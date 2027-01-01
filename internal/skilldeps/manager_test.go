package skilldeps

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/testutil/retrytest"
)

func zipTool(t *testing.T, name, body string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	h := &zip.FileHeader{Name: name, Method: zip.Deflate}
	h.SetMode(0755)
	f, err := w.CreateHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
func TestInstallConcurrentCacheAndCorruption(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a shell executable")
	}
	data := zipTool(t, "bin/tool", "#!/bin/sh\nexit 0\n")
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write(data)
	}))
	defer server.Close()
	dep := Dependency{Name: "tool", Version: "1.0.0", HealthCheck: []string{"--version"}, Packages: map[string]Package{"linux/amd64": {URL: server.URL, SHA256: fmt.Sprintf("%x", sha256.Sum256(data)), Format: "zip", Executable: "bin/tool"}}}
	manager := &Manager{CacheDir: t.TempDir(), Platform: "linux/amd64", Client: server.Client()}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := manager.Resolve(retrytest.Context(), []Dependency{dep})
			if err != nil || len(r) != 1 || r[0].Error != "" {
				t.Errorf("resolve: %v %v", r, err)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 2 {
		t.Fatalf("downloaded %d times", calls.Load())
	}
	server.Close()
	result, err := manager.Resolve(retrytest.Context(), []Dependency{dep})
	if err != nil || result[0].Status != "cached" {
		t.Fatalf("offline cache: %v %v", result, err)
	}
	if err = os.WriteFile(result[0].Executable, []byte("broken"), 0755); err != nil {
		t.Fatal(err)
	}
	// A broken offline cache must fail within the caller's retry budget.
	retryCtx, cancel := context.WithTimeout(retrytest.Context(), 100*time.Millisecond)
	defer cancel()
	result, err = manager.Resolve(retryCtx, []Dependency{dep})
	if err != nil || result[0].Executable != "" || result[0].Error == "" {
		t.Fatalf("used broken cache: %v %v", result, err)
	}
}

// A server that labels the archive's own gzip layer as HTTP content encoding
// must still deliver the pinned bytes, not a transparently decoded tar stream.
func TestDownloadKeepsPinnedArchiveBytesWhenServerLabelsGzip(t *testing.T) {
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "tool", Mode: 0755, Size: 3, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	data := raw.Bytes()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(data)
	}))
	defer server.Close()
	p := Package{URL: server.URL, SHA256: fmt.Sprintf("%x", sha256.Sum256(data)), Format: "tar.gz", Executable: "tool"}
	m := &Manager{Client: server.Client()}
	archive := filepath.Join(t.TempDir(), "package")
	if err := m.download(context.Background(), p, archive, "tool"); err != nil {
		t.Fatalf("download: %v", err)
	}
	saved, err := os.ReadFile(archive)
	if err != nil || !bytes.Equal(saved, data) {
		t.Fatalf("saved %d bytes, want the %d pinned archive bytes: %v", len(saved), len(data), err)
	}
	root := t.TempDir()
	if err := prepare(context.Background(), p, archive, root); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	f, err := os.Open(filepath.Join(root, "tool"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	body, err := io.ReadAll(f)
	if err != nil || string(body) != "abc" {
		t.Fatalf("extracted tool %q: %v", body, err)
	}
}

// Covers the control endpoint, ordinary and HTTPS-redirected downloads, and a
// changed archive presented with the old digest.
func TestDownloadControlRedirectAndDigestMismatch(t *testing.T) {
	archive := zipTool(t, "tool", "abc")
	digest := fmt.Sprintf("%x", sha256.Sum256(archive))
	mux := http.NewServeMux()
	mux.HandleFunc("/control", func(w http.ResponseWriter, r *http.Request) {
		w.Write(archive)
	})
	mux.HandleFunc("/labelled", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(archive)
	})
	mux.HandleFunc("/changed", func(w http.ResponseWriter, r *http.Request) {
		w.Write(zipTool(t, "tool", "xyz"))
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/control", http.StatusFound)
	})
	server := httptest.NewTLSServer(mux)
	defer server.Close()
	m := &Manager{Client: server.Client()}
	cases := []struct {
		name, path, sha string
		wantErr         string
	}{
		{"control", "/control", digest, ""},
		{"redirect", "/redirect", digest, ""},
		{"labelled", "/labelled", digest, ""},
		{"changed archive with old digest", "/changed", digest, "dependency archive checksum mismatch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := Package{URL: server.URL + tc.path, SHA256: tc.sha, Format: "zip", Executable: "tool"}
			dest := filepath.Join(t.TempDir(), "package")
			err := m.download(context.Background(), p, dest, "tool")
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("download error %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("download: %v", err)
			}
			saved, err := os.ReadFile(dest)
			if err != nil || !bytes.Equal(saved, archive) {
				t.Fatalf("saved %d bytes, want %d archive bytes: %v", len(saved), len(archive), err)
			}
		})
	}
}

