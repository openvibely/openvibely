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
	failedSource os.FileInfo
	task         string
	cancel       context.CancelFunc
	done         chan struct{}
	data         []byte
	err          error
}

type thumbnailTask struct {
	slots  chan struct{}
	active int
}

// VideoThumbnails is shared by the HTTP and remote action paths on the owner.
// Only misses compete for slots. Once queued, a job belongs to the cache.
// Navigation stops the caller waiting but leaves the job available for reuse.
type VideoThumbnails struct {
	mu     sync.Mutex
	tasks  map[string]*thumbnailTask
	jobs   map[string]*thumbnailJob
	decode func(context.Context, string) ([]byte, error)
}

// CancelTasks stops queued and active decoders after deletion commits. Wait for
// any final rename before the caller removes saved thumbnails.
func (v *VideoThumbnails) CancelTasks(ids ...string) {
	deleted := make(map[string]bool, len(ids))
	for _, id := range ids {
		deleted[id] = true
	}
	var pending []<-chan struct{}
	v.mu.Lock()
	for _, job := range v.jobs {
		if deleted[job.task] && job.cancel != nil {
			job.cancel()
			pending = append(pending, job.done)
		}
	}
	v.mu.Unlock()
	for _, done := range pending {
		<-done
	}
}

func (v *VideoThumbnails) Get(ctx context.Context, task, path string, checkTask func(context.Context) error) ([]byte, error) {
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
	if runtime.GOOS == "windows" {
		// Windows resolves file IDs lazily by path. Capture this file's ID
		// before a replacement can make both lookups point to the new file.
		_ = os.SameFile(info, info)
	}
	v.mu.Lock()
	if v.jobs == nil {
		v.jobs = make(map[string]*thumbnailJob)
		v.tasks = make(map[string]*thumbnailTask)
	}
	job := v.jobs[dest]
	// Only completed failures have a failedSource. Keep sharing active jobs.
	if job != nil && job.failedSource != nil && !sameVideoSource(job.failedSource, info) {
		job = nil
	}
	if job == nil {
		group := v.tasks[task]
		if group == nil {
			group = &thumbnailTask{slots: make(chan struct{}, 4)}
			v.tasks[task] = group
		}
		group.active++
		work, cancel := context.WithCancel(context.WithoutCancel(ctx))
		job = &thumbnailJob{done: make(chan struct{}), task: task, cancel: cancel}
		v.jobs[dest] = job
		go func() {
			defer cancel()
			select {
			case group.slots <- struct{}{}:
				defer func() { <-group.slots }()
				// An authorized request can reach the queue after deletion committed.
				// Recheck ownership once registered, before starting the decoder.
				job.err = work.Err()
				if job.err == nil && checkTask != nil {
					job.err = checkTask(work)
				}
				if job.err == nil {
					job.data, job.err = v.generate(work, path, dest, info)
				}
			case <-work.Done():
				job.err = work.Err()
			}
			v.mu.Lock()
			defer v.mu.Unlock()
			group.active--
			if group.active == 0 {
				delete(v.tasks, task)
			}
			job.cancel = nil
			close(job.done)
			if job.err != nil && work.Err() == nil {
				job.failedSource = info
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
	v.mu.Unlock()
	select {
	case <-job.done:
		return job.data, job.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func sameVideoSource(a, b os.FileInfo) bool {
	return a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && os.SameFile(a, b)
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
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 1024 || cfg.Height > 1024 || !bytes.HasSuffix(data, []byte{0xff, 0xd9}) {
		return false
	}
	// DecodeConfig only reads headers, so a damaged scan still needs a full decode.
	_, err = jpeg.Decode(bytes.NewReader(data))
	return err == nil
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
	if current, err := os.Stat(path); err != nil || !sameVideoSource(info, current) {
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
