package pages

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// A real WebSocket transport for page-only fixtures. Legacy event text is
// decoded at the fixture boundary; the browser receives the production protocol.
func serveBrowserLiveFixture(w http.ResponseWriter, r *http.Request, events <-chan string, intercept ...func(string) bool) {
	serveBrowserLiveFixtureWithComputer(w, r, events, false, intercept...)
}
func serveBrowserLiveFixtureWithComputer(w http.ResponseWriter, r *http.Request, events <-chan string, computerEnabled bool, intercept ...func(string) bool) {
	serveBrowserLiveSubscriptions(w, r, events, computerEnabled, false, intercept...)
}

func serveBrowserLiveSubscriptions(w http.ResponseWriter, r *http.Request, events <-chan string, computerEnabled, taskState bool, intercept ...func(string) bool) {
	serveBrowserLiveSnapshots(w, r, events, computerEnabled, taskState, nil, intercept...)
}

func serveBrowserLiveSnapshots(w http.ResponseWriter, r *http.Request, events <-chan string, computerEnabled, taskState bool, snapshot func(map[string]any) any, intercept ...func(string) bool) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	commands := make(chan map[string]any, 16)
	go func() {
		defer cancel()
		for {
			var cmd map[string]any
			if wsjson.Read(ctx, conn, &cmd) != nil {
				return
			}
			select {
			case commands <- cmd:
			case <-ctx.Done():
				return
			}
		}
	}()
	ready := map[string]any{"event": "ready"}
	if snapshot != nil {
		ready["data"] = map[string]string{"chat_snapshots": "1", "task_questions": "1"}
	}
	if wsjson.Write(ctx, conn, ready) != nil {
		return
	}
	liveIDs := make(map[string]bool)
	for {
		// Scripted events stay queued until the page subscribes; otherwise an
		// event emitted before the subscribe handshake is silently lost.
		pending := events
		if len(liveIDs) == 0 {
			pending = nil
		}
		select {
		case <-ctx.Done():
			return
		case cmd := <-commands:
			if cmd["op"] == "task_snapshot" && snapshot != nil {
				data := snapshot(cmd)
				event := "done"
				if data == nil {
					event = "error"
					data = "task snapshot unavailable"
				}
				if wsjson.Write(ctx, conn, map[string]any{"id": cmd["id"], "event": event, "data": data}) != nil {
					return
				}
			}
			if cmd["op"] == "prompt_navigation" {
				if wsjson.Write(ctx, conn, map[string]any{"id": cmd["id"], "event": "done", "data": map[string]any{"items": []any{}, "has_earlier": false, "has_newer": false}}) != nil {
					return
				}
			}
			if cmd["op"] == "computer" {
				if wsjson.Write(ctx, conn, map[string]any{"id": cmd["id"], "event": "subscribed"}) != nil {
					return
				}
				state := map[string]any{"project_id": cmd["project_id"], "task_id": cmd["task_id"], "enabled": computerEnabled && cmd["task_id"] == "", "project_enabled": computerEnabled, "task_enabled": false, "ready": false, "viewer_mode": cmd["viewer_mode"]}
				if wsjson.Write(ctx, conn, map[string]any{"id": cmd["id"], "event": "computer_status", "data": state}) != nil {
					return
				}
			}
			if cmd["op"] == "live" {
				id, _ := cmd["id"].(string)
				liveIDs[id] = true
				subscription := map[string]any{"id": id, "event": "subscribed"}
				if taskState && cmd["task_state"] == true {
					subscription["data"] = map[string]bool{"task_state": true}
				}
				if wsjson.Write(ctx, conn, subscription) != nil {
					return
				}
			}
			if cmd["op"] == "unsubscribe" {
				id, _ := cmd["id"].(string)
				delete(liveIDs, id)
			}
		case text := <-pending:
			if len(intercept) > 0 && intercept[0](text) {
				return
			}
			name, data := "", ""
			if strings.HasPrefix(text, "{") {
				var payload struct {
					Type string `json:"type"`
				}
				if json.Unmarshal([]byte(text), &payload) != nil {
					return
				}
				name, data = payload.Type, text
			}
			for _, line := range strings.Split(text, "\n") {
				if strings.HasPrefix(line, "event: ") {
					name = strings.TrimPrefix(line, "event: ")
				}
				if strings.HasPrefix(line, "data: ") {
					data = strings.TrimPrefix(line, "data: ")
				}
			}
			// The sidebar and prompt history can both subscribe on one socket.
			// Deliver to every live subscriber, not just the most recent one.
			for id := range liveIDs {
				if wsjson.Write(ctx, conn, map[string]any{"id": id, "event": name, "data": json.RawMessage(data)}) != nil {
					return
				}
			}
		}
	}
}

// Prompt history adds a second live subscription after the sidebar mounts.
// Neither subscribing nor unsubscribing it may steal the sidebar's events.
func TestBrowserLiveFixtureMultipleSubscribers(t *testing.T) {
	events := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveBrowserLiveFixture(w, r, events)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	read := func() map[string]any {
		t.Helper()
		var frame map[string]any
		if err := wsjson.Read(ctx, conn, &frame); err != nil {
			t.Fatal(err)
		}
		return frame
	}
	send := func(op, id string) {
		t.Helper()
		if err := wsjson.Write(ctx, conn, map[string]any{"op": op, "id": id}); err != nil {
			t.Fatal(err)
		}
	}
	if frame := read(); frame["event"] != "ready" {
		t.Fatalf("ready: %v", frame)
	}
	for _, id := range []string{"sidebar", "history"} {
		send("live", id)
		if frame := read(); frame["event"] != "subscribed" || frame["id"] != id {
			t.Fatalf("subscribe %s: %v", id, frame)
		}
	}
	event := `{"type":"file_modified","task_id":"task","project_id":"project"}`
	events <- event
	seen := make(map[string]bool)
	for range 2 {
		frame := read()
		id, _ := frame["id"].(string)
		if frame["event"] != "file_modified" || (id != "sidebar" && id != "history") || seen[id] {
			t.Fatalf("fanout: %v", frame)
		}
		seen[id] = true
	}
	send("unsubscribe", "history")
	// The response is a barrier proving unsubscribe was processed before publishing.
	send("prompt_navigation", "barrier")
	if frame := read(); frame["event"] != "done" || frame["id"] != "barrier" {
		t.Fatalf("barrier: %v", frame)
	}
	events <- event
	if frame := read(); frame["event"] != "file_modified" || frame["id"] != "sidebar" {
		t.Fatalf("remaining subscriber: %v", frame)
	}
	send("prompt_navigation", "after")
	if frame := read(); frame["event"] != "done" || frame["id"] != "after" {
		t.Fatalf("unsubscribed listener received event: %v", frame)
	}
}
