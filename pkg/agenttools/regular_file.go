package agenttools

import (
	"bytes"
	"fmt"
	"io"
	"os"
)

// ReadRegularFile follows links but rejects special files before opening them.
func ReadRegularFile(path string) ([]byte, error) {
	if err := checkRegularFile(os.Stat(path)); err != nil {
		return nil, err
	}
	return readCheckedPath(path)
}

// The path can change after Stat. Open without waiting for a FIFO writer,
// then validate the same descriptor we will read from.
func readCheckedPath(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|regularReadFlags, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err := checkRegularFile(info, err); err != nil {
		return nil, err
	}

	// Size is only a hint. Avoid large speculative allocations and keep
	// reading to EOF even if the file changes after Stat.
	const maxPrealloc = 64 << 20
	size := info.Size()
	if size <= 0 || size > maxPrealloc {
		return io.ReadAll(f)
	}
	var buf bytes.Buffer
	buf.Grow(int(size) + bytes.MinRead) // Leave room for ReadFrom's EOF probe.
	_, err = buf.ReadFrom(f)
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
