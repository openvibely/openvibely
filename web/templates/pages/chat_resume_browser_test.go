package pages

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/stretchr/testify/require"
)

func TestBrowserFunctional_SharedChatResumesSelectedConversation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, mode := range []string{"cold-remote-only", "cold-solo", "cold-local", "cold-shared-local", "cold-remote", "local", "remote", "cached-local", "cached-remote", "sidebar-local", "sidebar-remote", "empty", "offline-draft", "attachment-conflict", "attachment-only", "attachment-reopen-clear", "attachment-picker-clear", "attachment-initial-retry", "attachment-initial-evicted", "attachment-failure", "attachment-failure-evicted", "attachment-clear", "attachment-cancel", "attachment-background", "attachment-background-reopen", "attachment-background-reopen-clear", "attachment-background-cleared", "attachment-background-evicted", "attachment-background-expired", "attachment-background-rejected", "attachment-reload", "independent-tabs", "mentions", "switch", "switch-html", "switch-evicted", "reconnect", "draft", "draft-reload", "draft-back", "existing-reload", "existing-back", "existing-conflict", "reopen", "reopen-evicted", "reopen-cloud", "reopen-empty-cloud", "reopen-cleared", "loading", "error", "disconnect"} {
		t.Run(mode, func(t *testing.T) {
			cold := strings.HasPrefix(mode, "cold-")
			partial := mode == "cold-shared-local" || mode == "cold-remote"
			direct := mode == "cold-local" || mode == "cold-solo"
			sidebar := strings.HasPrefix(mode, "sidebar-")
			cached := sidebar || mode == "cached-local" || mode == "cached-remote"
			movingDraft := mode == "draft-reload" || mode == "draft-back"
			existingDraft := mode == "existing-reload" || mode == "existing-back" || mode == "existing-conflict"
			pickerClear := mode == "attachment-picker-clear"
			initialFailure := strings.HasPrefix(mode, "attachment-initial-")
			background := strings.HasPrefix(mode, "attachment-background")
			rejectUpload := mode == "attachment-background-rejected" || mode == "attachment-failure" || mode == "attachment-failure-evicted" || mode == "attachment-clear" || mode == "attachment-cancel"
			var requests, uploads atomic.Int32
			var restoredFromServer, failCatalog atomic.Bool
			release := make(chan struct{}, 1)
			blockedOptions, releaseOptions := context.WithCancel(t.Context())

			const groupID = "__repo_1234567890abcdef"
			const remoteID = "r-1234567890abcdef-remote-one"
			projects := []models.Project{{ID: "local-one", Name: "Project"}, {ID: remoteID, Name: "Project"}}
			remoteName := "Oldmac"
			if mode == "cold-remote" {
				remoteName = "Production Engineering Mac Studio" // Exceeds the Chat server button's width limit.
			}
			group := layout.SharedProject{ID: groupID, Name: "Project", Members: []layout.SharedMember{{ID: "local-one", Name: "Project", Machine: "Local"}, {ID: remoteID, Name: "Project", Machine: remoteName}}}
			if mode == "cold-remote-only" {
				projects[0].ID = "r-abcdefabcdefabcd-first"
				group.Members[0].ID = projects[0].ID
				group.Members[0].Machine = "Studio"
			}
			if mode == "cold-solo" {
				projects = projects[:1]
				group.Members = group.Members[:1]
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path == "/wails/runtime.js" {
					w.Header().Set("Content-Type", "application/javascript")
					fmt.Fprint(w, `export const Window={};`)
					return
				}
				if r.URL.Path == "/seed" {
					fmt.Fprint(w, `<title>Seed conversation</title>`)
					return
				}
				ctx := layout.WithSharedProjects(layout.WithUIPreferences(layout.WithDesktopMode(context.Background(), true), layout.UIPreferences{PinnedProjectIDs: []string{groupID}}), []layout.SharedProject{group})
				// Match the handler context used when refreshing the composer catalog.
				ctx = templateui.WithProjectNames(ctx, projects)
				if cold {
					ctx = templateui.WithServerDisplay(ctx, func(string) templateui.ServerDisplay { return templateui.ServerDisplay{Name: remoteName} })
				}
				if sidebar {
					ctx = context.WithValue(ctx, layout.TaskPaneTemplateKey{}, TaskPaneTemplate())
					if r.URL.Path == "/tasks/t1" {
						task := &models.Task{ID: "t1", ProjectID: "local-one", Title: "Local task", Status: models.StatusCompleted, Category: models.CategoryCompleted}
						thread := components.TaskThreadView(task, nil, nil, nil, nil, nil, false, 30)
						_ = TaskDetailContent(task, nil, nil, nil, nil, nil, nil, "chat", nil, thread).Render(components.WithTaskPane(ctx), w)
						return
					}
				}
				if r.URL.Path == "/start" {
					ctx = context.WithValue(ctx, layout.TaskPaneTemplateKey{}, TaskPaneTemplate())
					_ = layout.Base("Start", projects, groupID).Render(ctx, w)
					return
				}
				if r.URL.Path == "/ui/project-catalog" {
					_ = layout.ProjectCatalog(projects, groupID).Render(ctx, w)
					return
				}
				if r.URL.Path == "/tasks/new" {
					if r.URL.Query().Get("model_options") != "" || r.URL.Query().Get("agent_options") != "" {
						if r.FormValue("project_id") == remoteID && mode == "switch" {
							select {
							case <-blockedOptions.Done():
							case <-r.Context().Done():
								return
							}
						}
						w.WriteHeader(204)
						return
					}
					if (partial && requests.Load() > 0) || failCatalog.Load() || (mode == "attachment-reload" && uploads.Load() == 1) {
						select {
						case <-release:
							if failCatalog.Load() {
								http.Error(w, "Server list unavailable", http.StatusServiceUnavailable)
								return
							}
						case <-r.Context().Done():
							return
						}
					}
					_ = NewTaskContent(&models.Project{ID: groupID}, nil, nil, projects...).Render(ctx, w)
					return
				}
				if r.URL.Path == "/breadcrumb-selectors/tasks" {
					project := r.FormValue("project_id")
					if project != groupID {
						http.Error(w, "missing shared scope", http.StatusBadRequest)
						return
					}
					items := []models.BreadcrumbSelectorItem{
						{ID: "t1", Name: "Local task", ProjectID: "local-one"},
						{ID: "r-1234567890abcdef-t2", Name: "Remote task", ProjectID: remoteID},
					}
					_ = components.BreadcrumbSelectorResults("Task", "", items, false, false, project).Render(ctx, w)
					return
				}
				agents := []models.LLMConfig{{ID: "test", Name: "Test model", Model: "gpt-5.5", Provider: models.ProviderOpenAI, DiscoveryVisible: true}}
				if r.URL.Path == "/conversation/model-settings" {
					if mode == "cold-solo" && requests.Load() == 1 {
						select {
						case <-release:
						case <-r.Context().Done():
							return
						}
					}
					fmt.Fprint(w, `{"agent_id":"test","reasoning_effort":"medium","service_tier":""}`)
					return
				}
				if r.URL.Path == "/conversation/model-options" {
					_ = components.ComposerModelOptions(agents, "test").Render(ctx, w)
					return
				}
				if r.URL.Path == "/chat/attachments/pending/ready/notes.txt" {
					fmt.Fprint(w, "hello")
					return
				}
				if r.URL.Path == "/chat/attachments" {
					if uploads.Add(1) == 1 && initialFailure {
						http.Error(w, "Initial upload rejected", http.StatusServiceUnavailable)
						return
					}
					if r.URL.Query().Get("project_id") == remoteID {
						if background {
							select {
							case <-release:
							case <-r.Context().Done():
								return
							}
						}
						if rejectUpload && uploads.Load() <= 3 {
							http.Error(w, "Upload rejected", http.StatusServiceUnavailable)
							return
						}
						fmt.Fprint(w, `{"session_id":"cloud-ready","attachments":[{"filename":"notes.txt","size":5}]}`)
						return
					}
					fmt.Fprint(w, `{"session_id":"ready","attachments":[{"filename":"notes.txt","size":5}]}`)
					return
				}
				if r.URL.Path != "/chat" {
					w.WriteHeader(204)
					return
				}
				id := r.URL.Query().Get("project_id")
				if id == groupID && r.Header.Get("HX-History-Restore-Request") == "true" {
					restoredFromServer.Store(true)
				}
				if cold && id == groupID {
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				if id != groupID && requests.Add(1) == 1 && (cold || mode == "loading" || mode == "disconnect" || mode == "error") {
					if mode == "error" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					select {
					case <-release:
					case <-time.After(10 * time.Second):
					}
				}
				hasHistory := cold || (mode == "loading" || mode == "disconnect") || mode == "error" || mode == "local" || mode == "remote" || cached || (id == remoteID && !pickerClear && mode != "reopen-empty-cloud" && mode != "reopen-cleared" && !movingDraft)
				if cached && id != groupID && r.Header.Get("HX-Target") == "main-content" {
					select {
					case <-r.Context().Done():
						return
					case <-time.After(100 * time.Millisecond):
					}
				}
				if id != groupID && hasHistory {
					// A conversation fragment can know only its owner until the catalog returns.
					if partial {
						ctx = layout.WithSharedProjects(ctx, nil)
					}
					history := []models.Execution{{ID: "exec-" + id, Status: models.ExecCompleted, PromptSent: "Hello", Output: "History for " + id}}
					_ = ChatContent(agents, history, id, nil, nil, nil, false, false, 20, "test").Render(ctx, w)
					return
				}
				if r.Header.Get("HX-Request") == "true" {
					_ = SharedChatContent(nil, groupID, projects).Render(ctx, w)
				} else {
					_ = SharedChat(projects, groupID, nil, projects).Render(ctx, w)
				}
			}))
			defer server.Close()
			defer releaseOptions()
			runComposerFocusCDP(t, chrome, server.URL+"/seed", "chat-resume", func(b *composerFocusCDP) {
				selected := "local-one"
				if mode == "cold-remote" || mode == "remote" || mode == "cached-remote" || mode == "sidebar-remote" {
					selected = remoteID
				}
				b.waitFor("seed page ready", `document.title`, "Seed conversation")
				if mode != "sidebar-local" && mode != "cold-remote-only" {
					b.evaluate(fmt.Sprintf(`localStorage.setItem(%q, %q); 'seeded'`, "ov.composer.destination."+groupID, selected))
				}
				if mode == "independent-tabs" {
					b.evaluate(`localStorage.setItem('chat-draft-local-one','unrelated saved text');'seeded'`)
				}
				if cold {
					b.call("Page.navigate", map[string]any{"url": server.URL + "/start"}, nil)
					b.waitFor("loading template ready", `String(!!document.getElementById('ov-chat-loading-header') && document.readyState === 'complete')`, "true")
					b.evaluate(`window.beforeChat = history.length; 'ready'`)
					if direct {
						b.evaluate(`window.openVibelyNavigate('/chat?project_id=local-one');'started'`)
					} else {
						b.click(`a[data-nav-base="/chat"]`)
					}
					b.waitFor("loading frame", `String(!!document.querySelector('[data-chat-opening] ov-editor')?.offsetWidth)`, "true")
					b.evaluate(`const frame=document.querySelector('[data-chat-opening]');window.editorBefore=frame.querySelector('ov-editor');window.formBefore=editorBefore.closest('form');window.triggerBefore=frame.querySelector('[aria-controls="chat-actions-menu"]');window.bounds=el=>[el.offsetWidth,el.getBoundingClientRect().left,el.getBoundingClientRect().top].join(',');window.modelLeft=(form=formBefore)=>form.querySelector('.chat-model-select').getBoundingClientRect().left-form.getBoundingClientRect().left;window.loadingLeft=modelLeft();window.originalBounds=bounds(formBefore)+' '+bounds(triggerBefore);'saved'`)
					require.Equal(t, "true", b.evaluate(`String(!!triggerBefore && !!editorBefore.closest('[inert]') && !frame.querySelector('ov-task-checklist,[data-task-change-activity],[data-breadcrumb-title],[data-composer-changes-action]'))`))
					require.Equal(t, "true", b.evaluate(`String([...formBefore.querySelectorAll('.chat-model-select, [data-composer-server]')].filter(btn=>btn.offsetWidth && btn.hasAttribute('data-picker-skeleton')).every(btn=>{
                        const bar=getComputedStyle(btn,'::after');
                        return bar.backgroundImage.includes('gradient') && Math.abs(parseFloat(bar.width)-btn.clientWidth)<1;
                    }))`))
					require.Equal(t, "true", b.evaluate(`String(!!formBefore.querySelector('.chat-model-select[data-picker-skeleton]'))`))
					if mode == "cold-remote-only" {
						require.Equal(t, "true", b.evaluate(`String(!!formBefore.querySelector('[data-composer-server][data-picker-skeleton]'))`))
					} else if mode != "cold-solo" {
						expected := "Local"
						if selected == remoteID {
							expected = remoteName
						}
						require.Equal(t, expected, b.evaluate(`formBefore.querySelector('[data-composer-server]:not([data-picker-skeleton])')?.innerText.trim() || ''`))
					}
					if !direct {
						release <- struct{}{}
					}
					if mode == "cold-remote-only" {
						b.waitFor("server choice required", `document.querySelector('#shared-chat-form .chat-model-select')?.offsetWidth ? document.querySelector('#shared-chat-form .chat-project-select').innerText.trim() : ''`, "Select a server")
						b.evaluate(`window.loadedLeft=modelLeft(document.querySelector('#shared-chat-form')); 'measured'`)
						require.Equal(t, "true", b.evaluate(`String(Math.abs(loadingLeft-loadedLeft)<1)`), b.evaluate(`JSON.stringify([loadingLeft,loadedLeft])`))
						return
					}
					require.Eventually(t, func() bool { return requests.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
					require.Equal(t, b.evaluate(`originalBounds`), b.evaluate(`bounds(formBefore)+' '+bounds(triggerBefore)`))
					release <- struct{}{}
					b.waitFor("conversation loaded", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, selected)
					b.waitFor("composer bound", `String(!!document.querySelector('#chat-form')?._chatInputInitialized)`, "true")
					require.Equal(t, "true", b.evaluate(`String(formBefore===document.querySelector('#chat-form') && editorBefore===document.getElementById('message-input') && triggerBefore===document.querySelector('[aria-controls="chat-actions-menu"]') && !editorBefore.closest('[inert]'))`))
					require.Equal(t, b.evaluate(`originalBounds`), b.evaluate(`bounds(formBefore)+' '+bounds(triggerBefore)`))
					if partial {
						b.waitFor("model ready before server catalog", `String(formBefore.dataset.destinationCatalogPending==='true' && formBefore.elements.agent_id.value==='test')`, "true")
						position := b.evaluate(`String(!!formBefore.querySelector('.chat-project-select:not([data-picker-skeleton]):disabled') && formBefore.querySelector('.chat-project-select').innerText.trim() !== '' && Math.abs(loadingLeft-modelLeft())<1)`)
						close(release)
						require.Equal(t, "true", position)
					}
					if mode == "cold-solo" {
						b.waitFor("model settings pending", `String(!!formBefore.querySelector('.chat-model-select[data-picker-skeleton]')?._ovModelState?.loading)`, "true")
						release <- struct{}{}
					}
					b.waitFor("ready to send", `String(!!formBefore['htmx-internal-data'] && !formBefore._composerSendBlocked() && !document.querySelector('.htmx-settling') && formBefore.elements.agent_id.value==='test')`, "true")
					require.Equal(t, "true", b.evaluate(`String(!formBefore.querySelector('.chat-project-select[data-picker-skeleton], .chat-project-select:disabled') && Math.abs(loadingLeft-modelLeft())<1)`), b.evaluate(`JSON.stringify([loadingLeft,modelLeft(),formBefore.querySelector('.chat-project-select').innerText])`))
					b.evaluate(`formBefore.addEventListener('htmx:configRequest', e => {
                        e.preventDefault();
                        window.sentChat = e.detail.path + ' ' + e.detail.parameters.message;
                    }, {once:true});
                    editorBefore.value='test handoff';
                    editorBefore.dispatchEvent(new Event('input', {bubbles:true}));
                    formBefore.requestSubmit(); 'submitted'`)
					b.waitFor("message targets selected project", `window.sentChat || ''`, "/chat/send?project_id="+selected+" test handoff")
					require.Equal(t, int32(1), requests.Load())
					require.Equal(t, "1", b.evaluate(`String(history.length - beforeChat)`))
					b.evaluate(`history.back(); 'back'`)
					b.waitFor("Back returns to previous page", `String(location.pathname === "/start" && !document.getElementById("chat-page-root"))`, "true")
					b.evaluate(`history.forward(); 'forward'`)
					b.waitFor("Forward restores selected conversation", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, selected)
					return
				}
				b.call("Page.navigate", map[string]any{"url": server.URL + "/chat?project_id=" + groupID}, nil)
				if (mode == "loading" || mode == "disconnect") || mode == "error" {
					if mode == "error" {
						b.waitFor("retry visible", `String(document.querySelector('#shared-chat-retry')?.hidden === false)`, "true")
					} else {
						require.Eventually(t, func() bool { return requests.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
					}
					b.waitFor("composer visible and inert during resolution", `String(document.querySelector('#shared-chat-composer')?.inert && document.querySelector('#shared-chat-form ov-editor')?.getClientRects().length > 0)`, "true")
					b.evaluate(`window.triggerBefore=document.querySelector('[aria-controls="chat-actions-menu"]');'ready'`)
					if mode == "disconnect" {
						b.evaluate(`document.getElementById('shared-chat-form').dataset.destinationOffline='true';'disconnected'`)
						b.waitFor("offline composer editable", `String(document.querySelector('#shared-chat-composer')?.inert === false)`, "true")
						b.evaluate(`document.querySelector('#shared-chat-form ov-editor').value='keep text after disconnect';'typed'`)
						release <- struct{}{}
						b.evaluate(`setTimeout(function(){window.lateNavigationSettled=true;},300);'released'`)
						b.waitFor("late response settled", `String(window.lateNavigationSettled)`, "true")
						b.waitFor("late navigation discarded", `String(!document.querySelector('#chat-page-root') && document.querySelector('#shared-chat-form ov-editor')?.value === 'keep text after disconnect')`, "true")
						return
					}
					if mode == "error" {
						b.evaluate(`document.getElementById('shared-chat-retry').click();'retry'`)
					} else {
						release <- struct{}{}
					}
					b.waitFor("conversation restored", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, "local-one")
					b.waitFor("same menu button", `String(!!triggerBefore && triggerBefore === document.querySelector('#chat-page-root [aria-controls="chat-actions-menu"]'))`, "true")
					want := int32(1)
					if mode == "error" {
						want++
					}
					require.Equal(t, want, requests.Load())
					return
				}
				if mode == "local" || mode == "remote" || cached {
					b.waitFor("existing conversation restored", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, selected)
					if sidebar {
						b.waitFor("hydrated Chat", `String(!!document.querySelector('#chat-messages:not([data-transcript-hydrating])'))`, "true")
						b.evaluate(`window.oldMessages = document.getElementById('chat-messages');
                            window.oldEditor = document.querySelector('#chat-form ov-editor');
                            window.sameChat = () => oldMessages === document.getElementById('chat-messages') &&
                                oldEditor === document.querySelector('#chat-form ov-editor') && oldMessages.clientHeight > 0;
                            window.taskLink = document.createElement('a');
                            taskLink.dataset.taskListRow = 't1';
                            taskLink.dataset.taskOwnerProject = 'local-one';
                            taskLink.href = '/tasks/t1?project_id=` + groupID + `';
                            document.body.append(taskLink); 'ready'`)
						for visit := 1; visit <= 2; visit++ {
							b.evaluate(`taskLink.click(); 'leave'`)
							b.waitFor("opened task pane", `String(!!document.querySelector('[data-workspace-tab-host] [data-task-workspace-root]'))`, "true")
							require.Equal(t, "true", b.evaluate(`String(oldEditor.isConnected && !oldEditor.getClientRects().length)`))
							// Check the same click turn, before any server response can arrive.
							require.Equal(t, "true", b.evaluate(`document.querySelector('a[data-nav-base="/chat"]').click(); String(sameChat())`))
							b.waitFor("committed Chat URL", `location.pathname + '?' + new URLSearchParams(location.search).get('project_id')`, "/chat?"+selected)
							b.waitFor("settled Chat", `String(!document.querySelector('#main-content.htmx-settling'))`, "true")
							require.Equal(t, "true", b.evaluate(`String(sameChat())`))
							require.Equal(t, int32(1+visit), requests.Load())
						}
						return
					}
					if cached {
						b.evaluate(`window.openVibelyNavigate('/chat?project_id=` + groupID + `').then(()=>window.groupReopened=true);'reopen'`)
						b.waitFor("group page reopened", `String(window.groupReopened)`, "true")
						b.waitFor("cached conversation commits URL", `new URLSearchParams(location.search).get('project_id')`, selected)
						b.evaluate(`setTimeout(()=>window.resumeSettled=true,700);'settle'`)
						b.waitFor("restoration settled", `String(window.resumeSettled)`, "true")
						b.waitFor("conversation remains mounted", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, selected)
						if got := requests.Load(); got != 2 {
							t.Fatalf("expected two conversation navigations, got %d", got)
						}
					}
					return
				}
				b.waitFor("empty destination selected", `document.getElementById('shared-chat-project')?.value || ''`, "local-one")
				b.waitFor("catalog settled", `document.getElementById('shared-chat-form')?.dataset.destinationCatalogPending || ''`, "false")
				b.waitFor("empty composer ready", `String(document.querySelector('#shared-chat-composer')?.inert === false)`, "true")
				if mode == "independent-tabs" {
					require.Empty(t, b.evaluate(`document.querySelector('#shared-chat-input').value`))
					// Start the second tab before typing. Both tabs share preferences only.
					b.call("Runtime.evaluate", map[string]any{"expression": `window.peer = window.open(location.href, '_blank');`, "userGesture": true}, nil)
					b.waitFor("second Chat ready", `String(window.peer?.document.querySelector('#shared-chat-composer')?.inert === false)`, "true")
					b.evaluate(`for (const [tab,text] of [[window,'first'],[peer,'second']]) {
                        const input=tab.document.querySelector('#shared-chat-input');
                        input.value=text;input.dispatchEvent(new tab.Event('input',{bubbles:true}));
                    } window.peerInput=peer.document.querySelector('#shared-chat-input');peer.location.reload(); 'edited'`)
					b.waitFor("independent reply after reload", `peerInput !== peer.document.querySelector('#shared-chat-input') && peer.document.querySelector('#shared-chat-input')?.value || ''`, "second")
					require.Equal(t, "second", b.evaluate(`String(peer.sessionStorage.getItem('openvibely-chat-draft-local-one'))`))
					b.evaluate(`peer.close();'closed'`)
					b.reload()
					b.waitFor("original reply after reload", `document.querySelector('#shared-chat-input')?.value || ''`, "first")
					require.Equal(t, "unrelated saved text", b.evaluate(`String(localStorage.getItem('chat-draft-local-one'))`))
					return
				}
				if mode == "mentions" {
					b.evaluate(`document.getElementById('shared-chat-input').focus(); 'focused'`)
					b.typeText("Review ")
					for _, choice := range []struct{ project, title, id string }{{"local-one", "Local task", "t1"}, {remoteID, "Remote task", "t2"}} {
						b.waitFor("selected project", `document.getElementById('shared-chat-project').value`, choice.project)
						b.evaluate(`document.getElementById('shared-chat-input').focus(); 'focused'`)
						b.typeText("@")
						row := `#task-mention-dialog[open] [data-selector-project="` + choice.project + `"]`
						b.waitFor("both computers available", `String(document.querySelectorAll('#task-mention-dialog[open] [data-selector-project]').length)`, "2")
						b.click(row)
						b.waitFor("stored task reference", `document.getElementById('shared-chat-input').value`, "Review ["+choice.title+"](ov://task/"+choice.project+"/"+choice.id+") ")
						b.waitFor("ready to send", `String(!document.getElementById('shared-chat-form')._composerSendBlocked())`, "true")
						b.evaluate(`window.outgoing='';document.addEventListener('htmx:configRequest',function capture(e){
                            if(e.detail.elt.id!=='shared-chat-form')return;
                            document.removeEventListener('htmx:configRequest',capture);
                            if(!e.defaultPrevented)window.outgoing=e.detail.parameters.message.trim();e.preventDefault();
                        });document.getElementById('shared-chat-form').requestSubmit();'submitted'`)
						b.waitFor("request uses server local ID", `window.outgoing`, "Review ["+choice.title+"](ov://task/"+choice.id+")")
						next, target, path := remoteID, "/tasks/t1?project_id=local-one", "local-one/t1"
						if choice.project == remoteID {
							next, target, path = "local-one", "/tasks/r-1234567890abcdef-t2?project_id="+remoteID, remoteID[19:]+"/r-1234567890abcdef-t2"
						}
						b.evaluate(`document.getElementById('shared-chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'` + next + `'}}));'selected'`)
						b.waitFor("destination changed", `document.getElementById('shared-chat-project').value`, next)
						b.evaluate(`window.openVibelyNavigate=url=>window.badgeURL=url;
                            document.querySelector('#shared-chat-form [data-task-mention]').click(); 'clicked'`)
						b.waitFor("badge retains origin", `window.badgeURL`, target)
						b.waitFor("switch ready to send", `String(!document.getElementById('shared-chat-form')._composerSendBlocked())`, "true")
						b.evaluate(`window.outgoing='';document.addEventListener('htmx:configRequest',function capture(e){
                            if(e.detail.elt.id!=='shared-chat-form')return;
                            document.removeEventListener('htmx:configRequest',capture);
                            if(!e.defaultPrevented)window.outgoing=e.detail.parameters.message.trim();e.preventDefault();
                        });document.getElementById('shared-chat-form').requestSubmit();'submitted'`)
						b.waitFor("cross-server send retains origin", `window.outgoing`, "Review ["+choice.title+"](ov://task/"+path+")")
						b.waitFor("draft retained", `document.querySelector('#shared-chat-form [data-task-mention]').textContent`, choice.title)
						b.evaluate(`var input=document.getElementById('shared-chat-input');input.value='Review ';
                            input.dispatchEvent(new Event('input',{bubbles:true}));'reset'`)
					}
					return
				}
				if mode == "offline-draft" {
					b.evaluate(`document.querySelector('#shared-chat-input').focus();'ready'`)
					b.typeText("Review the notes")
					failCatalog.Store(true)
					b.reload()
					b.waitFor("destination selected while catalog pending", `String(document.querySelector('#shared-chat-project')?.value === 'local-one' && document.querySelector('#shared-chat-form')?.dataset.destinationCatalogPending === 'true')`, "true")
					close(release)
					b.waitFor("offline composer editable", `String(document.querySelector('#shared-chat-form')?.dataset.destinationOffline === 'true' && document.querySelector('#shared-chat-composer')?.inert === false)`, "true")
					require.Equal(t, "Review the notes", b.evaluate(`document.querySelector('#shared-chat-input').value`))
					b.evaluate(`const editor = document.querySelector('#shared-chat-input');editor.focus();editor.setSelectionRange(editor.value.length,editor.value.length);'ready'`)
					b.typeText(" today")
					require.Equal(t, "Review the notes today", b.evaluate(`sessionStorage.getItem('openvibely-chat-draft-local-one')`))
					require.Equal(t, "true", b.evaluate(`String(document.querySelector('#shared-chat-form .chat-send-button').disabled)`))

					failCatalog.Store(false)
					b.evaluate(`window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'updated'`)
					b.waitFor("reconnected", `String(!document.querySelector('#shared-chat-form .chat-send-button').disabled)`, "true")
					require.Equal(t, "Review the notes today", b.evaluate(`document.querySelector('#shared-chat-input').value`))
					b.evaluate(`editor.value='';editor.dispatchEvent(new Event('input',{bubbles:true}));
                        window.beforeSwitch=history.length;
                        document.getElementById('shared-chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'` + remoteID + `'}}));'selected'`)
					b.waitFor("Cloud after reconnect", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, remoteID)
					require.Equal(t, "1", b.evaluate(`String(history.length - beforeSwitch)`))
					b.evaluate(`history.back();'back'`)
					b.waitFor("Back restores Local", `document.querySelector('#shared-chat-project')?.value || ''`, "local-one")
					b.evaluate(`history.forward();'forward'`)
					b.waitFor("Forward restores Cloud", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, remoteID)
					return
				}
				if initialFailure || rejectUpload || background || mode == "attachment-reload" || mode == "attachment-conflict" || mode == "attachment-only" || mode == "attachment-reopen-clear" || pickerClear {
					b.evaluate(`document.querySelector('#shared-chat-input').focus();'ready'`)
					b.typeText("Review the attached notes")
					if mode == "attachment-conflict" {
						b.evaluate(`sessionStorage.setItem('openvibely-chat-draft-` + remoteID + `','Independent Cloud reply');
                            const originalFetch=window.fetch;
                            window.fetch=(url,options)=>String(url).startsWith('/chat/attachments?') ? new Promise(resolve=>window.finishFile=()=>resolve(originalFetch(url,options))) : originalFetch(url,options);'paused'`)
					}
					const attachFile = `(() => {const files = new DataTransfer();
                        files.items.add(new File(['hello'], 'notes.txt', {type:'text/plain'}));
                        const input = document.querySelector('#shared-chat-form input[type=file]');
                        input.files = files.files;
                        input.dispatchEvent(new Event('change', {bubbles:true}));return 'attached'})()`
					b.evaluate(attachFile)
					if initialFailure {
						const retry = `#shared-chat-form [data-attachment-retry]:not([hidden])`
						b.waitFor("initial upload failed", `String(!!document.querySelector('`+retry+`'))`, "true")
						b.evaluate(`window.openVibelyNavigate('/tasks/new?project_id=` + groupID + `').then(()=>window.left=true);'leaving'`)
						b.waitFor("left Chat", `String(!!window.left)`, "true")
						if mode == "attachment-initial-evicted" {
							b.evaluate(`window.clearRenderedThreads();'evicted'`)
						}
						b.evaluate(`history.back();'back'`)
						b.waitFor("draft restored", `document.querySelector('#shared-chat-input')?.value || ''`, "Review the attached notes")
						if mode == "attachment-initial-evicted" {
							require.Equal(t, "0", b.evaluate(`String(document.querySelectorAll('#shared-chat-form [data-pending-attachment]').length)`))
							b.waitFor("Send unlocked", `String(!document.querySelector('#shared-chat-form .chat-send-button').disabled)`, "true")
							b.evaluate(attachFile)
						} else {
							b.click(retry)
						}
						b.waitFor("replacement upload ready", `document.querySelector('#shared-chat-form').elements.attachment_session_id.value`, "ready")
						require.Equal(t, int32(2), uploads.Load())
						return
					}
					if mode == "attachment-conflict" {
						b.waitFor("upload pending", `typeof window.finishFile`, "function")
						require.Equal(t, "true", b.evaluate(`String(document.querySelector('#shared-chat-form .chat-send-button').disabled)`), "Send during upload")
						b.evaluate(`window.pickCloud=()=>document.getElementById('shared-chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'` + remoteID + `'}}));pickCloud();'selected'`)
						require.Equal(t, "local-one", b.evaluate(`document.querySelector('#shared-chat-project').value`))
						b.evaluate(`finishFile();window.fetch=originalFetch;'resumed'`)
					}
					b.waitFor("upload complete", `document.querySelector('#shared-chat-form').elements.attachment_session_id.value`, "ready")
					if mode == "attachment-reopen-clear" || pickerClear {
						b.evaluate(`window.originalForm=document.querySelector('#shared-chat-form');window.openVibelyNavigate('/tasks/new?project_id=` + groupID + `').then(()=>window.left=true);'leaving'`)
						b.waitFor("left Chat", `String(!!window.left)`, "true")
						if pickerClear {
							b.click(`#task-thread-form-project-select`)
							b.click(`.ov-menu-option[data-value="` + remoteID + `"]`)
						}
						b.click(`a[data-nav-base="/chat"]`)
						if pickerClear {
							b.waitFor("Cloud ready", `String(document.querySelector('#shared-chat-project')?.value==='`+remoteID+`' && !document.querySelector('#shared-chat-composer').inert)`, "true")
							b.evaluate(`window.cloudForm=document.querySelector('#shared-chat-form');'captured'`)
							b.evaluate(attachFile)
							b.waitFor("Cloud upload complete", `cloudForm.elements.attachment_session_id.value`, "cloud-ready")
							b.click(`#shared-chat-form-project-select`)
							b.click(`.ov-menu-option[data-value="local-one"]`)
						}
						b.waitFor("uploaded file restored", `String(document.querySelector('#shared-chat-form')?.elements.attachment_session_id.value==='ready' && !document.querySelector('#shared-chat-composer').inert)`, "true")
						require.Equal(t, "true", b.evaluate(`String(originalForm===document.querySelector('#shared-chat-form'))`), "reopening should reuse the uploaded draft")
						b.click(`#shared-chat-form [data-clear-func]`)
						b.click(`#shared-chat-form-project-select`)
						b.click(`.ov-menu-option[data-value="` + remoteID + `"]`)
						b.waitFor("Cloud selected", `document.querySelector('#shared-chat-project')?.value`, remoteID)
						if pickerClear {
							require.Equal(t, "true", b.evaluate(`String(cloudForm===document.querySelector('#shared-chat-form'))`))
							require.Equal(t, "cloud-ready", b.evaluate(`cloudForm.elements.attachment_session_id.value`))
							require.Equal(t, int32(2), uploads.Load())
						}
						b.evaluate(`history.back();'back'`)
						b.waitFor("New Task restored", `String(location.pathname==='/tasks/new' && !document.querySelector('#shared-chat-form'))`, "true")
						b.evaluate(`history.back();'back'`)
						b.waitFor("Local restored", `String(document.querySelector('#shared-chat-project')?.value==='local-one' && !document.querySelector('#shared-chat-composer').inert)`, "true")
						b.evaluate(`window.sent='';document.addEventListener('htmx:configRequest',e=>{if(e.detail.elt.id==='shared-chat-form'){e.preventDefault();window.sent=e.detail.path+'|'+e.detail.parameters.attachment_session_id}});document.querySelector('#shared-chat-form').elements.agent_id.value='test';document.querySelector('#shared-chat-input').focus();'ready'`)
						b.typeText("New message")
						b.click(`#shared-chat-form .chat-send-button`)
						b.waitFor("intercepted Local submit", `String(!!window.sent)`, "true")
						require.Equal(t, "/chat/send?project_id=local-one|", b.evaluate(`window.sent`))
						require.Equal(t, "0", b.evaluate(`String(document.querySelectorAll('#shared-chat-form [data-pending-attachment]').length)`))
						return
					}
					if mode == "attachment-only" {
						b.evaluate(`const cloud = '` + remoteID + `';
                            sessionStorage.setItem('openvibely-chat-attachments-'+cloud, JSON.stringify({projectID:cloud,sessionID:'cloud-file',attachments:[{filename:'cloud.txt',size:10}]}));
                            document.getElementById('shared-chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:cloud}}));'selected'`)
						b.waitFor("Cloud file", `document.querySelector('#shared-chat-form [data-pending-attachment]')?.dataset.pendingAttachmentFilename || ''`, "cloud.txt")
						require.Equal(t, "", b.evaluate(`document.querySelector('#shared-chat-input').value`))
						b.evaluate(`document.getElementById('shared-chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'local-one'}}));'selected'`)
						b.waitFor("Local file restored", `document.querySelector('#shared-chat-form [data-pending-attachment]')?.dataset.pendingAttachmentFilename || ''`, "notes.txt")
						b.waitFor("Local text restored", `document.querySelector('#shared-chat-input')?.value || ''`, "Review the attached notes")
						require.Equal(t, int32(1), uploads.Load())
						return
					}
					if mode == "attachment-conflict" {
						b.evaluate(`pickCloud();'selected'`)
						b.waitFor("independent Cloud reply", `document.querySelector('#shared-chat-input')?.value || ''`, "Independent Cloud reply")
						require.Equal(t, "0", b.evaluate(`String(document.querySelectorAll('#shared-chat-form [data-pending-attachment]').length)`))
						b.reload()
						b.waitFor("Cloud after reload", `document.querySelector('#message-input')?.value || ''`, "Independent Cloud reply")
						require.Equal(t, "0", b.evaluate(`String(document.querySelectorAll('#chat-form [data-pending-attachment]').length)`))
						b.evaluate(`document.getElementById('chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'local-one'}}));'selected'`)
						b.waitFor("Local text restored", `document.querySelector('#shared-chat-input')?.value || ''`, "Review the attached notes")
						b.waitFor("Local file restored", `document.querySelector('#shared-chat-form [data-pending-attachment]')?.dataset.pendingAttachmentFilename || ''`, "notes.txt")
						require.Equal(t, int32(1), uploads.Load())
						return
					}
					pickAndSend := func() {
						before := uploads.Load()
						b.click(`#shared-chat-form-project-select`)
						b.click(`.ov-menu-option[data-value="` + remoteID + `"]`)
						b.waitFor("Cloud selected", `document.querySelector('#shared-chat-form-project-select').dataset.currentValue`, remoteID)
						b.waitFor("Cloud ready", `String(!document.querySelector('#shared-chat-form .chat-send-button').disabled)`, "true")
						require.Equal(t, before, uploads.Load(), "selecting Cloud must not transfer files before Send")
						require.Equal(t, "ready", b.evaluate(`document.querySelector('#shared-chat-form').elements.attachment_session_id.value`))
						b.evaluate(`window.sent='';document.addEventListener('htmx:configRequest',e=>{if(e.detail.elt.id==='shared-chat-form'){e.preventDefault();window.sent=e.detail.path+'|'+e.detail.parameters.attachment_session_id}});document.querySelector('#shared-chat-form').elements.agent_id.value='test';'ready'`)
						b.click(`#shared-chat-form .chat-send-button`)
					}
					if background {
						b.evaluate(`window.transferRetry=document.querySelector('#shared-chat-form [data-attachment-retry]');'ready'`)
						pickAndSend()
						require.Eventually(t, func() bool { return uploads.Load() == 2 }, 5*time.Second, 10*time.Millisecond)
						b.evaluate(`window.openVibelyNavigate('/tasks/new?project_id=` + groupID + `').then(()=>window.left=true);'leaving'`)
						b.waitFor("left Chat", `String(!!window.left)`, "true")
						if strings.HasPrefix(mode, "attachment-background-reopen") {
							defer close(release)
							b.click(`a[data-nav-base="/chat"]`)
							b.waitFor("shared composer visible", `String(!!document.querySelector('#shared-chat-form') && !document.querySelector('#shared-chat-composer').inert)`, "true")
							require.Equal(t, "true", b.evaluate(`String(transferRetry.closest('form')===document.querySelector('#shared-chat-form'))`), "reopen must reuse the transferring form")
							require.Equal(t, "true", b.evaluate(`String(document.querySelector('#shared-chat-form .chat-send-button').disabled)`))
							b.evaluate(`document.querySelector('#shared-chat-form').requestSubmit();'attempted'`)
							require.Empty(t, b.evaluate(`window.sent`))
							if mode == "attachment-background-reopen-clear" {
								b.click(`#shared-chat-form [data-clear-func]`)
								release <- struct{}{}
								b.waitFor("Cloud ready without file", `String(!document.querySelector('#shared-chat-form .chat-send-button').disabled)`, "true")
								require.Empty(t, b.evaluate(`window.sent`))
								b.click(`#shared-chat-form .chat-send-button`)
								b.waitFor("Cloud submit without cancelled file", `window.sent`, "/chat/send?project_id="+remoteID+"|")
								require.Equal(t, int32(2), uploads.Load())
								return
							}
							release <- struct{}{}
							b.waitFor("Cloud submit", `window.sent`, "/chat/send?project_id="+remoteID+"|cloud-ready")
							require.Equal(t, remoteID, b.evaluate(`new URL(location.href).searchParams.get('chat_project')`))
							require.Equal(t, int32(2), uploads.Load())
							return
						}
						close(release)
						owner, session := remoteID, "cloud-ready"
						if rejectUpload {
							owner, session = "local-one", "ready"
							b.waitFor("parked transfer rejected", `String(!transferRetry.hidden)`, "true")
						} else {
							b.waitFor("background transfer complete", `JSON.parse(sessionStorage.getItem('openvibely-chat-attachments-`+remoteID+`'))?.sessionID || ''`, "cloud-ready")
						}
						if mode == "attachment-background-cleared" {
							require.Equal(t, "false", b.evaluate(`String(transferRetry.isConnected)`), "old composer was retained")
							b.evaluate(`window.openVibelyNavigate('/chat?project_id=` + groupID + `').then(()=>window.revisited=true);'reopen'`)
							b.waitFor("Cloud reopened", `String(!!window.revisited && document.querySelector('#shared-chat-form')?.elements.attachment_session_id.value==='cloud-ready' && !document.querySelector('#shared-chat-composer').inert)`, "true")
							b.click(`#shared-chat-form [data-clear-func]`)
							require.Empty(t, b.evaluate(`document.querySelector('#shared-chat-form').elements.attachment_session_id.value`))
							b.evaluate(`history.back();'back'`)
							b.waitFor("returned to New Task", `String(location.pathname==='/tasks/new' && !document.querySelector('#shared-chat-form'))`, "true")
						} else if mode == "attachment-background-expired" {
							b.evaluate(`const now=Date.now;Date.now=()=>now()+31*60*1000;htmx.config.historyCacheSize=1;'expired'`)
						} else if mode != "attachment-background" {
							b.evaluate(`window.clearRenderedThreads();'evicted'`)
						}
						require.Equal(t, "/tasks/new", b.evaluate(`location.pathname`))
						require.Empty(t, b.evaluate(`window.sent`))
						b.evaluate(`window.beforeBack=history.length;history.back();'back'`)
						b.waitFor("draft owner restored", `document.querySelector('#shared-chat-project')?.value || ''`, owner)
						b.waitFor("restored upload ready", `String(document.querySelector('#shared-chat-form')?.dataset.destinationAttachmentsPending !== 'true' && document.querySelector('#shared-chat-form .chat-send-button')?.disabled === false)`, "true")
						if mode == "attachment-background-cleared" {
							b.evaluate(`document.querySelector('#shared-chat-form').elements.agent_id.value='test';'ready'`)
							b.click(`#shared-chat-form .chat-send-button`)
							b.waitFor("intercepted submit", `String(!!window.sent)`, "true")
							require.Equal(t, "/chat/send?project_id="+remoteID+"|", b.evaluate(`window.sent`))
							require.Equal(t, "0", b.evaluate(`String(document.querySelectorAll('#shared-chat-form [data-pending-attachment]').length)`))
							require.Equal(t, int32(2), uploads.Load())
							return
						}
						require.Equal(t, session, b.evaluate(`document.querySelector('#shared-chat-form').elements.attachment_session_id.value`))
						require.Equal(t, owner, b.evaluate(`new URL(location.href).searchParams.get('chat_project')`))
						require.Equal(t, "true", b.evaluate(`String(history.length===beforeBack && sessionStorage.getItem('htmx-current-path-for-history')===location.pathname+location.search)`))
						b.evaluate(`history.forward();'forward'`)
						b.waitFor("Forward retains New Task", `location.pathname`, "/tasks/new")
						b.waitFor("Chat parked again", `String(!document.querySelector('#shared-chat-project'))`, "true")
						b.evaluate(`history.back();'back'`)
						b.waitFor("owner on second Back", `document.querySelector('#shared-chat-project')?.value || ''`, owner)
						b.reload()
						b.waitFor("draft after reload", `document.querySelector('#shared-chat-input,#message-input')?.value || ''`, "Review the attached notes")
						b.waitFor("attachment after reload", `document.querySelector('[name=attachment_session_id]')?.value || ''`, session)
						require.Equal(t, int32(2), uploads.Load())
						return
					}
					if rejectUpload {
						const failed = `String(!!document.querySelector('#shared-chat-form [data-attachment-retry]:not([hidden])'))`
						pickAndSend()
						b.waitFor("upload rejected", failed, "true")
						require.Empty(t, b.evaluate(`window.sent`))
						if mode == "attachment-failure-evicted" {
							b.evaluate(`window.openVibelyNavigate('/tasks/new?project_id=` + groupID + `').then(()=>window.left=true);'leaving'`)
							b.waitFor("left failed transfer", `String(!!window.left)`, "true")
							b.evaluate(`window.clearRenderedThreads();history.back();'back'`)
							b.waitFor("original draft", `document.querySelector('#shared-chat-input')?.value || ''`, "Review the attached notes")
							b.waitFor("original session", `document.querySelector('#shared-chat-form').elements.attachment_session_id.value`, "ready")
							b.waitFor("Send after eviction", `String(!document.querySelector('#shared-chat-form .chat-send-button').disabled)`, "true")
							require.Equal(t, "local-one", b.evaluate(`document.querySelector('#shared-chat-form-project-select').dataset.currentValue`))
							b.evaluate(`document.querySelector('#shared-chat-form').elements.agent_id.value='test';'ready'`)
							b.click(`#shared-chat-form .chat-send-button`)
							b.waitFor("Local send with restored attachment", `window.sent`, "/chat/send?project_id=local-one|ready")
							require.Equal(t, int32(2), uploads.Load())
							return
						}
						if mode == "attachment-cancel" {
							b.click(`#shared-chat-form-project-select`)
							b.click(`.ov-menu-option[data-value="local-one"]`)
							b.waitFor("Local ready", `String(!document.querySelector('#shared-chat-form .chat-send-button').disabled)`, "true")
							b.evaluate(`document.querySelector('#shared-chat-form').elements.agent_id.value='test';'ready'`)
							b.click(`#shared-chat-form .chat-send-button`)
							b.waitFor("Local with original file", `window.sent`, "/chat/send?project_id=local-one|ready")
							require.Equal(t, int32(2), uploads.Load())
							return
						}
						if mode == "attachment-clear" {
							b.click(`#shared-chat-form [data-clear-func]`)
							b.waitFor("Send after clear", `String(!document.querySelector('#shared-chat-form .chat-send-button').disabled)`, "true")
							require.Equal(t, remoteID, b.evaluate(`document.querySelector('#shared-chat-form-project-select').dataset.currentValue`))
							b.click(`#shared-chat-form .chat-send-button`)
							b.waitFor("Cloud without file", `window.sent`, "/chat/send?project_id="+remoteID+"|")
							return
						}
						b.reload()
						b.waitFor("Local draft after failed move", `document.querySelector('#shared-chat-input,#message-input')?.value || ''`, "Review the attached notes")
						require.Equal(t, "local-one", b.evaluate(`document.querySelector('#shared-chat-project')?.value || ''`))
						require.Equal(t, "ready", b.evaluate(`document.querySelector('#shared-chat-form').elements.attachment_session_id.value`))
						b.waitFor("picker ready", `String(!document.querySelector('#shared-chat-composer').inert)`, "true")
						pickAndSend()
						b.waitFor("second rejection", failed, "true")
						b.evaluate(`document.querySelector('#shared-chat-form [data-attachment-retry]').click();'retry'`)
						b.waitFor("Cloud session", `document.querySelector('#shared-chat-form').elements.attachment_session_id.value`, "cloud-ready")
						require.Equal(t, "Review the attached notes", b.evaluate(`sessionStorage.getItem('openvibely-chat-draft-`+remoteID+`')`))
						require.Equal(t, "true", b.evaluate(`String(!sessionStorage.getItem('openvibely-chat-draft-local-one') && !sessionStorage.getItem('openvibely-chat-attachments-local-one'))`))
						b.reload()
						b.waitFor("Cloud reply after retry", `document.querySelector('#shared-chat-input')?.value || ''`, "Review the attached notes")
						b.waitFor("Cloud file after retry", `document.querySelector('#shared-chat-form [data-pending-attachment]')?.dataset.pendingAttachmentFilename || ''`, "notes.txt")
						require.Equal(t, remoteID, b.evaluate(`document.querySelector('#shared-chat-project').value`))
						require.Equal(t, int32(4), uploads.Load())
						return
					}
					b.reload()
					b.waitFor("attachment restored", `document.querySelector('#shared-chat-form [data-pending-attachment]')?.dataset.pendingAttachmentFilename || ''`, "notes.txt")
					b.waitFor("catalog pending", `document.querySelector('#shared-chat-form').dataset.destinationCatalogPending`, "true")
					b.evaluate(`document.querySelector('#shared-chat-input').focus();'attempt'`)
					b.typeText("early edit")
					close(release)
					require.Equal(t, "Review the attached notes", b.evaluate(`sessionStorage.getItem('openvibely-chat-draft-local-one')`))
					b.waitFor("composer ready", `String(document.querySelector('#shared-chat-composer')?.inert === false && document.querySelector('#shared-chat-form')?.dataset.destinationCatalogPending === 'false')`, "true")
					const session = `document.querySelector('#shared-chat-form').elements.attachment_session_id.value`
					const sendEnabled = `String(!document.querySelector('#shared-chat-form .chat-send-button').disabled)`
					require.Equal(t, "ready", b.evaluate(session))
					b.waitFor("restored file can be sent", sendEnabled, "true")
					require.Equal(t, int32(1), uploads.Load())
					require.Equal(t, "Review the attached notes", b.evaluate(`document.querySelector('#shared-chat-input').value`))
					b.evaluate(`const editor = document.querySelector('#shared-chat-input');editor.focus();editor.setSelectionRange(editor.value.length,editor.value.length);'ready'`)
					b.typeText(" today")
					require.Equal(t, "Review the attached notes today", b.evaluate(`sessionStorage.getItem('openvibely-chat-draft-local-one')`))
					pickAndSend()
					b.waitFor("Cloud with file", `window.sent`, "/chat/send?project_id="+remoteID+"|cloud-ready")
					b.waitFor("file transferred to Cloud", session, "cloud-ready")
					b.waitFor("transferred file can be sent", sendEnabled, "true")
					require.Equal(t, "null", b.evaluate(`String(sessionStorage.getItem('openvibely-chat-attachments-local-one'))`))
					require.Equal(t, "cloud-ready", b.evaluate(`JSON.parse(sessionStorage.getItem('openvibely-chat-attachments-`+remoteID+`')).sessionID`))
					require.Equal(t, int32(2), uploads.Load())
					return
				}
				if mode == "empty" {
					require.Equal(t, int32(1), requests.Load())
					return
				}
				b.evaluate(`window.localForm=document.getElementById('shared-chat-form');window.beforeSwitch = history.length; 'ready'`)
				if movingDraft || existingDraft {
					if mode == "existing-conflict" {
						b.evaluate(`sessionStorage.setItem('openvibely-chat-draft-` + remoteID + `','Independent Cloud reply');'saved'`)
					}
					b.evaluate(`document.getElementById('shared-chat-input').focus();'ready'`)
					b.typeText("Move my draft")
					if mode == "existing-reload" {
						// Simulate a second view editing Local while this editor still shows the older text.
						b.evaluate(`ovThreadDrafts.save(ovThreadDrafts.chat('local-one'),'Newer Local edit');'updated'`)
					}
					b.evaluate(`document.getElementById('shared-chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'` + remoteID + `'}}));'selected'`)
					b.waitFor("draft moved to Cloud", `document.getElementById('shared-chat-project').value`, remoteID)
					require.Equal(t, "0", b.evaluate(`String(history.length-beforeSwitch)`))
					if mode == "existing-reload" {
						require.Equal(t, "Newer Local edit", b.evaluate(`String(sessionStorage.getItem('openvibely-chat-draft-local-one'))`))
					} else if mode == "draft-reload" {
						require.Equal(t, "null", b.evaluate(`String(sessionStorage.getItem('openvibely-chat-draft-local-one'))`))
					}
					if mode == "existing-conflict" {
						require.Equal(t, "Independent Cloud reply", b.evaluate(`document.getElementById('shared-chat-input').value`))
						require.Equal(t, "Move my draft", b.evaluate(`sessionStorage.getItem('openvibely-chat-draft-local-one')`))
					}
					if mode != "draft-back" && mode != "existing-back" {
						b.reload()
					} else {
						b.evaluate(`window.openVibelyNavigate('/tasks/new?project_id=` + groupID + `');'leaving'`)
						b.waitFor("new task", `String(!!document.getElementById('task-thread-form'))`, "true")
						b.evaluate(`window.openVibelyThreadCache.clear();htmx.config.historyCacheSize=1;history.back();'back'`)
					}
					if existingDraft {
						b.waitFor("existing Cloud conversation", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, remoteID)
						expected := "Move my draft"
						if mode == "existing-conflict" {
							expected = "Independent Cloud reply"
						}
						require.Equal(t, expected, b.evaluate(`document.getElementById('message-input').value`))
						require.Equal(t, mode == "existing-back", restoredFromServer.Load())
						return
					}
					b.waitFor("restored composer ready", `String(document.querySelector('#shared-chat-composer')?.inert === false)`, "true")
					require.Equal(t, remoteID, b.evaluate(`document.getElementById('shared-chat-project').value`))
					require.Equal(t, "Move my draft", b.evaluate(`document.getElementById('shared-chat-input').value`))
					require.Equal(t, mode == "draft-back", restoredFromServer.Load())
					return
				}
				if mode == "reopen" || mode == "reopen-evicted" || mode == "reopen-cloud" || mode == "reopen-empty-cloud" || mode == "reopen-cleared" {
					b.evaluate(`document.getElementById('shared-chat-input').focus();'ready'`)
					b.typeText("Unsent local message")
					b.waitFor("local draft typed", `document.getElementById('shared-chat-input').value`, "Unsent local message")
					b.evaluate(`window.openVibelyNavigate('/tasks/new?project_id=` + groupID + `');'leaving'`)
					b.waitFor("new task", `String(!!document.getElementById('task-thread-form'))`, "true")
					if mode == "reopen-evicted" {
						b.evaluate(`window.openVibelyThreadCache.clear();'cleared'`)
					}
					if mode == "reopen-cloud" || mode == "reopen-empty-cloud" || mode == "reopen-cleared" {
						b.evaluate(`localStorage.setItem('ov.composer.destination.` + groupID + `','` + remoteID + `');'cloud'`)
					}
					b.evaluate(`window.openVibelyNavigate('/chat?project_id=` + groupID + `');'reopening'`)
					if mode == "reopen-cloud" {
						b.waitFor("Cloud conversation", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, remoteID)
						require.Empty(t, b.evaluate(`document.getElementById('message-input').value`))
						return
					}
					b.waitFor("empty Chat ready", `String(document.querySelector('#shared-chat-composer')?.inert === false)`, "true")
					if mode == "reopen-empty-cloud" || mode == "reopen-cleared" {
						require.Equal(t, remoteID, b.evaluate(`document.getElementById('shared-chat-project').value`))
						require.Empty(t, b.evaluate(`document.getElementById('shared-chat-input').value`))
						b.evaluate(`document.getElementById('shared-chat-input').focus();'ready'`)
						b.typeText("Unsent Cloud message")
						if mode == "reopen-cleared" {
							b.evaluate(`window.cloudForm=document.getElementById('shared-chat-form');
                                window.pickServer=id=>document.getElementById('shared-chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:id}}));
                                pickServer('local-one');'selected'`)
							b.waitFor("Local draft", `document.getElementById('shared-chat-input').value`, "Unsent local message")
							b.evaluate(`const input=document.getElementById('shared-chat-input');input.value='';input.dispatchEvent(new Event('input',{bubbles:true}));pickServer('` + remoteID + `');'selected'`)
							b.waitFor("Cloud draft", `document.getElementById('shared-chat-input').value`, "Unsent Cloud message")
							b.evaluate(`window.openVibelyNavigate('/tasks/new?project_id=` + groupID + `');'leaving'`)
							b.waitFor("new task", `String(!!document.getElementById('task-thread-form'))`, "true")
							b.evaluate(`localStorage.setItem('ov.composer.destination.` + groupID + `','local-one');window.openVibelyNavigate('/chat?project_id=` + groupID + `');'opening'`)
							b.waitFor("Local ready", `String(document.querySelector('#shared-chat-composer')?.inert === false && document.getElementById('shared-chat-project').value==='local-one')`, "true")
							require.Empty(t, b.evaluate(`document.getElementById('shared-chat-input').value`))
							require.Equal(t, "true", b.evaluate(`String(document.getElementById('shared-chat-form')===localForm)`))
							require.Equal(t, "Unsent Cloud message", b.evaluate(`cloudForm.querySelector('ov-editor').value`))
							// A clear in another view must also survive live restoration.
							b.evaluate(`ovThreadDrafts.save(ovThreadDrafts.chat('` + remoteID + `'),'');pickServer('` + remoteID + `');'selected'`)
							b.waitFor("Cloud restored", `String(document.getElementById('shared-chat-form')===cloudForm)`, "true")
							require.Empty(t, b.evaluate(`document.getElementById('shared-chat-input').value`))
							return
						}
						for _, draft := range []struct{ project, text string }{{"local-one", "Unsent local message"}, {remoteID, "Unsent Cloud message"}} {
							b.evaluate(`document.getElementById('shared-chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'` + draft.project + `'}}));'selected'`)
							b.waitFor("selected destination", `document.getElementById('shared-chat-project').value`, draft.project)
							require.Equal(t, draft.text, b.evaluate(`document.getElementById('shared-chat-input').value`))
							b.reload()
							b.waitFor("draft composer restored", `String(document.querySelector('#shared-chat-composer')?.inert === false)`, "true")
							require.Equal(t, draft.project, b.evaluate(`document.getElementById('shared-chat-project').value`))
							require.Equal(t, draft.text, b.evaluate(`document.getElementById('shared-chat-input').value`))
						}
						return
					}
					require.Equal(t, "Unsent local message", b.evaluate(`document.getElementById('shared-chat-input').value`))
					require.Equal(t, mode == "reopen", b.evaluate(`String(document.getElementById('shared-chat-form')===localForm)`) == "true")
					b.waitFor("send unblocked", `String(document.getElementById('shared-chat-form')?._composerSendBlocked())`, "false")
					if mode == "reopen-evicted" {
						b.evaluate(`const input=document.getElementById('shared-chat-input');input.value='';input.dispatchEvent(new Event('input',{bubbles:true}));'cleared'`)
						b.reload()
						b.waitFor("empty composer after reload", `String(document.getElementById('shared-chat-composer')?.inert === false)`, "true")
						require.Empty(t, b.evaluate(`document.getElementById('shared-chat-input').value`))
					}
					return
				}
				if mode == "draft" {
					b.evaluate(`document.querySelector('#shared-chat-form ov-editor').value='keep my unsent message';'set'`)
				}
				if mode == "reconnect" {
					b.evaluate(`var f=document.getElementById('shared-chat-form');f.dataset.destinationOffline='true';document.getElementById('shared-chat-project').value='r-1234567890abcdef-remote-one';'offline'`)
					b.waitFor("offline composer retained", `String(!!document.getElementById('shared-chat-form'))`, "true")
					b.evaluate(`document.getElementById('shared-chat-form').dataset.destinationOffline='false';'online'`)
				} else {
					b.evaluate(`document.getElementById('shared-chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'r-1234567890abcdef-remote-one'}}));'selected'`)
				}
				if mode == "draft" {
					b.waitFor("draft retained", `document.querySelector('#shared-chat-form ov-editor')?.value || ''`, "keep my unsent message")
				} else {
					b.waitFor("remote conversation resumed", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, remoteID)
					if mode == "switch" || mode == "switch-html" || mode == "switch-evicted" {
						b.waitFor("remote transcript mounted", `String(!document.querySelector('#chat-messages[data-transcript-hydrating]'))`, "true")
						b.evaluate(`window.cloudForm=document.getElementById('chat-form');'saved'`)
						require.Equal(t, "1", b.evaluate(`String(history.length - beforeSwitch)`))
						if mode == "switch" {
							// Keep the old options request pending through the switch, then let it finish.
							releaseOptions()
							b.waitFor("Cloud catalog ready", `cloudForm.dataset.destinationCatalogPending || ''`, "false")
							b.evaluate(`window.catalogReads=0;
                                const originalFetch=window.fetch;
                                window.fetch=function(url,...args) {
                                    if (String(url).startsWith('/tasks/new?project_id=')) window.catalogReads++;
                                    return originalFetch.call(this,url,...args);
                                };
                                window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'updated'`)
							require.Equal(t, "1", b.evaluate(`String(window.catalogReads)`), "only visible Cloud should fetch the catalog")
							b.evaluate(`window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'updated again'`)
							b.waitFor("Cloud catalog refreshed", `cloudForm.dataset.destinationCatalogPending`, "false")
							require.Equal(t, "2", b.evaluate(`String(window.catalogReads)`))
						}
						if mode == "switch-html" {
							b.evaluate(`window.clearRenderedThreads();htmx.config.historyCacheSize=1;'html only'`)
						}
						if mode == "switch-evicted" {
							b.evaluate(`window.openVibelyThreadCache.clear();'cleared'`)
							// Saving Cloud on Back evicts the previous empty page.
							b.evaluate(`htmx.config.historyCacheSize = 1; 'limited'`)
						}
						b.evaluate(`history.back(); 'back'`)
						b.waitFor("back restores empty Local Chat", `String(document.querySelector('#shared-chat-project')?.value === 'local-one' && document.querySelector('#shared-chat-composer')?.inert === false && document.querySelector('#shared-chat-form')?.dataset.destinationCatalogPending === 'false')`, "true")
						if mode == "switch" {
							require.Equal(t, "3", b.evaluate(`String(window.catalogReads)`), "Local should refresh once on Back")
						}
						require.Equal(t, mode == "switch-evicted", restoredFromServer.Load())
						b.waitFor("Local Send unblocked", `String(document.getElementById('shared-chat-form')?._composerSendBlocked())`, "false")
						require.Equal(t, mode == "switch", b.evaluate(`String(localForm === document.getElementById('shared-chat-form'))`) == "true")
						require.Equal(t, "local-one", b.evaluate(`document.querySelector('#shared-chat-form-project-select').dataset.currentValue`))
						require.Equal(t, remoteID, b.evaluate(`localStorage.getItem('ov.composer.destination.`+groupID+`')`))
						b.evaluate(`history.forward(); 'forward'`)
						b.waitFor("forward restores remote conversation", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, remoteID)
						require.Equal(t, "true", b.evaluate(`String(cloudForm===document.getElementById('chat-form'))`))
					}
				}
			})
		})
	}
}

func TestBrowserFunctional_ExistingChatServerPicker(t *testing.T) {
	t.Run("multiple", checkExistingChatServerPicker)
	t.Run("sole-multiple-sole", checkLocalChatHidesSoleServer)
}

func checkExistingChatServerPicker(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	const groupID = "__repo_1234567890abcdef"
	const remoteID = "r-1234567890abcdef-remote-one"
	projects := []models.Project{{ID: "local-one", Name: "Project"}, {ID: remoteID, Name: "Project"}}
	group := layout.SharedProject{ID: groupID, Name: "Project", Members: []layout.SharedMember{{ID: "local-one", Name: "Project", Machine: "Local"}, {ID: remoteID, Name: "Project", Machine: "Oldmac"}}}
	var failNext atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/wails/runtime.js" {
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `export const Window={};`)
			return
		}
		ctx := layout.WithSharedProjects(layout.WithUIPreferences(layout.WithDesktopMode(context.Background(), true), layout.UIPreferences{PinnedProjectIDs: []string{groupID}}), []layout.SharedProject{group})
		// Match the handler context used when refreshing the composer catalog.
		ctx = templateui.WithProjectNames(ctx, projects)
		switch r.URL.Path {
		case "/fail-next":
			failNext.Store(true)
			w.WriteHeader(204)
		case "/ui/project-catalog":
			_ = layout.ProjectCatalog(projects, groupID).Render(ctx, w)
		case "/tasks/new":
			_ = NewTaskContent(&models.Project{ID: groupID}, nil, nil, projects...).Render(ctx, w)
		case "/chat":
			if failNext.Swap(false) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			id := r.URL.Query().Get("project_id")
			history := []models.Execution{{ID: "exec-" + id, Status: models.ExecCompleted, PromptSent: "Hello", Output: "History for " + id}}
			if r.Header.Get("HX-Request") == "true" {
				_ = ChatContent(nil, history, id, nil, nil, nil, false, false, 20).Render(ctx, w)
			} else {
				_ = Chat(projects, id, nil, history, nil, nil, nil, false, false, 20).Render(ctx, w)
			}
		default:
			w.WriteHeader(204)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/chat?project_id=local-one", "existing-chat-server-picker", func(b *composerFocusCDP) {
		b.waitFor("local picker initialized", `document.querySelector('#chat-form-project-select')?.dataset.currentValue || ''`, "local-one")
		b.waitFor("catalog ready", `document.querySelector('#chat-form')?.dataset.destinationCatalogPending || ''`, "false")
		b.evaluate(`window.initialHistoryLength = history.length; document.querySelector('#message-input').value='Keep this local draft';document.querySelector('#message-input').dispatchEvent(new Event('input',{bubbles:true}));'typed'`)
		b.waitFor("catalog ready before failed switch", `document.querySelector('#chat-form')?.dataset.destinationCatalogPending || ''`, "false")
		b.evaluate(`fetch('/fail-next').then(()=>{document.querySelector('#chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'` + remoteID + `'},bubbles:true}));window.failedSwitchStarted=true;});'started'`)
		b.waitFor("failed switch attempted", `String(window.failedSwitchStarted === true)`, "true")
		b.waitFor("failed switch unlocks composer", `String(!document.querySelector('#chat-form').inert && !document.querySelector('#chat-form')._composerSendBlocked())`, "true")
		b.waitFor("failed switch retains owner", `document.querySelector('#chat-form-project-id').value`, "local-one")
		b.waitFor("failed switch retains draft", `document.querySelector('#message-input').value`, "Keep this local draft")
		b.evaluate(`document.querySelector('#chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'` + remoteID + `'},bubbles:true}));'selected'`)
		b.waitFor("remote conversation", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, remoteID)
		b.waitFor("remote picker initialized", `document.querySelector('#chat-form-project-select')?.dataset.currentValue || ''`, remoteID)
		require.Equal(t, "1", b.evaluate(`String(history.length - initialHistoryLength)`))
		b.waitFor("remote picker visible", `String(document.querySelector('#chat-form-project-select').getClientRects().length > 0)`, "true")
		b.waitFor("remote send owner", `document.querySelector('#chat-form').getAttribute('hx-post')`, "/chat/send?project_id="+remoteID)
		b.waitFor("remote composer does not inherit local text", `document.querySelector('#message-input').value`, "")
		b.waitFor("catalog ready", `document.querySelector('#chat-form')?.dataset.destinationCatalogPending || ''`, "false")
		b.evaluate(`document.querySelector('#chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'local-one'},bubbles:true}));'selected'`)
		b.waitFor("local conversation", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, "local-one")
		b.waitFor("local draft restored", `document.querySelector('#message-input').value`, "Keep this local draft")
		b.waitFor("local switch committed", `String(location.search === '?project_id=local-one' && !document.getElementById('chat-form').inert)`, "true")

		// Revisit a cached destination. A failed refresh must undo its preview.
		failNext.Store(true)
		b.evaluate(`document.addEventListener('htmx:afterSwap', e => {
			if (e.detail._ovCachedPreview && document.querySelector('#chat-page-root')?.dataset.projectId === '` + remoteID + `') window.sawRemotePreview = true;
		});
		document.addEventListener('htmx:afterRequest', e => {
			if (e.detail.xhr.status === 503) window.cachedSwitchFailed = true;
		});
		document.querySelector('#chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'` + remoteID + `'},bubbles:true}));'selected'`)
		b.waitFor("remote preview displayed", `String(window.sawRemotePreview)`, "true")
		b.waitFor("cached switch rolled back", `String(window.cachedSwitchFailed && location.search === '?project_id=local-one' &&
			document.querySelector('#chat-page-root')?.dataset.projectId === 'local-one' &&
			!document.querySelector('#chat-form')?.inert && document.querySelector('#message-input')?.value === 'Keep this local draft')`, "true")
	})
	runComposerFocusCDP(t, chrome, server.URL+"/chat?project_id=local-one", "chat-history-copy", func(b *composerFocusCDP) {
		b.waitFor("Local ready", `String(document.querySelector('#chat-form')?.dataset.destinationCatalogPending === 'false')`, "true")
		// A transcript still hydrating at swap time must fall back to HTMX history.
		b.evaluate(`window.originalForm = document.querySelector('#chat-form');
            window.addEventListener('htmx:beforeSwap', function hydrating(e) {
                if (e.detail.target.id !== 'main-content') return;
                window.removeEventListener('htmx:beforeSwap', hydrating, true);
                document.getElementById('chat-messages').dataset.transcriptHydrating = 'true';
            }, true);
            document.querySelector('#chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'` + remoteID + `'},bubbles:true}));
            window.blockedDuringSwitch = originalForm._composerSendBlocked() && originalForm.querySelector('button[type=submit]').disabled;
            'selected'`)
		b.waitFor("Cloud open", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, remoteID)
		b.waitFor("Cloud navigation settled before Back", `String(!document.querySelector('.htmx-settling') && document.querySelector('#chat-form')?.dataset.destinationCatalogPending === 'false')`, "true")
		b.evaluate(`history.back();'back'`)
		b.waitFor("Local restored", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, "local-one")
		require.Equal(t, "true", b.evaluate(`String(document.querySelector('#chat-form') !== originalForm && !document.querySelector('#chat-form').inert)`))
		require.Equal(t, "true", b.evaluate(`String(blockedDuringSwitch)`))
		b.waitFor("Local send enabled", `String(!document.querySelector('#chat-form')._composerSendBlocked() && !document.querySelector('#chat-form button[type=submit]').disabled)`, "true")
		b.evaluate(`document.querySelector('#message-input').focus();'focused'`)
		b.typeText("Reply after Back")
		require.Equal(t, "Reply after Back", b.evaluate(`document.querySelector('#message-input').value`))
	})
	runComposerFocusCDP(t, chrome, server.URL+"/chat?project_id=local-one", "chat-attachment-ownership", func(b *composerFocusCDP) {
		waitReady := func(project string) {
			b.waitFor("conversation", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, project)
			b.waitFor("ready for retention", `String(document.querySelector('#chat-form')?.dataset.destinationCatalogPending === 'false' && !document.querySelector('[data-transcript-hydrating], .htmx-settling'))`, "true")
		}
		waitReady("local-one")
		b.evaluate(`window.localForm = document.querySelector('#chat-form');
            document.querySelector('#chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'` + remoteID + `'},bubbles:true}));'selected'`)
		waitReady(remoteID)
		b.evaluate(`window.cloudForm = document.querySelector('#chat-form');
            cloudForm.elements.attachment_session_id.value = 'cloud-unsent';
            cloudForm.querySelector('[id$="-attachments-list"]').innerHTML = '<div data-pending-attachment="true" data-pending-attachment-filename="notes.txt"></div>';
            saveChatPendingAttachmentState(cloudForm); history.back(); 'back'`)
		waitReady("local-one")
		require.Equal(t, "true", b.evaluate(`String(document.querySelector('#chat-form') === localForm && cloudForm.isConnected)`))
		// Simulate acceptance of the restored Local form's attachment session.
		b.evaluate(`localForm.elements.attachment_session_id.value = 'local-sent';
            localForm.dispatchEvent(new CustomEvent('htmx:afterRequest', {detail:{elt:localForm,successful:true,
                xhr:{status:200,responseText:'accepted',getResponseHeader:()=>null,_chatSubmittedAttachmentSession:'local-sent'}}}));'sent'`)
		require.Empty(t, b.evaluate(`localForm.elements.attachment_session_id.value`))
		b.evaluate(`history.forward();'forward'`)
		waitReady(remoteID)
		require.Equal(t, "cloud-unsent", b.evaluate(`document.querySelector('#chat-form').elements.attachment_session_id.value`))
		require.Equal(t, "notes.txt", b.evaluate(`document.querySelector('#chat-form [data-pending-attachment]')?.dataset.pendingAttachmentFilename || ''`))
	})
}

