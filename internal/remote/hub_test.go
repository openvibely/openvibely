package remote

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestSilentRemoteIsMarkedDown(t *testing.T) {
	old := silenceTimeout
	silenceTimeout = 300 * time.Millisecond
	t.Cleanup(func() { silenceTimeout = old })

	var dials atomic.Int32
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{"openvibely-live"}})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		_ = wsjson.Write(r.Context(), ws, Frame{Event: "ready"})
		// The first socket goes silent; its replacement answers heartbeats.
		if dials.Add(1) == 1 {
			<-hold
		} else {
			for {
				if _, _, err := ws.Read(r.Context()); err != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(srv.Close)

	var changes atomic.Int32
	hub := &Hub{OnChange: func(string, string) { changes.Add(1) }}
	base, _ := url.Parse(srv.URL)
	jar, _ := cookiejar.New(nil)
	hub.Connect("u", "box", base, jar, nil)
	t.Cleanup(hub.Shutdown)

	deadline := time.Now().Add(5 * time.Second)
	for !hub.Get("u", "box").Down() {
		if time.Now().After(deadline) {
			t.Fatal("silent remote was never marked down")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(hub.Servers("u")) != 0 {
		t.Fatal("a down server is still listed")
	}
	if changes.Load() < 2 {
		t.Fatalf("pages were not told: %d changes", changes.Load())
	}
	deadline = time.Now().Add(5 * time.Second)
	for dials.Load() < 2 || !hub.Get("u", "box").Connected() {
		if time.Now().After(deadline) {
			t.Fatal("silent socket was not reconnected")
		}
		time.Sleep(10 * time.Millisecond)
	}

}

func TestPingingRemoteStaysConnected(t *testing.T) {
	old := silenceTimeout
	silenceTimeout = 300 * time.Millisecond
	t.Cleanup(func() { silenceTimeout = old })

	var dials atomic.Int32
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{"openvibely-live"}})
		if err != nil {
			return
		}
		dials.Add(1)
		defer ws.CloseNow()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			defer cancel()
			for {
				if _, _, err := ws.Read(ctx); err != nil {
					return
				}
			}
		}()
		_ = wsjson.Write(ctx, ws, Frame{Event: "ready"})
		// Send only pings, like an idle remote.
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-hold:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				if ws.Ping(ctx) != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(srv.Close)

	hub := &Hub{}
	base, _ := url.Parse(srv.URL)
	jar, _ := cookiejar.New(nil)
	hub.Connect("u", "remote1", base, jar, nil)
	t.Cleanup(hub.Shutdown)

	deadline := time.Now().Add(5 * time.Second)
	for dials.Load() == 0 || hub.Get("u", "remote1").Down() {
		if time.Now().After(deadline) {
			t.Fatal("remote never connected")
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(4 * silenceTimeout)
	if hub.Get("u", "remote1").Down() || dials.Load() != 1 {
		t.Fatalf("idle remote that pings was dropped: down=%v dials=%d", hub.Get("u", "remote1").Down(), dials.Load())
	}
}

func TestOnlySignInRedirectsExpireTheSession(t *testing.T) {
	for name, tc := range map[string]struct {
		location string
		expired  bool
	}{
		"login":          {"/login?next=abc", true},
		"hosted sso":     {"/auth/sso/start?next=abc", true},
		"absolute login": {"{base}/login?next=abc", true},
		"https upgrade":  {"https://{host}/events/ws", false},
		"other host":     {"https://elsewhere.example/login", false},
		"maintenance":    {"/maintenance", false},
	} {
		t.Run(name, func(t *testing.T) {
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				loc := strings.ReplaceAll(strings.ReplaceAll(tc.location, "{base}", srv.URL), "{host}", r.Host)
				http.Redirect(w, r, loc, http.StatusFound)
			}))
			t.Cleanup(srv.Close)
			expired := make(chan struct{}, 1)
			hub := &Hub{}
			base, _ := url.Parse(srv.URL)
			jar, _ := cookiejar.New(nil)
			hub.Connect("u", "box", base, jar, func() { expired <- struct{}{} })
			t.Cleanup(hub.Shutdown)
			select {
			case <-expired:
				if !tc.expired {
					t.Fatal("a non-sign-in redirect signed the user out")
				}
			case <-time.After(500 * time.Millisecond):
				if tc.expired {
					t.Fatal("a sign-in redirect did not expire the session")
				}
				if !hub.Get("u", "box").Down() {
					t.Fatal("server should be shown offline")
				}
			}
		})
	}
}

