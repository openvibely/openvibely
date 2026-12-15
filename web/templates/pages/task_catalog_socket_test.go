package pages

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
)

type catalogFixture struct {
	*httptest.Server
	selected atomic.Pointer[string]
	push     atomic.Value
	socket   atomic.Pointer[websocket.Conn]
}

// Reuse the fixtures' option renderers in-process. Browsers must only receive
// catalogs over the shared socket, including when the destination changes.
func taskCatalogServer(t *testing.T, page http.Handler, usePageSocket ...func() bool) *catalogFixture {
	fixture := &catalogFixture{}
	fixture.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/events/ws" || (len(usePageSocket) > 0 && usePageSocket[0]()) {
			if r.URL.Query().Has("model_options") || r.URL.Path == "/conversation/model-options" {
				t.Errorf("unexpected model GET %s", r.URL)
				w.WriteHeader(400)
				return
			}
			page.ServeHTTP(w, r)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		fixture.socket.Store(c)
		ctx := r.Context()
		if wsjson.Write(ctx, c, map[string]any{"event": "ready", "data": map[string]string{"task_catalog": "1"}}) != nil {
			return
		}
		for {
			var req struct {
				ID, Op  string
				Server  string `json:"server_id"`
				Project string `json:"project_id"`
			}
			if wsjson.Read(ctx, c, &req) != nil {
				return
			}
			if req.Op != "task_catalog" {
				continue
			}
			if req.Project == "" && req.Server != "" {
				req.Project = remoteid.ID(req.Server, "project")
			}
			push := func() error {
				rec := httptest.NewRecorder()
				page.ServeHTTP(rec, httptest.NewRequest("GET", "/tasks/new?model_options=1&project_id="+url.QueryEscape(req.Project), nil))
				data := map[string]any{"user": models.BootstrapUserID, "server": req.Server, "selected": "default", "options": "{}"}
				if selected := fixture.selected.Load(); selected != nil {
					data["selected"] = *selected
				}
				html := rec.Body.String()
				if !strings.Contains(html, "<li") {
					html = `<li data-value="default">Default</li>`
				}
				if rec.Code >= 400 {
					data["error"] = true
				} else {
					data["html"] = html
				}
				return wsjson.Write(ctx, c, map[string]any{"id": req.ID, "event": "task_catalog", "data": data})
			}
			fixture.push.Store(push)
			if push() != nil {
				return
			}
		}
	}))
	return fixture
}
