package pages

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_ChatNavigationStateAndActiveStreamInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	htmxJS, err := os.ReadFile(filepath.Join("..", "components", "testdata", "htmx-2.0.11.min.js"))
	if err != nil {
		t.Fatalf("read pinned HTMX fixture: %v", err)
	}

	performanceScripts := `<script src="` + static.URL("conversation-renderer.js") + `"></script><script src="` + static.URL("task-mentions.js") + `"></script><script src="` + static.URL("chat-input-requests.js") + `"></script><script src="` + static.URL("thread-navigation.js") + `"></script><script src="` + static.URL("chat-virtual-list.js") + `"></script>`

	history := make([]models.Execution, 0, 14)
	for i := 0; i < 14; i++ {
		history = append(history, models.Execution{
			ID:         fmt.Sprintf("history-%02d", i),
			Status:     models.ExecCompleted,
			PromptSent: strings.Repeat(fmt.Sprintf("user-%02d ", i), 8),
			Output:     "",
			StartedAt:  time.Unix(int64(i+1), 0),
		})
	}

	var stateMu sync.Mutex
	persistedOutput := ""
	streamOffsets := make([]int, 0, 8)
	latestConnection := 0
	growthRelease := make(chan struct{})
	var releaseGrowth sync.Once

	renderChatFragment := func() string {
		stateMu.Lock()
		output := persistedOutput
		stateMu.Unlock()
		currentHistory := append([]models.Execution(nil), history...)
		if output != "" {
			currentHistory = append(currentHistory, models.Execution{
				ID:         "exec-live",
				Status:     models.ExecRunning,
				PromptSent: "stream this response",
				Output:     output,
				StartedAt:  time.Unix(100, 0),
			})
		}
		var rendered bytes.Buffer
		if err := ChatContent(nil, currentHistory, "project-browser", nil, nil, nil, false, false, 30).Render(context.Background(), &rendered); err != nil {
			t.Fatalf("render production ChatContent: %v", err)
		}
		return rendered.String()
	}

	runner := `<script>
window.requestAnimationFrame = function(callback) { return setTimeout(callback, 0); };
window.cancelAnimationFrame = function(handle) { clearTimeout(handle); };
window.renderChatMarkdown = function(text) {
  var div = document.createElement('div');
  div.textContent = String(text || '');
  return div.innerHTML;
};
window.renderChatMarkdownAsync = null;
window.addCodeCopyButtons = function() {};
window.addEventListener('DOMContentLoaded', function() {
	  function fail(message) { throw new Error(message); }
  function wait(ms) { return new Promise(function(resolve) { setTimeout(resolve, ms); }); }
  function waitFor(check, label, timeout) {
    var started = performance.now();
    return new Promise(function(resolve, reject) {
      function poll() {
        try { if (check()) { resolve(); return; } } catch (error) { reject(error); return; }
        if (performance.now() - started > (timeout || 4000)) { reject(new Error('timed out waiting for ' + label)); return; }
        setTimeout(poll, 10);
      }
      poll();
    });
  }
  function messages() { return document.getElementById('chat-messages'); }
  function bottomDistance() { var el = messages(); return el.scrollHeight - el.scrollTop - el.clientHeight; }
	  function attachmentSession() { var input = document.querySelector('#chat-form input[name="attachment_session_id"]'); return input && input.value; }
	  function attachmentSessionAttribute() { var input = document.querySelector('#chat-form input[name="attachment_session_id"]'); return input && input.getAttribute('value'); }
  function attachmentVisible() { var row = document.querySelector('#chat-form [data-pending-attachment="true"]'); return row && row.textContent.indexOf('pending.txt') !== -1; }
	  function streamNode() { return document.getElementById('streaming-message-exec-live'); }
	  function rawStream() { var node = streamNode(); return node ? (node.getAttribute('data-raw-content') || '') : ''; }
  function waitForChat(stage) { return waitFor(function() { return document.getElementById('chat-page-root') && messages() && messages().style.visibility !== 'hidden'; }, stage + ' Chat restoration'); }
  function waitForOther() { return waitFor(function() { return document.getElementById('other-page'); }, 'other page'); }
	  function assertComposerState(stage) {
	    if (attachmentSession() !== 'session-browser' || attachmentSessionAttribute() !== 'session-browser' || !attachmentVisible()) fail(stage + ' lost pending attachment state: session=' + attachmentSession() + '; attribute=' + attachmentSessionAttribute());
    var draft = document.getElementById('message-input');
    if (!draft || draft.value !== 'unsent browser draft') fail(stage + ' lost composer draft');
  }
  function reportResult(status, message) {
    return fetch('/browser-result?status=' + encodeURIComponent(status) + '&message=' + encodeURIComponent(message || ''), {method: 'POST'}).catch(function() {});
  }
  function markFailure(error) {
    var message = String(error && error.stack || error);
    var root = document.getElementById('chat-page-root') || document.getElementById('other-page') || document.body;
    root.setAttribute('data-test-result', 'fail');
    root.setAttribute('data-test-error', message);
    reportResult('fail', message);
  }

  (async function() {
    await reportResult('progress', 'runner-started');
    if (window.initializeChatTranscriptScroll) {
      await reportResult('progress', 'initializing-chat');
      await window.initializeChatTranscriptScroll();
      await reportResult('progress', 'initialized-chat');
    }
    await waitForChat('initial');
	    await reportResult('progress', 'initial-chat-ready');
	    if (bottomDistance() > 1) fail('direct Chat load did not settle at true bottom: ' + bottomDistance());

	    var fileInput = document.getElementById('chat-form-file-input');
    var transfer = new DataTransfer();
    transfer.items.add(new File(['pending'], 'pending.txt', {type: 'text/plain'}));
    fileInput.files = transfer.files;
    fileInput.dispatchEvent(new Event('change', {bubbles: true}));
    await reportResult('progress', 'attachment-upload-dispatched');
	    await waitFor(function() { return attachmentSession() === 'session-browser' && attachmentSessionAttribute() === 'session-browser' && attachmentVisible(); }, 'pending attachment upload');
    await reportResult('progress', 'attachment-uploaded');

    var draft = document.getElementById('message-input');
    var draftKey = 'openvibely-chat-draft-project-browser';
    draft.value = 'still typing';
    draft.dispatchEvent(new Event('input', {bubbles: true}));
    if (localStorage.getItem('chat-draft-project-browser') !== null || sessionStorage.getItem(draftKey) !== draft.value) fail('typing should save only in this tab');
    draft.dispatchEvent(new Event('blur'));
    if (sessionStorage.getItem(draftKey) !== draft.value) fail('blur lost pending text');
    ovThreadDrafts.save(ovThreadDrafts.chat('project-browser'), 'other view');
    draft.dispatchEvent(new Event('blur'));
    if (sessionStorage.getItem(draftKey) !== 'other view') fail('blur overwrote a newer draft without an edit');
    // The document paste handler inserts text after the editor receives paste.
    draft.dispatchEvent(new Event('paste', {bubbles: true}));
    draft.value = 'pasted text';
    draft.dispatchEvent(new Event('input', {bubbles: true}));
    await new Promise(function(resolve) { setTimeout(resolve, 0); });
    if (sessionStorage.getItem(draftKey) !== draft.value) fail('paste did not save the inserted text');
    draft.dispatchEvent(new Event('paste', {bubbles: true}));
    draft.value = 'accepted';
    draft.dispatchEvent(new Event('input', {bubbles: true}));
    draft.value = '';
    draft.dispatchEvent(new Event('input', {bubbles:true}));
    await new Promise(function(resolve) { setTimeout(resolve, 0); });
    if (sessionStorage.getItem(draftKey) !== null) fail('paste callback resurrected an accepted draft');
    // The mention handler intercepts paste before it reaches the editor.
    draft.focus();
    var clipboard = new DataTransfer();
    clipboard.setData('text/plain', 'Example');
    clipboard.setData('application/x-openvibely-task-mentions', '[Example](ov://task/project-browser/abc)');
    draft.dispatchEvent(new ClipboardEvent('paste', {bubbles: true, cancelable: true, clipboardData: clipboard}));
    if (draft.value !== '[Example](ov://task/abc)') fail('mention paste lost the task reference');
    if (sessionStorage.getItem(draftKey) !== draft.value) fail('mention paste did not save immediately');
    draft.value = 'unsent browser draft';
    draft.dispatchEvent(new Event('input', {bubbles: true}));

    window.dispatchEvent(new CustomEvent('sse-chat-live-event', {detail: {
      type: 'chat_new_message', project_id: 'project-browser', exec_id: 'exec-live', message: 'stream this response', queued: false
    }}));
    await waitFor(function() { return rawStream() === 'hé'; }, 'first live-created stream chunk');
    var liveNode = streamNode();
    if (!liveNode || liveNode.getAttribute('data-streaming-resume') !== 'true' || liveNode.getAttribute('data-initial-byte-length') !== '3') {
      fail('live-created stream did not persist resumable UTF-8 state');
    }
    messages().scrollTop = messages().scrollHeight;

    await window.openVibelyNavigate('/other');
    await waitForOther();
    await window.openVibelyNavigate('/chat?project_id=project-browser');
	    await waitForChat('direct in-app return');
	    assertComposerState('direct in-app return');
    if (document.getElementById('message-input') !== draft) fail('direct return replaced the retained editor');
	    await waitFor(function() { return rawStream() === 'héllo'; }, 'offset-aware direct-return stream catch-up');
    if (streamNode().getAttribute('data-initial-byte-length') !== '6') fail('direct-return stream offset was not advanced to six UTF-8 bytes');
    if (bottomDistance() > 1) fail('direct in-app return did not restore pinned bottom: ' + bottomDistance());

    await window.openVibelyNavigate('/other');
    await waitForOther();
    history.back();
	    await waitForChat('first Back');
	    assertComposerState('Back restoration');
	    await waitFor(function() { return bottomDistance() <= 1; }, 'pinned Back bottom reconciliation');
    if (bottomDistance() > 1) fail('Back restoration did not return to true bottom: ' + bottomDistance());
    window.dispatchEvent(new CustomEvent('sse-chat-live-event', {detail: {
      type: 'mixture_progress', project_id: 'project-browser', exec_id: 'exec-live', message: 'history handler restored'
    }}));
    await waitFor(function() {
      var progress = document.getElementById('mixture-progress-exec-live');
      return progress && progress.textContent === 'history handler restored';
    }, 'Chat live-event handler reattachment after Back');
    history.forward();
    await waitForOther();
    history.back();
	    await waitForChat('Forward/Back');
	    await waitFor(function() { return bottomDistance() <= 1; }, 'Forward/Back bottom reconciliation');
	    assertComposerState('Forward/Back restoration');

    var readingMessages = messages();
    readingMessages.dispatchEvent(new WheelEvent('wheel', {deltaY: -160, bubbles: true}));
    readingMessages.scrollTop = 80;
    readingMessages.dispatchEvent(new Event('scroll'));
    await waitFor(function() { return window._chatPageTracker && window._chatPageTracker.userScrolledUp; }, 'upward scroll intent');
	    var readingState = window.getChatTranscriptScrollState('chat-scroll-project-browser');
	    if (!readingState || Math.abs(readingState.scrollTop - 80) > 2 || !readingState.userScrolledUp) fail('upward reading state was not saved before navigation: ' + JSON.stringify(readingState));
	    if (window.hasChatSendScrollIntent && window.hasChatSendScrollIntent('chat-messages')) fail('unexpected pending send-scroll intent before reading-state navigation');
	    await reportResult('progress', 'reading-state=' + JSON.stringify(readingState));
	    await window.openVibelyNavigate('/other');
	    await waitForOther();
	    // A queued scroll from the last wheel gesture can arrive after parking.
	    readingMessages.dispatchEvent(new Event('scroll'));
	    var awayReadingState = window.getChatTranscriptScrollState('chat-scroll-project-browser');
	    if (!awayReadingState || !awayReadingState.userScrolledUp || Math.abs(awayReadingState.scrollTop - 80) > 2) fail('navigation-away capture overwrote reading state: ' + JSON.stringify(awayReadingState));
	    history.back();
	    await waitForChat('scrolled-up Back');
	    await waitFor(function() { return Math.abs(messages().scrollTop - 80) <= 2; }, 'scrolled-up Back position reconciliation', 2500);
	    assertComposerState('scrolled-up Back restoration');
	    var restoredTop = messages().scrollTop;
	    if (Math.abs(restoredTop - 80) > 2) fail('scrolled-up Back restoration moved reading position: ' + restoredTop + '; state=' + JSON.stringify(window.getChatTranscriptScrollState('chat-scroll-project-browser')) + '; trackerUp=' + !!(window._chatPageTracker && window._chatPageTracker.userScrolledUp));

    await fetch('/release-growth', {method: 'POST'});
    await waitFor(function() { return rawStream().length > 500; }, 'post-restoration stream growth');
    await wait(150);
    if (Math.abs(messages().scrollTop - restoredTop) > 2) fail('stream growth overrode intentional upward reading position: ' + messages().scrollTop + ' vs ' + restoredTop);

    var submittedDraft = document.getElementById('message-input');
    submittedDraft.value = 'submitted browser draft';
    submittedDraft.dispatchEvent(new Event('input', {bubbles: true}));
    var submittedForm = document.getElementById('chat-form');
    var nested = submittedForm.querySelector('button');
    nested.dispatchEvent(new CustomEvent('htmx:afterRequest', {bubbles:true, detail:{elt:nested, successful:true, xhr:{responseText:'ok'}}}));
    if (sessionStorage.getItem(draftKey) !== 'submitted browser draft') fail('nested action cleared the reply');
    // The composer captures the draft on the request before clearing an accepted send.
    var xhr = {status: 200, responseText: '<div>accepted</div>', getResponseHeader: function() { return null; }};
    submittedForm.dispatchEvent(new CustomEvent('htmx:beforeRequest', {bubbles: true, detail: {elt: submittedForm, xhr: xhr}}));
    submittedForm.dispatchEvent(new CustomEvent('htmx:afterRequest', {bubbles: true, detail: {
      elt: submittedForm, successful: true, xhr: xhr
    }}));
    if (submittedDraft.value !== '' || sessionStorage.getItem(draftKey) !== null) {
      fail('successful send did not clear the live and saved draft');
    }

    submittedDraft.value = 'first reply';
    submittedDraft.dispatchEvent(new Event('input', {bubbles: true}));
    var pending = {status: 200, responseText: 'accepted', getResponseHeader: () => null};
    submittedForm.dispatchEvent(new CustomEvent('htmx:beforeRequest', {detail: {elt: submittedForm, xhr: pending}}));
    submittedDraft.value = 'newer reply';
    submittedDraft.dispatchEvent(new Event('input', {bubbles: true}));
    submittedForm.dispatchEvent(new CustomEvent('htmx:afterRequest', {detail: {elt: submittedForm, successful: true, xhr: pending}}));
    if (submittedDraft.value !== 'newer reply' || sessionStorage.getItem(draftKey) !== 'newer reply') fail('late send cleared newer edits');

    var root = document.getElementById('chat-page-root');
    root.setAttribute('data-test-result', 'pass');
    await reportResult('pass', '');
  })().catch(markFailure);
});
</script>`

	style := `<style>
html, body, #main-content { height: 100%; margin: 0; }
#chat-page-root { height: 620px; }
#chat-messages { display: block; height: 260px; flex: none; overflow-y: auto; }
#chat-messages > [data-execution-pair="true"] { min-height: 92px; display: block; }
	.chat-stream-content { white-space: pre-wrap; overflow-wrap: anywhere; max-width: 420px; }
	#chat-form-attachments-preview.hidden { display: none; }
#other-page { height: 400px; }
.hidden { display: none !important; }
</style>`

	var server *httptest.Server
	browserResult := make(chan string, 32)
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/htmx-2.0.11.min.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write(htmxJS)
		case "/chat":
			fragment := renderChatFragment()
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.Header.Get("HX-Request") == "true" {
				_, _ = w.Write([]byte(fragment))
				return
			}
			doc := `<!doctype html><html><head><meta charset="utf-8"><script src="/htmx-2.0.11.min.js"></script><script src="/static/page-navigation.js"></script><script src="` + static.URL("retry.js") + `"></script><script src="` + static.URL("live-transport.js") + `"></script>` + performanceScripts + style + runner + `</head><body><main id="main-content">` + fragment + `</main></body></html>`
			_, _ = w.Write([]byte(doc))
		case "/other":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<div id="other-page"><span hidden data-openvibely-page-title="Other - OpenVibely"></span><h1>Other</h1></div>`))
		case "/chat/attachments":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"session_id":  "session-browser",
				"attachments": []map[string]any{{"filename": "pending.txt", "size": 7}},
			})
		case "/events/ws":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			streamCtx, stop := context.WithCancel(r.Context())
			defer stop()
			_ = wsjson.Write(streamCtx, conn, map[string]any{"event": "ready"})
			subs := map[string]context.CancelFunc{}
			for {
				var cmd struct {
					Op     string `json:"op"`
					ID     string `json:"id"`
					Offset int    `json:"offset"`
				}
				if wsjson.Read(streamCtx, conn, &cmd) != nil {
					return
				}
				if cmd.Op == "unsubscribe" {
					if cancel := subs[cmd.ID]; cancel != nil {
						cancel()
						delete(subs, cmd.ID)
					}
					continue
				}
				if cmd.Op != "execution" {
					continue
				}
				offset, id := cmd.Offset, cmd.ID
				stateMu.Lock()
				streamOffsets = append(streamOffsets, offset)
				latestConnection++
				connection := latestConnection
				stateMu.Unlock()
				subctx, cancel := context.WithCancel(streamCtx)
				subs[id] = cancel
				go func() {
					writeChunk := func(chunk string) {
						stateMu.Lock()
						if len(persistedOutput) == offset {
							persistedOutput += chunk
						}
						stateMu.Unlock()
						_ = wsjson.Write(subctx, conn, map[string]any{"id": id, "event": "message", "data": chunk, "start": offset, "offset": offset + len(chunk)})
					}
					switch offset {
					case 0:
						writeChunk("hé")
					case 3:
						writeChunk("llo")
					default:
						select {
						case <-growthRelease:
							stateMu.Lock()
							isLatest := connection == latestConnection
							stateMu.Unlock()
							if isLatest && subctx.Err() == nil {
								writeChunk(strings.Repeat(" growth", 140))
							}
						case <-subctx.Done():
						}
					}
				}()
			}

		case "/release-growth":
			releaseGrowth.Do(func() { close(growthRelease) })
			w.WriteHeader(http.StatusNoContent)
		case "/browser-result":
			result := r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			select {
			case browserResult <- result:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
		case "/chat/composer-action":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<button id="chat-form-primary-action" type="submit">Send</button>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stdoutPath := filepath.Join(t.TempDir(), "chat-navigation.html")
	stderrPath := filepath.Join(t.TempDir(), "chat-navigation.stderr")
	stdoutFile, err := os.Create(stdoutPath)
	if err != nil {
		t.Fatalf("create Chrome stdout: %v", err)
	}
	defer stdoutFile.Close()
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatalf("create Chrome stderr: %v", err)
	}
	defer stderrFile.Close()

	cmd := exec.Command(chrome,
		"--headless=new",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-software-rasterizer",
		"--disable-dev-shm-usage",
		"--disable-background-networking",
		"--disable-background-timer-throttling",
		"--no-first-run",
		"--no-default-browser-check",

		server.URL+"/chat?project_id=project-browser",
	)
	cmd.Stdout = stdoutFile
	cmd.Stderr = stderrFile
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome Chat navigation fixture: %v", err)
	}

	var outcome string
	lastProgress := "none"
	deadline := time.After(30 * time.Second)
	for outcome == "" {
		select {
		case result := <-browserResult:
			if strings.HasPrefix(result, "progress:") {
				lastProgress = strings.TrimPrefix(result, "progress:")
				continue
			}
			outcome = result
		case <-deadline:
			outcome = "fail:timed out waiting for browser result callback; last progress=" + lastProgress
		}
	}
	stopBrowserProcess(cmd)

	if outcome != "pass:" {
		stderr, _ := os.ReadFile(stderrPath)
		if len(stderr) > 8000 {
			stderr = stderr[len(stderr)-8000:]
		}
		t.Fatalf("real HTMX Chat navigation fixture failed: %s\nLast browser progress: %s\nChrome stderr tail:\n%s", outcome, lastProgress, stderr)
	}

	stateMu.Lock()
	offsets := append([]int(nil), streamOffsets...)
	stateMu.Unlock()
	if !containsInt(offsets, 0) || !containsInt(offsets, 3) || !containsInt(offsets, 6) {
		t.Fatalf("stream reconnect offsets = %v, want live-created 0 then UTF-8 resume offsets 3 and 6", offsets)
	}
}

func TestBrowserFunctional_ChatActionsDropdownRuntimeInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	htmxJS, err := os.ReadFile(filepath.Join("..", "components", "testdata", "htmx-2.0.11.min.js"))
	if err != nil {
		t.Fatalf("read pinned HTMX fixture: %v", err)
	}

	for _, runtime := range []string{"web", "desktop"} {
		runtime := runtime
		t.Run(runtime, func(t *testing.T) {
			runChatActionsDropdownInChrome(t, chrome, htmxJS, runtime)
		})
	}
}

func layoutStyleBlocks(t *testing.T, html string) string {
	t.Helper()
	var styles strings.Builder
	for rest := html; ; {
		start := strings.Index(rest, "<style>")
		if start < 0 {
			break
		}
		end := strings.Index(rest[start:], "</style>")
		if end < 0 {
			t.Fatal("could not find end of production layout CSS")
		}
		end += start + len("</style>")
		styles.WriteString(rest[start:end])
		rest = rest[end:]
	}
	if styles.Len() == 0 {
		t.Fatal("could not isolate production layout CSS")
	}
	return styles.String()
}

func extractChatLayoutInteractions(t *testing.T, html string) string {
	t.Helper()
	marker := strings.Index(html, "function handleDropdownToggle(event)")
	if marker < 0 {
		t.Fatal("could not find production dropdown controller")
	}
	start := strings.LastIndex(html[:marker], "<script>")
	end := strings.Index(html[marker:], "</script>")
	if start < 0 || end < 0 {
		t.Fatal("could not isolate production layout interaction script")
	}
	return html[start+len("<script>") : marker+end]
}

func runChatActionsDropdownInChrome(t *testing.T, chrome string, htmxJS []byte, runtime string) {
	t.Helper()

	baseContext := context.Background()
	if runtime == "desktop" {
		baseContext = layout.WithDesktopMode(baseContext, true)
	}
	var base bytes.Buffer
	if err := layout.Base("Chat actions fixture", nil, "project-actions").Render(baseContext, &base); err != nil {
		t.Fatalf("render production layout: %v", err)
	}
	baseHTML := base.String()
	productionStyle := layoutStyleBlocks(t, baseHTML)
	var confirmation bytes.Buffer
	if err := layout.ConfirmationDialog().Render(context.Background(), &confirmation); err != nil {
		t.Fatal(err)
	}
	navigationScript := extractChatLayoutInteractions(t, baseHTML)
	performanceScripts := `<script src="` + static.URL("chat-input-requests.js") + `"></script><script src="` + static.URL("thread-navigation.js") + `"></script><script src="` + static.URL("chat-virtual-list.js") + `"></script>`

	var renderedChat bytes.Buffer
	if err := ChatContent(nil, nil, "project-actions", nil, nil, nil, false, false, 30).Render(context.Background(), &renderedChat); err != nil {
		t.Fatalf("render production ChatContent: %v", err)
	}
	chatFragment := renderedChat.String()

	runner := `<script>
