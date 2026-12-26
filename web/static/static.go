// Package static serves the front-end assets built by scripts/build-assets.sh and embedded
// in the binary, so pages never depend on third-party CDNs.
package static

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
)

// Prefix is the URL path assets are served under.
const Prefix = "/static/"

//go:embed dist
var embedded embed.FS

// Keep generated variants outside the public file server.
//
//go:embed precompressed
var compressed embed.FS

var dist = mustSub(embedded, "dist")

func mustSub(fsys fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		panic(err)
	}
	return sub
}

var (
	hashesOnce sync.Once
	hashes     map[string]string
)

// URL returns the path for an asset with a content-hash query, so browsers can cache it
// for a long time and still pick up a new build. name is relative to dist, e.g.
// "app.css" or "vendor/htmx.min.js". It panics on a missing asset, which a test covers.
func URL(name string) string {
	hashesOnce.Do(func() {
		hashes = map[string]string{}
		_ = fs.WalkDir(dist, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := fs.ReadFile(dist, p)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			hashes[p] = hex.EncodeToString(sum[:])[:12]
			return nil
		})
	})
	hash, ok := hashes[name]
	if !ok {
		panic("static: unknown asset " + name)
	}
	return Prefix + name + "?v=" + hash
}

var fileServer = http.StripPrefix(strings.TrimSuffix(Prefix, "/"), http.FileServer(http.FS(dist)))

// Handler serves embedded assets under Prefix. Requests carrying a content-hash query are
// cached for a year; the URL changes whenever the file does.
func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean(r.URL.Path), Prefix)
		if name == "" || strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		w.Header().Add("Vary", "Accept-Encoding")
		// Range and conditional requests keep going through http.FileServer so they get the
		// 206/304 handling it provides; only plain requests get the gzip representation.
		if acceptsGzip(r) && !hasRangeOrConditional(r) {
			if body, ok := gzipped(name); ok {
				if ct := mime.TypeByExtension(path.Ext(name)); ct != "" {
					w.Header().Set("Content-Type", ct)
				}
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				w.WriteHeader(http.StatusOK)
				if r.Method != http.MethodHead {
					_, _ = w.Write(body)
				}
				return
			}
		}
		fileServer.ServeHTTP(w, r)
	})
}

// hasRangeOrConditional reports whether r carries a Range or conditional request header.
func hasRangeOrConditional(r *http.Request) bool {
	if r.Header.Get("Range") != "" {
		return true
	}
	for _, h := range []string{"If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since", "If-Range"} {
		if _, ok := r.Header[http.CanonicalHeaderKey(h)]; ok {
			return true
		}
	}
	return false
}

// acceptsGzip reports whether the request lists gzip in Accept-Encoding without a q=0 weight.
func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		coding, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(coding, "gzip") {
			continue
		}
		q := strings.TrimSpace(params)
		if v, ok := strings.CutPrefix(strings.ToLower(q), "q="); ok {
			weight, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			return err != nil || weight > 0
		}
		return true
	}
	return false
}

// gzipEntry caches the compressed body of one asset. once guards its computation, so
// compressing one asset never blocks requests for other assets.
type gzipEntry struct {
	once sync.Once
	body []byte
	ok   bool
}

var gzipCache sync.Map // asset name -> *gzipEntry

// gzipped returns the gzip-compressed body of a text asset. Results are computed once per
// asset and kept for the life of the process. Binary assets are not compressed.
func gzipped(name string) ([]byte, bool) {
	ct := mime.TypeByExtension(path.Ext(name))
	if !strings.HasPrefix(ct, "text/") && !strings.Contains(ct, "javascript") && !strings.Contains(ct, "json") && !strings.Contains(ct, "svg") {
		return nil, false
	}
	v, _ := gzipCache.LoadOrStore(name, &gzipEntry{})
	e := v.(*gzipEntry)
	e.once.Do(func() {
		data, err := fs.ReadFile(dist, name)
		if err != nil {
			gzipCache.Delete(name)
			return
		}
		// Key by actual content so stale or missing generated files always
		// fall back to the current embedded source, even in local builds.
		if !strings.Contains(name, "/") || name == "vendor/htmx.min.js" || name == "vendor/idiomorph-ext.min.js" {
			sum := sha256.Sum256(data)
			if body, err := compressed.ReadFile("precompressed/" + path.Base(name) + "." + hex.EncodeToString(sum[:]) + ".gz"); err == nil {
				e.body, e.ok = body, true
				return
			}
		}
		var buf bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if _, err := zw.Write(data); err != nil {
			return
		}
		if err := zw.Close(); err != nil {
			return
		}
		e.body, e.ok = buf.Bytes(), true
	})
	return e.body, e.ok
}

// ServeAsset serves r from the embedded assets when its path is under Prefix and reports
// whether it did. Test fixture servers use it to serve the pages' assets.
func ServeAsset(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, Prefix) {
		return false
	}
	Handler().ServeHTTP(w, r)
	return true
}

// InlineChatScript keeps standalone fragments synchronous on their first visit.
// Use the same embedded bytes as the versioned document scripts.
var chatScripts = sync.OnceValue(func() map[string]string {
	scripts := make(map[string]string)
	for _, name := range []string{"task-mentions.js", "chat-composer.js", "chat-rendering.js", "chat-model-picker.js"} {
		body, err := fs.ReadFile(dist, name)
		if err != nil {
			panic(err)
		}
		tag := "<script>"
		if name == "chat-composer.js" {
			tag = `<script type="text/javascript">`
		}
		scripts[name] = tag + string(body) + "</script>"
	}
	return scripts
})

func InlineChatScript(name string) string { return chatScripts()[name] }
