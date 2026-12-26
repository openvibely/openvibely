// Command precompress prepares gzip variants for the shared page shell.
// Leave large, on-demand vendor libraries to the runtime cache.
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"log"
	"os"
	"path/filepath"
)

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: precompress dist output")
	}
	for _, pattern := range []string{"*.css", "*.js", "vendor/htmx.min.js", "vendor/idiomorph-ext.min.js"} {
		files, err := filepath.Glob(filepath.Join(os.Args[1], pattern))
		if err != nil || len(files) == 0 {
			log.Fatalf("matching %s failed (%v)", pattern, err)
		}
		for _, file := range files {
			data, err := os.ReadFile(file)
			if err != nil {
				log.Fatal(err)
			}
			var buf bytes.Buffer
			w, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
			if _, err := w.Write(data); err != nil {
				log.Fatal(err)
			}
			if err := w.Close(); err != nil {
				log.Fatal(err)
			}
			name := fmt.Sprintf("%s.%x.gz", filepath.Base(file), sha256.Sum256(data))
			if err := os.WriteFile(filepath.Join(os.Args[2], name), buf.Bytes(), 0644); err != nil {
				log.Fatal(err)
			}
		}
	}
}