window.requestAnimationFrame = function(callback) { return setTimeout(callback, 0); };
window.cancelAnimationFrame = function(handle) { clearTimeout(handle); };
window.renderChatMarkdown = function(text) {
  var div = document.createElement('div');
  div.textContent = String(text || '');
  return div.innerHTML;
};
window.renderChatMarkdownAsync = null;
window.addCodeCopyButtons = function() {};
window.addEventListener('DOMContentLoaded', function() {
  function fail(message) { throw new Error(message); }
  function wait(ms) { return new Promise(function(resolve) { setTimeout(resolve, ms); }); }
  function waitFor(check, label, timeout) {
    var started = performance.now();
    return new Promise(function(resolve, reject) {
      function poll() {
        try {
          if (check()) { resolve(); return; }
        } catch (error) {
          reject(error);
          return;
        }
        if (performance.now() - started > (timeout || 5000)) {
          reject(new Error('timed out waiting for ' + label));
          return;
        }
        setTimeout(poll, 10);
      }
      poll();
    });
  }
  function root() { return document.getElementById('chat-page-root'); }
  function dropdown() { return document.querySelector('[data-chat-actions-dropdown]'); }
  function trigger() { return document.querySelector('[data-chat-actions-dropdown] [aria-controls="chat-actions-menu"]'); }
  function menu() { return document.getElementById('chat-actions-menu'); }
  function clearItem() { return document.querySelector('[data-chat-actions-dropdown] [role="menuitem"]'); }
  function isVisible() {
    var currentMenu = menu();
    if (!currentMenu) return false;
    var styles = getComputedStyle(currentMenu);
    return styles.visibility !== 'hidden' && styles.opacity !== '0' && styles.pointerEvents !== 'none';
  }
  function assertClosed(stage) {
    var currentRoot = root();
    var currentDropdown = dropdown();
    var currentTrigger = trigger();
    var currentMenu = menu();
    if (!currentRoot || !currentDropdown || !currentTrigger || !currentMenu) fail(stage + ' lost Chat actions controls');
    if (currentDropdown.hasAttribute('data-chat-actions-open')) fail(stage + ' left the explicit open state set');
    if (currentTrigger.getAttribute('aria-expanded') !== 'false') fail(stage + ' left aria-expanded open');
    if (isVisible()) fail(stage + ' left the menu visible');
    if (document.activeElement && currentMenu.contains(document.activeElement)) fail(stage + ' left focus inside the hidden menu');
  }
  function assertOpen(stage) {
    var currentRoot = root();
    var currentDropdown = dropdown();
    var currentTrigger = trigger();
    if (!currentRoot || !currentDropdown || !currentTrigger || !isVisible()) fail(stage + ' did not open the menu');
    if (currentDropdown.getAttribute('data-chat-actions-open') !== 'true') fail(stage + ' did not set explicit open state');
    if (currentTrigger.getAttribute('aria-expanded') !== 'true') fail(stage + ' did not update aria-expanded');
  }
  function key(target, value) {
    var event = new KeyboardEvent('keydown', {key: value, bubbles: true, cancelable: true});
    target.dispatchEvent(event);
    // Untrusted key events do not perform the browser's native button activation.
    if (!event.defaultPrevented && target.matches('button') && (value === 'Enter' || value === ' ')) target.click();
  }
  function mouseClick(target) {
    if (!target) fail('mouse click target is missing');
    target.focus();
    var pointerInit = {bubbles: true, cancelable: true, view: window, button: 0, buttons: 1};
    if (typeof PointerEvent === 'function') target.dispatchEvent(new PointerEvent('pointerdown', pointerInit));
    target.dispatchEvent(new MouseEvent('mousedown', pointerInit));
    target.dispatchEvent(new MouseEvent('mouseup', pointerInit));
    if (typeof PointerEvent === 'function') target.dispatchEvent(new PointerEvent('pointerup', pointerInit));
    target.dispatchEvent(new MouseEvent('click', {bubbles: true, cancelable: true, view: window, button: 0, buttons: 0}));
  }
  function reportResult(status, message) {
    return fetch('/browser-result?status=' + encodeURIComponent(status) + '&message=' + encodeURIComponent(message || ''), {method: 'POST'}).catch(function() {});
  }
  function markFailure(error) {
    var message = String(error && error.stack || error);
    var currentRoot = root() || document.body;
    currentRoot.setAttribute('data-test-result', 'fail');
    currentRoot.setAttribute('data-test-error', message);
    reportResult('fail', message);
  }

  (async function() {
    var reloadStage = sessionStorage.getItem('chat-actions-reload-stage');
    await waitFor(function() { return root() && trigger() && menu(); }, reloadStage ? 'reloaded Chat actions controls' : 'initial Chat actions controls');
    trigger().focus();
    await wait(30);
    assertClosed(reloadStage ? 'reload startup focus' : 'startup focus');

    if (!reloadStage) {
      mouseClick(trigger());
      await wait(30);
      assertOpen('mouse activation');
      mouseClick(trigger());
      await wait(30);
      assertClosed('mouse close');
      if (document.activeElement !== trigger()) fail('mouse close did not restore focus to the trigger');

      key(trigger(), 'Enter');
      await wait(30);
      assertOpen('Enter activation');
      menu().querySelector('[role="menuitem"]').focus();
      key(menu().querySelector('[role="menuitem"]'), 'Escape');
      await wait(30);
      assertClosed('Escape from menu item');
      if (document.activeElement !== trigger()) fail('Escape from menu item did not restore focus to the trigger');

      key(trigger(), ' ');
      await wait(30);
      assertOpen('Space activation');
      key(trigger(), 'Escape');
      await wait(30);
      assertClosed('Escape from trigger');
      if (document.activeElement !== trigger()) fail('Escape from trigger did not retain focus on the trigger');

      window.confirm = function() { throw new Error('native confirm must not be called'); };
      mouseClick(trigger());
      await wait(40);
      clearItem().click();
      var modal = document.getElementById('clear_chat_confirm_modal');
      await waitFor(function() { return modal.open; }, 'app confirmation');
      if (!modal.hasAttribute('data-destructive-confirm-dialog')) fail('not the standard destructive modal');
      if (modal.querySelector('h3').textContent !== 'Clear Chat' || !modal.querySelector('h3').classList.contains('text-error')) fail('wrong destructive title');
      var accept = modal.querySelector('[data-confirm-accept]');
      if (!accept.classList.contains('btn-error') || accept.textContent !== 'Clear Chat') fail('wrong destructive action');
      if (!modal.querySelector('.bg-base-200').textContent.includes('permanently deleted')) fail('missing deletion warning');
      modal.querySelector('[autofocus]').click();
      await wait(100);
      var historyCount = await fetch('/chat-history-count').then(function(response) { return response.text(); });
      if (historyCount !== '0') fail('cancelled clear action issued a request');
      clearItem().click();
      await waitFor(function() { return modal.open; }, 'second app confirmation');
      modal.querySelector('[data-confirm-accept]').click();
      modal.querySelector('[data-confirm-accept]').click();
      await wait(150);
      historyCount = await fetch('/chat-history-count').then(function(response) { return response.text(); });
      if (historyCount !== '1') fail('confirmed clear action must issue exactly one request: ' + historyCount);
      for (var dismissal of ['escape', 'close', 'backdrop']) {
        clearItem().click();
        await waitFor(function() { return modal.open; }, 'reopened confirmation');
        if (dismissal === 'escape') key(modal, 'Escape');
        else if (dismissal === 'close') modal.querySelector('.ov-modal-close').click();
        else modal.querySelector('.modal-backdrop button').click();
        await wait(60);
        if (modal.open) fail('confirmation remained open after ' + dismissal);
      }
      historyCount = await fetch('/chat-history-count').then(function(response) { return response.text(); });
      if (historyCount !== '1') fail('dismissal reused an earlier confirmation');
      document.body.dispatchEvent(new Event('pointerdown', {bubbles: true}));
      await wait(30);
      assertClosed('outside close after cancelled confirmation');

      mouseClick(trigger());
      await wait(30);
      assertOpen('navigation setup');
      await window.openVibelyNavigate('/other');
      await waitFor(function() { return document.getElementById('other-page'); }, 'other page');
      history.back();
      await waitFor(function() { return root() && trigger() && menu(); }, 'history-back Chat');
      await wait(100);
      assertClosed('history-back restoration');
      sessionStorage.setItem('chat-actions-reload-stage', 'pending');
      location.reload();
      return;
    }

    sessionStorage.removeItem('chat-actions-reload-stage');
    key(trigger(), 'Enter');
    await wait(30);
    assertOpen('post-reload Enter activation');
    key(trigger(), 'Escape');
    await wait(30);
    assertClosed('post-reload Escape');
    if (document.activeElement !== trigger()) fail('post-reload Escape did not retain focus on the trigger');
    root().setAttribute('data-test-result', 'pass');
    await reportResult('pass', 'runtime=' + document.documentElement.getAttribute('data-openvibely-runtime'));
  })().catch(markFailure);
});
</script>`

	fixtureStyle := `<style>
