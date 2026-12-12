package filecontent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// VideoThumbnailPath uses the immutable upload path resolved from the file ID.
// Rows sharing one stored file also share the preview and its cleanup lifetime.
func VideoThumbnailPath(path string) string {
	return filepath.Join(filepath.Dir(path), ".ov-thumbnails", fmt.Sprintf("%x.jpg", sha256.Sum256([]byte(filepath.Base(path)))))
}

func RemoveVideoThumbnail(path string) {
	if path == "" {
		return
	}
	dest := VideoThumbnailPath(path)
	if os.Remove(dest) == nil {
		_ = os.Remove(filepath.Dir(dest)) // Only succeeds if empty.
	}
}

type thumbnailJob struct {
	done   chan struct{}
	cancel context.CancelFunc
	users  int
	data   []byte
	err    error
}

type thumbnailTask struct {
	slots  chan struct{}
	active int
}

// VideoThumbnails is shared by the HTTP and remote action paths on the owner.
// Only misses compete for slots. A caller leaving a task releases its interest
// without canceling a concurrent request from another window.
type VideoThumbnails struct {
	mu     sync.Mutex
	tasks  map[string]*thumbnailTask
	jobs   map[string]*thumbnailJob
	decode func(context.Context, string) ([]byte, error)
}

func (v *VideoThumbnails) Get(ctx context.Context, task, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("missing video")
	}
	dest := VideoThumbnailPath(path)
	if data := cachedJPEG(dest, info); data != nil {
		return data, nil
	}
	v.mu.Lock()
	if v.jobs == nil {
		v.jobs = make(map[string]*thumbnailJob)
		v.tasks = make(map[string]*thumbnailTask)
	}
	job := v.jobs[dest]
	if job == nil {
		group := v.tasks[task]
		if group == nil {
			group = &thumbnailTask{slots: make(chan struct{}, 4)}
			v.tasks[task] = group
		}
		group.active++
		work, cancel := context.WithCancel(context.WithoutCancel(ctx))
		job = &thumbnailJob{done: make(chan struct{}), cancel: cancel}
		v.jobs[dest] = job
		go func() {
			defer cancel()
			select {
			case group.slots <- struct{}{}:
				job.data, job.err = v.generate(work, path, dest, info)
				<-group.slots
			case <-work.Done():
				job.err = work.Err()
			}
			v.mu.Lock()
			defer v.mu.Unlock()
			group.active--
			if group.active == 0 {
				delete(v.tasks, task)
			}
			close(job.done)
			if job.err != nil && work.Err() == nil {
				// Back off malformed videos and unavailable decoders across repeated swaps.
				time.AfterFunc(time.Minute, func() {
					v.mu.Lock()
					defer v.mu.Unlock()
					if v.jobs[dest] == job {
						delete(v.jobs, dest)
					}
				})
			} else if v.jobs[dest] == job {
				delete(v.jobs, dest)
			}
		}()
	}
	job.users++
	v.mu.Unlock()
	select {
	case <-job.done:
		return job.data, job.err
	case <-ctx.Done():
		v.mu.Lock()
		defer v.mu.Unlock()
		job.users--
		if job.users == 0 && v.jobs[dest] == job {
			delete(v.jobs, dest)
			job.cancel()
		}
		return nil, ctx.Err()
	}
}

func cachedJPEG(dest string, source os.FileInfo) []byte {
	info, err := os.Stat(dest)
	if err != nil || info.ModTime().Before(source.ModTime()) || info.Size() > 1<<20 || !info.Mode().IsRegular() {
		return nil
	}
	data, err := os.ReadFile(dest)
	if err != nil || !validThumbnail(data) {
		return nil
	}
	return data
}

func validThumbnail(data []byte) bool {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	return err == nil && cfg.Width > 0 && cfg.Height > 0 && cfg.Width <= 1024 && cfg.Height <= 1024 && bytes.HasSuffix(data, []byte{0xff, 0xd9})
}

func (v *VideoThumbnails) generate(ctx context.Context, path, dest string, info os.FileInfo) ([]byte, error) {
	if data := cachedJPEG(dest, info); data != nil {
		return data, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	decode := v.decode
	if decode == nil {
		decode = decodeVideoFrame
	}
	data, err := decode(ctx, path)
	if err != nil {
		return nil, err
	}
	if len(data) > 1<<20 || !validThumbnail(data) {
		return nil, errors.New("invalid video thumbnail")
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	dir := filepath.Dir(dest)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, ".frame-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if err = os.Rename(f.Name(), dest); err != nil {
		return nil, err
	}
	if current, err := os.Stat(path); err != nil || !os.SameFile(info, current) || current.ModTime() != info.ModTime() {
		RemoveVideoThumbnail(path)
		return nil, errors.New("video changed")
	}
	return data, nil
}

func decodeVideoFrame(ctx context.Context, path string) ([]byte, error) {
	input, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "ov-video-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	output := filepath.Join(dir, "preview.jpg")
	if ffmpeg, err := exec.LookPath("ffmpeg"); err == nil {
		if data := ffmpegThumbnail(ctx, ffmpeg, input, output); data != nil {
			return data, nil
		}
	}
	switch runtime.GOOS {
	case "darwin":
		if err := exec.CommandContext(ctx, "/usr/bin/qlmanage", "-t", "-s", "480", "-o", dir, input).Run(); err != nil {
			return nil, err
		}
		f, err := os.Open(filepath.Join(dir, filepath.Base(input)+".png"))
		if err != nil {
			return nil, err
		}
		defer f.Close()
		img, err := png.Decode(f)
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85})
		return buf.Bytes(), err
	case "windows":
		cmd := exec.CommandContext(ctx, "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", windowsImagePreviewScript)
		cmd.Env = append(os.Environ(), "OPENVIBELY_PREVIEW_INPUT="+input, "OPENVIBELY_PREVIEW_OUTPUT="+output)
		if err := cmd.Run(); err != nil {
			return nil, err
		}
		return os.ReadFile(output)
	default:
		return nil, errors.New("no supported video decoder")
	}
}

func ffmpegThumbnail(ctx context.Context, ffmpeg, input, output string) []byte {
	// Reject playlists and network protocols. Retry at the start for short clips.
	for _, pos := range []string{"0.1", "0"} {
		cmd := exec.CommandContext(ctx, ffmpeg,
			"-nostdin", "-v", "error", "-y", "-protocol_whitelist", "file",
			"-format_whitelist", "mov,mp4,m4a,3gp,3g2,mj2,matroska,webm,ogg",
			"-threads", "1", "-ss", pos, "-i", input, "-map", "0:v:0", "-frames:v", "1",
			"-vf", "scale=480:480:force_original_aspect_ratio=decrease", "-threads", "1", "-q:v", "4", output)
		if cmd.Run() == nil {
			if data, err := os.ReadFile(output); err == nil && validThumbnail(data) {
				return data
			}
		}
	}
	return nil
}
