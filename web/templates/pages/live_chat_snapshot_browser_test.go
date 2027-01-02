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

func writeSteeringAccess(t *testing.T, w http.ResponseWriter, r *http.Request, projectID, turn string) {
	t.Helper()
	if r.Method != http.MethodGet || r.URL.Query().Get("project_id") != projectID {
		t.Errorf("unexpected steering access request %s %s", r.Method, r.URL)
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"allowed":%t,"execution_id":%q}`, turn != "", turn)
}

func TestBrowserFunctional_ChatSocketRecovery(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, tc := range []struct{ path, scenario string }{
		{"/chat", ""}, {"/plugin-pages/example", ""}, {"/tasks/page-task", ""},
		{"/chat", "send-first"}, {"/chat", "stop-first"}, {"/chat", "quick-finish"},
		{"/chat", "scroll"}, {"/chat", "plain"}, {"/chat", "attachment"}, {"/plugin-pages/example", "plain"}, {"/tasks/page-task", "plain"},
	} {
		path := tc.path
		name := path[1:]
		consecutive := tc.scenario == "send-first" || tc.scenario == "stop-first" || tc.scenario == "quick-finish"
		if consecutive {
			name += "-" + tc.scenario
		} else if tc.scenario != "" {
			name += "-history-" + tc.scenario
		}
		scroll := tc.scenario == "scroll"
		page, thread := path == "/plugin-pages/example", path != "/chat"
		t.Run(name, func(t *testing.T) {
			project := models.Project{ID: "chat-project", Name: "Chat test"}
			task := &models.Task{ID: "page-task", ProjectID: project.ID, Category: models.CategoryPageChat, Status: models.StatusCompleted}
			if thread && !page {
				task.Category = models.CategoryActive
			}
			runs := []models.Execution{{ID: "recovered", TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "Recovered question", Output: "Recovered reply", StartedAt: time.Now()}}
			if scroll {
				for i := 1; i < 5; i++ {
					runs = append(runs, models.Execution{ID: fmt.Sprintf("latest%d", i), TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "Later prompt", Output: "Later reply", StartedAt: runs[0].StartedAt.Add(time.Duration(i) * time.Second)})
				}
			}
			events := make(chan string, 4)
			var threads, questions, queues, actions, starts, revisions atomic.Int32
			var mounted, started, waiting, missed, plain, finished atomic.Bool
			accessPath := "/chat/steering-access"
			if page {
				accessPath = "/api/plugin-pages/example/chat/thread/steering-access"
			} else if thread {
				accessPath = path + "/thread/steering-access"
			}
			activeTurn := func() string {
				if !started.Load() {
					return ""
				}
				if plain.Load() {
					return "plain-turn"
				}
				return "new-turn"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				ctx := r.Context()
				if page {
					ctx = components.WithThreadSurface(ctx, components.ThreadSurface{BaseURL: "/api/plugin-pages/example/chat/thread", InstanceID: "example", ProjectID: project.ID, SendURL: "/api/plugin-pages/example/chat", StopURL: "/api/plugin-pages/example/chat/stop"})
				}
				switch r.URL.Path {
				case accessPath:
					writeSteeringAccess(t, w, r, project.ID, activeTurn())
				case "/events/ws":
					serveBrowserLiveSnapshots(w, r, events, false, false, func(cmd map[string]any) any {
						if cmd["project_id"] != project.ID || (page && (cmd["instance_id"] != "example" || cmd["task_id"] != task.ID)) || (!thread && cmd["chat"] != true) || (thread && !page && (cmd["task_id"] != task.ID || cmd["instance_id"] != nil)) {
							t.Errorf("wrong chat scope %v", cmd)
						}
						var fragment templ.Component
						current := *task
						history := runs
						if consecutive && plain.Load() {
							history = append(history, models.Execution{ID: "new-turn", TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "Live followup", Output: "Done", IsFollowup: true, StartedAt: runs[0].StartedAt.Add(time.Second)})
							if finished.Load() {
								history = append(history, models.Execution{ID: "plain-turn", TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "Live followup", Output: "Done", IsFollowup: true, StartedAt: runs[0].StartedAt.Add(2 * time.Second)})
							}
						}
						if missed.Load() {
							history = append(history, models.Execution{ID: "missed-turn", TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "Missed message", Output: "Missed reply", StartedAt: runs[0].StartedAt.Add(time.Second)})
						}
						turn := activeTurn()
						if turn != "" {
							current.Status = models.StatusRunning
							history = append(history, models.Execution{ID: turn, TaskID: task.ID, Status: models.ExecRunning, PromptSent: "Live followup", IsFollowup: true, StartedAt: runs[0].StartedAt.Add(time.Duration(len(history)) * time.Second)})
						}
						pairs := make([]string, len(history))
						state := map[string]any{"revision": components.ChatTranscriptRevision(history, nil, project.ID), "earlier": scroll, "pairs": pairs, "status": current.Status, "category": current.Category}
						for i, exec := range history {
							pairs[i] = components.ChatExecutionRevision(exec)
							if cmd["exec_id"] == exec.ID {
								hash := fnv.New64a()
								hash.Write([]byte(exec.Output))
								state["outputHash"] = fmt.Sprintf("%x", hash.Sum64())
								state["expectedStatus"] = exec.Status
							}
						}
						switch cmd["mode"] {
						case "execution":
							starts.Add(1)
							if turn == "" || cmd["exec_id"] != turn {
								t.Errorf("invalid start %v", cmd)
								return nil
							}
							if thread {
								fragment = components.TaskExecutionStart(&current, history, 1, false, nil)
							} else {
								fragment = ChatSocketAction(history, project.ID)
							}
						case "revision":
							revisions.Add(1)
							return map[string]any{"state": state}
						case "thread":
							threads.Add(1)
							if thread {
								fragment = components.TaskThreadSocketView(&current, history, nil, nil, nil, false, 50, nil)
							} else {
								fragment = ChatSocketTranscript(history, nil, project.ID, nil, nil, scroll, 5)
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
							if thread && !page {
								fragment = workspacePanelSnapshot(cmd["mode"], &current)
							}
							if fragment == nil {
								t.Errorf("unexpected command %v", cmd)
								return nil
							}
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
				default:
					if scroll && r.URL.Path == path && r.URL.Query().Get("before") == "recovered" {
						earlier := []models.Execution{{ID: "past", TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "Past prompt", Output: strings.Repeat("Old reply words ", 1200), StartedAt: runs[0].StartedAt.Add(-time.Hour)}}
						if err := ChatEarlierMessages(earlier, nil, project.ID, false, 5).Render(ctx, w); err != nil {
							t.Error(err)
						}
						return
					}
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
				// Live snapshots can arrive before deferred prompt-history scripts load.
				b.waitFor("chat ready", `String(document.readyState==='complete' && !!window.openVibelyLive?.chatSnapshots && !!document.querySelector('#message-input,#task-message-input'))`, "true")
				b.evaluate(`window.savedDraft=document.querySelector('#message-input,#task-message-input');savedDraft.value='retain me';savedDraft.dispatchEvent(new Event('input',{bubbles:true}));'ready'`)
				events <- "disconnect"
				b.waitFor("recovered reply", `String(!!document.querySelector('[data-exec-id="recovered"] [data-raw-content="Recovered reply"]'))`, "true")
				if !thread {
					if revisions.Load() != 0 || actions.Load() != 0 {
						t.Errorf("reconnect requested %d extra revisions and %d separate buttons", revisions.Load(), actions.Load())
					}
					b.evaluate(`window.syncChatTranscriptRevision().then(ok=>window.verified=ok);'ready'`)
					b.waitFor("revision verified", `String(window.verified)`, "true")
				}
				b.waitFor("preserved composer", `String(savedDraft.isConnected && savedDraft.value==='retain me' && !!document.querySelector('#chat-form-primary-action,#task-thread-form-primary-action'))`, "true")
				if threads.Load() != 1 || queues.Load() == 0 || (!thread && questions.Load() == 0) {
					t.Errorf("thread %d queue %d questions %d composer %d", threads.Load(), queues.Load(), questions.Load(), actions.Load())
				}
				if scroll {
					// Ordinary scrollback loads older rows without entering prompt navigation.
					b.evaluate(`window.viewport=document.getElementById('chat-messages'); htmx.trigger(document.getElementById('chat-messages-earlier-loader'),'ov:load-earlier'); 'ready'`)
					b.waitFor("older reply loaded", `String(!!document.getElementById('chat-execution-past') && viewport.dataset.earlierAnchorRestoring !== 'true' && viewport.scrollTop > 1000)`, "true")
					b.evaluate(`window.loadedPosition=viewport.scrollTop; 'ready'`)
					b.wheel("#chat-messages", -600)
					b.waitFor("reading older reply", `String(viewport.scrollTop > 0 && viewport.scrollTop < loadedPosition)`, "true")
					b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>{
                        window.oldReply=document.getElementById('chat-execution-past');
                        window.readingPosition=viewport.scrollTop;
                        window.oldButton=document.getElementById('chat-form-primary-action');
                        resolve('ready');
                    })))`)
					events <- "disconnect"
					b.waitFor("bundled action applied", `String(!oldButton.isConnected && !!document.querySelector('#chat-form-primary-action[data-composer-running="false"]'))`, "true")
					b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('ready'))))`)
					if got := b.evaluate(`String(viewport.contains(oldReply) && viewport.scrollTop===readingPosition && savedDraft.isConnected && savedDraft.value==='retain me')`); got != "true" {
						t.Errorf("unchanged reconnect lost scrollback or draft: %s", b.evaluate(`JSON.stringify([oldReply.isConnected,readingPosition,viewport.scrollTop,savedDraft.value])`))
					}
					if threads.Load() != 2 || actions.Load() != 0 || revisions.Load() != 1 {
						t.Errorf("unexpected recovery requests: threads=%d actions=%d revisions=%d", threads.Load(), actions.Load(), revisions.Load())
					}
					return
				}
				if page && tc.scenario != "" {
					b.evaluate(`document.querySelector('[data-page-chat-toggle]').click();'ok'`)
					b.waitFor("visible side chat", `String(document.querySelector('#task-thread-messages').clientHeight>0)`, "true")
				}
				if tc.scenario != "" && !consecutive {
					// Hold the real bundled response until prompt navigation has replaced the visible rows.
					b.evaluate(`window.viewport=document.querySelector('#chat-messages,#task-thread-messages');
                        const live=window.openVibelyLive, snapshot=live.taskSnapshot, navigate=live.promptNavigation;
                        live.promptNavigation=(scope,mode,...rest)=>mode==='window' ? Promise.resolve({
                            items:[{id:'past'}],has_newer:true,
                            html:'<div id="past" data-execution-pair="true" data-exec-id="past" style="height:2400px">Past</div>'
                        }) : navigate(scope,mode,...rest);
                        live.taskSnapshot=async (...args)=>{
                            const data=await snapshot(...args);
                            if(args[1]==='execution'||args[1]==='thread') await new Promise(resolve=>window.releaseStart=resolve);
                            return data;
                        }; 'ready'`)
					beforeActions, beforeRevisions, beforeThreads := actions.Load(), revisions.Load(), threads.Load()
					started.Store(true)
					switch {
					case thread:
						events <- `{"type":"task_thread_execution_started","project_id":"chat-project","task_id":"page-task","exec_id":"new-turn"}`
					case tc.scenario == "attachment":
						events <- `{"type":"chat_new_message","project_id":"chat-project","exec_id":"new-turn","has_attachments":true}`
					default:
						events <- `{"type":"chat_new_message","project_id":"chat-project","exec_id":"new-turn","message":"Live followup"}`
					}
					b.waitFor("held start", `String(!!window.releaseStart)`, "true")
					b.evaluateAwait(`window.createPromptHistory(viewport,()=>{}).open('past').then(()=>new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>{viewport.scrollTop=80;resolve('done')}))))`)
					b.waitFor("opened history", `String(!!document.querySelector('[data-prompt-history] #past') && viewport.scrollTop===80)`, "true")
					b.evaluate(`window.releaseStart();'ok'`)
					b.waitForTimeout("bundled Stop in history", `String(!!document.querySelector('[data-active-turn-id="new-turn"][data-composer-running="true"]'))`, "true", 3*time.Second)
					b.waitFor("history preserved", `String(viewport.isConnected && getComputedStyle(viewport).visibility==='visible' && viewport.scrollTop===80 && viewport.querySelector('#past') && !viewport.querySelector('#chat-execution-new-turn') && savedDraft.isConnected && savedDraft.value==='retain me')`, "true")
					if starts.Load()+threads.Load()-beforeThreads != 1 || actions.Load() != beforeActions || revisions.Load() != beforeRevisions {
						t.Errorf("starts %d transcripts %d extra actions %d extra revisions %d", starts.Load(), threads.Load()-beforeThreads, actions.Load()-beforeActions, revisions.Load()-beforeRevisions)
					}
					return
				}
				if !thread && !consecutive {
					// A remote turn is never mounted while the reader is in prompt history.
					b.evaluate(`window.historyView=document.getElementById('chat-messages'); historyView.dataset.promptHistory='';
						window.historyPair=document.getElementById('chat-execution-recovered');
						historyView.style.height='150px'; historyPair.style.minHeight='900px'; 'ready'`)
					b.waitFor("reconnected transcript settled", `String(!historyView.hasAttribute('data-transcript-hydrating'))`, "true")
					b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>{historyView.scrollTop=80;resolve('ready')})))`)
					beforeHistory := actions.Load()
					started.Store(true)
					events <- `{"type":"chat_new_message","project_id":"chat-project","exec_id":"new-turn","message":"Live followup"}`
					b.waitFor("history shows Stop", `String(!!document.querySelector('#chat-form-primary-action[data-active-turn-id="new-turn"]'))`, "true")
					started.Store(false)
					events <- `{"type":"chat_response_done","project_id":"chat-project","exec_id":"new-turn","status":"completed"}`
					b.waitFor("history returns to Send", `String(!!document.querySelector('#chat-form-primary-action[data-composer-running="false"]'))`, "true")
					if actions.Load() != beforeHistory+2 || threads.Load() != 1 || starts.Load() != 0 {
						t.Fatalf("history requested %d buttons, %d transcripts, %d starts", actions.Load()-beforeHistory, threads.Load()-1, starts.Load())
					}
					b.waitFor("history and draft preserved", `String(historyView.isConnected && historyView.contains(historyPair) && historyView.scrollTop===80 && !document.getElementById('chat-execution-new-turn') && savedDraft.isConnected && savedDraft.value==='retain me')`, "true")
					b.evaluate(`delete historyView.dataset.promptHistory; historyView.style.height=''; historyPair.style.minHeight=''; 'ready'`)

					// A local stream can be incomplete even when its last stored revision matches.
					b.evaluate(`document.querySelector('[data-exec-id="recovered"] [data-raw-content]').dataset.rawContent='Partial'; window.syncChatTranscriptRevision('recovered'); 'ready'`)
					b.waitFor("corrected incomplete output", `String(!!document.querySelector('[data-exec-id="recovered"] [data-raw-content="Recovered reply"]'))`, "true")
					events <- `{"type":"chat_new_message","queued":true,"project_id":"chat-project","exec_id":"queue-edit"}`
					b.waitFor("live queue", `String(document.querySelector('#pending-thread-inputs')?.textContent.includes('Queued on another device'))`, "true")
				}

				beforeThreads, beforeActions := threads.Load(), actions.Load()
				started.Store(true)
				if thread {
					events <- `{"type":"task_thread_execution_started","project_id":"chat-project","task_id":"page-task","exec_id":"new-turn"}`
				} else {
					events <- `{"type":"chat_new_message","project_id":"chat-project","exec_id":"new-turn","has_attachments":true}`
				}
				b.waitFor("active message and Stop", `String(document.querySelectorAll('#chat-execution-new-turn').length===1 && !!document.querySelector('[data-active-turn-id="new-turn"][data-composer-running="true"]') && savedDraft.isConnected && savedDraft.value==='retain me')`, "true")
				if !thread && (threads.Load() != beforeThreads+1 || actions.Load() != beforeActions) {
					t.Fatalf("attachment start requested %d transcripts and %d separate buttons", threads.Load()-beforeThreads, actions.Load()-beforeActions)
				}
				if thread && threads.Load() != 1 {
					t.Error("thread start reloaded transcript")
				}

				if consecutive {
					// Hold the previous Send and the next bundled Stop independently.
					b.evaluate(`(() => {
                        const live = window.openVibelyLive, snapshot = live.taskSnapshot;
                        live.taskSnapshot = async (...args) => {
                            const result = await snapshot(...args);
                            if (args[1] === 'composer' && !window.releaseSend) await new Promise(resolve => window.releaseSend = resolve);
                            if (args[1] === 'execution') await new Promise(resolve => window.releaseStop = resolve);
                            return result;
                        };
                    })(); 'ready'`)
					started.Store(false)
					plain.Store(true)
					events <- `{"type":"chat_response_done","project_id":"chat-project","exec_id":"new-turn","status":"completed","completed_output":"Done"}`
					b.waitFor("first Send held", `String(!!window.releaseSend)`, "true")
					started.Store(true)
					events <- `{"type":"chat_new_message","project_id":"chat-project","exec_id":"plain-turn","message":"Live followup"}`
					b.waitFor("next Stop held", `String(!!window.releaseStop)`, "true")
					switch tc.scenario {
					case "send-first":
						b.evaluate(`releaseSend(); 'ready'`)
						b.evaluate(`releaseStop(); 'ready'`)
					case "stop-first":
						b.evaluate(`releaseStop(); 'ready'`)
						b.evaluate(`releaseSend(); 'ready'`)
					case "quick-finish":
						finished.Store(true)
						started.Store(false)
						events <- `{"type":"chat_response_done","project_id":"chat-project","exec_id":"plain-turn","status":"completed","completed_output":"Done"}`
						b.waitFor("second completion", `String(!!document.querySelector('#chat-form-primary-action[data-composer-running="false"]'))`, "true")
						b.evaluate(`releaseSend(); releaseStop(); 'ready'`)
					}
					b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('ready'))))`)
					want, completions := "plain-turn", int32(1)
					if tc.scenario == "quick-finish" {
						want, completions = "", 2
					}
					if starts.Load() != 1 || actions.Load()-beforeActions != completions {
						t.Errorf("got %d bundled starts and %d separate buttons, want 1 and %d", starts.Load(), actions.Load()-beforeActions, completions)
					}
					if got := b.evaluate(`document.getElementById('chat-form-primary-action').dataset.activeTurnId`); got != want {
						t.Errorf("active turn = %q, want %q", got, want)
					}
					if got := b.evaluate(`String(savedDraft.isConnected && savedDraft.value==='retain me' && document.querySelectorAll('#chat-execution-plain-turn').length===1)`); got != "true" {
						t.Error("lost draft or new message")
					}
					return
				}

				// The active turn stays mounted during both outages. No question event is replayed.
				events <- "disconnect-question"
				b.waitFor("missed question restored", `String(!!document.getElementById('chat-input-request-pending'))`, "true")
				events <- "disconnect-answer"
				b.waitFor("question answered elsewhere removed", `String(!document.getElementById('chat-input-request-pending') && savedDraft.isConnected && savedDraft.value==='retain me')`, "true")

				if !thread {
					// The completion event is the first notification for a turn started elsewhere.
					beforeThreads, beforeActions = threads.Load(), actions.Load()
					started.Store(false)
					missed.Store(true)
					events <- `{"type":"chat_response_done","project_id":"chat-project","exec_id":"missed-turn","status":"completed"}`
					b.waitFor("missed completion restores Send", `String(!!document.querySelector('#chat-execution-missed-turn') && !!document.querySelector('#chat-form-primary-action[data-composer-running="false"]') && savedDraft.isConnected && savedDraft.value==='retain me')`, "true")
					if threads.Load() != beforeThreads+1 || actions.Load() != beforeActions {
						t.Fatalf("missed completion requested %d transcripts and %d separate buttons", threads.Load()-beforeThreads, actions.Load()-beforeActions)
					}
					// An idle reconnect snapshot must not replace the button captured by a
					// newer start. Deliver the stale response first, then the bundled Stop.
					b.evaluate(`(() => {
                        const live = window.openVibelyLive, snapshot = live.taskSnapshot;
                        live.taskSnapshot = async (...args) => {
                            const result = await snapshot(...args);
                            if (args[1] === 'thread') await new Promise(resolve => window.releaseIdle = resolve);
                            if (args[1] === 'execution') await new Promise(resolve => window.releaseRunning = resolve);
                            return result;
                        };
                    })(); 'ready'`)
					b.waitFor("completion superseded deferred reconnect", `String(!window._chatReconnectCatchupTimer)`, "true")
					beforeRevisions := revisions.Load()
					beforeThreads = threads.Load()
					events <- "disconnect"
					b.waitFor("idle recovery held", `String(!!window.releaseIdle)`, "true")
					plain.Store(true)
					started.Store(true)
					events <- `{"type":"chat_new_message","project_id":"chat-project","exec_id":"plain-turn","message":"Live followup"}`
					b.waitFor("newer start held", `String(!!window.releaseRunning)`, "true")
					b.evaluate(`window.releaseIdle(); 'ready'`)
					b.evaluate(`window.releaseRunning(); 'ready'`)
					b.waitFor("plain text start includes Stop", `String(document.querySelectorAll('#chat-execution-plain-turn').length===1 && !!document.querySelector('#chat-form-primary-action[data-active-turn-id="plain-turn"][data-composer-running="true"]') && savedDraft.isConnected && savedDraft.value==='retain me')`, "true")
					if starts.Load() != 1 || threads.Load() != beforeThreads+1 || actions.Load() != beforeActions || revisions.Load() != beforeRevisions {
						t.Errorf("reconnect and plain start requested %d execution, %d transcripts, %d separate buttons and %d revisions", starts.Load(), threads.Load()-beforeThreads, actions.Load()-beforeActions, revisions.Load()-beforeRevisions)
					}

				}
			})
		})
	}
}
