package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

func openPackageFixture(t *testing.T, data []byte) *os.File {
	t.Helper()
	name := filepath.Join(t.TempDir(), "package")
	if err := os.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestExtractPackagedBinaryRejectsDamagedArchives(t *testing.T) {
	payload := []byte("executable content")
	zipData := zipBinaryFixture(t, "openvibely", payload)
	tarData := tarGzipBinaryFixture(t, "openvibely", payload)
	// Use a stored ZIP entry so changing payload bytes specifically tests CRC.
	var stored bytes.Buffer
	zw := zip.NewWriter(&stored)
	h := &zip.FileHeader{Name: "openvibely", Method: zip.Store}
	h.SetMode(0755)
	w, err := zw.CreateHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	corruptZIP := bytes.Clone(stored.Bytes())
	offset := bytes.Index(corruptZIP, payload)
	if offset < 0 {
		t.Fatal("missing payload")
	}
	corruptZIP[offset] ^= 1
	badGzipCRC := bytes.Clone(tarData)
	badGzipCRC[len(badGzipCRC)-8] ^= 1
	var symlink bytes.Buffer
	zw = zip.NewWriter(&symlink)
	h = &zip.FileHeader{Name: "openvibely"}
	h.SetMode(os.ModeSymlink | 0755)
	w, err = zw.CreateHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("target")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, format string
		data         []byte
		size         int64
	}{
		{"zip short metadata", "zip", zipData[:len(zipData)-1], int64(len(zipData))},
		{"zip long metadata", "zip", append(bytes.Clone(zipData), 0), int64(len(zipData))},
		{"tar short metadata", "tar.gz", tarData[:len(tarData)-1], int64(len(tarData))},
		{"tar long metadata", "tar.gz", append(bytes.Clone(tarData), 0), int64(len(tarData))},
		{"zip truncated", "zip", zipData[:len(zipData)-12], 0},
		{"zip CRC", "zip", corruptZIP, 0},
		{"gzip malformed", "tar.gz", []byte("invalid gzip"), 0},
		{"gzip truncated trailer", "tar.gz", tarData[:len(tarData)-1], 0},
		{"gzip truncated payload", "tar.gz", tarData[:len(tarData)/2], 0},
		{"gzip CRC", "tar.gz", badGzipCRC, 0},
		{"gzip appended garbage", "tar.gz", append(bytes.Clone(tarData), []byte("garbage")...), 0},
		{"zip symlink", "zip", symlink.Bytes(), 0},
		{"tar symlink", "tar.gz", tarGzipFixtures(t, []tarFixture{{name: "openvibely", typeflag: tar.TypeSymlink}}), 0},
		{"tar traversal", "tar.gz", tarGzipBinaryFixture(t, "../openvibely", payload), 0},
		{"zip metadata only", "zip", zipBinaryFixture(t, "._openvibely", payload), 0},
		{"tar metadata only", "tar.gz", tarGzipBinaryFixture(t, "._openvibely", payload), 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			size := tc.size
			if size == 0 {
				size = int64(len(tc.data))
			}
			output := filepath.Join(t.TempDir(), "output")
			if err := extractPackagedBinary(openPackageFixture(t, tc.data), size, tc.format, output); err == nil {
				t.Fatal("invalid archive accepted")
			}
			for _, name := range []string{output, output + ".partial"} {
				if _, err := os.Stat(name); !os.IsNotExist(err) {
					t.Fatalf("left output %s: %v", name, err)
				}
			}
		})
	}
}

func TestExtractPackagedBinaryWriteFailure(t *testing.T) {
	for _, format := range []string{"zip", "tar.gz"} {
		t.Run(format, func(t *testing.T) {
			data := zipBinaryFixture(t, "openvibely", []byte("payload"))
			if format == "tar.gz" {
				data = tarGzipBinaryFixture(t, "openvibely", []byte("payload"))
			}
			// A nonexistent output directory gives a deterministic open-for-write failure,
			// including when tests run with elevated privileges.
			output := filepath.Join(t.TempDir(), "missing", "output")
			if err := extractPackagedBinary(openPackageFixture(t, data), int64(len(data)), format, output); err == nil {
				t.Fatal("write failure ignored")
			}
			for _, name := range []string{output, output + ".partial"} {
				if _, err := os.Stat(name); !os.IsNotExist(err) {
					t.Fatalf("left output %s: %v", name, err)
				}
			}
		})
	}
}

func TestExtractPackagedBinaryUsesOpenedFile(t *testing.T) {
	for _, format := range []string{"zip", "tar.gz"} {
		t.Run(format, func(t *testing.T) {
			payload := []byte("verified executable")
			data := zipBinaryFixture(t, "openvibely", payload)
			if format == "tar.gz" {
				data = tarGzipBinaryFixture(t, "openvibely", payload)
			}
			name := filepath.Join(t.TempDir(), "package")
			if err := os.WriteFile(name, data, 0600); err != nil {
				t.Fatal(err)
			}
			input, err := openPackageFileForRename(name)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { input.Close() })
			// Replace the pathname with a different inode after opening. Both the size
			// check and archive reads must still use the original descriptor.
			if err := os.Rename(input.Name(), input.Name()+".verified"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(input.Name(), []byte("replacement"), 0600); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(t.TempDir(), "output")
			if err := extractPackagedBinary(input, int64(len(data)), format, output); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("output = %q", got)
			}
		})
	}
}

func TestExtractPackagedBinaryRenameFailureCleansPartial(t *testing.T) {
	data := zipBinaryFixture(t, "openvibely", []byte("payload"))
	output := filepath.Join(t.TempDir(), "directory")
	if err := os.Mkdir(output, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(output, "keep"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := extractPackagedBinary(openPackageFixture(t, data), int64(len(data)), "zip", output); err == nil {
		t.Fatal("rename failure ignored")
	}
	if _, err := os.Stat(output + ".partial"); !os.IsNotExist(err) {
		t.Fatalf("partial left after failure: %v", err)
	}
}

func TestExtractPackagedBinarySizeBounds(t *testing.T) {
	data := zipBinaryFixture(t, "openvibely", []byte("payload"))
	for _, size := range []int64{-1, 0, maxPackagedBinarySize + 1} {
		if err := extractPackagedBinary(openPackageFixture(t, data), size, "zip", filepath.Join(t.TempDir(), "output")); err == nil {
			t.Fatalf("accepted archive size %d", size)
		}
	}
	var oversized bytes.Buffer
	gz := gzip.NewWriter(&oversized)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "openvibely", Mode: 0755, Size: maxPackagedBinarySize + 1, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	// Intentionally omit the enormous payload; the declared size must be rejected.
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "output")
	if err := extractPackagedBinary(openPackageFixture(t, oversized.Bytes()), int64(oversized.Len()), "tar.gz", output); err == nil {
		t.Fatal("oversized executable accepted")
	}
	for _, name := range []string{output, output + ".partial"} {
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("left output: %v", err)
		}
	}
}
