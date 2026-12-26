package handler

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v4"
)

func TestTaskPaneBlockTransfer(t *testing.T) {
	var previous []string
	var key string
	script := "<script>" + strings.Repeat("  foo();\n", 100) + "</script>"
	style := "<style>" + strings.Repeat(".red { color:red }", 40) + "</style>"
	for _, tc := range []struct {
		name, html, encoding string
		reuse                bool
	}{
		{"first", "<div>🐝</div>" + script + style, "gzip", false},
		{"second", "<div>Different task</div>" + script + "<p>New text</p>" + style, "gzip", true},
		{"new code", "<div>After deploy</div>" + style + script, "gzip;q=0", false},
		{"plain", "<p>Live</p>" + style + script, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/tasks/123", nil)
			r.Header.Set(paneBlocksHeader, key)
			r.Header.Set("Accept-Encoding", tc.encoding)
			rec := httptest.NewRecorder()
			c := echo.New().NewContext(r, rec)
			component := templ.ComponentFunc(func(ctx context.Context, w io.Writer) error { _, err := io.WriteString(w, tc.html); return err })
			if err := renderPaneBlocks(c, r.Context(), component); err != nil {
				t.Fatal(err)
			}
			var reader io.Reader = rec.Body
			if tc.encoding == "gzip" {
				gz, err := gzip.NewReader(reader)
				if err != nil {
					t.Fatal(err)
				}
				defer gz.Close()
				reader = gz
			}
			var payload struct{ Parts, Blocks []string }
			if err := json.NewDecoder(reader).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			next := rec.Header().Get(paneBlocksHeader)
			if next == "" || (next == key) != tc.reuse || (payload.Blocks == nil) != tc.reuse {
				t.Fatal("incorrect block reuse")
			}
			key = next
			if !tc.reuse {
				previous = payload.Blocks
			}
			if len(payload.Parts) != len(previous)+1 {
				t.Fatal("missing markup")
			}
			got := payload.Parts[0]
			for i, b := range previous {
				got += b + payload.Parts[i+1]
			}
			if got != tc.html {
				t.Fatal("reconstructed pane differs")
			}
		})
	}
}

func TestInitialTaskPaneBlockTransfer(t *testing.T) {
	script := "<script>" + strings.Repeat("foo();", 100) + "</script>"
	style := "<style>" + strings.Repeat(".yes { color:blue }", 50) + "</style>"
	digest := sha256.Sum256([]byte(script))
	id := base64.StdEncoding.EncodeToString(digest[:])
	var key string
	for _, tt := range []struct {
		name, offer, pane string
		reuse             bool
	}{
		{"partial", "init:" + id, "1", true},
		{"stale", "init:stale", "1", false},
		{"too many", "init:" + strings.Repeat(id+",", 97), "1", false},
		{"other client", "init:" + id, "", false},
		{"missing", "init", "1", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/tasks/t", nil)
			r.Header.Set(paneBlocksHeader, tt.offer)
			r.Header.Set("X-Task-Pane", tt.pane)
			rec := httptest.NewRecorder()
			c := echo.New().NewContext(r, rec)
			if err := renderPaneBlocks(c, r.Context(), templ.Raw(script+"hello"+style+script)); err != nil {
				t.Fatal(err)
			}
			var body struct{ Parts, Blocks []string }
			if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			expected := script
			if tt.reuse {
				expected = id
			}
			if !slices.Equal(body.Blocks, []string{expected, style, expected}) || !slices.Equal(body.Parts, []string{"", "hello", "", ""}) {
				t.Fatal("unexpected pane transfer")
			}
			if key == "" {
				key = rec.Header().Get(paneBlocksHeader)
			}
			if key == "" || key != rec.Header().Get(paneBlocksHeader) {
				t.Fatal("bundle key depends on initial offer")
			}
		})
	}
}