html, body, #main-content { height: 100%; margin: 0; }
.dropdown-content { display: none; visibility: hidden; opacity: 0; pointer-events: none; }
.dropdown:focus-within > .dropdown-content, .dropdown.dropdown-open > .dropdown-content { display: block; }
.hidden { display: none !important; }
</style>`

	var stateMu sync.Mutex
	historyRequests := 0
	browserResult := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/htmx-2.0.11.min.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write(htmxJS)
		case "/chat":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.Header.Get("HX-Request") == "true" {
				_, _ = w.Write([]byte(chatFragment))
				return
			}
			doc := `<!doctype html><html lang="en" data-theme="dark" data-openvibely-runtime="` + runtime + `"><head><meta charset="utf-8"><script src="/htmx-2.0.11.min.js"></script><script src="/static/page-navigation.js"></script><script>` + navigationScript + `</script><script src="` + static.URL("retry.js") + `"></script><script src="` + static.URL("live-transport.js") + `"></script>` + performanceScripts + productionStyle + fixtureStyle + runner + `</head><body><main id="main-content">` + chatFragment + `</main>` + confirmation.String() + `</body></html>`
			_, _ = w.Write([]byte(doc))
		case "/other":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<div id="other-page"><span hidden data-openvibely-page-title="Other - OpenVibely"></span><h1>Other</h1></div>`))
		case "/chat/history":
			stateMu.Lock()
			historyRequests++
			stateMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/chat-history-count":
			stateMu.Lock()
			count := historyRequests
			stateMu.Unlock()
			_, _ = fmt.Fprintf(w, "%d", count)
		case "/chat/composer-action":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<button id="chat-form-primary-action" type="submit">Send</button>`))
		case "/browser-result":
			result := r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			select {
			case browserResult <- result:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stdoutPath := filepath.Join(t.TempDir(), "chat-actions.html")
	stderrPath := filepath.Join(t.TempDir(), "chat-actions.stderr")
	stdoutFile, err := os.Create(stdoutPath)
	if err != nil {
		t.Fatalf("create Chrome stdout: %v", err)
	}
	defer stdoutFile.Close()
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatalf("create Chrome stderr: %v", err)
	}
	defer stderrFile.Close()

	cmd := exec.Command(chrome,
		"--headless=new",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-software-rasterizer",
		"--disable-dev-shm-usage",
		"--disable-background-networking",
		"--disable-background-timer-throttling",
		"--no-first-run",
		"--no-default-browser-check",

		server.URL+"/chat?project_id=project-actions",
	)
	cmd.Stdout = stdoutFile
	cmd.Stderr = stderrFile
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome Chat actions fixture: %v", err)
	}

	var outcome string
	lastProgress := "none"
	deadline := time.After(45 * time.Second)
	for outcome == "" {
		select {
		case result := <-browserResult:
			if strings.HasPrefix(result, "progress:") {
				lastProgress = strings.TrimPrefix(result, "progress:")
				continue
			}
			outcome = result
		case <-deadline:
			outcome = "fail:timed out waiting for browser result callback; last progress=" + lastProgress
		}
	}
	stopBrowserProcess(cmd)

	if !strings.HasPrefix(outcome, "pass:") {
		stderr, _ := os.ReadFile(stderrPath)
		if len(stderr) > 8000 {
			stderr = stderr[len(stderr)-8000:]
		}
		t.Fatalf("real Chat actions runtime fixture failed for %s: %s\nLast browser progress: %s\nChrome stderr tail:\n%s", runtime, outcome, lastProgress, stderr)
	}

	stateMu.Lock()
	defer stateMu.Unlock()
	if historyRequests != 1 {
		t.Fatalf("expected one confirmed Chat clear request, got %d in %s runtime", historyRequests, runtime)
	}
}

func chatNavigationChromePath(t *testing.T) string {
	t.Helper()
	if os.Getenv("OPENVIBELY_SKIP_BROWSER_TESTS") == "1" {
		t.Skip("browser tests run in an isolated CI step")
	}
	chrome := "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	if _, err := os.Stat(chrome); err == nil {
		return chrome
	}
	for _, candidate := range []string{"google-chrome", "chromium", "chromium-browser"} {
		if resolved, err := exec.LookPath(candidate); err == nil {
			return resolved
		}
	}
	t.Skip("Chrome or Chromium is required for real HTMX Chat navigation coverage")
	return ""
}

func containsInt(values []int, target int) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
