package pages

import (
	"fmt"
	"github.com/openvibely/openvibely/web/static"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_TaskStreamComposerOwnership(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, scoped := range []bool{false, true} {
		for _, resume := range []bool{false, true} {
			t.Run(fmt.Sprintf("resume-%v-scoped-%v", resume, scoped), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					fmt.Fprint(w, `<!doctype html><body><script>
     window.streams={};window.actions=[];window.revisions=[];
     window.htmx={process(){},ajax(method,url,options){actions.push({url,task:options.target.closest('[data-task-thread-view], #task-thread-view').dataset.taskId});return Promise.resolve();}};
     window.openVibelyThreadController={attach(id,project,text,container){const stream=new EventTarget();stream.close=()=>{stream.closed=true;};streams[id]={stream,project,container};return stream;}};
     window.resolveScrollTracker=()=>({shouldAutoScroll:()=>false});
     window.syncTaskThreadTranscriptRevision=(id,container)=>revisions.push({id,task:container.closest('[data-task-thread-view], #task-thread-view').dataset.taskId});
     </script>`)
					ctx := r.Context()
					if scoped {
						ctx = components.WithTaskPane(ctx)
					}
					if err := components.TaskThreadLiveEventsScript("left").Render(ctx, w); err != nil {
						t.Error(err)
					}
					if err := components.TaskPaneDOMScript().Render(ctx, w); err != nil {
						t.Error(err)
					}
					for _, id := range []string{"left", "right"} {
						domID := func(role string) string { return components.TaskPaneDOMID(ctx, id, role) }
						fmt.Fprintf(w, `<section id="%s" data-task-thread-view data-thread-id-suffix="%s" data-task-id="%s" data-thread-project-id="owner-%s" data-task-active="true" hx-get="/poll-%s" hx-trigger="every 5s"><form id="%s"><textarea id="%s"></textarea><button id="%s">Send</button></form><div id="%s">`, domID("task-thread-view"), strings.TrimPrefix(domID("task-thread-view"), "task-thread-view"), id, id, id, domID("task-thread-form"), domID("task-message-input"), domID("task-thread-form-primary-action"), domID("task-thread-messages"))
						if resume {
							fmt.Fprintf(w, `<div id="streaming-message-%s" data-streaming-resume="true" data-exec-id="%s" data-messages-container="%s" data-pause-polling-target="%s" data-raw-content=""></div>`, id, id, domID("task-thread-messages"), domID("task-thread-view"))
						} else if err := components.ChatBubbleStreaming("Assistant", id, domID("task-thread-messages"), domID("task-thread-view"), true).Render(r.Context(), w); err != nil {
							t.Error(err)
						}
						fmt.Fprint(w, `</div></section>`)
					}
					if resume {
						if err := components.ChatStreamingResumeInitScript().Render(r.Context(), w); err != nil {
							t.Error(err)
						}
						fmt.Fprint(w, `<script>_initThreadStreaming();</script>`)
					}
					fmt.Fprint(w, `</body>`)
				}))
				defer server.Close()
				runComposerFocusCDP(t, chrome, server.URL, fmt.Sprintf("task-stream-ownership-%v", resume), func(b *composerFocusCDP) {
					b.waitFor("both subscriptions use owner projects", `String(window.streams?.left?.project==='owner-left' && window.streams?.right?.project==='owner-right')`, "true")
					b.evaluate(`streams.right.stream.dispatchEvent(new MessageEvent('done',{data:'cancelled'}));'right done'`)
					b.waitFor("right completion targets right composer", `String(actions.length===1 && actions[0].task==='right' && actions[0].url.includes('/right/') && revisions[0].task==='right')`, "true")
					b.waitFor("left stays active without right terminal status", `String(document.querySelector('[data-task-id=left]').dataset.taskActive==='true' && !document.querySelector('[data-task-id=left] [id^="task-thread-terminal-status"]') && !!document.querySelector('[data-task-id=right] [id^="task-thread-terminal-status"]') && !streams.left.stream.closed)`, "true")
					b.evaluate(`streams.left.stream.dispatchEvent(new MessageEvent('done',{data:'cancelled'}));'left done'`)
					b.waitFor("left completion targets left composer", `String(actions.length===2 && actions[1].task==='left' && revisions[1].task==='left')`, "true")
				})
			})
		}
	}

}

