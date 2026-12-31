package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

func TestBrowserFunctional_PageSideChatAnswersQuestion(t *testing.T) {
	testPageSideChatQuestion(t, false)
}
func TestBrowserFunctional_PageSideChatDiscoversAnalyzeQuestion(t *testing.T) {
	testPageSideChatQuestion(t, true)
}
func testPageSideChatQuestion(t *testing.T, analyze bool) {
	if testing.Short() {
		t.Skip("skipping browser regression in short mode")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome/Chromium executable not found")
	}
	env := setupPluginPages(t)
	in := env.inA
	if analyze {
		createTask(t, env.h, in.ProjectID, "Side chat reference")
	}
	var turn streamingResponseParams
	handle := env.openPage(t, in)
	if !analyze {
		rec := env.do(t, http.MethodPost, "/api/plugin-pages/"+in.ID+"/chat?project_id="+in.ProjectID, "message=hello", map[string]string{"HX-Request": "true", "Content-Type": "application/x-www-form-urlencoded"})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		turn = env.starts[len(env.starts)-1]
	}

	created := make(chan *chatInputRequest, 1)
	runner := `<script>
	(async function() {
		function report(status, message) { return fetch('/browser-result', {method:'POST', headers:{'X-Browser-Status':status}, body:message || status, keepalive:true}); }
		async function waitFor(predicate, message) {
			var deadline = Date.now() + 5000;
			while (Date.now() < deadline) { var v = predicate(); if (v) return v; await new Promise(function(r) { setTimeout(r, 25); }); }
			throw new Error(message);
		}
		var event, card = function() { return event && document.querySelector('#task-thread-messages [data-chat-input-request-id="' + event.input_request.id + '"]'); };
		try {
            var toggle = document.querySelector('[data-page-chat-toggle]');
            var panel = document.getElementById('page-side-chat');
            if (!toggle || !panel || !panel.hidden) throw new Error('shared panel must start collapsed');
            toggle.click();
            if (panel.hidden || toggle.getAttribute('aria-expanded') !== 'true') throw new Error('panel did not open');
            if (!panel.querySelector('form.chat-input-container') || !panel.querySelector('[aria-label="Attach files"]')) throw new Error('shared composer missing');
            var shellFrame = document.documentElement.getAttribute('data-shell-frame');
            document.documentElement.setAttribute('data-shell-frame', '');
            var main = document.getElementById('main-content');
            var composer = panel.querySelector('form.chat-input-container');
            var gutter = composer.closest('.chat-input-shadow-gutter');
            var expectedBottom = main.getBoundingClientRect().bottom - parseFloat(getComputedStyle(main).paddingBottom) - parseFloat(getComputedStyle(gutter).paddingBottom);
            var actualBottom = composer.getBoundingClientRect().bottom;
            if (Math.abs(actualBottom - expectedBottom) > 1) throw new Error('page chat composer bottom differs from task thread layout: ' + actualBottom + ' vs ' + expectedBottom);
            if (Math.abs(panel.getBoundingClientRect().bottom - window.innerHeight) > 1) throw new Error('page chat retains an extra shell bottom gap');
            if (shellFrame === null) document.documentElement.removeAttribute('data-shell-frame');
            else document.documentElement.setAttribute('data-shell-frame', shellFrame);
            if (panel.textContent.includes('uses page context + tools') || panel.textContent.includes('Chat ·')) throw new Error('unexpected panel header');
            toggle.click();
            if (!panel.hidden) throw new Error('panel did not collapse');
            toggle.click();
            if (ANALYZE_TEST) {
                // The empty page conversation must use the owning project's task picker.
                const input = composer.querySelector('[name=message]');
                input.focus();
                document.execCommand('insertText', false, '@');
                const row = await waitFor(() => document.querySelector('#task-mention-dialog[open] [data-selector-active]'), 'page mention picker missing');
                row.click();
                const badge = await waitFor(() => composer.querySelector('[data-task-mention]'), 'page mention missing');
                if (badge.textContent !== 'Side chat reference') throw new Error('wrong page mention '+badge.textContent);
                input.value = '';
                input.dispatchEvent(new Event('input', {bubbles:true}));
            }
			if (!ANALYZE_TEST) await waitFor(function() { return document.querySelector('#task-thread-messages [data-exec-id]'); }, 'side chat history missing');
			if (!ANALYZE_TEST) await waitFor(function() { return Array.from(document.querySelectorAll('#task-thread-messages [data-streaming-resume]')).some(function(el){ return el._sseConnected; }); }, 'running reply did not reconnect after page load');
            if (!ANALYZE_TEST) {
                var html = document.documentElement;
                var oldWidth = html.getAttribute('data-thread-width');
                var oldPanelStyle = panel.getAttribute('style');
                var transcript = panel.querySelector('[data-chat-transcript]');
                var row = transcript.querySelector('[data-exec-id]');
                while (row.parentElement !== transcript) row = row.parentElement;
                for (var mode of ['full', 'focused']) {
                    html.setAttribute('data-thread-width', mode);
                    for (var width of [420, 1000]) {
                        panel.style.setProperty('width', width + 'px', 'important');
                        var messageRect = row.getBoundingClientRect();
                        var composerRect = composer.getBoundingClientRect();
                        if (Math.abs(messageRect.left - composerRect.left) > 1 || Math.abs(messageRect.width - composerRect.width) > 1)
                            throw new Error('horizontal alignment ' + mode + '/' + width + ': message ' + messageRect.left + ',' + messageRect.width + ' composer ' + composerRect.left + ',' + composerRect.width);
                    }
                }
                if (oldWidth === null) html.removeAttribute('data-thread-width'); else html.setAttribute('data-thread-width', oldWidth);
                if (oldPanelStyle === null) panel.removeAttribute('style'); else panel.setAttribute('style', oldPanelStyle);
            }
            if (!ANALYZE_TEST) {
                var streamNode = document.querySelector('#task-thread-messages [data-streaming-resume]');
                var controller = window.openVibelyThreadController, attach = controller.attach, source;
                controller.detach(streamNode); delete streamNode._sseConnected;
                controller.attach = function(){ source = attach.apply(controller,arguments);return source; };
                window._initThreadStreaming(); controller.attach = attach;
                if(!source) throw new Error('reply stream did not attach');
                var closeCount = 0, closeSource = source.close.bind(source);
                source.close = function(){closeCount++;closeSource();};
                var link = document.querySelector('[data-nav-base="/tasks"]');
                link.dispatchEvent(new CustomEvent('htmx:beforeRequest',{bubbles:true,detail:{elt:link},cancelable:true}));
                document.getElementById('main-content').dispatchEvent(new CustomEvent('htmx:beforeSwap',{bubbles:true,detail:{target:document.getElementById('main-content'),shouldSwap:false}}));
                if(closeCount || !streamNode._sseConnected) throw new Error('failed navigation disconnected reply stream');
            }
            if (panel.dataset.overlay === 'true') {
                var close = panel.querySelector('[data-page-chat-close]');
                if (getComputedStyle(close).display === 'none') throw new Error('overlay close hidden');
                close.click();
                if (!panel.hidden) throw new Error('overlay close failed');
                toggle.click();
            }
			event = await (await fetch('/make-question')).json();
			if (ANALYZE_TEST) {
             window.dispatchEvent(new CustomEvent('sse-task-event', {detail:{type:'task_thread_execution_started',task_id:document.getElementById('task-thread-view').dataset.taskId,exec_id:event.exec_id}}));
             await waitFor(function(){return document.querySelector('[data-exec-id="'+event.exec_id+'"]');},'Analyze turn did not load through task-thread event');
            }
            window.dispatchEvent(new CustomEvent('sse-chat-live-event', {detail: event}));
			await waitFor(card, 'question card did not render in side chat');
			card().querySelector('[data-option-label="No"]').click();
			await waitFor(function() { var b = card().querySelector('[data-chat-input-nav="submit"]'); return b && !b.disabled; }, 'submit not enabled');
			card().querySelector('[data-chat-input-nav="submit"]').click();
			await waitFor(function() { return !card(); }, 'card not removed after answer');
            if (!ANALYZE_TEST) {
                document.getElementById('main-content').dispatchEvent(new CustomEvent('htmx:beforeSwap',{bubbles:true,detail:{target:document.getElementById('main-content'),shouldSwap:true}}));
                document.querySelector('[data-page-chat-root]').remove();
                document.getElementById('main-content').dispatchEvent(new CustomEvent('htmx:afterSwap',{bubbles:true,detail:{target:document.getElementById('main-content')}}));
                if(closeCount !== 1) throw new Error('successful view removal did not release reply stream');
            }
			await report('pass');
		} catch (err) { await report('fail', String(err && err.stack || err)); }
	})();
	</script>`

	runner = strings.ReplaceAll(runner, "ANALYZE_TEST", strconv.FormatBool(analyze))
	result := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/browser-result" {
			body, _ := io.ReadAll(io.LimitReader(r.Body, 8192))
			select {
			case result <- r.Header.Get("X-Browser-Status") + ":" + string(body):
			default:
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/make-question" {
			if analyze {
				response, _ := env.bridge(t, in, in.ProjectID, handle, "analyze.request", `{"prompt":"Analyze the selected rows"}`)
				if response.Code != http.StatusOK {
					http.Error(w, response.Body.String(), 500)
					return
				}
				turn = env.starts[len(env.starts)-1]
			}
			pending, err := env.h.chatInputRequests.create(in.ProjectID, turn.ExecID, []chatInputRequestQuestion{{
				ID: "continue", Question: "Continue?", Options: []chatInputRequestOption{{Label: "Yes", Description: "Continue"}, {Label: "No", Description: "Stop"}},
			}})
			if err == nil {
				err = env.h.persistChatInputRequest(bootstrapRequest(r).Context(), pending)
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			created <- pending
			_ = json.NewEncoder(w).Encode(map[string]any{"type": events.ChatUserInputRequested, "project_id": in.ProjectID, "exec_id": turn.ExecID, "input_request": map[string]any{"id": pending.ID, "exec_id": turn.ExecID}})
			return
		}
		recorder := httptest.NewRecorder()
		// The page mention picker looks up people as well as tasks for the signed-in user.
		owner := models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}
		env.e.ServeHTTP(recorder, r.WithContext(models.WithPrincipal(r.Context(), owner)))
		for key, values := range recorder.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(recorder.Code)
		body := recorder.Body.String()
		if r.URL.Path == "/p/"+in.ID {
			body = strings.Replace(body, "</body>", runner+"</body>", 1)
		}
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()

	cmd := exec.Command(chrome,
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-software-rasterizer",
		"--disable-dev-shm-usage", "--disable-extensions", "--no-first-run", "--no-default-browser-check",
		"--window-size=500,768", server.URL+"/p/"+in.ID+"?project_id="+in.ProjectID,
	)
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	defer stopHandlerBrowserProcess(t, cmd)
	select {
	case outcome := <-result:
		require.True(t, strings.HasPrefix(outcome, "pass:"), outcome)
	case <-time.After(30 * time.Second):
		t.Fatal("page side chat question browser test timed out")
	}
	pending := <-created
	mainList := env.do(t, http.MethodGet, "/chat/input-requests?project_id="+in.ProjectID, "", nil).Body.String()
	require.NotContains(t, mainList, pending.ID, "page questions must not appear in project Chat")
	answers, err := env.h.chatInputRequests.wait(t.Context(), pending.ID)
	require.NoError(t, err)
	require.Equal(t, "No", answers[0].Label)
}
