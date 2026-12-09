package pages

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/web/static"
)

func TestBrowserFunctional_ServerConnectionCardLiveUpdates(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var phase atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/servers/cloud/disconnect":
			phase.Store(1)
		case "/servers/cloud/connect":
			phase.Store(2)
		case "/servers":
		default:
			w.WriteHeader(http.StatusNoContent)
			return
		}
		status, enabled := ServerStatusConnected, true
		if phase.Load() == 1 {
			status, enabled = ServerStatusDisabled, false
		}
		if phase.Load() == 2 {
			status = ServerStatusConnecting
		}
		data := ServersPageData{Servers: []SavedServer{{ID: "cloud", Name: "Cloud", URL: "https://cloud.example", AuthType: "ov_account", Enabled: enabled, Status: status}}}
		if r.Method == http.MethodPost {
			_ = ServersCardList(data).Render(r.Context(), w)
			return
		}
		_ = Servers(nil, "", data).Render(r.Context(), w)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/servers", "server-live-status", func(b *composerFocusCDP) {
		b.waitFor("ready", `typeof reconnectHostedServer`, "function")
		badge := `document.querySelector('[data-server-id="cloud"] .badge').textContent.trim()`
		b.evaluate(`disconnectServer(document.querySelector('[data-server-id="cloud"] button')); 'disconnect'`)
		b.waitFor("disconnected", badge, "Disconnected")
		b.evaluate(`reconnectHostedServer(document.querySelector('[data-server-id="cloud"] button')); 'reconnect'`)
		b.waitFor("connecting", badge, "Connecting")
		b.evaluate(`openServerModal();document.getElementById('server_password').value='keep draft';'editor'`)
		phase.Store(3)
		b.evaluate(`window.dispatchEvent(new Event('openvibely-servers-changed')); 'updated'`)
		b.waitFor("connected live", badge, "Connected")
		b.waitFor("editor preserved", `String(document.getElementById('server_modal').open && document.getElementById('server_password').value==='keep draft')`, "true")
	})
}