// Hold the legacy page-wide queue while both real stream callbacks finish.
// Neither composer refresh may wait on, or replace a request from, that queue.
func TestBrowserFunctional_TaskStreamCompletionQueues(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprintf("resume-%v", resume), func(t *testing.T) {
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if r.URL.Path == "/block" {
					select {
					case <-release:
					case <-r.Context().Done():
					}
					w.WriteHeader(204)
					return
				}
				for _, id := range []string{"left", "right"} {
					if r.URL.Path == "/tasks/"+id+"/thread/composer-action" {
						if r.Header.Get("X-Task-Pane") != "1" {
							http.Error(w, "missing pane context", 400)
							return
						}
						fmt.Fprintf(w, `<button id="%s" data-completed="%s">Send</button>`, components.TaskPaneDOMID(components.WithTaskPane(r.Context()), id, "task-thread-form-primary-action"), id)
						return
					}
				}
				if r.URL.Path != "/" {
					w.WriteHeader(204)
					return
				}
				fmt.Fprint(w, `<!doctype html><body><script src="/static/vendor/htmx.min.js"></script><script>
 window.streams={};window.requestErrors=[];
 document.addEventListener('htmx:responseError',()=>requestErrors.push('response'));
 window.openVibelyThreadController={attach(id,project,text,container){const stream=new EventTarget();stream.close=()=>{};streams[id]=stream;return stream;}};
 window.resolveScrollTracker=()=>({shouldAutoScroll:()=>false});
 window.syncTaskThreadTranscriptRevision=()=>Promise.resolve();
 </script><div id="block-target"></div>`)
				ctx := components.WithTaskPane(r.Context())
				if err := components.TaskThreadLiveEventsScript("left").Render(ctx, w); err != nil {
					t.Error(err)
				}
				if err := components.TaskPaneDOMScript().Render(ctx, w); err != nil {
					t.Error(err)
				}
				for _, id := range []string{"left", "right"} {
					dom := func(role string) string { return components.TaskPaneDOMID(ctx, id, role) }
					fmt.Fprintf(w, `<section data-task-thread-view id="%s" data-thread-id-suffix="%s" data-task-id="%s" data-thread-project-id="project-%s" hx-headers='{"X-Task-Pane":"1"}'><form id="%s"><textarea id="%s"></textarea><button id="%s">Stop</button></form><div id="%s">`, dom("task-thread-view"), strings.TrimPrefix(dom("task-thread-view"), "task-thread-view"), id, id, dom("task-thread-form"), dom("task-message-input"), dom("task-thread-form-primary-action"), dom("task-thread-messages"))
					if resume {
						fmt.Fprintf(w, `<div id="streaming-message-%s" data-streaming-resume="true" data-exec-id="%s" data-messages-container="%s" data-pause-polling-target="%s" data-raw-content=""></div>`, id, id, dom("task-thread-messages"), dom("task-thread-view"))
					} else if err := components.ChatBubbleStreaming("Assistant", id, dom("task-thread-messages"), dom("task-thread-view"), true).Render(ctx, w); err != nil {
						t.Error(err)
					}
					fmt.Fprint(w, `</div></section>`)
				}
				if resume {
					if err := components.ChatStreamingResumeInitScript().Render(ctx, w); err != nil {
						t.Error(err)
					}
					fmt.Fprint(w, `<script>_initThreadStreaming();</script>`)
				}
				fmt.Fprint(w, `</body>`)
			}))
			defer server.Close()
			defer unblock()
			runComposerFocusCDP(t, chrome, server.URL, "stream-completion-queues", func(b *composerFocusCDP) {
				b.waitFor("both streams ready", `String(!!window.streams?.left && !!window.streams?.right && !!window.htmx?.ajax)`, "true")
				b.evaluate(`window.blockFinished=false;htmx.ajax('GET','/block',{target:'#block-target'}).then(()=>blockFinished=true);streams.left.dispatchEvent(new MessageEvent('done',{data:'completed'}));streams.right.dispatchEvent(new MessageEvent('done',{data:'completed'}));'done'`)
				b.waitFor("both buttons refresh without the page queue", `String(document.querySelector('[data-task-id=left] [data-completed=left]')?.textContent==='Send' && document.querySelector('[data-task-id=right] [data-completed=right]')?.textContent==='Send' && !blockFinished && requestErrors.length===0)`, "true")
				unblock()
				b.waitFor("blocked request releases", `String(blockFinished)`, "true")
			})
		})
	}
}
