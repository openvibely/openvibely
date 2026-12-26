package pages

import (
	"bytes"
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	templateui "github.com/openvibely/openvibely/web/templates"
)

func TestNewTaskReusesOnlyInstalledStaticInitializers(t *testing.T) {
	render := func(id, version, known, site string, fragment bool) string {
		t.Helper()
		h := http.Header{}
		h.Set("X-OV-Task-Initializers", known)
		h.Set("X-OV-Chat-Scripts", version)
		h.Set("Sec-Fetch-Site", site)
		ctx := templateui.WithChatScripts(context.Background(), h, fragment)
		var buf bytes.Buffer
		if err := NewTaskContent(&models.Project{ID: id, Name: id}, nil, nil).Render(ctx, &buf); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	defs := regexp.MustCompile(`Object.create\(null\)\)\["([a-f0-9]+)"\] = function`)
	keys := func(html string) []string {
		var result []string
		for _, match := range defs.FindAllStringSubmatch(html, -1) {
			result = append(result, match[1])
		}
		return result
	}
	v := templateui.ChatScriptVersion()
	first := keys(render("first-project", v, "", "same-origin", true))
	if len(first) != 4 {
		t.Fatalf("expected four static initializers, got %v", first)
	}
	known := strings.Join(first, ",")
	for _, tc := range []struct {
		label, version, site, key string
		fragment                  bool
	}{
		{"stale version", "old", "same-origin", known, true},
		{"stale bodies", v, "same-origin", "invalid", true},
		{"cross site", v, "cross-site", known, true},
		{"full page", v, "same-origin", known, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			html := render("other-project", tc.version, tc.key, tc.site, tc.fragment)
			if !slices.Equal(first, keys(html)) {
				t.Fatal("expected the same static definitions in a different project")
			}
		})
	}
	html := render("other-project", v, known, "same-origin", true)
	if len(keys(html)) != 0 || !strings.Contains(html, "other-project") || strings.Contains(html, "first-project") {
		t.Fatal("only the initializer calls should be reused")
	}
	for _, key := range first {
		if !strings.Contains(html, `window.ovTaskInitializers["`+key+`"]();`) {
			t.Fatalf("missing call for %s", key)
		}
	}
}
