package pages

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_ChatDitherWaitsForComposer(t *testing.T) {
	const groupID = "__repo_1234567890abcdef"
	projects := []models.Project{{ID: "local-one", Name: "Project"}}
	group := layout.SharedProject{ID: groupID, Name: "Project", Members: []layout.SharedMember{{ID: "local-one", Name: "Project", Machine: "Local"}}}
	release := make(chan struct{})
	var once sync.Once
	var history atomic.Bool
	waiting := make(chan struct{}, 1)
	resume := make(chan struct{})
	var hold atomic.Bool
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		ctx := templateui.WithProjectNames(layout.WithSharedProjects(r.Context(), []layout.SharedProject{group}), projects)
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/ui/project-catalog":
			_ = layout.ProjectCatalog(projects, groupID).Render(ctx, w)
		case "/themes":
			_ = ThemesContent(nil).Render(ctx, w)
		case "/tasks/new":
			if r.URL.Query().Has("model_options") || r.URL.Query().Has("agent_options") {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			// Destination refreshes must keep the local copy available while
			// the conversation lookup below is deliberately held.
			if err := NewTaskContent(&models.Project{ID: groupID}, nil, nil, projects...).Render(ctx, w); err != nil {
				t.Error(err)
			}
		case "/chat":
			if r.Header.Get("HX-Request") == "true" {
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				if history.Load() && r.URL.Query().Get("project_id") == "local-one" {
					if hold.Swap(false) {
						waiting <- struct{}{}
						select {
						case <-resume:
						case <-r.Context().Done():
							return
						}
					}
					executions := []models.Execution{{ID: "exec-1", Status: models.ExecCompleted, PromptSent: "Hello", Output: "New reply"}}
					_ = ChatContent(nil, executions, "local-one", nil, nil, nil, false, false, 20).Render(ctx, w)
					return
				}
				_ = SharedChatContent(nil, groupID, projects).Render(ctx, w)
				return
			}
			var page bytes.Buffer
			if err := SharedChat(projects, groupID, nil, projects).Render(ctx, &page); err != nil {
				t.Error(err)
				return
			}
			probe := `<script>window.ditherFrames=[];var originalClear=CanvasRenderingContext2D.prototype.clearRect;CanvasRenderingContext2D.prototype.clearRect=function(){if(this.canvas.closest('[data-thread-empty-stage]')){var f=document.querySelector('.chat-input-shadow-gutter');ditherFrames.push({composerHeight:f.getBoundingClientRect().height,composerTop:f.getBoundingClientRect().top});}return originalClear.apply(this,arguments);};</script>`
			fmt.Fprint(w, strings.Replace(page.String(), "<head>", "<head>"+probe, 1))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer func() { unblock(); server.Close() }()
	runComposerFocusCDP(t, chatNavigationChromePath(t), server.URL+"/chat?project_id="+groupID, "chat-dither-ready", func(b *composerFocusCDP) {
		b.waitFor("composer resolving", `String(document.getElementById('shared-chat-composer')?.inert && !!document.getElementById('shared-chat-form')?.offsetWidth && document.querySelector('[data-thread-empty-stage]')?._ovInit===true)`, "true")
		// Let the avatar load and animation frames run while the conversation lookup is held.
		b.evaluateAwait(`(async function(){var image=new Image();image.src=document.querySelector('[data-thread-empty-stage]').dataset.src;await image.decode();await new Promise(resolve=>setTimeout(resolve,250));return 'ready';})()`)
		if got := b.evaluate(`String(ditherFrames.length)`); got != "0" {
			t.Fatalf("dither animated before composer was visible (%s frames)", got)
		}
		unblock()
		b.waitFor("composer shown", `String(document.querySelector('.chat-input-shadow-gutter').getBoundingClientRect().height>0)`, "true")
		b.waitFor("dither starts after reveal", `String(ditherFrames.length>0)`, "true")
		b.waitFor("all animation origins use visible composer", `String(ditherFrames.every(f=>f.composerHeight>0 && f.composerTop>0))`, "true")

		b.evaluate(`localStorage.setItem('openvibely.lastSettingsSection','/themes#themes');window.destination=document.getElementById('shared-chat-project');'ready'`)
		returnFromSettings := func() {
			b.evaluate(`document.querySelector('.sidebar-aside [data-settings-entry]').click();'settings'`)
			b.waitFor("themes ready", `String(!!document.getElementById('themes-container') && !document.querySelector('.htmx-settling'))`, "true")
			b.click(`#appearance-settings-nav [data-settings-back]`)
		}
		checkComposer := func(draft string) {
			b.waitFor("chat restored", `String(location.pathname === '/chat' && !document.querySelector('.htmx-settling') && !!document.getElementById('shared-chat-form')?.offsetWidth && !document.getElementById('shared-chat-resolution').offsetWidth)`, "true")
			b.waitFor("same destination", `String(destination === document.getElementById('shared-chat-project') && destination.value === 'local-one')`, "true")
			b.waitFor("chat draft", `document.getElementById('shared-chat-input').value`, draft)
		}
		returnFromSettings()
		checkComposer("")

		// Hold the refresh while the user starts a draft in the restored composer.
		history.Store(true)
		hold.Store(true)
		returnFromSettings()
		select {
		case <-waiting:
		case <-b.ctx.Done():
			t.Fatal("background lookup missing")
		}
		checkComposer("")
		b.evaluate(`document.getElementById('shared-chat-input').focus();'focused'`)
		b.typeText("Keep this draft")
		close(resume)
		b.evaluateAwait(`(async()=>{await new Promise(resolve=>setTimeout(resolve,200));return 'done'})()`)
		checkComposer("Keep this draft")
		returnFromSettings()
		checkComposer("Keep this draft")

		b.evaluate(`var input=document.getElementById('shared-chat-input');input.value='';input.dispatchEvent(new Event('input',{bubbles:true}));'cleared'`)
		b.evaluate(`document.addEventListener('htmx:beforeSend',event=>{
            if(event.detail.target?.id==='main-content' && event.detail.requestConfig.path.startsWith('/chat?')) {
                window.visibleDuringLoad=!!document.getElementById('shared-chat-form')?.offsetWidth;
            }
        });'watch'`)
		returnFromSettings()
		b.waitFor("conversation started elsewhere", `String(document.getElementById('chat-page-root')?.innerText.includes('New reply'))`, "true")
		if b.evaluate(`String(window.visibleDuringLoad)`) != "true" {
			t.Fatal("loading the new conversation hid the composer")
		}
	})
}

func TestBrowserFunctional_ChatEmptyStageRecovery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/chat":
			_ = Chat([]models.Project{{ID: "one", Name: "Project"}}, "one", nil, nil, nil, nil, nil, false, false, 20).Render(r.Context(), w)
		case "/first":
			fmt.Fprint(w, `<div data-execution-pair="true">Original prompt</div>`)
		case "/reject":
			w.WriteHeader(http.StatusConflict)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chatNavigationChromePath(t), server.URL+"/chat?project_id=one", "chat-stage-recovery", func(b *composerFocusCDP) {
		b.waitFor("empty chat", `String(!!document.querySelector('[data-thread-empty-stage]')?._ovInit)`, "true")
		got := b.evaluateAwait(`(async () => {
			const root = document.querySelector('#chat-page-root');
			const stage = root.querySelector('[data-thread-empty-stage]');
			const send = path => htmx.ajax('POST', path, {source:'#chat-form', target:'#chat-messages', swap:'beforeend'});
			await send('/setup');
			if (stage.hidden) return 'setup guard';
			await send('/reject');
			if (stage.hidden) return 'first rejection';
			stage.hidden = true;
			await send('/reject');
			if (!stage.hidden) return 'previously hidden stage';
			stage.hidden = false;
			await send('/first');
			const prompt = root.querySelector('[data-execution-pair]');
			if (!stage.hidden || !prompt) return 'first send';
			for (const path of ['/chat/steer', '/queue', '/reject']) {
				await send(path);
				if (!stage.hidden || getComputedStyle(root, '::after').content !== 'none' || prompt.getBoundingClientRect().top < root.getBoundingClientRect().top) return path;
			}
			prompt.remove();
			stage.hidden = false;
			document.addEventListener('htmx:beforeSend', () => {
				root.querySelector('[data-pending-thread-inputs]').innerHTML = '<div data-thread-input-id="one">Steering pending</div>';
			}, {once:true});
			await send('/chat/steer');
			return stage.hidden ? 'ok' : 'pending row';
		})()`)
		if got != "ok" {
			t.Fatalf("unexpected empty stage layout after %s", got)
		}
	})
}
