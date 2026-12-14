package pages

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
		identity := ""
		if status == ServerStatusConnected {
			identity = "Alice"
		}
		if phase.Load() == 3 {
			identity = "Bob"
		}
		data := ServersPageData{Servers: []SavedServer{{SignedInAs: identity, ID: "cloud", Name: "Cloud", URL: "https://cloud.example", AuthType: "ov_account", Enabled: enabled, Status: status}}}
		if r.URL.Query().Get("connection-status") == "1" {
			_ = json.NewEncoder(w).Encode(ServerConnectionStates(data.Servers))
			return
		}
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
		b.waitFor("identity cleared", `String(document.querySelector('[data-server-identity]').hidden && document.querySelector('[data-server-identity]').textContent==='')`, "true")
		b.evaluate(`reconnectHostedServer(document.querySelector('[data-server-id="cloud"] button')); 'reconnect'`)
		b.waitFor("connecting", badge, "Connecting")
		b.evaluate(`openServerModal();document.getElementById('server_password').value='keep draft';'editor'`)
		phase.Store(3)
		b.evaluate(`window.dispatchEvent(new Event('openvibely-servers-changed')); 'updated'`)
		b.waitFor("connected live", badge, "Connected")
		b.waitFor("new identity", `document.querySelector('[data-server-identity]').textContent`, "Signed in as Bob")
		b.waitFor("editor preserved", `String(document.getElementById('server_modal').open && document.getElementById('server_password').value==='keep draft')`, "true")
	})
}

func TestBrowserFunctional_ServerConnectionUpdateDuringReconnect(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var phase atomic.Int32
	ready := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	finish := func() { releaseOnce.Do(func() { close(release) }) }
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
		if r.URL.Query().Get("connection-status") == "1" {
			_ = json.NewEncoder(w).Encode(ServerConnectionStates(data.Servers))
			return
		}
		if r.Method == http.MethodPost {
			var html bytes.Buffer
			_ = ServersCardList(data).Render(r.Context(), &html)
			if r.URL.Path == "/servers/cloud/connect" {
				close(ready)
				<-release
			}
			w.Write(html.Bytes())
			return
		}
		_ = Servers(nil, "", data).Render(r.Context(), w)
	}))
	defer server.Close()
	defer finish()
	runComposerFocusCDP(t, chrome, server.URL+"/servers", "server-live-status", func(b *composerFocusCDP) {
		b.waitFor("ready", `typeof reconnectHostedServer`, "function")
		badge := `document.querySelector('[data-server-id="cloud"] .badge').textContent.trim()`
		b.evaluate(`disconnectServer(document.querySelector('[data-server-id="cloud"] button')); 'disconnect'`)
		b.waitFor("disconnected", badge, "Disconnected")
		b.evaluate(`reconnectHostedServer(document.querySelector('[data-server-id="cloud"] button')); 'reconnect'`)
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("reconnect request did not arrive")
		}
		phase.Store(3)
		b.evaluate(`window.dispatchEvent(new Event('openvibely-servers-changed')); 'changed during reconnect'`)
		finish()
		b.waitFor("connected after concurrent event", badge, "Connected")
		b.evaluate(`openServerModal();document.getElementById('server_password').value='keep draft';'editor'`)
		phase.Store(3)
		b.evaluate(`window.dispatchEvent(new Event('openvibely-servers-changed')); 'updated'`)
		b.waitFor("connected live", badge, "Connected")
		b.waitFor("editor preserved", `String(document.getElementById('server_modal').open && document.getElementById('server_password').value==='keep draft')`, "true")
	})
}

func TestBrowserFunctional_ServerDisconnectDuringStatusRefresh(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var phase atomic.Int32
	var blockNext atomic.Bool
	ready := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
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
		if r.URL.Query().Get("connection-status") == "1" {
			if blockNext.Swap(false) {
				close(ready)
				<-release
			}
			_ = json.NewEncoder(w).Encode(ServerConnectionStates(data.Servers))
			return
		}
		if r.Method == http.MethodPost {
			_ = ServersCardList(data).Render(r.Context(), w)
			return
		}
		_ = Servers(nil, "", data).Render(r.Context(), w)
	}))
	defer server.Close()
	defer finish()
	runComposerFocusCDP(t, chrome, server.URL+"/servers", "server-live-status", func(b *composerFocusCDP) {
		b.waitFor("ready", `typeof reconnectHostedServer`, "function")
		badge := `document.querySelector('[data-server-id="cloud"] .badge').textContent.trim()`
		b.waitFor("document ready", `document.readyState`, "complete")
		b.evaluateAwait(`new Promise(resolve=>setTimeout(()=>resolve('ready'), 100))`)
		b.evaluate(`window.originalServerCard=document.querySelector('[data-server-id="cloud"]');window.originalServerList=document.getElementById('servers-card-list');'saved'`)
		blockNext.Store(true)
		b.evaluate(`window.dispatchEvent(new Event('openvibely-servers-changed'));'refresh'`)
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("status refresh did not start")
		}
		b.evaluate(`disconnectServer(document.querySelector('[data-server-id="cloud"] button'));window.dispatchEvent(new Event('openvibely-servers-changed'));'disconnect'`)
		b.waitFor("disconnected while refresh blocked", badge, "Disconnected")
		finish()
		b.evaluateAwait(`new Promise(resolve=>setTimeout(()=>resolve('ready'), 100))`)
		b.waitFor("stale status ignored", badge, "Disconnected")
		b.waitFor("same card and list", `String(window.originalServerCard===document.querySelector('[data-server-id="cloud"]') && window.originalServerList===document.getElementById('servers-card-list'))`, "true")
		b.waitFor("actions updated", `String(document.querySelector('[data-server-disconnect]').hidden && !document.querySelector('[data-server-reconnect]').hidden)`, "true")
		phase.Store(3)
		b.evaluate(`window.dispatchEvent(new Event('live-transport-connected'));'restore'`)
		b.waitFor("status after transport restored", badge, "Connected")

	})
}
