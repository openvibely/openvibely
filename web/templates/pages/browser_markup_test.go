package pages

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/a-h/templ"
)

// Scope each cache to a single suite. Only identical template inputs share
// bytes. Requests, response ordering, socket state and browser storage remain
// independent. A canceled navigation must not poison a later render.
type fixtureMarkup struct {
	mu    sync.Mutex
	pages map[string][]byte
}

func (m *fixtureMarkup) serve(t *testing.T, w http.ResponseWriter, key string, ctx context.Context, page templ.Component) {
	t.Helper()
	m.mu.Lock()
	body, ok := m.pages[key]
	if !ok {
		var buf bytes.Buffer
		if err := page.Render(context.WithoutCancel(ctx), &buf); err != nil {
			m.mu.Unlock()
			t.Errorf("render fixture %s: %v", key, err)
			http.Error(w, "fixture render failed", 500)
			return
		}
		if m.pages == nil {
			m.pages = make(map[string][]byte)
		}
		body = buf.Bytes()
		m.pages[key] = body
	}
	m.mu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(body)
}

// Use only at the end of an isolated target, after all real timing races.
// Let Chrome fire production timers through the whole negative assertion
// window. The page's clock remains paused once this budget is exhausted.
func (b *composerFocusCDP) advanceQuietWindow(d time.Duration) {
	b.t.Helper()
	b.evaluate(fmt.Sprintf(`window.quietWindowEnded=false;setTimeout(()=>window.quietWindowEnded=true,%d);'armed'`, d.Milliseconds()))
	b.call("Emulation.setVirtualTimePolicy", map[string]any{"policy": "advance", "budget": d.Milliseconds() + 50}, nil)
	b.waitFor("quiet window elapsed", `String(window.quietWindowEnded)`, "true")
}
