// Package computertransfer implements bounded file transfer copies. Path policy
// and source identity checks remain with the caller.
package computertransfer

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"sync"
)

var (
	ErrLimit       = errors.New("file exceeds 25 MB")
	ErrDestination = errors.New("destination already exists or is unavailable")
	ErrOwnership   = errors.New("file ownership failed")
)

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func copyBounded(ctx context.Context, dst io.Writer, src io.Reader, limit int64) (int64, error) {
	// Hide optional ReaderFrom/WriterTo methods so the copy always uses a fixed
	// buffer, and probe one byte beyond the limit even without a length header.
	// Batch small HTTP chunks into bounded writes to avoid one filesystem
	// syscall per network read.
	buffered := bufio.NewWriterSize(dst, 256<<10)
	n, err := io.CopyBuffer(struct{ io.Writer }{buffered}, contextReader{ctx, io.LimitReader(src, limit+1)}, make([]byte, 32<<10))
	if n > limit {
		err = errors.Join(err, ErrLimit)
	}
	if err == nil {
		err = buffered.Flush()
	}
	return n, errors.Join(err, ctx.Err())
}

// Copy closes both streams before reporting success, including on copy failure.
func Copy(ctx context.Context, dst io.WriteCloser, src io.ReadCloser, limit int64) (int64, error) {
	n, err := copyBounded(ctx, dst, src, limit)
	return n, errors.Join(err, src.Close(), dst.Close(), ctx.Err())
}

// Receive creates exclusively inside root. A failed transfer never leaves a
// partial destination; existing files (including symlinks) are never opened.
func Receive(ctx context.Context, root *os.Root, path string, src io.ReadCloser, limit int64, own func(*os.File) error) (n int64, err error) {
	f, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return 0, errors.Join(ErrDestination, err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, root.Remove(path))
		}
	}()
	if own != nil {
		if err = own(f); err != nil {
			return 0, errors.Join(ErrOwnership, err, f.Close())
		}
	}
	return Copy(ctx, f, src, limit)
}

// UploadBody reads directly into the HTTP transport's bounded buffer. A source
// failure (including Close) is returned before a clean EOF can complete HTTP
// framing. The mutex coordinates transport Close with Read on the source file.
type UploadBody struct {
	mu        sync.Mutex
	readMu    sync.Mutex
	ctx       context.Context
	src       io.ReadCloser
	remaining int64
	limit     int64
	total     int64
	finished  bool
	err       error
}

func Upload(ctx context.Context, src io.ReadCloser, limit int64) *UploadBody {
	return &UploadBody{ctx: ctx, src: src, remaining: limit + 1, limit: limit}
}

func (b *UploadBody) finish(err error) {
	b.err = errors.Join(err, b.src.Close())
	b.finished = true
}

func (b *UploadBody) Read(p []byte) (int, error) {
	b.readMu.Lock()
	defer b.readMu.Unlock()
	b.mu.Lock()
	if b.finished {
		err := b.err
		b.mu.Unlock()
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	if err := b.ctx.Err(); err != nil {
		b.finish(err)
		err = b.err
		b.mu.Unlock()
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	// Close must be able to close the source while this read is blocked.
	b.mu.Unlock()
	n, err := b.src.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished {
		return n, b.err
	}
	b.total += int64(n)
	b.remaining -= int64(n)
	if b.total > b.limit {
		b.finish(ErrLimit)
		return n, b.err
	}
	if err != nil {
		if err == io.EOF {
			err = nil
		}
		b.finish(err)
		if b.err != nil {
			return n, b.err
		}
		return n, io.EOF
	}
	return n, nil
}

// WriteTo lets the HTTP transport emit larger chunks without introducing a
// second producer or a whole-file buffer. Read still enforces every limit and
// source-close check, including when the transport chooses this fast path.
func (b *UploadBody) WriteTo(w io.Writer) (int64, error) {
	return io.CopyBuffer(struct{ io.Writer }{w}, struct{ io.Reader }{b}, make([]byte, 256<<10))
}

func (b *UploadBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.finished {
		b.finish(io.ErrUnexpectedEOF)
	}
	return b.err
}

// Err reports a source or premature-close failure after HTTP has finished.
func (b *UploadBody) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}
