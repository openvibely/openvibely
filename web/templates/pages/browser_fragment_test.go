package pages

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
	"golang.org/x/net/html"
)

// Keep the production cascade (including Base's inline button styles) without
// booting the application shell. Only immutable markup is shared across tests.
var fragmentBase = sync.OnceValues(func() (*html.Node, error) {
	var page bytes.Buffer
	if err := layout.Base("Fixture", nil, "").Render(context.Background(), &page); err != nil {
		return nil, err
	}
	return html.Parse(&page)
})

var fragmentStyles = sync.OnceValues(func() (string, error) {
	doc, err := fragmentBase()
	if err != nil {
		return "", err
	}
	var styles strings.Builder
	for head := range doc.Descendants() {
		if head.Type != html.ElementNode || head.Data != "head" {
			continue
		}
		for node := range head.ChildNodes() {
			if node.Type != html.ElementNode {
				continue
			}
			include := node.Data == "style"
			for _, attr := range node.Attr {
				if node.Data == "link" && attr.Key == "rel" && attr.Val == "stylesheet" {
					include = true
				}
				// MenuStyles ships its controller and CSS together in the fragment.
				if attr.Key == "data-ov-menu-styles" {
					include = false
				}
			}
			if include {
				if err := html.Render(&styles, node); err != nil {
					return "", err
				}
			}
		}
		return styles.String(), nil
	}
	return "", fmt.Errorf("missing layout head")
})

// Serve a production fragment at / and delegate its requests to the same
// handlers as the page tests. Open it with runFragmentCDP for isolation.
func fragmentFixture(t *testing.T, content templ.Component, routes http.Handler, scripts ...string) *httptest.Server {
	t.Helper()
	page := fragmentDocument(t, content, scripts...)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/" {
			routes.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
	}))
}

func fragmentDocument(t *testing.T, content templ.Component, scripts ...string) []byte {
	t.Helper()
	styles, err := fragmentStyles()
	if err != nil {
		t.Fatal(err)
	}
	var page bytes.Buffer
	page.WriteString(`<!doctype html><html lang="en" data-theme="dark" data-ov-theme-layer="native"><head><meta charset="utf-8">`)
	page.WriteString(styles)
	for _, name := range append([]string{"vendor/htmx.min.js"}, scripts...) {
		fmt.Fprintf(&page, `<script src="%s"></script>`, html.EscapeString(static.URL(name)))
	}
	page.WriteString(`</head><body class="h-screen bg-base-200 overflow-hidden">`)
	if err := content.Render(t.Context(), &page); err != nil {
		t.Fatal(err)
	}
	page.WriteString(`</body></html>`)
	return page.Bytes()
}

// Fail on missing assets or uncaught exceptions even if a component's fallback
// behavior happens to satisfy the interaction being tested.
func runFragmentCDP(t *testing.T, chrome, targetURL, profileName string, run func(*composerFocusCDP)) {
	t.Helper()
	runComposerFocusCDP(t, chrome, targetURL, profileName, func(b *composerFocusCDP) {
		b.waitFor("fragment styles and HTMX", `String(document.readyState !== 'loading' && !!window.htmx && [...document.querySelectorAll('link[rel="stylesheet"]')].every(link => link.sheet))`, "true")
		run(b)
		for _, event := range b.events {
			if strings.HasPrefix(event, "Runtime.exceptionThrown:") {
				t.Errorf("unexpected fragment exception: %s", event)
			}
		}
	})
}

// Reuse Base's actual lazy asset loader, including its versioned URLs, without
// installing the application shell, sidebar, navigation or live subscriptions.
var conversationLoader = sync.OnceValues(func() (string, error) {
	doc, err := fragmentBase()
	if err != nil {
		return "", err
	}
	var loader strings.Builder
	for node := range doc.Descendants() {
		if node.Type != html.ElementNode {
			continue
		}
		for _, attr := range node.Attr {
			if (node.Data == "script" && attr.Key == "data-code-copy") || (node.Data == "meta" && attr.Key == "name" && attr.Val == "ov-asset-mermaid") {
				if err := html.Render(&loader, node); err != nil {
					return "", err
				}
				break
			}
		}
	}
	if !strings.Contains(loader.String(), "window.ensureConversationRenderer") || !strings.Contains(loader.String(), "ov-asset-mermaid") {
		return "", fmt.Errorf("missing renderer assets in Base")
	}
	return loader.String(), nil
})

func viewerFragment(t *testing.T) templ.Component {
	t.Helper()
	loader, err := conversationLoader()
	if err != nil {
		t.Fatal(err)
	}
	return templ.Join(templ.Raw(loader), layout.MermaidDiagrams(), layout.ImageGallery(), layout.FileViewer())
}

// Include only the production catalog and theme initializer for themed controls.
func fragmentThemeController(t *testing.T) templ.Component {
	return fragmentLayoutScript(t, "window.applyOpenVibelyTheme =", "ov-theme-catalog")
}

func fragmentLayoutScript(t *testing.T, marker, metadataID string) templ.Component {
	t.Helper()
	return fragmentLayoutElement(t, "script", marker, metadataID)
}

func fragmentLayoutElement(t *testing.T, tag, marker, metadataID string) templ.Component {
	t.Helper()
	doc, err := fragmentBase()
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for node := range doc.Descendants() {
		if node.Type != html.ElementNode {
			continue
		}
		include := node.Data == tag && node.FirstChild != nil && strings.Contains(node.FirstChild.Data, marker)
		for _, attr := range node.Attr {
			if attr.Key == "id" && metadataID != "" && attr.Val == metadataID {
				include = true
			}
		}
		if include {
			if err := html.Render(&out, node); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !strings.Contains(out.String(), marker) {
		t.Fatalf("layout %s missing %s", tag, marker)
	}
	return templ.Raw(out.String())
}
