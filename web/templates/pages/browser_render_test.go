package pages

import (
	"strings"
	"testing"

	"github.com/a-h/templ"
)

func renderBrowserComponent(t *testing.T, component templ.Component) string {
	t.Helper()
	var html strings.Builder
	if err := component.Render(t.Context(), &html); err != nil {
		t.Fatalf("render browser fixture: %v", err)
	}
	return html.String()
}
