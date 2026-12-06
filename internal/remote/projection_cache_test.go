package remote

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/openvibely/openvibely/internal/models"
)

func projectionPeer(t *testing.T, hub *Hub, id string, stalled *atomic.Bool, calls *atomic.Int32, denied *atomic.Bool) *Conn {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{"openvibely-live"}})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		if wsjson.Write(r.Context(), ws, Frame{Event: "ready"}) != nil {
			return
		}
		for {
			var cmd struct {
				Op   string `json:"op"`
				ID   string `json:"id"`
				Read Read   `json:"read"`
			}
			if wsjson.Read(r.Context(), ws, &cmd) != nil {
				return
			}
			if cmd.Op != "read" && cmd.Op != "action" {
				continue
			}
			calls.Add(1)
			if stalled.Load() {
				continue
			}
			values, err := encodeValues([]reflect.Value{reflect.ValueOf(7)})
			if err != nil {
				return
			}
			result := Result{Values: values}
			if denied != nil && denied.Load() {
				result = Result{Code: "denied", Error: "project access denied"}
			}
			data, _ := json.Marshal(result)
			if wsjson.Write(r.Context(), ws, Frame{ID: cmd.ID, Event: "result", Data: data}) != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	jar, _ := cookiejar.New(nil)
	hub.Connect("u", id, base, jar, nil)
	t.Cleanup(func() { hub.Close("u", id) })
	conn := hub.Get("u", id)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := conn.waitReady(ctx); err != nil {
		t.Fatal(err)
	}
	return conn
}

