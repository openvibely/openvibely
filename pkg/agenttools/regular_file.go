package agenttools

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os"
)

// ReadRegularFile follows links but rejects special files before opening them.
func ReadRegularFile(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := checkRegularFile(os.Stat(path)); err != nil {
		return nil, err
	}
	return readCheckedPath(ctx, path)
}

// The path can change after Stat. Open without waiting for a FIFO writer,
// then validate the same descriptor we will read from.
func readCheckedPath(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|regularReadFlags, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err := checkRegularFile(info, err); err != nil {
		return nil, err
	}

	// Check the size plus ReadFrom's EOF probe before converting to int.
	// Read to EOF even if the file changes after Stat.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reader := ReaderWithContext(ctx, f)
	size := info.Size()
	if size <= 0 || size > math.MaxInt-bytes.MinRead {
		return io.ReadAll(reader)
	}
	var buf bytes.Buffer
	buf.Grow(int(size) + bytes.MinRead)
	_, err = buf.ReadFrom(reader)
	return buf.Bytes(), err
}

func checkRegularFile(info os.FileInfo, err error) error {
	if err != nil {
		return err
	}
	mode := info.Mode()
	if mode.IsRegular() {
		return nil
	}
	kind := "a special file"
	switch {
	case mode.IsDir():
		kind = "a directory"
	case mode&os.ModeNamedPipe != 0:
		kind = "a named pipe"
	case mode&os.ModeSocket != 0:
		kind = "a socket"
	case mode&os.ModeDevice != 0:
		kind = "a device"
	}
	return fmt.Errorf("%s is %s. Only regular files are supported", info.Name(), kind)
}
