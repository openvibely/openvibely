package pageplugins

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
)

// Independent v2 encoding oracle, using complete file contents instead of copying.
func expectedTreeHash(files map[string]string) string {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	h := sha256.New()
	h.Write([]byte("openvibely-page-plugin-tree-v2\x00"))
	for _, p := range paths {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write([]byte(p))
		digest := sha256.Sum256([]byte(files[p]))
		h.Write(digest[:])
	}
	return HashPrefix + hex.EncodeToString(h.Sum(nil))
}

func TestHashTreeV2Compatibility(t *testing.T) {
	fixtures := []map[string]string{{}, {"empty": ""}, {"z": "last", "a/z": "nested", "a.txt": "first", "empty": ""}, {"a": "ab", "b": "c"}, {"a": "a", "b": "bc"}, {"renamed": "ab", "b": "c"}, {"a": "changed", "b": "c"}}
	seen := map[string]bool{}
	for i, files := range fixtures {
		root := t.TempDir()
		for p, data := range files {
			full := filepath.Join(root, filepath.FromSlash(p))
			if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
		}
		got, err := HashTree(os.DirFS(root))
		if err != nil || got != expectedTreeHash(files) {
			t.Fatalf("fixture %d: %s, %v", i, got, err)
		}
		if seen[got] {
			t.Fatalf("distinct trees collided: %d", i)
		}
		seen[got] = true
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			for j := 0; j < 10; j++ {
				h, err := HashTree(os.DirFS(root))
				if err != nil || h != got {
					t.Fatalf("concurrent hash: %s, %v", h, err)
				}
			}
		})
	}
}

func TestHashTreeRejectsLimitsAndSpecialFiles(t *testing.T) {
	for _, mode := range []fs.FileMode{fs.ModeSymlink, fs.ModeNamedPipe, fs.ModeSocket, fs.ModeDevice} {
		t.Run(mode.String(), func(t *testing.T) {
			if _, err := HashTree(fstest.MapFS{"special": {Mode: mode}}); err == nil {
				t.Fatal("accepted special file")
			}
		})
	}
	files := fstest.MapFS{}
	for i := 0; i < MaxPackageFiles+1; i++ {
		files[fmt.Sprint(i)] = &fstest.MapFile{}
	}
	if _, err := HashTree(files); err == nil {
		t.Fatal("accepted too many files")
	}
	root := t.TempDir()
	f, err := os.Create(filepath.Join(root, "large"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(MaxPackageBytes + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := HashTree(os.DirFS(root)); err == nil {
		t.Fatal("accepted too many bytes")
	}
}

type failingHashFS struct {
	fs.FS
	file *failingHashFile
}

func (f failingHashFS) Open(p string) (fs.File, error) {
	opened, err := f.FS.Open(p)
	if err == nil && p == "file" {
		f.file.File = opened
		return f.file, nil
	}
	return opened, err
}

type failingHashFile struct {
	fs.File
	closed, wroteTo bool
	readErr         error
}

func (f *failingHashFile) Read(p []byte) (int, error) { copy(p, "partial"); return 7, f.readErr }
func (f *failingHashFile) Close() error               { f.closed = true; return f.File.Close() }
func (f *failingHashFile) WriteTo(w io.Writer) (int64, error) {
	f.wroteTo = true
	return io.Copy(w, strings.NewReader("bypassed"))
}
func TestHashTreeReadFailureClosesAndDoesNotUseWriterTo(t *testing.T) {
	sentinel := errors.New("read failed")
	file := &failingHashFile{readErr: sentinel}
	_, err := HashTree(failingHashFS{FS: fstest.MapFS{"file": {Data: []byte("data")}}, file: file})
	if !errors.Is(err, sentinel) || !file.closed || file.wroteTo {
		t.Fatalf("err=%v closed=%v WriterTo=%v", err, file.closed, file.wroteTo)
	}
}
