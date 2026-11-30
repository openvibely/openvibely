package computertransfer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type faultyReader struct {
	io.Reader
	readErr, closeErr error
	closed            bool
}

func (r *faultyReader) Read(p []byte) (int, error) {
	if r.readErr != nil {
		return 0, r.readErr
	}
	return r.Reader.Read(p)
}
func (r *faultyReader) Close() error { r.closed = true; return r.closeErr }

type faultyWriter struct {
	bytes.Buffer
	writeErr, closeErr error
	closed             bool
}

func (w *faultyWriter) Write(p []byte) (int, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return w.Buffer.Write(p)
}
func (w *faultyWriter) Close() error { w.closed = true; return w.closeErr }

func TestCopyFailuresCloseBothStreams(t *testing.T) {
	fault := errors.New("injected failure")
	for _, kind := range []string{"read", "write", "source close", "destination close", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			src := &faultyReader{Reader: bytes.NewBufferString("payload")}
			dst := &faultyWriter{}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := fault
			switch kind {
			case "read":
				src.readErr = fault
			case "write":
				dst.writeErr = fault
			case "source close":
				src.closeErr = fault
			case "destination close":
				dst.closeErr = fault
			case "cancel":
				cancel()
				want = context.Canceled
			}
			_, err := Copy(ctx, dst, src, 10)
			if !errors.Is(err, want) || !src.closed || !dst.closed {
				t.Fatalf("err=%v source closed=%v destination closed=%v", err, src.closed, dst.closed)
			}
		})
	}
}

func TestReceiveCleanupAndExclusiveDestination(t *testing.T) {
	for _, kind := range []string{"empty", "exact", "overflow", "read", "close", "ownership", "cancel", "existing"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			src := &faultyReader{Reader: bytes.NewBufferString("12345678")}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var own func(*os.File) error
			fault := errors.New("fault")
			switch kind {
			case "empty":
				src.Reader = bytes.NewReader(nil)
			case "overflow":
				src.Reader = bytes.NewBufferString("123456789")
			case "read":
				src.readErr = fault
			case "close":
				src.closeErr = fault
			case "ownership":
				own = func(*os.File) error { return fault }
			case "cancel":
				cancel()
			case "existing":
				if err := os.WriteFile(filepath.Join(dir, "out"), []byte("original"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, err = Receive(ctx, root, "out", src, 8, own)
			entries, _ := os.ReadDir(dir)
			if kind == "empty" || kind == "exact" {
				if err != nil || len(entries) != 1 {
					t.Fatal(err, entries)
				}
				return
			}
			if err == nil {
				t.Fatal("accepted failure")
			}
			if kind == "existing" {
				data, _ := os.ReadFile(filepath.Join(dir, "out"))
				if string(data) != "original" {
					t.Fatal("overwritten")
				}
			} else if len(entries) != 0 {
				t.Fatal("partial file remains", entries)
			}
		})
	}
}

func TestUploadGrowingSourceAndErrors(t *testing.T) {
	for _, kind := range []string{"grow", "read", "close"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "source")
			if err := os.WriteFile(path, []byte("12345678"), 0600); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			info, err := f.Stat()
			if err != nil || info.Size() != 8 {
				t.Fatal(info, err)
			}
			src := &faultyReader{Reader: f}
			defer f.Close()
			fault := errors.New("fault")
			switch kind {
			case "grow":
				w, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				_, err = w.WriteString("9")
				if err != nil {
					t.Fatal(err)
				}
				w.Close()
			case "read":
				src.readErr = fault
			case "close":
				src.closeErr = fault
			}
			body := Upload(t.Context(), src, 8)
			defer body.Close()
			_, err = io.Copy(io.Discard, body)
			if err == nil {
				t.Fatal("failure framed as clean EOF")
			}
			if err = body.Err(); err == nil {
				t.Fatal("upload succeeded")
			}
		})
	}
}

// net/http requires request Body.Close to unblock an outstanding Read.
type notifyingTransferSource struct {
	*io.PipeReader
	started chan struct{}
}

func (r notifyingTransferSource) Read(p []byte) (int, error) {
	close(r.started)
	return r.PipeReader.Read(p)
}
func TestUploadCloseUnblocksRead(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	started := make(chan struct{})
	body := Upload(t.Context(), notifyingTransferSource{reader, started}, 8)
	readDone := make(chan error, 1)
	go func() { _, err := body.Read(make([]byte, 1)); readDone <- err }()
	<-started
	closeDone := make(chan error, 1)
	go func() { closeDone <- body.Close() }()
	select {
	case err := <-closeDone:
		if err == nil {
			t.Fatal("premature Close succeeded")
		}
	case <-time.After(time.Second):
		writer.Close() // Unblock a regression before failing.
		t.Fatal("Close could not interrupt Read")
	}
	select {
	case err := <-readDone:
		if err == nil {
			t.Fatal("interrupted Read succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("Read remained blocked")
	}
}