func eventuallyProjection(t *testing.T, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatal("projection condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCachedProjectionsDoNotWaitForStalledRemote(t *testing.T) {
	hub := &Hub{}
	var stalled, healthy atomic.Bool
	var slowCalls, fastCalls atomic.Int32
	stalled.Store(true)
	slow := projectionPeer(t, hub, "slow", &stalled, &slowCalls, nil)
	fast := projectionPeer(t, hub, "fast", &healthy, &fastCalls, nil)
	read := Read{Store: "Alerts", Method: "CountUnread", Args: []byte("scope-a")}
	readNow := func(c *Conn) (Result, *ProjectionStatus, error) {
		ctx, status := WithCachedProjections(context.Background())
		start := time.Now()
		result, err := c.cachedProjection(ctx, read, status)
		if time.Since(start) > 100*time.Millisecond {
			t.Fatal("UI read waited for remote")
		}
		return result, status, err
	}
	for i := 0; i < 20; i++ {
		_, status, _ := readNow(slow)
		if !status.Stale() {
			t.Fatal("cold read must be marked stale")
		}
	}
	eventuallyProjection(t, func() bool { return slowCalls.Load() == 1 })
	// A different server refreshes independently while the first is stuck.
	readNow(fast)
	eventuallyProjection(t, func() bool { _, status, err := readNow(fast); return err == nil && !status.Stale() })
	eventuallyProjection(t, func() bool {
		slow.mu.Lock()
		defer slow.mu.Unlock()
		for _, entry := range slow.projections {
			if entry.failed && !entry.refreshing {
				return true
			}
		}
		return false
	})
	if !slow.Connected() {
		t.Fatal("failed projection disconnected responsive socket")
	}
	for i := 0; i < 20; i++ {
		readNow(slow)
	}
	if slowCalls.Load() != 1 {
		t.Fatalf("failed reads were not coalesced/backed off: %d", slowCalls.Load())
	}
	// Recovery on the same socket should not require restarting the application.
	stalled.Store(false)
	slow.mu.Lock()
	for _, entry := range slow.projections {
		entry.next = time.Time{}
	}
	slow.mu.Unlock()
	readNow(slow)
	eventuallyProjection(t, func() bool { _, status, err := readNow(slow); return err == nil && !status.Stale() })
	if !slow.Connected() {
		t.Fatal("recovered remote still unhealthy")
	}
	// A warm projection remains readable, explicitly stale, during another outage.
	stalled.Store(true)
	slow.mu.Lock()
	for _, entry := range slow.projections {
		entry.next = time.Time{}
	}
	slow.mu.Unlock()
	result, status, err := readNow(slow)
	if err != nil || !status.Stale() || len(result.Values) == 0 {
		t.Fatal("last known result lost during outage")
	}
	// Distinct scopes never receive each other's cached values.
	ctx, status2 := WithCachedProjections(context.Background())
	_, err = slow.cachedProjection(ctx, Read{Store: "Alerts", Method: "CountUnread", Args: []byte("scope-b")}, status2)
	if err == nil {
		t.Fatal("cache leaked a different scope")
	}
	// Session expiry/cancellation must never expose a previous session's cache.
	slow.cancel()
	if _, _, err := readNow(slow); err == nil {
		t.Fatal("expired session returned cached data")
	}

}

func TestProjectionCacheOptInDoesNotCacheAuthorization(t *testing.T) {
	for _, read := range []Read{{Store: "ProjectAccess", Method: "Require"}, {Store: "Tasks", Method: "GetByID"}, {Store: "Alerts", Method: "GetByIDForProject"}} {
		if cacheableProjection(read) {
			t.Fatalf("non-projection read was cacheable: %+v", read)
		}
	}
	ctx, _ := WithCachedProjections(models.WithPrincipal(context.Background(), models.Principal{UserID: "u"}))
	if callerUserID(ctx) != "u" {
		t.Fatal("principal lost")
	}
}

func TestProjectionDenialDiscardsCachedData(t *testing.T) {
	hub := &Hub{}
	var stalled, denied atomic.Bool
	var calls atomic.Int32
	conn := projectionPeer(t, hub, "box", &stalled, &calls, &denied)
	read := Read{Store: "Alerts", Method: "CountUnread", Args: []byte("scope")}
	readNow := func() error {
		ctx, status := WithCachedProjections(context.Background())
		_, err := conn.cachedProjection(ctx, read, status)
		return err
	}
	eventuallyProjection(t, func() bool { return readNow() == nil })
	denied.Store(true)
	conn.mu.Lock()
	for _, entry := range conn.projections {
		entry.next = time.Time{}
	}
	conn.mu.Unlock()
	readNow()
	eventuallyProjection(t, func() bool { return readNow() != nil })
	if !conn.Connected() {
		t.Fatal("permission denial is not a connection failure")
	}
}

func TestOlderProjectionTimeoutDoesNotBlockResponsiveRemote(t *testing.T) {
	var changes atomic.Int32
	hub := &Hub{OnProjectionChange: func(string, string) { changes.Add(1) }}
	var stalled atomic.Bool
	var calls atomic.Int32
	stalled.Store(true)
	conn := projectionPeer(t, hub, "box", &stalled, &calls, nil)
	ctx, status := WithCachedProjections(context.Background())
	_, _ = conn.cachedProjection(ctx, Read{Store: "Alerts", Method: "CountUnread"}, status)
	eventuallyProjection(t, func() bool { return calls.Load() == 1 })
	// The newer live read succeeds before the older background check times out.
	stalled.Store(false)
	live, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := conn.Call(live, Read{Store: "Tasks", Method: "GetByID"}); err != nil {
		t.Fatal(err)
	}
	eventuallyProjection(t, func() bool { return changes.Load() == 1 })
	if !conn.Connected() {
		t.Fatal("older timeout marked working remote unavailable")
	}
	if _, err := conn.Act(live, Action{}); err != nil {
		t.Fatalf("action blocked by unrelated read timeout: %v", err)
	}
	conn.mu.Lock()
	defer conn.mu.Unlock()
	for _, entry := range conn.projections {
		if !entry.failed || entry.valid || entry.backoff == 0 {
			t.Fatal("failed projection must remain stale and retry independently")
		}
	}
}
