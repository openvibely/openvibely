package filecontent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func testVideo(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name+".mp4")
	require.NoError(t, os.WriteFile(path, []byte("fixture"), 0600))
	return path
}

func TestVideoThumbnailsIndependentTasksAndCancellation(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 12, 8)), nil))
	started := make(chan string, 12)
	release := make(chan struct{})
	defer func() {
		if release != nil {
			close(release)
		}
	}()
	var calls atomic.Int32
	v := VideoThumbnails{decode: func(ctx context.Context, path string) ([]byte, error) {
		calls.Add(1)
		started <- path
		select {
		case <-release:
			return buf.Bytes(), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	run := func(ctx context.Context, task, path string) <-chan error {
		done := make(chan error, 1)
		go func() { _, err := v.Get(ctx, task, path); done <- err }()
		return done
	}
	var results []<-chan error
	for i := range 4 {
		p := testVideo(t, dir, fmt.Sprint(i))
		results = append(results, run(ctx, "first", p))
	}
	for range 4 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("four workers did not start")
		}
	}
	queued, stop := context.WithCancel(ctx)
	defer stop()
	fifth := run(queued, "first", testVideo(t, dir, "queued"))
	require.Eventually(t, func() bool { v.mu.Lock(); defer v.mu.Unlock(); return v.tasks["first"].active == 5 }, time.Second, time.Millisecond)
	p := testVideo(t, dir, "other")
	results = append(results, run(ctx, "second", p))
	select {
	case got := <-started:
		require.Equal(t, p, got)
	case <-ctx.Done():
		t.Fatal("other task blocked")
	}
	stop()
	require.ErrorIs(t, <-fifth, context.Canceled)
	duplicate, leave := context.WithCancel(ctx)
	defer leave()
	dup := run(duplicate, "second", p)
	require.Eventually(t, func() bool {
		v.mu.Lock()
		defer v.mu.Unlock()
		j := v.jobs[VideoThumbnailPath(p)]
		return j != nil && j.users == 2
	}, time.Second, time.Millisecond)
	leave()
	require.ErrorIs(t, <-dup, context.Canceled)
	close(release)
	for _, done := range results {
		require.NoError(t, <-done)
	}
	release = nil
	require.EqualValues(t, 5, calls.Load())
	require.NoFileExists(t, VideoThumbnailPath(filepath.Join(dir, "queued.mp4")))
	var reopened VideoThumbnails
	data, err := reopened.Get(ctx, "second", p)
	require.NoError(t, err)
	require.Equal(t, buf.Bytes(), data)
	RemoveVideoThumbnail(p)
	require.NoFileExists(t, VideoThumbnailPath(p))
}

func TestVideoThumbnailFailureBackoff(t *testing.T) {
	calls := 0
	v := VideoThumbnails{decode: func(context.Context, string) ([]byte, error) { calls++; return nil, errors.New("no decoder") }}
	path := testVideo(t, t.TempDir(), "broken")
	for range 5 {
		data, err := v.Get(t.Context(), "task", path)
		require.Error(t, err)
		require.Empty(t, data)
	}
	require.Equal(t, 1, calls)
	require.NoFileExists(t, VideoThumbnailPath(path))
}

func TestVideoThumbnailFFmpeg(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("FFmpeg unavailable")
	}
	input, err := filepath.Abs("../../web/templates/pages/testdata/video-preview.webm")
	require.NoError(t, err)
	output := filepath.Join(t.TempDir(), "preview.jpg")
	data := ffmpegThumbnail(t.Context(), ffmpeg, input, output)
	img, err := jpeg.Decode(bytes.NewReader(data))
	require.NoError(t, err)
	require.LessOrEqual(t, max(img.Bounds().Dx(), img.Bounds().Dy()), 480)
}
