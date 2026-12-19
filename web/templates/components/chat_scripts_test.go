package components

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/web/static"
	templateui "github.com/openvibely/openvibely/web/templates"
)

func TestChatScriptDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, version string
		fragment      bool
	}{
		{"document", "", false}, {"first fragment", "", true}, {"old tab", "stale", true}, {"ready", templateui.ChatScriptVersion(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := make(http.Header)
			if !tc.fragment {
				header.Set("Sec-Fetch-Dest", "document")
			}
			header.Set("X-OV-Chat-Scripts", tc.version)
			ctx := templateui.WithChatScripts(context.Background(), header, tc.fragment)
			for _, name := range []string{"chat-rendering.js", "chat-composer.js", "chat-model-picker.js"} {
				var out strings.Builder
				if err := chatScript(name).Render(ctx, &out); err != nil {
					t.Fatal(err)
				}
				got := out.String()
				switch tc.name {
				case "document":
					if got != `<script src="`+static.URL(name)+`"></script>` {
						t.Errorf("%s must be a versioned blocking script", name)
					}
				case "ready":
					want := ""
					if name == "chat-composer.js" {
						want = `<script>window.ovInitChatComposer();</script>`
					}
					if got != want {
						t.Errorf("%s must only bind the new form", name)
					}
				default:
					if got == "" || got != static.InlineChatScript(name) {
						t.Errorf("%s must be self-contained", name)
					}
				}
			}
		})
	}
}
