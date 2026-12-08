package remote

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/stretchr/testify/require"
)

func TestAccountAuthHTTPSWebSocketAndAuxiliaryStream(t *testing.T) {
	requests := make(chan *http.Request, 4)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Clone(context.Background())
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{"openvibely-live", "binary"}})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		if r.URL.Path == "/events/ws" {
			_ = wsjson.Write(r.Context(), ws, Frame{Event: "ready"})
		}
		for {
			if _, _, err := ws.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	hub := &Hub{Client: server.Client()}
	defer hub.Shutdown()
	base, err := url.Parse(server.URL)
	require.NoError(t, err)
	jar, _ := cookiejar.New(nil)
	jar.SetCookies(base, []*http.Cookie{{Name: "session", Value: "old-cookie"}})
	var token atomic.Value
	token.Store("first")
	hub.Connect("owner", "hosted", base, jar, nil, func(ctx context.Context, h http.Header) error {
		h.Del("Cookie")
		h.Set("Authorization", "Bearer "+token.Load().(string))
		return nil
	})
	select {
	case r := <-requests:
		require.Equal(t, "Bearer first", r.Header.Get("Authorization"))
		require.Empty(t, r.Header.Get("Cookie"))
		require.Equal(t, "/events/ws", r.URL.Path)
	case <-time.After(5 * time.Second):
		t.Fatal("missing live handshake")
	}
	token.Store("refreshed")
	stream, err := hub.Get("owner", "hosted").Dial(t.Context(), "/projects/p/computer/stream/view", nil, []string{"binary"})
	require.NoError(t, err)
	defer stream.CloseNow()
	select {
	case r := <-requests:
		require.Equal(t, "Bearer refreshed", r.Header.Get("Authorization"))
		require.Empty(t, r.Header.Get("Cookie"))
		require.Equal(t, "/projects/p/computer/stream/view", r.URL.Path)
	case <-time.After(5 * time.Second):
		t.Fatal("missing stream handshake")
	}
}
