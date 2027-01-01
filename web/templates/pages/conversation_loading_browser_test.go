package pages

import (
	"bytes"
	"context"
	"fmt"
	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/templates/components"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/web/static"
)

// Opt-in repeatable cold-cache measurements of real page templates, with embedded assets.
func TestBrowserPerformance_ConversationLoadingMeasurements(t *testing.T) {
	out := os.Getenv("OV_RENDERER_TRACE_DIR")
	if out == "" {
		t.Skip("set OV_RENDERER_TRACE_DIR to capture 30 cold loads per page")
	}
	if err := os.MkdirAll(out, 0755); err != nil {
		t.Fatal(err)
	}
	var schedule, providers bytes.Buffer
	if err := Schedule(nil, nil, nil, 0, nil, nil).Render(context.Background(), &schedule); err != nil {
		t.Fatal(err)
	}
	if err := ProvidersPage(nil, "", nil).Render(context.Background(), &providers); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/schedule":
			w.Write(schedule.Bytes())
		case "/providers":
			w.Write(providers.Bytes())
		case "/blank":
			w.Write([]byte("<!doctype html><title>Blank</title>"))
		default:
			w.WriteHeader(204)
		}
	}))
	defer server.Close()
	for _, page := range []string{"schedule", "providers"} {
		runDedicatedComposerFocusCDP(t, chatNavigationChromePath(t), server.URL+"/blank", "renderer-measurement-"+page, func(b *composerFocusCDP) {
			b.call("Network.enable", nil, nil)
			b.call("Network.setCacheDisabled", map[string]any{"cacheDisabled": true}, nil)
			b.call("Network.emulateNetworkConditions", map[string]any{"offline": false, "latency": 20, "downloadThroughput": 1250000, "uploadThroughput": 1250000}, nil)
			b.call("Emulation.setCPUThrottlingRate", map[string]any{"rate": 4}, nil)
			var version map[string]any
			b.call("Browser.getVersion", nil, &version)
			t.Logf("browser: %v", version)
			for i := 0; i < 30; i++ {
				b.call("Page.navigate", map[string]any{"url": server.URL + "/blank"}, nil)
				b.waitFor("blank", "location.pathname", "/blank")
				b.call("Network.clearBrowserCache", nil, nil)
				b.traceStream = ""
				b.call("Tracing.start", map[string]any{"categories": "devtools.timeline,v8,blink.user_timing,loading", "transferMode": "ReturnAsStream"}, nil)
				b.call("Page.navigate", map[string]any{"url": server.URL + "/" + page}, nil)
				b.waitFor("paint", "String(location.pathname === '/"+page+"' && document.readyState === 'complete' && performance.getEntriesByName('first-contentful-paint').length > 0)", "true")
				data := b.evaluate(`JSON.stringify({navigation:performance.getEntriesByType('navigation')[0].toJSON(),paint:performance.getEntriesByType('paint').map(p=>p.toJSON()),renderer:typeof window.renderChatMarkdown,resources:performance.getEntriesByType('resource').map(r=>r.name)})`)
				name := filepath.Join(out, fmt.Sprintf("%s-%02d", page, i))
				if err := os.WriteFile(name+".json", []byte(data), 0644); err != nil {
					t.Fatal(err)
				}
				b.call("Tracing.end", nil, nil)
				b.saveChromeTrace(name + ".trace.json")
			}
		})
	}
}

