package handler

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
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