func TestUnsupportedAndLocalOverrides(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a shell executable")
	}
	local := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(local, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	deps := []Dependency{{Name: "tool", Version: "0.0.0-dev", HealthCheck: []string{"version"}}, {Name: "office", Version: "0.0.0-local", HealthCheck: []string{"--version"}}}
	m := &Manager{Platform: "windows/arm64", LookupEnv: func(name string) string {
		if name == "OPENVIBELY_TOOL_TOOL" {
			return local
		}
		return ""
	}}
	r, err := m.Resolve(context.Background(), deps)
	if err != nil || r[0].Executable != local || r[0].Status != "local" || r[1].Status != "unsupported" {
		t.Fatalf("%v %v", r, err)
	}
	if err = os.WriteFile(local, []byte("#!/bin/sh\nexit 7\n"), 0755); err != nil {
		t.Fatal(err)
	}
	r, err = m.Resolve(context.Background(), deps)
	if err != nil || r[0].Status != "failed" || r[0].Executable != "" {
		t.Fatalf("bad local tool accepted: %v %v", r, err)
	}
}
func TestRejectUnsafeArchivesAndBadChecksums(t *testing.T) {
	for _, name := range []string{"../escape", "/absolute", "C:/drive", "bin/../../escape", "bin\\escape"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			archive := filepath.Join(root, "package")
			os.WriteFile(archive, zipTool(t, name, "bad"), 0600)
			if err := prepare(context.Background(), Package{Format: "zip"}, archive, filepath.Join(root, "out")); err == nil {
				t.Fatal("unsafe archive accepted")
			}
		})
	}
	data := zipTool(t, "tool", "data")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(data) }))
	defer server.Close()
	m := &Manager{CacheDir: t.TempDir(), Platform: "linux/amd64", Client: server.Client()}
	r, err := m.Resolve(context.Background(), []Dependency{{Name: "tool", Version: "1.0.0", HealthCheck: []string{"version"}, Packages: map[string]Package{"linux/amd64": {URL: server.URL, SHA256: strings.Repeat("0", 64), Format: "zip", Executable: "tool"}}}})
	if err != nil || !strings.Contains(r[0].Error, "checksum mismatch") {
		t.Fatalf("%v %v", r, err)
	}
	filepath.Walk(m.CacheDir, func(p string, i os.FileInfo, e error) error {
		if e == nil && (i.Name() == ".ready" || strings.HasPrefix(i.Name(), ".prepare-")) {
			t.Errorf("partial install remains: %s", p)
		}
		return nil
	})
}
func TestCancelledInstallAndProgress(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(started); <-r.Context().Done() }))
	defer server.Close()
	var stages []string
	m := &Manager{CacheDir: t.TempDir(), Platform: "linux/amd64", Client: server.Client(), Progress: func(p Progress) { stages = append(stages, p.Stage) }}
	dep := Dependency{Name: "tool", Version: "1.0.0", HealthCheck: []string{"version"}, Packages: map[string]Package{"linux/amd64": {URL: server.URL, SHA256: strings.Repeat("0", 64), Format: "raw", Executable: "tool"}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan []Result)
	go func() { r, _ := m.Resolve(ctx, []Dependency{dep}); done <- r }()
	<-started
	cancel()
	select {
	case r := <-done:
		if len(r) != 1 || r[0].Error == "" {
			t.Fatalf("%v", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("download did not cancel")
	}
	if strings.Join(stages, ",") != "downloading,failed" {
		t.Fatalf("progress: %v", stages)
	}
}

func TestCancellationPreservesCachedExecutable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	marker := filepath.Join(t.TempDir(), "check")
	data := zipTool(t, "bin/tool", fmt.Sprintf("#!/bin/sh\nif [ -f '%s' ]; then touch '%s.started'; while :; do :; done; fi\nexit 0\n", marker, marker))
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(data) }))
	defer server.Close()
	dep := Dependency{Name: "tool", Version: "1.0.0", HealthCheck: []string{"version"}, Packages: map[string]Package{"linux/amd64": {URL: server.URL, SHA256: fmt.Sprintf("%x", sha256.Sum256(data)), Format: "zip", Executable: "bin/tool"}}}
	manager := &Manager{CacheDir: t.TempDir(), Platform: "linux/amd64", Client: server.Client()}
	installed, err := manager.Resolve(context.Background(), []Dependency{dep})
	if err != nil || installed[0].Error != "" {
		t.Fatalf("install: %v %v", installed, err)
	}
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); manager.Resolve(ctx, []Dependency{dep}) }()
	for {
		if _, err := os.Stat(marker + ".started"); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("health check did not start")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	<-done
	if _, err := os.Stat(installed[0].Executable); err != nil {
		t.Fatalf("cancellation removed working cache: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	server.Close()
	cached, err := manager.Resolve(context.Background(), []Dependency{dep})
	if err != nil || cached[0].Status != "cached" {
		t.Fatalf("offline cache after cancellation: %v %v", cached, err)
	}
}

func TestPackageReadyDataSurvivesInstallAndReuse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a shell executable")
	}
	for _, format := range []string{"zip", "tar.gz"} {
		t.Run(format, func(t *testing.T) {
			const version = "dataset-v1"
			name := ".ready"
			if format == "tar.gz" {
				name += "/version"
			}
			script := "#!/bin/sh\nif [ \"$1\" = --version ]; then exit 0; fi\ncat \"$(dirname \"$0\")/" + name + "\"\n"
			files := map[string]string{"tool": script, name: version}
			var data bytes.Buffer
			if format == "zip" {
				w := zip.NewWriter(&data)
				for path, body := range files {
					f, err := w.Create(path)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := io.WriteString(f, body); err != nil {
						t.Fatal(err)
					}
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				gz := gzip.NewWriter(&data)
				w := tar.NewWriter(gz)
				for path, body := range files {
					if err := w.WriteHeader(&tar.Header{Name: path, Mode: 0644, Size: int64(len(body))}); err != nil {
						t.Fatal(err)
					}
					if _, err := io.WriteString(w, body); err != nil {
						t.Fatal(err)
					}
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				if err := gz.Close(); err != nil {
					t.Fatal(err)
				}
			}
			var downloads atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { downloads.Add(1); w.Write(data.Bytes()) }))
			defer server.Close()
			m := &Manager{CacheDir: t.TempDir(), Platform: runtime.GOOS + "/" + runtime.GOARCH, Client: server.Client()}
			pkg := Package{URL: server.URL, SHA256: fmt.Sprintf("%x", sha256.Sum256(data.Bytes())), Format: format, Executable: "tool"}
			d := Dependency{Name: "tool", Version: "1.0.0", HealthCheck: []string{"--version"}, Packages: map[string]Package{m.Platform: pkg}}
			deps := []Dependency{d}
			ctx := context.Background()
			check := func(r []Result, err error, status string) {
				t.Helper()
				if err != nil || len(r) != 1 || r[0].Status != status {
					t.Fatalf("want %s: %+v %v", status, r, err)
				}
				tool := r[0].Executable
				b, err := os.ReadFile(filepath.Join(filepath.Dir(tool), name))
				if err != nil || string(b) != version {
					t.Errorf("data after %s: %q %v", status, b, err)
				}
				out, err := exec.CommandContext(ctx, tool).Output()
				if err != nil || string(out) != version {
					t.Errorf("output after %s: %q %v", status, out, err)
				}
			}
			r, err := m.Resolve(ctx, deps)
			check(r, err, "installed")
			r, err = m.Resolve(ctx, deps)
			check(r, err, "cached")
			r, err = m.ResolveWithInstallPrompt(ctx, testSkill(), deps, nil)
			check(r, err, "cached")
			if downloads.Load() != 1 {
				t.Fatalf("downloads: %d", downloads.Load())
			}
		})
	}
}

func TestLegacyMarkerDoesNotProvePackageDataIntact(t *testing.T) {
	m, d, downloads := installationFixture(t)
	p := d.Packages[m.Platform]
	manifest, err := json.Marshal(struct {
		Package Package
		Check   []string
	}{p, d.HealthCheck})
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(m.CacheDir, d.Name, d.Version, m.Platform, fmt.Sprintf("%x", sha256.Sum256(manifest)))
	if err := os.MkdirAll(filepath.Join(root, filepath.Dir(p.Executable)), 0700); err != nil {
		t.Fatal(err)
	}
	script := []byte("#!/bin/sh\nexit 0\n")
	if err := os.WriteFile(filepath.Join(root, p.Executable), script, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".ready"), []byte(fmt.Sprintf("%x", sha256.Sum256(script))), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = m.ResolveWithInstallPrompt(context.Background(), testSkill(), []Dependency{d}, nil)
	if !errors.Is(err, ErrApprovalRequired) || downloads.Load() != 0 {
		t.Fatalf("legacy cache accepted or downloaded without approval: %v", err)
	}
}
