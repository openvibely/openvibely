package static

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"path"
	"testing"
)

func TestPrecompressedAssets(t *testing.T) {
	for _, name := range shellAssets(t) {
		t.Run(name, func(t *testing.T) {
			src, err := fs.ReadFile(dist, name)
			if err != nil {
				t.Fatal(err)
			}
			file := fmt.Sprintf("precompressed/%s.%x.gz", path.Base(name), sha256.Sum256(src))
			body, err := compressed.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			r, err := gzip.NewReader(bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got, err := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(src, got) {
				t.Fatal("gzip variant differs from embedded source")
			}
			if served, ok := gzipped(name); !ok || !bytes.Equal(served, body) {
				t.Fatal("unexpected gzip response")
			}
		})
	}
}
