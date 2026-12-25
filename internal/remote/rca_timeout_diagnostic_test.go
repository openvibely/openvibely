package remote

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// Diagnostic reproducer: the socket opens, then stops answering application reads.
func TestRCATimedOutReadsRemainEligible(t *testing.T) {
	hold := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{"openvibely-live"}})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		_ = wsjson.Write(r.Context(), ws, Frame{Event: "ready"})
		<-hold
	}))
	defer srv.Close()
	defer close(hold)
	hub := &Hub{}
	defer hub.Shutdown()
	base, _ := url.Parse(srv.URL)
	jar, _ := cookiejar.New(nil)
	hub.Connect("u", "offline", base, jar, nil)
	conn := hub.Get("u", "offline")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := conn.waitReady(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		callCtx, stop := context.WithTimeout(context.Background(), 50*time.Millisecond)
		start := time.Now()
		_, err := conn.Call(callCtx, Read{Store: "Projects", Method: "ListAPIProjects"})
		stop()
		if err == nil {
			t.Fatal("expected timeout")
		}
		t.Logf("attempt=%d elapsed=%v down=%v eligible=%v", i+1, time.Since(start), conn.Down(), hub.Servers("u"))
		if conn.Down() || len(hub.Servers("u")) != 1 {
			t.Fatal("timed out remote no longer eligible")
		}
	}
}
