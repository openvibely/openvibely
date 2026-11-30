package skilldeps

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTarTraversalParity(t *testing.T) {
	for _, deb := range []bool{false, true} {
		t.Run(fmt.Sprintf("deb=%v", deb), func(t *testing.T) {
			x := extractor{ctx: context.Background(), root: t.TempDir(), links: map[string]string{}}
			stream := officeTar(t, []*tar.Header{
				{Name: "./", Typeflag: tar.TypeDir},
				{Name: "./bin/", Typeflag: tar.TypeDir, Mode: 0755},
				{Name: "./bin/tool", Typeflag: tar.TypeReg, Mode: 0755, Size: 1},
				{Name: "other", Typeflag: tar.TypeRegA, Mode: 0644, Size: 1},
				{Name: "bin/link", Typeflag: tar.TypeSymlink, Linkname: "tool"},
			})
			if err := extractTar(&x, stream, deb); err != nil {
				t.Fatal(err)
			}
			if x.count != 4 || x.bytes != 2 {
				t.Fatalf("counters: %d %d", x.count, x.bytes)
			}
			if _, err := os.Lstat(filepath.Join(x.root, "bin/link")); !os.IsNotExist(err) {
				t.Fatalf("link finalized early: %v", err)
			}
			if err := x.finishLinks(); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"bin/tool", "other", "bin/link"} {
				if b, err := os.ReadFile(filepath.Join(x.root, name)); err != nil || string(b) != "x" {
					t.Fatalf("%s: %q %v", name, b, err)
				}
			}
			if err := extractTar(&x, bytes.NewReader(nil), deb); err != nil {
				t.Fatalf("EOF: %v", err)
			}
		})
	}
}

func TestTarAdmissionAndValidationOrder(t *testing.T) {
	cases := []struct {
		name          string
		header        tar.Header
		ordinary, deb string
	}{
		{"absolute link", tar.Header{Name: "bin/link", Typeflag: tar.TypeSymlink, Linkname: "/bin/tool"}, "unsafe archive symlink", ""},
		{"traversal", tar.Header{Name: "../escape", Typeflag: tar.TypeReg}, `unsafe archive path "../escape"`, `unsafe DEB payload path "../escape"`},
		{"escaping link", tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../escape"}, "archive symlink escapes package", "archive symlink escapes package"},
		{"hardlink", tar.Header{Name: "link", Typeflag: tar.TypeLink, Linkname: "tool"}, "unsupported archive entry type 49", "unsupported DEB payload type 49"},
		{"fifo", tar.Header{Name: "fifo", Typeflag: tar.TypeFifo}, "unsupported archive entry type 54", "unsupported DEB payload type 54"},
		{"root before rebasing", tar.Header{Name: "./", Typeflag: tar.TypeSymlink, Linkname: "/../escape"}, "", ""},
		{"root before type", tar.Header{Name: ".", Typeflag: tar.TypeFifo}, "unsupported archive entry type 54", ""},
		{"path before type", tar.Header{Name: "../escape", Typeflag: tar.TypeFifo}, "unsupported archive entry type 54", `unsafe DEB payload path "../escape"`},
		{"path before rebasing", tar.Header{Name: "../escape", Typeflag: tar.TypeSymlink, Linkname: "/../bad"}, `unsafe archive path "../escape"`, `unsafe DEB payload path "../escape"`},
		{"unsafe absolute target", tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/../bad"}, "unsafe archive symlink", `unsafe DEB link target "/../bad"`},
	}
	for _, tc := range cases {
		for _, deb := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/deb=%v", tc.name, deb), func(t *testing.T) {
				x := extractor{ctx: context.Background(), root: t.TempDir(), links: map[string]string{}}
				err := extractTar(&x, officeTar(t, []*tar.Header{&tc.header}), deb)
				want := tc.ordinary
				if deb {
					want = tc.deb
				}
				if want == "" {
					if err != nil {
						t.Fatal(err)
					}
				} else if err == nil || err.Error() != want {
					t.Fatalf("got %v, want %s", err, want)
				}
				if tc.name == "absolute link" && deb && x.links["bin/link"] != "tool" {
					t.Fatalf("rebased link: %v", x.links)
				}
			})
		}
	}
}

func TestTarReadAndCancellationFailures(t *testing.T) {
	for _, deb := range []bool{false, true} {
		for _, cancelled := range []bool{false, true} {
			t.Run(fmt.Sprintf("deb=%v/cancel=%v", deb, cancelled), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				stream := officeTar(t, []*tar.Header{{Name: "tool", Mode: 0755, Size: 10}})
				var source io.Reader = io.LimitReader(stream, 515)
				want := "unexpected EOF"
				if cancelled {
					cancel()
					source = stream
					want = "context canceled"
				}
				x := extractor{ctx: ctx, root: t.TempDir(), links: map[string]string{}}
				if err := extractTar(&x, source, deb); err == nil || err.Error() != want {
					t.Fatalf("got %v, want %s", err, want)
				}
			})
		}
	}
}

