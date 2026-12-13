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

func TestVideoThumbnailsIndependentTasksAndNavigation(t *testing.T) {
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
	queuedPath := testVideo(t, dir, "queued")
	fifth := run(queued, "first", queuedPath)
	require.Eventually(t, func() bool { v.mu.Lock(); defer v.mu.Unlock(); return v.tasks["first"].active == 5 }, time.Second, time.Millisecond)
	p := testVideo(t, dir, "other")
	view, leave := context.WithCancel(ctx)
	defer leave()
	firstView := run(view, "second", p)
	select {
	case got := <-started:
		require.Equal(t, p, got)
	case <-ctx.Done():
		t.Fatal("other task blocked")
	}
	v.mu.Lock()
	queuedJob := v.jobs[VideoThumbnailPath(queuedPath)]
	runningJob := v.jobs[VideoThumbnailPath(p)]
	v.mu.Unlock()
	require.NotNil(t, queuedJob)
	require.NotNil(t, runningJob)

	// Leave both tasks with no remaining callers, then revisit the running one.
	stop()
	require.ErrorIs(t, <-fifth, context.Canceled)
	leave()
	require.ErrorIs(t, <-firstView, context.Canceled)
	v.mu.Lock()
	retained := v.jobs[VideoThumbnailPath(p)]
	v.mu.Unlock()
	require.Same(t, runningJob, retained)
	results = append(results, run(ctx, "second", p))
	close(release)
	for _, done := range results {
		require.NoError(t, <-done)
	}
	// The fifth job must finish even though nobody revisited the first task.
	select {
	case <-queuedJob.done:
		require.NoError(t, queuedJob.err)
	case <-ctx.Done():
		t.Fatal("abandoned queued thumbnail did not finish")
	}
	release = nil
	require.EqualValues(t, 6, calls.Load())
	require.FileExists(t, VideoThumbnailPath(queuedPath))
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
