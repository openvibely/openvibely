package remote

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/stretchr/testify/require"
)

// Notify once payload bytes reach the transport, rather than relying on how
// quickly a particular machine can encode a large command.
type observedWriteConn struct {
	net.Conn
	bytes   atomic.Int64
	started chan struct{}
	once    sync.Once
}

func (c *observedWriteConn) Write(p []byte) (int, error) {
	if c.bytes.Add(int64(len(p))) > 4096 {
		c.once.Do(func() { close(c.started) })
	}
	return c.Conn.Write(p)
}

func TestCancelledWriteKeepsSharedConnection(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	received := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{"openvibely-live"}})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ws.SetReadLimit(64 << 20)
		if wsjson.Write(r.Context(), ws, Frame{Event: "ready"}) != nil {
			return
		}
		<-release
		for {
			var cmd struct {
				ID string `json:"id"`
				Op string `json:"op"`
			}
			if wsjson.Read(r.Context(), ws, &cmd) != nil {
				return
			}
			if cmd.Op != "read" {
				continue
			}
			received <- cmd.ID
			if wsjson.Write(r.Context(), ws, Frame{ID: cmd.ID, Data: json.RawMessage(`{}`)}) != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	started := make(chan struct{})
	transport := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &observedWriteConn{Conn: conn, started: started}, nil
	}}
	t.Cleanup(transport.CloseIdleConnections)
	hub := &Hub{Client: &http.Client{Transport: transport}}
	t.Cleanup(hub.Shutdown)
	t.Cleanup(unblock)
	base, err := url.Parse(srv.URL)
	require.NoError(t, err)
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	hub.Connect("u", "box", base, jar, nil)
	conn := hub.Get("u", "box")
	ready, stopReady := context.WithTimeout(context.Background(), time.Second)
	defer stopReady()
	require.NoError(t, conn.waitReady(ready))

	// Fill the socket while the peer is not reading. Cancelling this caller
	// must return promptly, but leave the shared write alive until it drains.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := conn.Call(ctx, Read{Store: "Tasks", Method: "GetByID", Args: make([]byte, 32<<20)})
		result <- err
	}()
	select {
	case <-started:
	case err := <-result:
		t.Fatalf("write unexpectedly finished: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("write did not reach the socket")
	}
	cancel()
	select {
	case err := <-result:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("cancelled request did not return")
	}
	require.True(t, conn.Connected())

	// A second cancelled request waiting behind this write must never be sent.
	queued, stopQueued := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stopQueued()
	_, err = conn.Call(queued, Read{Store: "Tasks", Method: "GetByID"})
	require.Error(t, err)
	require.True(t, conn.Connected())
	unblock()
	live, stopLive := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopLive()
	_, err = conn.Call(live, Read{Store: "Tasks", Method: "GetByID"})
	require.NoError(t, err)
	require.Equal(t, "q1", <-received)
	require.Equal(t, "q3", <-received)
	require.True(t, conn.Connected())
}
