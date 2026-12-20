package static

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Every asset the layout references must exist, or URL panics at render time.
var layoutAssets = []string{
	"app.css",
	"permission-errors.js",
	"page-navigation.js",
	"model-provider-icons.js",
	"chat-input-requests.js",
	"conversation-renderer.js",
	"code-copy.js",
	"thread-empty-stage.js",
	"ov-avatar.png",
	"ov-avatar-light.png",
	"app-utilities.css",
	"vendor/htmx.min.js",
	"vendor/idiomorph-ext.min.js",
	"vendor/marked.min.js",
	"vendor/highlight.min.js",
	"vendor/highlight-github-dark.min.css",
	"vendor/chart.umd.min.js",
}

func TestURLHashesEveryLayoutAsset(t *testing.T) {
	for _, name := range layoutAssets {
		u := URL(name)
		if !strings.HasPrefix(u, Prefix+name+"?v=") || len(u) != len(Prefix+name+"?v=")+12 {
			t.Errorf("URL(%q) = %q, want %s%s?v=<12-char hash>", name, u, Prefix, name)
		}
	}
	defer func() {
		if recover() == nil {
			t.Error("URL of a missing asset should panic")
		}
	}()
	URL("vendor/missing.js")
}

func TestHandlerServesAssetsWithTypesAndCaching(t *testing.T) {
	cases := []struct {
		url, contentType, cache string
	}{
		{URL("app.css"), "text/css", "immutable"},
		{URL("vendor/htmx.min.js"), "javascript", "immutable"},
		{Prefix + "vendor/htmx.min.js", "javascript", "no-cache"},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, c.url, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("%s: status %d, %d bytes", c.url, rec.Code, rec.Body.Len())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, c.contentType) {
			t.Errorf("%s: Content-Type %q, want %s", c.url, ct, c.contentType)
		}
		if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, c.cache) {
			t.Errorf("%s: Cache-Control %q, want %s", c.url, cc, c.cache)
		}
	}
	for _, bad := range []string{Prefix, Prefix + "vendor/", Prefix + "nope.js", Prefix + "../static.go"} {
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, bad, nil))
		if rec.Code == http.StatusOK {
			t.Errorf("%s: served %d bytes, want an error", bad, rec.Body.Len())
		}
	}
}

func TestHandlerGzipsForClientsThatAcceptIt(t *testing.T) {
	u := URL("app.css")
	req := httptest.NewRequest(http.MethodGet, u, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if ce := rec.Header().Get("Content-Encoding"); ce != "gzip" {
		t.Fatalf("Content-Encoding %q, want gzip", ce)
	}
	if vary := rec.Header().Get("Vary"); !strings.Contains(vary, "Accept-Encoding") {
		t.Errorf("Vary %q, want Accept-Encoding", vary)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/css") {
		t.Errorf("Content-Type %q, want text/css", ct)
	}
	zr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	want, err := embedded.ReadFile("dist/app.css")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("decoded body differs from dist/app.css (%d vs %d bytes)", len(got), len(want))
	}

	// Clients that do not accept gzip still get the identity representation.
	rec = httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
	if ce := rec.Header().Get("Content-Encoding"); ce != "" {
		t.Errorf("identity request got Content-Encoding %q", ce)
	}
	if !bytes.Equal(rec.Body.Bytes(), want) {
		t.Errorf("identity body differs from dist/app.css")
	}
}

func TestGzippedDoesNotCacheMissingAsset(t *testing.T) {
	const name = "missing-asset.css"
	if _, ok := gzipped(name); ok {
		t.Fatal("unexpected gzip body for missing asset")
	}
	if _, cached := gzipCache.Load(name); cached {
		t.Fatal("missing asset remained in gzip cache")
	}
}

func TestHandlerGzipNegotiationEdgeCases(t *testing.T) {
	u := URL("app.css")
	serve := func(method string, headers map[string]string, target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, req)
		return rec
	}

	for _, encoding := range []string{"gzip;q=0, identity", "gzip;Q=0, identity"} {
		rec := serve(http.MethodGet, map[string]string{"Accept-Encoding": encoding}, u)
		if ce := rec.Header().Get("Content-Encoding"); ce != "" {
			t.Errorf("Accept-Encoding %q got Content-Encoding %q, want identity", encoding, ce)
		}
	}

	// HEAD gets the gzip headers with no body.
	rec := serve(http.MethodHead, map[string]string{"Accept-Encoding": "gzip"}, u)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Errorf("HEAD: status %d, Content-Encoding %q", rec.Code, rec.Header().Get("Content-Encoding"))
	}
	if rec.Body.Len() != 0 {
		t.Errorf("HEAD wrote %d body bytes", rec.Body.Len())
	}
	if cl := rec.Header().Get("Content-Length"); cl == "" || cl == "0" {
		t.Errorf("HEAD Content-Length %q, want the gzip length", cl)
	}

	// Identity responses still carry Vary so caches key on Accept-Encoding.
	rec = serve(http.MethodGet, nil, u)
	if vary := rec.Header().Get("Vary"); !strings.Contains(vary, "Accept-Encoding") {
		t.Errorf("identity Vary %q, want Accept-Encoding", vary)
	}

	// Binary assets are never compressed.
	rec = serve(http.MethodGet, map[string]string{"Accept-Encoding": "gzip"}, URL("ov-avatar.png"))
	if ce := rec.Header().Get("Content-Encoding"); ce != "" {
		t.Errorf("png got Content-Encoding %q, want none", ce)
	}

	// Range requests are left to http.FileServer and stay uncompressed.
	rec = serve(http.MethodGet, map[string]string{"Accept-Encoding": "gzip", "Range": "bytes=0-9"}, u)
	if rec.Code != http.StatusPartialContent {
		t.Errorf("Range: status %d, want 206", rec.Code)
	}
	if ce := rec.Header().Get("Content-Encoding"); ce != "" {
		t.Errorf("Range got Content-Encoding %q, want none", ce)
	}
}

func TestServeAssetOnlyHandlesStaticPaths(t *testing.T) {
	rec := httptest.NewRecorder()
	if ServeAsset(rec, httptest.NewRequest(http.MethodGet, "/tasks", nil)) {
		t.Fatal("ServeAsset handled a non-static path")
	}
	if !ServeAsset(rec, httptest.NewRequest(http.MethodGet, URL("app.css"), nil)) || rec.Code != http.StatusOK {
		t.Fatalf("ServeAsset did not serve app.css: %d", rec.Code)
	}
}

func TestThemePickerUtilitiesAreBundled(t *testing.T) {
	var data []byte
	for _, name := range []string{"dist/app.css", "dist/app-utilities.css"} {
		part, err := embedded.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, part...)
	}
	for _, selector := range []string{`.shadow-md{`, `.hover\:shadow-md:hover{`, `.min-h-24{`, `.focus-visible\:outline-primary:focus-visible{`, `.focus-visible\:outline-offset-2:focus-visible{`} {
		if !strings.Contains(string(data), selector) {
			t.Errorf("theme picker utility missing from offline bundle: %s", selector)
		}
	}
}