func TestShutdownClosesEverySocket(t *testing.T) {
	var open atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{"openvibely-live"}})
		if err != nil {
			return
		}
		open.Add(1)
		defer open.Add(-1)
		defer ws.CloseNow()
		_ = wsjson.Write(r.Context(), ws, Frame{Event: "ready"})
		for {
			if _, _, err := ws.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	hub := &Hub{}
	base, _ := url.Parse(srv.URL)
	for _, server := range []string{"a", "b"} {
		jar, _ := cookiejar.New(nil)
		hub.Connect("u", server, base, jar, nil)
	}
	deadline := time.Now().Add(5 * time.Second)
	for open.Load() != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("sockets did not open: %d", open.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	hub.Shutdown()
	if hub.Get("u", "a") != nil || hub.Get("u", "b") != nil {
		t.Fatal("sockets still listed after shutdown")
	}
	for open.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("remote still has %d sockets", open.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	jar, _ := cookiejar.New(nil)
	hub.Connect("u", "c", base, jar, nil)
	if hub.Get("u", "c") != nil {
		t.Fatal("a stopped hub accepted a new socket")
	}
}

func TestMachineMetadataFromReady(t *testing.T) {
	for _, kind := range []string{"laptop", "desktop", "cloud", "", "unknown"} {
		t.Run(kind, func(t *testing.T) {
			hold := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{"openvibely-live"}})
				if err != nil {
					return
				}
				defer ws.CloseNow()
				_ = wsjson.Write(r.Context(), ws, map[string]any{"event": "ready", "data": map[string]string{"version": "test", "machine_type": kind}})
				<-hold
			}))
			defer srv.Close()
			defer close(hold)
			hub := &Hub{}
			base, _ := url.Parse(srv.URL)
			jar, _ := cookiejar.New(nil)
			hub.Connect("u", "box", base, jar, nil)
			defer hub.Close("u", "box")
			conn := hub.Get("u", "box")
			deadline := time.Now().Add(3 * time.Second)
			for conn.Version() != "test" {
				if time.Now().After(deadline) {
					t.Fatal("missing ready")
				}
				time.Sleep(10 * time.Millisecond)
			}
			want := kind
			if kind == "" || kind == "unknown" {
				want = "server"
			}
			if conn.MachineType() != want {
				t.Fatalf("got %s want %s", conn.MachineType(), want)
			}
		})
	}
}

func TestDesktopHeartbeatKeepsIdleRemoteConnected(t *testing.T) {
	testHeartbeatTraffic(t, true)
}

func TestIncomingTrafficKeepsRemoteConnectedWithoutPong(t *testing.T) {
	testHeartbeatTraffic(t, false)
}

func testHeartbeatTraffic(t *testing.T, answerPings bool) {
	t.Helper()
	old := silenceTimeout
	silenceTimeout = 300 * time.Millisecond
	t.Cleanup(func() { silenceTimeout = old })
	var pings, dials atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true, Subprotocols: []string{"openvibely-live"},
			OnPingReceived: func(context.Context, []byte) bool { pings.Add(1); return answerPings },
		})
		if err != nil {
			return
		}
		dials.Add(1)
		defer ws.CloseNow()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		if err := wsjson.Write(ctx, ws, Frame{Event: "ready"}); err != nil {
			return
		}
		if !answerPings {
			go func() {
				tick := time.NewTicker(50 * time.Millisecond)
				defer tick.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-tick.C:
						if wsjson.Write(ctx, ws, Frame{Event: "update"}) != nil {
							return
						}
					}
				}
			}()
		}
		for {
			if _, _, err := ws.Read(ctx); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	hub := &Hub{}
	t.Cleanup(hub.Shutdown)
	base, _ := url.Parse(srv.URL)
	jar, _ := cookiejar.New(nil)
	hub.Connect("u", "box", base, jar, nil)
	conn := hub.Get("u", "box")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := conn.waitReady(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(4 * silenceTimeout)
	if !conn.Connected() || dials.Load() != 1 {
		t.Fatal("healthy socket was replaced")
	}
	if pings.Load() == 0 {
		t.Fatal("desktop never sent a heartbeat")
	}
	if answerPings && pings.Load() < 3 {
		t.Fatal("desktop did not keep sending heartbeats")
	}
}

func TestReconcileWakesOnlyAffectedLocalTaskReaders(t *testing.T) {
	hub := &Hub{}
	peer := &Conn{hub: hub, userID: "alice", serverID: "oldmac"}
	watch := func(user, server string) chan struct{} {
		ch := make(chan struct{}, 1)
		t.Cleanup(hub.WatchReconcile(user, server, ch))
		return ch
	}
	project := watch("alice", "oldmac")
	secondWindow := watch("alice", "oldmac")
	aggregate := watch("alice", "")
	unrelated := watch("alice", "another")
	otherUser := watch("bob", "")
	closed := make(chan struct{}, 1)
	stop := hub.WatchReconcile("alice", "oldmac", closed)
	stop()
	for range 2 {
		peer.dispatch(Frame{Event: "reconcile"})
	}
	for _, ch := range []chan struct{}{project, secondWindow, aggregate} {
		if len(ch) != 1 {
			t.Fatal("missing coalesced invalidation")
		}
	}
	for _, ch := range []chan struct{}{unrelated, otherUser, closed} {
		if len(ch) != 0 {
			t.Fatal("unexpected invalidation for unrelated or closed view")
		}
	}
}