func TestDEBPayloadsShareLimitsAndDeferredLinks(t *testing.T) {
	x := extractor{ctx: context.Background(), root: t.TempDir(), links: map[string]string{}}
	if err := extractDEBPayload(&x, officeTar(t, []*tar.Header{{Name: "bin/link", Typeflag: tar.TypeSymlink, Linkname: "/lib/tool"}})); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(x.root, "bin/link")); !os.IsNotExist(err) {
		t.Fatalf("premature link: %v", err)
	}
	if err := extractDEBPayload(&x, officeTar(t, []*tar.Header{{Name: "lib/tool", Mode: 0755, Size: 1}})); err != nil {
		t.Fatal(err)
	}
	if x.count != 2 || x.bytes != 1 {
		t.Fatalf("counters: %d %d", x.count, x.bytes)
	}
	if err := x.finishLinks(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(x.root, "bin/link")); err != nil || string(b) != "x" {
		t.Fatalf("cross-payload link: %q %v", b, err)
	}
	for _, limit := range []string{"entries", "bytes"} {
		t.Run(limit, func(t *testing.T) {
			x := extractor{ctx: context.Background(), root: t.TempDir(), links: map[string]string{}}
			if limit == "entries" {
				x.count = 199999
			} else {
				x.bytes = (8 << 30) - 1
			}
			for i := 0; i < 2; i++ {
				err := extractDEBPayload(&x, officeTar(t, []*tar.Header{{Name: fmt.Sprintf("file%d", i), Mode: 0644, Size: 1}}))
				if i == 0 && err != nil {
					t.Fatal(err)
				}
				if i == 1 && (err == nil || err.Error() != "archive expansion limit exceeded") {
					t.Fatalf("aggregate limit: %v", err)
				}
			}
		})
	}
}

func TestTarFailuresDoNotPublishCache(t *testing.T) {
	for _, kind := range []string{"traversal", "escaping link", "absolute link", "hardlink", "unsupported", "truncated", "truncated header", "cancelled"} {
		t.Run(kind, func(t *testing.T) {
			h := &tar.Header{Name: "tool", Mode: 0755, Size: 10}
			switch kind {
			case "traversal":
				h.Name = "../escape"
			case "escaping link":
				h.Typeflag = tar.TypeSymlink
				h.Linkname = "../escape"
				h.Size = 0
			case "absolute link":
				h.Typeflag = tar.TypeSymlink
				h.Linkname = "/tool"
				h.Size = 0
			case "hardlink":
				h.Typeflag = tar.TypeLink
				h.Linkname = "tool"
				h.Size = 0
			case "unsupported":
				h.Typeflag = tar.TypeFifo
				h.Size = 0
			}
			var source io.Reader = officeTar(t, []*tar.Header{h})
			if kind == "truncated" {
				source = io.LimitReader(source, 515)
			} else if kind == "truncated header" {
				source = io.LimitReader(source, 100)
			}
			var data bytes.Buffer
			gz := gzip.NewWriter(&data)
			if _, err := io.Copy(gz, source); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(data.Bytes()) }))
			defer server.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m := &Manager{CacheDir: t.TempDir(), Platform: "linux/amd64", Client: server.Client(), Progress: func(p Progress) {
				if kind == "cancelled" && p.Stage == "preparing" {
					cancel()
				}
			}}
			dep := Dependency{Name: "tool", Version: "1.0.0", HealthCheck: []string{"--version"}, Packages: map[string]Package{"linux/amd64": {URL: server.URL, SHA256: fmt.Sprintf("%x", sha256.Sum256(data.Bytes())), Format: "tar.gz", Executable: "tool"}}}
			results, err := m.Resolve(ctx, []Dependency{dep})
			if err != nil || len(results) != 1 || results[0].Status != "failed" {
				t.Fatalf("%v %v", results, err)
			}
			want := map[string]string{
				"traversal":        "unsafe archive path",
				"escaping link":    "archive symlink escapes package",
				"absolute link":    "unsafe archive symlink",
				"hardlink":         "unsupported archive entry type",
				"unsupported":      "unsupported archive entry type",
				"truncated":        "unexpected EOF",
				"truncated header": "unexpected EOF",
				"cancelled":        "context canceled",
			}[kind]
			if !strings.Contains(results[0].Error, want) {
				t.Fatalf("%v", results)
			}
			if err := filepath.Walk(m.CacheDir, func(p string, i os.FileInfo, e error) error {
				if e != nil {
					return e
				}
				if i.Name() == ".ready" || strings.HasPrefix(i.Name(), ".prepare-") {
					t.Errorf("partial cache: %s", p)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
