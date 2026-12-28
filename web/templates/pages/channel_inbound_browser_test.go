package pages

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/stretchr/testify/require"
)

func TestBrowserFunctional_ChannelInbound(t *testing.T) {
	var buf bytes.Buffer
	view := defaultChannelsSettingsView("project-a")
	view.ManageInbound = true
	view.Inbound = []channel.InboundSummary{{Provider: "slack", Project: "Test project", Connection: strings.Repeat("workspace", 16), Status: "pending", Reason: "model selection failed", Attempts: 2, Retryable: true, ID: "message", Version: 7}, {Provider: "telegram", Project: "Test project", Connection: "Other bot", Status: "failed", Reason: "original access revoked", ID: "permanent", Version: 3}}
	require.NoError(t, SettingsContent(view).Render(t.Context(), &buf))
	file := http.FileServer(http.Dir("../../static/dist"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Write([]byte(`<!doctype html><meta name="viewport" content="width=device-width"><link rel="stylesheet" href="/app.css"><link rel="stylesheet" href="/app-utilities.css"><script src="/vendor/htmx.min.js"></script><body>` + buf.String()))
		case "/channels/inbound":
			if r.Method != "POST" || r.URL.Query().Get("project_id") != "project-a" || r.PostFormValue("version") != "7" || r.PostFormValue("id") != "message" {
				http.Error(w, "invalid action", 400)
				return
			}
			w.Write([]byte(`<section id="channel-inbound">` + r.PostFormValue("action") + `</section>`))
		default:
			file.ServeHTTP(w, r)
		}
	}))
	defer srv.Close()
	for _, width := range []int{390, 1200} {
		runComposerFocusCDP(t, chatNavigationChromePath(t), srv.URL, "inbound", func(b *composerFocusCDP) {
			b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 800, "deviceScaleFactor": 1, "mobile": width < 500}, nil)
			b.waitFor("render", `document.readyState`, "complete")
			require.Equal(t, "ok", b.evaluate(`(()=>{const s=document.querySelector('#channel-inbound');if(!s||s.querySelectorAll('[value=retry]').length!==1||s.querySelectorAll('[value=dismiss]').length!==2)return 'actions';if(s.scrollWidth>s.clientWidth||[...s.querySelectorAll('button')].some(b=>b.getBoundingClientRect().right>innerWidth))return 'overflow';return 'ok'})()`))
			action := "retry"
			if width == 390 {
				action = "dismiss"
			}
			b.evaluate(`document.querySelector('#channel-inbound [value=` + action + `]').click();'ok'`)
			b.waitFor("action", `document.querySelector('#channel-inbound').textContent`, action)
		})
	}
}
