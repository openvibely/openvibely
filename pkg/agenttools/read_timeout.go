package agenttools

import (
	"context"
	"fmt"
	"io"
	"time"
)

const fileReadTimeout = 30 * time.Second

var errFileReadTimeout = fmt.Errorf("file read timed out after %s: %w", fileReadTimeout, context.DeadlineExceeded)

// RunFileRead gives a file read one deadline, including formatting.
// An earlier caller deadline or cancellation takes precedence.
func RunFileRead[T any](ctx context.Context, read func(context.Context) (T, error)) (T, error) {
	var zero T
	ctx, cancel := context.WithTimeoutCause(ctx, fileReadTimeout, errFileReadTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	out, err := read(ctx)
	if stopped := ctx.Err(); stopped != nil {
		if context.Cause(ctx) == errFileReadTimeout {
			return zero, errFileReadTimeout
		}
		return zero, stopped
	}
	return out, err
}

// ReaderWithContext checks cancellation between bounded reads. A filesystem call
// already blocked in the kernel must return before cancellation takes effect.
func ReaderWithContext(ctx context.Context, r io.Reader) io.Reader {
	return fileReadReader{ctx, r}
}

type fileReadReader struct {
	ctx context.Context
	src io.Reader
}

func (r fileReadReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.src.Read(p[:min(len(p), 256<<10)])
	if stopped := r.ctx.Err(); stopped != nil {
		return 0, stopped
	}
	return n, err
}