func TestBrowserFunctional_ConversationRendererLazyLoading(t *testing.T) {
	project := models.Project{ID: "lazy-renderer", Name: "Lazy renderer"}
	history := []models.Execution{{ID: "lazy-exec", Status: models.ExecCompleted, PromptSent: "Hello", Output: "**Rendered first**\n\n```go\nvar answer = 42\n```\n\n[Thinking]Private reasoning[/Thinking]\n[Using tool: bash]\n[Tool bash done]\nTool output\n[/Tool]\n\n[Task](/tasks/lazy-task)", StartedAt: time.Now()}}
	task := &models.Task{ID: "lazy-task", ProjectID: project.ID, Title: "Renderer task", Status: models.StatusCompleted}
	servePage := func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html")
		var component templ.Component
		switch r.URL.Path {
		case "/schedule":
			component = Schedule(nil, nil, nil, 0, nil, nil)
		case "/providers":
			if r.Header.Get("HX-Request") == "true" {
				component = ProvidersContent(nil)
			} else {
				component = ProvidersPage(nil, project.ID, nil)
			}
		case "/chat":
			if r.Header.Get("HX-Request") == "true" {
				component = ChatContent(nil, history, project.ID, nil, nil, nil, false, false, 30)
			} else {
				component = Chat([]models.Project{project}, project.ID, nil, history, nil, nil, nil, false, false, 30)
			}
		case "/tasks/lazy-task":
			thread := components.TaskThreadView(task, history, nil, nil, nil, nil, false, 30)
			if r.Header.Get("HX-Request") == "true" {
				component = TaskDetailContent(task, nil, nil, nil, nil, nil, nil, "history", nil, thread)
			} else {
				component = TaskDetailPage([]models.Project{project}, task, nil, nil, nil, nil, nil, nil, "history", nil, thread)
			}
		case "/away":
			component = templ.Raw(`<h1 id="away">Away</h1>`)
		case "/fixture/preview.md":
			component = templ.Raw(`<div data-file-markdown class="chat-markdown">**Preview ready**</div>`)
		case "/organization":
			component = Organization(nil, project.ID, templ.Raw(`<div id="organization-invite-link"><pre><code>invite-code</code></pre></div>`))
		case "/alerts":
			summaries := []models.AlertSummary{{ID: "lazy-alert", Title: "Detail", Severity: models.SeverityInfo}}
			if r.Header.Get("HX-Request") == "true" {
				component = AlertsContent(summaries, project.ID, 1)
			} else {
				component = Alerts(nil, project.ID, summaries, 1)
			}
		case "/alerts/lazy-alert/details":
			component = alertDetailForTest(models.Alert{ID: "lazy-alert", Body: "**Alert first**\n\n```go\nvar answer = 42\n```"})
		default:
			w.WriteHeader(204)
			return
		}
		if err := component.Render(r.Context(), w); err != nil {
			t.Error(err)
		}
	}
	for _, entry := range []string{"/schedule", "/providers", "/chat", "/tasks/lazy-task", "/alerts", "/alerts?closed", "/organization", "/providers?preview"} {
		t.Run(entry, func(t *testing.T) {
			// Hold only dynamic requests until the pending-state checks finish.
			// Direct transcript loads need the script to reach document complete.
			var requests atomic.Int32
			ready := make(chan struct{})
			release := sync.OnceFunc(func() { close(ready) })
			if entry == "/chat" || entry == "/tasks/lazy-task" {
				release()
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/static/conversation-renderer.js" {
					requests.Add(1)
					select {
					case <-ready:
					case <-r.Context().Done():
						return
					}
				}
				servePage(w, r)
			}))
			defer server.Close()
			defer release()
			initial := entry
			if strings.HasPrefix(entry, "/alerts") {
				initial = "/providers"
			}
			runComposerFocusCDP(t, chatNavigationChromePath(t), server.URL+initial, "lazy-renderer", func(b *composerFocusCDP) {
				defer func() {
					for _, event := range b.events {
						if strings.HasPrefix(event, "Runtime.exceptionThrown:") {
							t.Errorf("unexpected browser exception: %s", event)
						}
					}
				}()
				b.waitFor("page loaded", "document.readyState", "complete")
				if entry == "/organization" {
					b.waitFor("invite copy button", `document.querySelector('#organization-invite-link button')?.getAttribute('aria-label')||''`, "Copy invite link")
					if got := b.evaluate("typeof window.renderChatMarkdown"); got != "undefined" {
						t.Fatalf("invite loaded Markdown: %s", got)
					}
					if got := requests.Load(); got != 0 {
						t.Fatalf("invite requested renderer %d times", got)
					}
					return
				}
				if entry == "/providers?preview" {
					b.waitFor("viewer ready", `String(!!window.OVFileViewer)`, "true")
					b.evaluate(`window.OVFileViewer.open('/fixture/preview.md');'opened'`)
					b.waitFor("renderer requested", `String(!!document.querySelector('script[src*="conversation-renderer.js"]'))`, "true")
					if got := b.evaluate(`String(!!document.querySelector('.file-preview-loading') && !document.querySelector('[data-file-markdown]'))`); got != "true" {
						t.Fatal("preview exposed source before renderer was ready")
					}
					release()
					b.waitFor("formatted preview", `document.querySelector('[data-file-markdown] strong')?.textContent||''`, "Preview ready")
					if got := b.evaluate(`String(!!document.querySelector('.file-preview-loading'))`); got != "false" {
						t.Fatal("preview spinner remains")
					}
				} else if strings.HasPrefix(entry, "/alerts") {
					b.evaluateAwait(`window.openVibelyNavigate('/alerts').then(()=>"alerts")`)
					b.waitFor("alert navigation", "location.pathname", "/alerts")
					if got := b.evaluate("typeof window.renderChatMarkdown"); got != "undefined" {
						t.Fatalf("closed alerts requested renderer: %s", got)
					}
					b.evaluate(`document.querySelector('[data-alert-detail-url]').open=true;'opened'`)
					b.waitFor("pending alert detail", `String(!!document.querySelector('[data-alert-markdown]') && typeof window.renderChatMarkdown === 'undefined')`, "true")
					if entry == "/alerts?closed" {
						b.evaluate(`document.querySelector('[data-alert-detail-url]').open=false;'closed while loading'`)
					}
					b.evaluateAwait(`window.openVibelyNavigate('/away').then(()=>"away")`)
					b.waitFor("away URL committed", "location.pathname", "/away")
					b.evaluate(`history.back();'back while loading'`)
					b.waitFor("alerts URL restored", "location.pathname", "/alerts")
					b.waitFor("restored alert", `String(!!document.querySelector('[data-alert-markdown]'))`, "true")
					if entry == "/alerts?closed" {
						b.evaluate(`document.querySelector('[data-alert-detail-url]').open=true;'reopened after restore'`)
					}
					release()
					b.waitFor("alert Markdown", `document.querySelector('[data-alert-markdown] strong')?.textContent||''`, "Alert first")
					b.evaluate(`document.querySelector('[data-alert-detail-url]').open=false;'closed'`)
					b.evaluate(`document.querySelector('[data-alert-detail-url]').open=true;'reopened'`)
					b.waitFor("reopened alert", `document.querySelector('[data-alert-detail-container]')?.dataset.alertDetailState||''`, "loaded")
					b.waitFor("alert code and copy control", `String(!!document.querySelector('[data-alert-markdown] pre code') && !!document.querySelector('[data-alert-markdown] .code-copy-btn'))`, "true")
				} else {
					if entry == "/providers" || entry == "/schedule" {
						if got := b.evaluate("typeof window.renderChatMarkdown"); got != "undefined" {
							t.Fatalf("%s loaded renderer: %s", entry, got)
						}
						if got := b.evaluate(`String(performance.getEntriesByType('resource').filter(r=>/\/(conversation-renderer\.js|marked\.min\.js|highlight[^/]*)/.test(r.name)).length)`); got != "0" {
							t.Fatalf("unused conversation assets requested: %s", got)
						}
						b.evaluate(`window.openVibelyNavigate('/chat');'navigating'`)
						b.waitFor("late transcript", "String(!!document.getElementById('chat-messages'))", "true")
						if got := b.evaluate(`document.querySelector('.chat-stream-content')?.textContent||''`); got != "" {
							t.Fatalf("raw content flashed while renderer delayed: %q", got)
						}
						if got := b.evaluate(`String(window.ensureConversationRenderer()===window.ensureConversationRenderer())`); got != "true" {
							t.Fatal("load promise not shared")
						}
						// Restore serialized HTML while the first asset request is still pending.
						b.waitFor("Chat URL committed", "location.pathname", "/chat")
						b.evaluateAwait(`window.openVibelyNavigate('/providers').then(()=>"away")`)
						b.evaluate(`history.back();'back while loading'`)
						b.waitFor("pending history transcript", "String(!!document.getElementById('chat-messages'))", "true")
					}
					release()
					b.waitFor("first Markdown", `document.querySelector('.chat-stream-content strong')?.textContent||''`, "Rendered first")
					b.evaluate(`document.querySelector('.stream-activity-summary')?.click();'expanded'`)
					b.waitFor("tool and thinking", `String(!!document.querySelector('.stream-thinking')&&!!document.querySelector('.stream-tool')&&!!document.querySelector('.chat-stream-content a[href="/tasks/lazy-task"]'))`, "true")
					if got := b.evaluate(`String(!!document.querySelector('.chat-stream-content pre code'))`); got != "true" {
						t.Fatal("code missing")
					}
					b.evaluate(`window.openVibelyNavigate('/providers');'navigating'`)
					b.waitFor("providers navigation", "location.pathname", "/providers")
					// A cached transcript is visible before its HTMX refresh completes.
					// Await that response before closing Chrome and its server connection.
					b.evaluateAwait(`new Promise(resolve=>{
 const complete=event=>{
  if(event.detail.target?.id!=='main-content')return;
  document.removeEventListener('htmx:afterRequest',complete);
  resolve('history refreshed');
 };
 document.addEventListener('htmx:afterRequest',complete);
 history.back();
})`)
					b.waitFor("history Markdown", `document.querySelector('.chat-stream-content strong')?.textContent||''`, "Rendered first")
					b.waitFor("history copy control", `String(!!document.querySelector('.chat-stream-content .code-copy-btn'))`, "true")
				}
				if got := requests.Load(); got != 1 {
					t.Fatalf("renderer requests = %d, want 1", got)
				}
			})
		})
	}
}
