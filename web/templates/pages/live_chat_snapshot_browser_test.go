package pages

import (
	"bytes"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_ChatSocketRecovery(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, path := range []string{"/chat", "/plugin-pages/example", "/tasks/page-task"} {
		page, thread := path == "/plugin-pages/example", path != "/chat"
		t.Run(path[1:], func(t *testing.T) {
			project := models.Project{ID: "chat-project", Name: "Chat test"}
			task := &models.Task{ID: "page-task", ProjectID: project.ID, Category: models.CategoryPageChat, Status: models.StatusCompleted}
			if thread && !page {
				task.Category = models.CategoryActive
			}
			runs := []models.Execution{{ID: "recovered", TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "Recovered question", Output: "Recovered reply", StartedAt: time.Now()}}
			events := make(chan string, 4)
			var threads, questions, queues, actions atomic.Int32
			var mounted, started, waiting atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				ctx := r.Context()
				if page {
					ctx = components.WithThreadSurface(ctx, components.ThreadSurface{BaseURL: "/api/plugin-pages/example/chat/thread", InstanceID: "example", ProjectID: project.ID, SendURL: "/api/plugin-pages/example/chat", StopURL: "/api/plugin-pages/example/chat/stop"})
				}
				switch r.URL.Path {
				case "/events/ws":
					serveBrowserLiveSnapshots(w, r, events, false, false, func(cmd map[string]any) any {
						if cmd["project_id"] != project.ID || (page && (cmd["instance_id"] != "example" || cmd["task_id"] != task.ID)) || (!thread && cmd["chat"] != true) || (thread && !page && (cmd["task_id"] != task.ID || cmd["instance_id"] != nil)) {
							t.Errorf("wrong chat scope %v", cmd)
						}
						var fragment templ.Component
						current := *task
						history := runs
						turn := ""
						if started.Load() {
							turn = "new-turn"
							current.Status = models.StatusRunning
							history = append(history, models.Execution{ID: turn, TaskID: task.ID, Status: models.ExecRunning, PromptSent: "Live followup", IsFollowup: true, StartedAt: runs[0].StartedAt.Add(time.Second)})
						}
						state := map[string]any{"revision": "current", "pairs": []string{components.ChatExecutionRevision(runs[0])}}
						if turn != "" {
							state["pairs"] = []string{components.ChatExecutionRevision(history[0]), components.ChatExecutionRevision(history[1])}
							state["status"] = current.Status
							state["category"] = current.Category
						}
						switch cmd["mode"] {
						case "execution":
							if !thread || turn == "" || cmd["exec_id"] != turn {
								t.Errorf("invalid start %v", cmd)
								return nil
							}
							fragment = components.TaskExecutionStart(&current, history, 1, false, nil)
						case "revision":
							if cmd["exec_id"] == "recovered" {
								hash := fnv.New64a()
								hash.Write([]byte(runs[0].Output))
								state["outputHash"] = fmt.Sprintf("%x", hash.Sum64())
								state["expectedStatus"] = runs[0].Status
							}
							return map[string]any{"state": state}
						case "thread":
							threads.Add(1)
							if thread {
								fragment = components.TaskThreadSocketView(&current, history, nil, nil, nil, false, 50, nil)
							} else {
								fragment = ChatTranscript(history, nil, project.ID, nil, nil, false, 5)
							}
						case "queue":
							var inputs []models.ThreadInput
							if queues.Add(1) > 1 {
								inputs = []models.ThreadInput{{ID: "queue-edit", InputMode: models.ThreadInputModeQueued, Content: "Queued on another device", ProjectID: project.ID}}
							}
							fragment = components.ChatComposerQueuedInputRows(inputs, components.ChatQueuedSteerEndpoint)
						case "questions":
							questions.Add(1)
							if waiting.Load() && (!thread || cmd["exec_id"] == "new-turn") {
								return map[string]any{"html": `<section id="chat-input-request-pending" data-chat-input-request-id="pending" data-chat-input-exec-id="new-turn">Continue?</section>`}
							}
							return map[string]any{"html": ""}
						case "composer":
							actions.Add(1)
							id := "chat-form-primary-action"
							if thread {
								id = "task-thread-form-primary-action"
							}
							fragment = components.ChatComposerActionButtonOOB(id, "/chat/stop", turn != "", turn)
						default:
							t.Errorf("unexpected command %v", cmd)
							return nil
						}
						var buf bytes.Buffer
						if err := fragment.Render(ctx, &buf); err != nil {
							t.Error(err)
						}
						return map[string]any{"html": buf.String(), "state": state}
					}, func(s string) bool {
						switch s {
						case "disconnect-question":
							waiting.Store(true)
						case "disconnect-answer":
							waiting.Store(false)
						default:
							return s == "disconnect"
						}
						return true
					})
				case "/events/running-executions":
					fmt.Fprint(w, "[]")
				default:
					if r.URL.Path == path && !mounted.Swap(true) {
						var view templ.Component = Chat([]models.Project{project}, project.ID, nil, nil, nil, nil, nil, false, false, 5)
						if thread && !page {
							content := components.TaskThreadView(task, nil, nil, nil, nil, nil, false, 30)
							view = TaskDetailPage([]models.Project{project}, task, nil, nil, nil, nil, nil, nil, "chat", nil, content)
						} else if page {
							view = PluginPage([]models.Project{project}, project.ID, PluginPageView{Title: "Page", OwningProjectID: project.ID, InstanceID: "example", ChatTask: task, AssetURL: "about:blank"})
						}
						w.Header().Set("Content-Type", "text/html; charset=utf-8")
						if err := view.Render(ctx, w); err != nil {
							t.Error(err)
						}
						return
					}
					if strings.HasPrefix(r.URL.Path, "/chat") || strings.Contains(r.URL.Path, "/chat/thread") || strings.Contains(r.URL.Path, "/tasks/page-task/thread") {
						t.Errorf("unexpected HTTP request %s", r.URL)
					}
					w.WriteHeader(204)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+path+"?project_id="+project.ID, "chat-socket", func(b *composerFocusCDP) {
				b.waitFor("chat ready", `String(!!window.openVibelyLive?.chatSnapshots && !!document.querySelector('#message-input,#task-message-input'))`, "true")
				b.evaluate(`window.savedDraft=document.querySelector('#message-input,#task-message-input');savedDraft.value='retain me';savedDraft.dispatchEvent(new Event('input',{bubbles:true}));'ready'`)
				events <- "disconnect"
				b.waitFor("recovered reply", `String(!!document.querySelector('[data-exec-id="recovered"] [data-raw-content="Recovered reply"]'))`, "true")
				if !thread {
					b.evaluate(`window.syncChatTranscriptRevision().then(ok=>window.verified=ok);'ready'`)
					b.waitFor("revision verified", `String(window.verified)`, "true")
				}
				b.waitFor("preserved composer", `String(savedDraft.isConnected && savedDraft.value==='retain me' && !!document.querySelector('#chat-form-primary-action,#task-thread-form-primary-action'))`, "true")
				if threads.Load() != 1 || queues.Load() == 0 || (!thread && (questions.Load() == 0 || actions.Load() != 1)) {
					t.Errorf("thread %d queue %d questions %d composer %d", threads.Load(), queues.Load(), questions.Load(), actions.Load())
				}
				if !thread {
					// A local stream can be incomplete even when its last stored revision matches.
					b.evaluate(`document.querySelector('[data-exec-id="recovered"] [data-raw-content]').dataset.rawContent='Partial'; window.syncChatTranscriptRevision('recovered'); 'ready'`)
					b.waitFor("corrected incomplete output", `String(!!document.querySelector('[data-exec-id="recovered"] [data-raw-content="Recovered reply"]'))`, "true")
					events <- `{"type":"chat_new_message","queued":true,"project_id":"chat-project","exec_id":"queue-edit"}`
					b.waitFor("live queue", `String(document.querySelector('#pending-thread-inputs')?.textContent.includes('Queued on another device'))`, "true")
				}

				started.Store(true)
				if thread {
					events <- `{"type":"task_thread_execution_started","project_id":"chat-project","task_id":"page-task","exec_id":"new-turn"}`
				} else {
					events <- `{"type":"chat_new_message","project_id":"chat-project","exec_id":"new-turn","has_attachments":true}`
				}
				b.waitFor("active message and Stop", `String(document.querySelectorAll('#chat-execution-new-turn').length===1 && !!document.querySelector('[data-active-turn-id="new-turn"][data-composer-running="true"]') && savedDraft.isConnected && savedDraft.value==='retain me')`, "true")
				if thread && threads.Load() != 1 {
					t.Error("thread start reloaded transcript")
				}

				// The active turn stays mounted during both outages. No question event is replayed.
				events <- "disconnect-question"
				b.waitFor("missed question restored", `String(!!document.getElementById('chat-input-request-pending'))`, "true")
				events <- "disconnect-answer"
				b.waitFor("question answered elsewhere removed", `String(!document.getElementById('chat-input-request-pending') && savedDraft.isConnected && savedDraft.value==='retain me')`, "true")

			})
		})
	}
}
