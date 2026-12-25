package agenttools

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type slowReadFS struct {
	localFileSystem
	calls int
}

func (s *slowReadFS) ReadFileContext(ctx context.Context, path string) ([]byte, error) {
	return io.ReadAll(ReaderWithContext(ctx, s))
}

func (s *slowReadFS) Read(p []byte) (int, error) {
	s.calls++
	time.Sleep(time.Second)
	p[0] = 'x'
	if s.calls == 40 {
		return 1, io.EOF
	}
	return 1, nil
}

func TestReadFileDeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		duration time.Duration
		want     error
	}{
		{"default", 30 * time.Second, context.DeadlineExceeded},
		{"earlier deadline", 3 * time.Second, context.DeadlineExceeded},
		{"cancel", 2 * time.Second, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				switch tc.name {
				case "earlier deadline":
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, tc.duration)
					defer stop()
				case "cancel":
					time.AfterFunc(tc.duration, cancel)
				}
				fs := &slowReadFS{}
				start := time.Now()
				out, err := ExecuteFiles(ctx, ".", "read_file", []byte(`{"file_path":"slow"}`), fs)
				if out != "" || !errors.Is(err, tc.want) {
					t.Fatalf("out=%q err=%v", out, err)
				}
				if tc.name == "default" && !strings.Contains(err.Error(), "30s") {
					t.Fatalf("missing timeout duration: %v", err)
				}
				if elapsed := time.Since(start); elapsed < tc.duration || elapsed > tc.duration+time.Second || fs.calls < 1 || fs.calls > int(tc.duration/time.Second)+1 {
					t.Fatalf("elapsed %v, %d reads", elapsed, fs.calls)
				}
			})
		})
	}
}

func TestReadFileAlreadyCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Execute(ctx, ".", "read_file", []byte(`{"file_path":"missing"}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation before stat, got %v", err)
	}
}

func TestRunFileReadReleasesContext(t *testing.T) {
	var child context.Context
	out, err := RunFileRead(t.Context(), func(ctx context.Context) (string, error) { child = ctx; return "done", nil })
	if err != nil || out != "done" || child.Err() != context.Canceled {
		t.Fatalf("result=%q err=%v child=%v", out, err, child.Err())
	}
}