func checkLocalChatHidesSoleServer(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	const groupID = "__repo_1234567890abcdef"
	const remoteID = "r-1234567890abcdef-remote-one"
	var multiple atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		projects := []models.Project{{ID: "local-one", Name: "Docs"}}
		members := []layout.SharedMember{{ID: "local-one", Name: "Docs", Machine: "Local"}}
		if multiple.Load() {
			projects = append(projects, models.Project{ID: remoteID, Name: "Docs"})
			members = append(members, layout.SharedMember{ID: remoteID, Name: "Docs", Machine: "Remote"})
		}
		ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), projects), true)
		ctx = layout.WithSharedProjects(ctx, []layout.SharedProject{{ID: groupID, Name: "Docs", Members: members}})
		switch r.URL.Path {
		case "/chat":
			if err := Chat(projects, "local-one", nil, nil, nil, nil, nil, false, false, 20).Render(ctx, w); err != nil {
				t.Error(err)
			}
		case "/tasks/new":
			id := "local-one"
			if multiple.Load() {
				id = groupID
			}
			if err := NewTaskContent(&models.Project{ID: id}, nil, nil, projects...).Render(ctx, w); err != nil {
				t.Error(err)
			}
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/chat?project_id=local-one", "local-chat-server", func(b *composerFocusCDP) {
		b.waitFor("initial catalog", `document.querySelector('#chat-form')?.dataset.destinationCatalogPending || ''`, "false")
		b.waitFor("sole Local hidden", `String(document.querySelector('#chat-form-project-select').getClientRects().length === 0)`, "true")
		b.waitFor("local owner retained", `document.getElementById('chat-form-project-id').value`, "local-one")
		multiple.Store(true)
		b.evaluate(`window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'updated'`)
		b.waitFor("multiple copies expose picker", `String(document.querySelector('#chat-form-project-select').getClientRects().length > 0)`, "true")
		multiple.Store(false)
		b.evaluate(`window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'updated'`)
		b.waitFor("sole Local hidden again", `String(document.querySelector('#chat-form-project-select').getClientRects().length === 0)`, "true")
		b.waitFor("owner unchanged", `document.getElementById('chat-form-project-id').value`, "local-one")
	})
}
