package components

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/web/static"
)

func TestBrowserFunctional_ChatComposerShortcutsInChrome(t *testing.T) {
	chrome := testChromePath(t)

	type requestRecord struct {
		Path string
		Form url.Values
	}
	var mu sync.Mutex
	records := make([]requestRecord, 0)

	renderForm := func(config ChatInputFormConfig) string {
		var buf bytes.Buffer
		if err := ChatInputForm(config).Render(context.Background(), &buf); err != nil {
			t.Fatalf("render composer: %v", err)
		}
		return buf.String()
	}
	idle := renderForm(ChatInputFormConfig{FormID: "chat-form", InputID: "message-input", PostEndpoint: "/chat/send", SteerEndpoint: "/chat/steer", TargetID: "chat-messages"})
	active := renderForm(ChatInputFormConfig{FormID: "task-thread-form", InputID: "task-message-input", PostEndpoint: "/tasks/task-1/thread", SteerEndpoint: "/tasks/task-1/thread/steer", StopEndpoint: "/tasks/task-1/cancel?composer_stop=1", TargetID: "task-thread-messages", TaskID: "task-1", IsRunning: true, ActiveTurnID: "active-turn"})

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/htmx.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = w.Write(htmx2011)
		case "/records":
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(records)
		case "/chat/send", "/chat/steer", "/tasks/task-1/thread", "/tasks/task-1/thread/steer", "/tasks/task-1/cancel":
			_ = r.ParseForm()
			mu.Lock()
			records = append(records, requestRecord{Path: r.URL.Path, Form: r.PostForm})
			mu.Unlock()
			w.Header().Set("Content-Type", "text/html")
			if r.URL.Path == "/chat/steer" || r.URL.Path == "/tasks/task-1/thread/steer" {
				_, _ = w.Write([]byte(`<div class="steering-input-row" data-test-steering-row="true">steering pending</div>`))
				return
			}
			_, _ = w.Write([]byte(`<div data-accepted="true">accepted</div>`))
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><body data-test-result="pending">
<style>ov-editor::selection { background-color: rgb(12, 34, 56); }</style>
<script src="/htmx.js"></script>
<div id="chat-messages" data-chat-transcript></div>%s
<div id="task-thread-messages" data-chat-transcript><div data-execution-pair="true" data-exec-status="running" data-exec-id="active-turn"></div></div>%s
<div id="browser-result">pending</div>
<script>
(async function() {
  function fail(message) { document.body.setAttribute('data-test-result', 'fail'); document.body.setAttribute('data-test-error', message); document.getElementById('browser-result').textContent = 'FAIL:' + message; throw new Error(message); }
  function key(input, options) { input.dispatchEvent(new KeyboardEvent('keydown', Object.assign({key:'Enter', bubbles:true, cancelable:true}, options || {}))); }
  function click(button, options) { button.dispatchEvent(new MouseEvent('click', Object.assign({bubbles:true, cancelable:true}, options || {}))); }
  function wait() { return new Promise(function(resolve) { setTimeout(resolve, 150); }); }
  var idleInput = document.getElementById('message-input');
  var activeInput = document.getElementById('task-message-input');
  var idleForm = document.getElementById('chat-form');
  var activeForm = document.getElementById('task-thread-form');
  if (!idleForm.noValidate || !activeForm.noValidate) fail('composer forms must suppress native validation tooltips');
  if (!idleInput.required || !activeInput.required) fail('composer required semantics are missing');
  var apple = idleInput.placeholder.includes('⌘+⏎ steers');
  var modifier = apple ? {metaKey:true} : {ctrlKey:true};
  var expectedHint = apple ? '⏎ sends or queues, ⌘+⏎ steers' : 'Enter sends or queues, Ctrl+Enter steers';
  if (idleInput.placeholder !== expectedHint || activeInput.placeholder !== expectedHint) fail('shortcut copy was not concise or platform appropriate');
  if (idleInput.placeholder.includes('click') || idleInput.placeholder.includes('Shift+Enter')) fail('shortcut copy advertised extra shortcuts');
  if (idleInput.getAttribute('title') !== null || activeInput.getAttribute('title') !== null) fail('composer shortcut tooltip is redundant and should be absent');
  if (idleInput.getAttribute('aria-label') !== 'Message' || activeInput.getAttribute('aria-label') !== 'Message') fail('composer accessible name is missing');

  for (var input of [idleInput, activeInput]) {
    if (getComputedStyle(input, '::selection').backgroundColor !== 'rgba(0, 0, 0, 0)') fail('empty composer can highlight the shortcut hint');
    input.value = 'draft';
    if (getComputedStyle(input, '::selection').backgroundColor !== 'rgb(12, 34, 56)') fail('draft selection highlight was suppressed');
    input.value = '';
  }

  idleInput.value = 'composing'; key(idleInput, {isComposing:true});
  activeInput.value = 'newline'; key(activeInput, {shiftKey:true});
  await wait();

  idleInput.value = ''; key(idleInput); await wait();
  idleInput.value = ' '; key(idleInput); await wait();
  var beforeSetupResponse = await fetch('/records');
  var beforeSetupRecords = await beforeSetupResponse.json();
  if (beforeSetupRecords.length !== 0) fail('whitespace-only draft was submitted');
  idleInput.value = 'setup normal'; key(idleInput); await wait();
  idleInput.value = 'validation recovery'; key(idleInput, modifier); await wait();
  var beforePendingResponse = await fetch('/records');
  var beforePendingRecords = await beforePendingResponse.json();
  if (beforePendingRecords.length !== 2 || beforePendingRecords[0].Form.message[0] !== 'setup normal' || beforePendingRecords[1].Form.message[0] !== 'validation recovery') fail('normal setup or validation recovery was lost');
  var pendingNormalXHR = null;
  function beginPendingNormalSend(initialDraft) {
    var chatForm = document.getElementById('chat-form');
    pendingNormalXHR = {status:200, getResponseHeader:function(){return null;}};
    chatForm.setAttribute('data-submit-intent', 'normal');
    idleInput.value = initialDraft;
    chatForm.dispatchEvent(new CustomEvent('htmx:beforeRequest', {bubbles:true, detail:{elt:chatForm, xhr:pendingNormalXHR}}));
  }
  function acceptPendingNormalSend(turnID) {
    var chatForm = document.getElementById('chat-form');
    document.getElementById('chat-messages').innerHTML = '<div data-execution-pair="true" data-exec-status="running" data-exec-id="' + turnID + '"></div>';
    document.getElementById('chat-form-primary-action').outerHTML = '<div id="chat-form-primary-action" data-composer-running="true"><button type="button" aria-label="Stop response">Stop</button></div>';
    pendingNormalXHR.responseText = 'accepted';
    chatForm.dispatchEvent(new CustomEvent('htmx:afterRequest', {bubbles:true, detail:{elt:chatForm, successful:true, xhr:pendingNormalXHR}}));
    pendingNormalXHR = null;
  }

  beginPendingNormalSend('immediate initial keyboard');
  idleInput.value = 'immediate keyboard steer'; key(idleInput, modifier);
  acceptPendingNormalSend('keyboard-turn'); await wait(); await wait();
  if (!document.querySelector('#chat-form #pending-thread-inputs [data-test-steering-row="true"]')) fail('immediate keyboard steer did not render pending');
  document.querySelector('#chat-form #pending-thread-inputs').innerHTML = '';
  document.getElementById('chat-messages').innerHTML = '';
  document.getElementById('chat-form-primary-action').outerHTML = '<div id="chat-form-primary-action" data-composer-running="false"><button type="submit" aria-label="Send message">Send</button></div>';
  await wait();

  idleInput.value = 'idle enter'; key(idleInput); await wait();
  idleInput.value = 'idle steer fallback'; key(idleInput, modifier); await wait();
  idleInput.value = 'idle modifier click fallback'; click(document.querySelector('#chat-form-primary-action button'), modifier); await wait();
  document.getElementById('chat-form').remove();
  var activeActionHTML = document.getElementById('task-thread-form-primary-action').outerHTML;
  document.getElementById('task-thread-form-primary-action').outerHTML = '<div id="task-thread-form-primary-action" data-composer-running="false"><button type="submit" aria-label="Send message">Send</button></div>';
  activeInput.value = 'keyboard steer'; key(activeInput, modifier); await wait();
  activeInput.value = 'steer with attachment'; document.querySelector('#task-thread-form input[name="attachment_session_id"]').value = 'session-1';
  click(document.querySelector('#task-thread-form-primary-action button'), modifier); await wait();
  document.getElementById('task-thread-form-primary-action').outerHTML = activeActionHTML;
  htmx.process(document.getElementById('task-thread-form-primary-action'));
  if (!document.querySelector('#task-thread-form #pending-thread-inputs [data-test-steering-row="true"]')) fail('steering response was not inserted into pending inputs');
  if (document.querySelector('#task-thread-messages [data-test-steering-row="true"]')) fail('steering response was inserted into the transcript');
  activeInput.value = 'preserved stop draft'; click(document.querySelector('#task-thread-form-primary-action button')); await wait();
  if (activeInput.value !== 'preserved stop draft') fail('normal Stop cleared the draft');

  var activePair = document.querySelector('#task-thread-messages [data-execution-pair="true"]');
  activePair.setAttribute('data-exec-status', 'completed');
  document.getElementById('task-thread-form-primary-action').outerHTML = '<div id="task-thread-form-primary-action" data-composer-running="false"><button type="submit" aria-label="Send message">Send</button></div>';
  await wait();
  if (document.querySelector('#task-thread-form input[name="expected_turn_id"]')) fail('idle action refresh retained stale expected-turn guard');
  activeInput.value = 'transition idle enter fallback'; key(activeInput, modifier); await wait();
  activeInput.value = 'transition idle click fallback'; click(document.querySelector('#task-thread-form-primary-action button'), modifier); await wait();

  var response = await fetch('/records');
  var records = await response.json();
  if (records.length !== 11) fail('request count was ' + records.length + ', want 11');
  var paths = records.map(function(record) { return record.Path; }).join(',');
  if (paths !== '/chat/send,/chat/send,/chat/steer,/chat/send,/chat/send,/chat/send,/tasks/task-1/thread/steer,/tasks/task-1/thread/steer,/tasks/task-1/cancel,/tasks/task-1/thread,/tasks/task-1/thread') fail('request paths were ' + paths);
  if (records[0].Form.message[0] !== 'setup normal') fail('valid setup draft was lost');
  if (records[1].Form.message[0] !== 'validation recovery') fail('validation-blocked submit stranded or changed the recovery draft');
  if (records[2].Form.message[0] !== 'immediate keyboard steer' || records[2].Form.expected_turn_id[0] !== 'keyboard-turn') fail('immediate keyboard steer was not deferred to the accepted turn');
  if (records[3].Form.message[0] !== 'idle enter') fail('plain idle Enter lost or changed its draft');
  if (records[4].Form.message[0] !== 'idle steer fallback') fail('idle steer fallback lost or changed its draft');
  if (records[5].Form.message[0] !== 'idle modifier click fallback') fail('idle modifier-click fallback lost or changed its draft');
  if (records[6].Form.expected_turn_id[0] !== 'active-turn') fail('keyboard steer omitted expected-turn guard');
  if (records[7].Form.expected_turn_id[0] !== 'active-turn') fail('click steer omitted expected-turn guard');
  if (records[0].Form.schedule_timezone?.[0] !== Intl.DateTimeFormat().resolvedOptions().timeZone) fail('send omitted browser timezone');
  if (records[7].Form.attachment_session_id[0] !== 'session-1') fail('steer omitted attachment session');
  if (records[9].Form.message[0] !== 'transition idle enter fallback') fail('active-to-idle Enter fallback lost or changed its draft');
  if (records[10].Form.message[0] !== 'transition idle click fallback') fail('active-to-idle click fallback lost or changed its draft');
  if (activeInput.value !== '') fail('successful active-to-idle fallbacks did not clear the draft');
  document.getElementById('browser-result').textContent = 'PASS';
  document.body.setAttribute('data-test-result', 'pass');
})().catch(function(error) { document.body.setAttribute('data-test-result', 'fail'); document.body.setAttribute('data-test-error', error && error.stack || error && error.message || String(error)); });
</script></body></html>`, idle, active)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		t.Logf("composer shortcut requests: %+v", records)
	})

	runHeadlessChromeCDPFixture(t, chrome, server.URL+"/", "composer shortcuts", 1200, 700, 25*time.Second)

	mu.Lock()
	defer mu.Unlock()
	if len(records) != 11 {
		t.Fatalf("recorded requests = %d, want 11: %+v", len(records), records)
	}
	wantDrafts := []string{
		"setup normal",
		"validation recovery",
		"immediate keyboard steer",
		"idle enter",
		"idle steer fallback",
		"idle modifier click fallback",
		"keyboard steer",
		"steer with attachment",
	}
	for i, want := range wantDrafts {
		if got := records[i].Form.Get("message"); got != want {
			t.Fatalf("request %d draft = %q, want %q; records: %+v", i, got, want, records)
		}
	}
	if got := strings.TrimSpace(records[9].Form.Get("message")); got != "transition idle enter fallback" {
		t.Fatalf("active-to-idle Enter fallback draft = %q; records: %+v", got, records)
	}
	if got := strings.TrimSpace(records[10].Form.Get("message")); got != "transition idle click fallback" {
		t.Fatalf("active-to-idle click fallback draft = %q; records: %+v", got, records)
	}
}

func TestBrowserFunctional_ChatComposerAutoFocusLifecycleInChrome(t *testing.T) {
	chrome := testChromePath(t)

	renderForm := func(config ChatInputFormConfig) string {
		var buf bytes.Buffer
		if err := ChatInputForm(config).Render(context.Background(), &buf); err != nil {
			t.Fatalf("render composer: %v", err)
		}
		return buf.String()
	}
	chat := renderForm(ChatInputFormConfig{FormID: "chat-form", InputID: "message-input", PostEndpoint: "/chat/send", TargetID: "chat-messages"})
	thread := renderForm(ChatInputFormConfig{FormID: "task-thread-form", InputID: "task-message-input", PostEndpoint: "/tasks/task-1/thread", TargetID: "task-thread-messages", TaskID: "task-1"})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/htmx.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = w.Write(htmx2011)
		case "/direct-thread":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			body := `<!doctype html><html><body data-test-result="pending"><script src="/htmx.js"></script><div id="task-thread-view"><div id="task-thread-messages" data-chat-transcript></div>` + thread + `</div><div id="browser-result">pending</div><script>
(function poll(started) {
  var input = document.getElementById('task-message-input');
  if (document.activeElement === input) {
    input.setRangeText('direct thread', input.selectionStart, input.selectionEnd, 'end');
    if (input.value === 'direct thread' && input.selectionStart === input.value.length) {
      document.getElementById('browser-result').textContent = 'PASS';
      document.body.setAttribute('data-test-result', 'pass');
      return;
    }
  }
  if (performance.now() - started > 2500) {
    document.getElementById('browser-result').textContent = 'FAIL:direct task Thread did not focus';
    document.body.setAttribute('data-test-result', 'fail');
    return;
  }
  setTimeout(function() { poll(started); }, 10);
})(performance.now());
</script></body></html>`
			_, _ = w.Write([]byte(body))
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			body := `<!doctype html><html><body data-test-result="pending">
<script src="/htmx.js"></script>
<button id="meaningful-control" type="button">Other control</button>
<dialog id="active-dialog"><button>Dialog action</button></dialog>
<div id="main-content"><div id="chat-page-root"><div id="chat-messages" data-chat-transcript></div>` + chat + `</div></div>
<template id="chat-fragment"><div id="chat-page-root"><div id="chat-messages" data-chat-transcript></div>` + chat + `</div></template>
<template id="thread-fragment"><div id="task-detail-content"><button id="task-breadcrumb" data-breadcrumb-selector-button>Task</button><div id="task-thread-view"><div id="task-thread-messages" data-chat-transcript></div>` + thread + `</div></div></template>
<div id="browser-result">pending</div>
<script>
(async function() {
  function fail(message) { document.body.setAttribute('data-test-result', 'fail'); document.body.setAttribute('data-test-error', message); document.getElementById('browser-result').textContent = 'FAIL:' + message; throw new Error(message); }
  function waitFor(check, message) { return new Promise(function(resolve) { var started = performance.now(); (function poll() { if (check()) return resolve(); if (performance.now() - started > 2500) return fail(message + ':active=' + (document.activeElement && (document.activeElement.id || document.activeElement.tagName)) + ':manager=' + typeof window.openVibelyRequestComposerFocus + ':state=' + JSON.stringify(window._openVibelyComposerFocusState) + ':overlay=' + !!document.querySelector('dialog[open], [role="dialog"][aria-modal="true"], [data-chat-actions-open="true"], [aria-haspopup][aria-expanded="true"]')); setTimeout(poll, 10); })(); }); }
  function settle(root) { document.dispatchEvent(new CustomEvent('htmx:afterSettle', {detail:{target:root}})); }
  function mount(templateID) {
    var main = document.getElementById('main-content');
    main.innerHTML = document.getElementById(templateID).innerHTML;
    main.querySelectorAll('script').forEach(function(oldScript) { var script = document.createElement('script'); script.textContent = oldScript.textContent; oldScript.replaceWith(script); });
    settle(main);
    return main;
  }
  function typeImmediately(input, text) {
    input.setSelectionRange(input.value.length, input.value.length);
    if (!document.execCommand('insertText', false, text)) {
      input.setRangeText(text, input.selectionStart, input.selectionEnd, 'end');
      input.dispatchEvent(new InputEvent('input', {bubbles:true, inputType:'insertText', data:text}));
    }
  }

  // Until the window has system focus Chrome defers focusin, so the
  // breadcrumb restore below would fire after htmx-settling is removed.
  await waitFor(function() { return document.hasFocus(); }, 'page never received focus');
  await waitFor(function() { return document.activeElement && document.activeElement.id === 'message-input'; }, 'direct Chat did not focus');
  var directChat = document.getElementById('message-input');
  typeImmediately(directChat, 'direct chat');
  if (directChat.value !== 'direct chat' || directChat.selectionStart !== directChat.value.length) fail('direct Chat was not immediately editable');

  var other = document.getElementById('meaningful-control');
  other.focus();
  settle(document.getElementById('main-content'));
  await new Promise(function(resolve) { setTimeout(resolve, 80); });
  if (document.activeElement !== other) fail('HTMX settle stole focus from another control');

  other.blur();
  var interruptedThread = mount('thread-fragment');
  // A second swap can cancel the scheduled attempt before the browser focuses.
  document.dispatchEvent(new CustomEvent('htmx:beforeSwap', {detail:{target:interruptedThread}}));
  settle(interruptedThread);
  // Browser focus restoration can arrive after the new composer script runs.
  interruptedThread.classList.add('htmx-settling');
  document.getElementById('task-breadcrumb').focus();
  interruptedThread.classList.remove('htmx-settling');
  await waitFor(function() { return document.activeElement && document.activeElement.id === 'task-message-input'; }, 'HTMX/lazy Thread did not focus');
  var taskInput = document.getElementById('task-message-input');
  typeImmediately(taskInput, 'task thread');
  if (taskInput.value !== 'task thread' || taskInput.selectionStart !== taskInput.value.length) fail('task Thread was not immediately editable');

  window.openVibelyRequestComposerFocus({root:document.getElementById('task-thread-form'), force:true});
  mount('chat-fragment');
  await waitFor(function() { return document.activeElement && document.activeElement.id === 'message-input'; }, 'returning to Chat did not focus live textarea');
  if (document.activeElement === taskInput || taskInput.isConnected) fail('detached task textarea retained focus');

  // An intentional keystroke while focus is pending must still cancel it,
  // even if a later swap settles after the user leaves the composer.
  document.activeElement.blur();
  window.openVibelyRequestComposerFocus({root:document.getElementById('chat-form'), force:true});
  document.body.dispatchEvent(new KeyboardEvent('keydown', {key:'Escape', bubbles:true}));
  settle(document.getElementById('main-content'));
  await new Promise(function(resolve) { setTimeout(resolve, 80); });
  if (document.activeElement.id === 'message-input') fail('settle retried focus after intentional interaction');

  // Cancellation must survive the interval between beforeSwap and afterSettle.
  // Mount a fresh textarea: an already initialized composer would mask the bug.
  for (var interaction of ['keydown', 'pointerdown']) {
    document.activeElement.blur();
    var interruptedChat = mount('chat-fragment');
    document.dispatchEvent(new CustomEvent('htmx:beforeSwap', {detail:{target:interruptedChat}}));
    document.body.dispatchEvent(interaction === 'keydown'
      ? new KeyboardEvent('keydown', {key:'Escape', bubbles:true})
      : new PointerEvent('pointerdown', {bubbles:true}));
    settle(interruptedChat);
    await new Promise(function(resolve) { setTimeout(resolve, 80); });
    if (document.activeElement.id === 'message-input') fail('settle retried focus after ' + interaction + ' during interrupted swap');
  }

  var dialog = document.getElementById('active-dialog');
  dialog.showModal();
  window.openVibelyRequestComposerFocus({root:document.getElementById('chat-form'), force:true});
  await new Promise(function(resolve) { setTimeout(resolve, 80); });
  if (document.activeElement.id === 'message-input') fail('open dialog lost focus to composer');
  dialog.close();

  other.focus();
  document.dispatchEvent(new CustomEvent('htmx:historyRestore', {detail:{target:document.getElementById('main-content')}}));
  await new Promise(function(resolve) { setTimeout(resolve, 80); });
  if (document.activeElement !== other) fail('history restoration focus was overridden');

  document.getElementById('browser-result').textContent = 'PASS';
  document.body.setAttribute('data-test-result', 'pass');
})();
</script></body></html>`
			_, _ = w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	runHeadlessChromeFixture(t, chrome, server.URL+"/", "Chat and task Thread autofocus lifecycle", 8000, 25*time.Second)
	runHeadlessChromeFixture(t, chrome, server.URL+"/direct-thread", "direct task Thread autofocus", 5000, 20*time.Second)
}

func TestBrowserFunctional_ChatComposerIOSShortcutHintAndModifierInChrome(t *testing.T) {
	chrome := testChromePath(t)

	var form bytes.Buffer
	if err := ChatInputForm(ChatInputFormConfig{
		FormID:        "chat-form",
		InputID:       "message-input",
		PostEndpoint:  "/chat/send",
		SteerEndpoint: "/chat/steer",
		TargetID:      "chat-messages",
		IsRunning:     true,
		ActiveTurnID:  "ios-turn",
	}).Render(context.Background(), &form); err != nil {
		t.Fatalf("render composer: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<!doctype html><html><body data-test-result="pending">
<script>
Object.defineProperty(navigator, 'userAgentData', { configurable: true, value: { platform: 'iOS' } });
window.__iosComposerRequests = [];
window.htmx = {
  ajax: function(method, endpoint, options) {
    var data = options.values || Object.fromEntries(new FormData(options.source));
    window.__iosComposerRequests.push({ path: endpoint, message: data.message, expectedTurnID: data.expected_turn_id });
  }
};
</script>
<div id="chat-messages" data-chat-transcript><div data-execution-pair="true" data-exec-status="running" data-exec-id="ios-turn"></div></div>%s
<div id="browser-result">pending</div>
<script>
(function() {
  function fail(message) { document.body.setAttribute('data-test-result', 'fail'); document.body.setAttribute('data-test-error', message); document.getElementById('browser-result').textContent = 'FAIL:' + message; throw new Error(message); }
  function key(input, options) { input.dispatchEvent(new KeyboardEvent('keydown', Object.assign({key:'Enter', bubbles:true, cancelable:true}, options || {}))); }
  try {
    var form = document.getElementById('chat-form');
    var input = document.getElementById('message-input');
    var expectedHint = '⏎ sends or queues, ⌘+⏎ steers';
    if (input.placeholder !== expectedHint) fail('iOS did not receive Apple shortcut hint');
    if (input.getAttribute('title') !== null) fail('iOS composer shortcut tooltip is redundant and should be absent');
    if (input.getAttribute('aria-label') !== 'Message') fail('iOS composer accessible name is missing');
    form.addEventListener('submit', function(event) {
      event.preventDefault();
      window.__iosComposerRequests.push({ path: form.getAttribute('hx-post'), message: new FormData(form).get('message') });
    });

    input.value = 'ctrl normal send'; key(input, {ctrlKey:true});
    input.value = 'meta steer'; key(input, {metaKey:true});

    var records = window.__iosComposerRequests;
    if (records.length !== 2) fail('request count was ' + records.length + ', want 2');
    if (records[0].path !== '/chat/send' || records[0].message !== 'ctrl normal send') fail('iOS Ctrl+Enter did not use the normal send path');
    if (records[1].path !== '/chat/steer' || records[1].message !== 'meta steer' || records[1].expectedTurnID !== 'ios-turn') fail('iOS Meta+Enter did not use guarded steering');
    document.getElementById('browser-result').textContent = 'PASS';
    document.body.setAttribute('data-test-result', 'pass');
  } catch (error) {
    document.body.setAttribute('data-test-result', 'fail');
    document.body.setAttribute('data-test-error', error.message);
  }
})();
</script></body></html>`, form.String())
	}))
	defer server.Close()

	runHeadlessChromeFixture(t, chrome, server.URL+"/", "iOS composer shortcuts", 5000, 20*time.Second)
}

func TestBrowserFunctional_ChatComposerPreservesSteerInfoDuringSteerAndQueueInChrome(t *testing.T) {
	chrome := testChromePath(t)

	type requestRecord struct {
		Path string
		Form url.Values
	}

	runSurface := func(t *testing.T, surface string, config ChatInputFormConfig, messagesID, inputID, sendPath, steerPath string) {
		t.Helper()
		var form bytes.Buffer
		if err := ChatInputForm(config).Render(context.Background(), &form); err != nil {
			t.Fatalf("render %s composer: %v", surface, err)
		}

		var mu sync.Mutex
		var records []requestRecord
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if static.ServeAsset(w, r) {
				return
			}
			switch r.URL.Path {
			case "/htmx.js":
				w.Header().Set("Content-Type", "text/javascript")
				_, _ = w.Write(htmx2011)
			case sendPath, steerPath:
				_ = r.ParseForm()
				if r.PostForm.Get("message") == "explicit clear" {
					time.Sleep(150 * time.Millisecond)
				}
				mu.Lock()
				records = append(records, requestRecord{Path: r.URL.Path, Form: r.PostForm})
				mu.Unlock()
				w.Header().Set("Content-Type", "text/html")
				if r.URL.Path == steerPath {
					_, _ = w.Write([]byte(`<div data-test-steering-row="true">steering pending</div>`))
					return
				}
				_, _ = w.Write([]byte(`<div data-test-queued-row="true">queued pending</div>`))
			case "/":
				w.Header().Set("Content-Type", "text/html")
				_, _ = fmt.Fprintf(w, `<!doctype html><html><body data-test-result="pending">
<script src="/htmx.js"></script>
<div id=%q><div data-execution-pair="true" data-exec-status="running" data-exec-id="active-turn"></div></div>%s
<div id="browser-result">pending</div>
<script>
(async function() {
  function fail(message) { document.body.setAttribute('data-test-result', 'fail'); document.body.setAttribute('data-test-error', message); document.getElementById('browser-result').textContent = 'FAIL:' + message; throw new Error(message); }
  function key(input, options) { input.dispatchEvent(new KeyboardEvent('keydown', Object.assign({key:'Enter', bubbles:true, cancelable:true}, options || {}))); }
  function click(button, options) { button.dispatchEvent(new MouseEvent('click', Object.assign({bubbles:true, cancelable:true}, options || {}))); }
  function wait(ms) { return new Promise(function(resolve) { setTimeout(resolve, ms || 180); }); }
  var input = document.getElementById(%q);
  var form = document.getElementById(%q);
  var apple = input.placeholder.includes('⌘+⏎ steers');
  var modifier = apple ? {metaKey:true} : {ctrlKey:true};

  input.value = 'first steer info';
  key(input, modifier);
  await wait();
	  if (input.value !== '') fail('accepted steer did not clear the first visible steer info');
  input.value = 'second steer info';
  click(document.querySelector('#' + form.id + '-primary-action button'), modifier);
  await wait();
	  if (input.value !== '') fail('accepted second steer did not clear changed steer info');
  input.value = 'queued steer info';
  key(input);
  await wait();
	  if (input.value !== '') fail('accepted active queue did not clear visible steer info');
  input.value = 'explicit clear';
  key(input, modifier);
  input.value = '';
  await wait(260);
  if (input.value !== '') fail('explicitly cleared steer info was restored');

  document.getElementById(%q).innerHTML = '';
  document.getElementById(form.id + '-primary-action').outerHTML = '<div id="' + form.id + '-primary-action" data-composer-running="false"><button type="submit" aria-label="Send message">Send</button></div>';
  await wait(50);
  input.value = 'idle send clears';
  key(input);
  await wait();
  if (input.value !== '') fail('ordinary idle send no longer clears the draft');

  document.getElementById('browser-result').textContent = 'PASS';
  document.body.setAttribute('data-test-result', 'pass');
})().catch(function(error) { document.body.setAttribute('data-test-result', 'fail'); document.body.setAttribute('data-test-error', error.message); });
</script></body></html>`, messagesID, form.String(), inputID, config.FormID, messagesID)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		runHeadlessChromeFixture(t, chrome, server.URL+"/", surface+" steer info persistence", 10000, 25*time.Second)

		mu.Lock()
		defer mu.Unlock()
		if len(records) != 5 {
			t.Fatalf("%s recorded requests = %d, want 5: %+v", surface, len(records), records)
		}
		wantPaths := []string{steerPath, steerPath, sendPath, steerPath, sendPath}
		wantMessages := []string{"first steer info", "second steer info", "queued steer info", "explicit clear", "idle send clears"}
		for i := range wantPaths {
			if records[i].Path != wantPaths[i] {
				t.Fatalf("%s request %d path = %q, want %q: %+v", surface, i, records[i].Path, wantPaths[i], records)
			}
			if got := records[i].Form.Get("message"); got != wantMessages[i] {
				t.Fatalf("%s request %d message = %q, want %q: %+v", surface, i, got, wantMessages[i], records)
			}
		}
	}

	t.Run("chat", func(t *testing.T) {
		runSurface(t, "chat", ChatInputFormConfig{
			FormID:        "chat-form",
			InputID:       "message-input",
			PostEndpoint:  "/chat/send",
			SteerEndpoint: "/chat/steer",
			StopEndpoint:  "/chat/cancel",
			TargetID:      "chat-messages",
			IsRunning:     true,
			ActiveTurnID:  "active-turn",
		}, "chat-messages", "message-input", "/chat/send", "/chat/steer")
	})

	t.Run("task thread", func(t *testing.T) {
		runSurface(t, "task thread", ChatInputFormConfig{
			FormID:        "task-thread-form",
			InputID:       "task-message-input",
			PostEndpoint:  "/tasks/task-1/thread",
			SteerEndpoint: "/tasks/task-1/thread/steer",
			StopEndpoint:  "/tasks/task-1/cancel?composer_stop=1",
			TargetID:      "task-thread-messages",
			TaskID:        "task-1",
			IsRunning:     true,
			ActiveTurnID:  "active-turn",
		}, "task-thread-messages", "task-message-input", "/tasks/task-1/thread", "/tasks/task-1/thread/steer")
	})
}

func TestBrowserFunctional_ChatComposerStaleSteerConflictFallsBackToNormalSendInChrome(t *testing.T) {
	chrome := testChromePath(t)

	type requestRecord struct {
		Path string
		Form url.Values
	}
	var mu sync.Mutex
	var records []requestRecord

	var form bytes.Buffer
	if err := ChatInputForm(ChatInputFormConfig{
		FormID:        "chat-form",
		InputID:       "message-input",
		PostEndpoint:  "/chat/send",
		SteerEndpoint: "/chat/steer",
		TargetID:      "chat-messages",
		IsRunning:     true,
		ActiveTurnID:  "active-turn",
	}).Render(context.Background(), &form); err != nil {
		t.Fatalf("render composer: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/htmx.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = w.Write(htmx2011)
		case "/chat/steer":
			_ = r.ParseForm()
			mu.Lock()
			records = append(records, requestRecord{Path: r.URL.Path, Form: r.PostForm})
			mu.Unlock()
			http.Error(w, "active turn changed; queue the message instead", http.StatusConflict)
		case "/chat/send":
			_ = r.ParseForm()
			mu.Lock()
			records = append(records, requestRecord{Path: r.URL.Path, Form: r.PostForm})
			mu.Unlock()
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<div data-test-queued-row="true">queued pending</div>`))
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><body data-test-result="pending">
<script src="/htmx.js"></script>
<div id="chat-messages" data-chat-transcript><div data-execution-pair="true" data-exec-status="running" data-exec-id="active-turn"></div></div>%s
<div id="browser-result">pending</div>
<script>
(async function() {
  function fail(message) { document.body.setAttribute('data-test-result', 'fail'); document.body.setAttribute('data-test-error', message); document.getElementById('browser-result').textContent = 'FAIL:' + message; throw new Error(message); }
  function key(input, options) { input.dispatchEvent(new KeyboardEvent('keydown', Object.assign({key:'Enter', bubbles:true, cancelable:true}, options || {}))); }
  function wait(ms) { return new Promise(function(resolve) { setTimeout(resolve, ms || 180); }); }
  var input = document.getElementById('message-input');
  var session = document.querySelector('#chat-form input[name="attachment_session_id"]');
  var apple = input.placeholder.includes('⌘+⏎ steers');
  var modifier = apple ? {metaKey:true} : {ctrlKey:true};
  input.value = '';
  key(input, modifier);
  await wait(50);
  input.value = 'late steer should queue';
  session.value = 'late-session';
  key(input, modifier);
  // A repeated shortcut while the guarded request is unresolved must not create
  // a duplicate steering instruction or a second conflict fallback.
  key(input, modifier);
  input.value = 'distinct late steer should queue';
  session.value = 'distinct-late-session';
  key(input, modifier);
  await wait(650);
  if (input.value !== '') fail('accepted fallback queue did not clear the draft');
  if (session.value !== '') fail('accepted fallback queue did not clear the attachment session');
  document.getElementById('browser-result').textContent = 'PASS';
  document.body.setAttribute('data-test-result', 'pass');
})().catch(function(error) { document.body.setAttribute('data-test-result', 'fail'); document.body.setAttribute('data-test-error', error.message); });
</script></body></html>`, form.String())
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	runHeadlessChromeFixture(t, chrome, server.URL+"/", "stale steer fallback", 10000, 25*time.Second)

	mu.Lock()
	defer mu.Unlock()
	if len(records) != 4 {
		t.Fatalf("recorded requests = %d, want 4: %+v", len(records), records)
	}
	if records[0].Path != "/chat/steer" || records[1].Path != "/chat/send" || records[2].Path != "/chat/steer" || records[3].Path != "/chat/send" {
		t.Fatalf("request paths = %q, %q, %q, %q; records: %+v", records[0].Path, records[1].Path, records[2].Path, records[3].Path, records)
	}
	for i, record := range records {
		wantMessage := "late steer should queue"
		wantSession := "late-session"
		if i >= 2 {
			wantMessage = "distinct late steer should queue"
			wantSession = "distinct-late-session"
		}
		if got := record.Form.Get("message"); got != wantMessage {
			t.Fatalf("request %d message = %q: %+v", i, got, records)
		}
		if got := record.Form.Get("attachment_session_id"); got != wantSession {
			t.Fatalf("request %d attachment session = %q: %+v", i, got, records)
		}
	}
}

func TestBrowserFunctional_ChatComposerImmediateModifierClickSteersInChrome(t *testing.T) {
	chrome := testChromePath(t)

	type requestRecord struct {
		Path string
		Form url.Values
	}
	var mu sync.Mutex
	var records []requestRecord

	var form bytes.Buffer
	if err := ChatInputForm(ChatInputFormConfig{
		FormID:        "chat-form",
		InputID:       "message-input",
		PostEndpoint:  "/chat/send",
		SteerEndpoint: "/chat/steer",
		TargetID:      "chat-messages",
	}).Render(context.Background(), &form); err != nil {
		t.Fatalf("render composer: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/htmx.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = w.Write(htmx2011)
		case "/chat/steer":
			_ = r.ParseForm()
			mu.Lock()
			records = append(records, requestRecord{Path: r.URL.Path, Form: r.PostForm})
			mu.Unlock()
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<div data-test-steering-row="true">steering pending</div>`))
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><body data-test-result="pending">
<script src="/htmx.js"></script>
<div id="chat-messages" data-chat-transcript></div>%s
<div id="browser-result">pending</div>
<script>
(async function() {
  function fail(message) { document.body.setAttribute('data-test-result', 'fail'); document.body.setAttribute('data-test-error', message); document.getElementById('browser-result').textContent = 'FAIL:' + message; throw new Error(message); }
  function wait() { return new Promise(function(resolve) { setTimeout(resolve, 150); }); }
  var composer = document.getElementById('chat-form');
  var input = document.getElementById('message-input');
  var session = composer.querySelector('input[name="attachment_session_id"]');
  var apple = input.placeholder.includes('⌘+⏎ steers');
  var modifier = apple ? {metaKey:true} : {ctrlKey:true};
  var pendingXHR = {status:200, getResponseHeader:function(){return null;}};

  composer.setAttribute('data-submit-intent', 'normal');
  input.value = 'initial message';
  composer.dispatchEvent(new CustomEvent('htmx:beforeRequest', {bubbles:true, detail:{elt:composer, xhr:pendingXHR}}));

  input.value = 'immediate click steer';
  session.value = 'session-immediate';
  document.querySelector('#chat-form-primary-action button').dispatchEvent(new MouseEvent('click', Object.assign({bubbles:true, cancelable:true}, modifier)));
  await wait();

  document.getElementById('chat-messages').innerHTML = '<div data-execution-pair="true" data-exec-status="running" data-exec-id="click-turn"></div>';
  document.getElementById('chat-form-primary-action').outerHTML = '<div id="chat-form-primary-action" data-composer-running="true"><button type="button" aria-label="Stop response">Stop</button></div>';
  pendingXHR.responseText = 'accepted';
  composer.dispatchEvent(new CustomEvent('htmx:afterRequest', {bubbles:true, detail:{elt:composer, successful:true, xhr:pendingXHR}}));
  await wait(); await wait();

  if (!document.querySelector('#chat-form #pending-thread-inputs [data-test-steering-row="true"]')) fail('deferred click steer did not render in pending inputs');
  if (document.querySelector('#chat-messages [data-test-steering-row="true"]')) fail('deferred click steer rendered in transcript');
	  if (input.value !== '') fail('accepted deferred click steer did not clear its draft');
	  if (session.value !== '') fail('accepted deferred click steer did not clear its attachment session');  document.getElementById('browser-result').textContent = 'PASS';
  document.body.setAttribute('data-test-result', 'pass');
})();
</script></body></html>`, form.String())
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	runHeadlessChromeFixture(t, chrome, server.URL+"/", "immediate modifier-click steer", 10000, 25*time.Second)

	mu.Lock()
	defer mu.Unlock()
	if len(records) != 1 {
		t.Fatalf("recorded requests = %d, want 1: %+v", len(records), records)
	}
	if records[0].Path != "/chat/steer" {
		t.Fatalf("request path = %q, want /chat/steer", records[0].Path)
	}
	if got := records[0].Form.Get("message"); got != "immediate click steer" {
		t.Fatalf("steer message = %q, want immediate click steer", got)
	}
	if got := records[0].Form.Get("expected_turn_id"); got != "click-turn" {
		t.Fatalf("expected turn = %q, want click-turn", got)
	}
	if got := records[0].Form.Get("attachment_session_id"); got != "session-immediate" {
		t.Fatalf("attachment session = %q, want session-immediate", got)
	}
}

func TestBrowserFunctional_ChatComposerRunningActionModifierSteersInChrome(t *testing.T) {
	chrome := testChromePath(t)

	type requestRecord struct {
		Path string
		Form url.Values
	}
	var mu sync.Mutex
	var records []requestRecord

	var form bytes.Buffer
	if err := ChatInputForm(ChatInputFormConfig{
		FormID:        "chat-form",
		InputID:       "message-input",
		PostEndpoint:  "/chat/send",
		SteerEndpoint: "/chat/steer",
		TargetID:      "chat-messages",
	}).Render(context.Background(), &form); err != nil {
		t.Fatalf("render composer: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/htmx.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = w.Write(htmx2011)
		case "/chat/steer", "/chat/stop":
			_ = r.ParseForm()
			mu.Lock()
			records = append(records, requestRecord{Path: r.URL.Path, Form: r.PostForm})
			mu.Unlock()
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<div data-test-steering-row="true">steering pending</div>`))
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><body data-test-result="pending">
<script src="/htmx.js"></script>
<div id="chat-messages" data-chat-transcript></div>%s
<div id="browser-result">pending</div>
<script>
(async function() {
  function fail(message) { document.body.setAttribute('data-test-result', 'fail'); document.body.setAttribute('data-test-error', message); document.getElementById('browser-result').textContent = 'FAIL:' + message; throw new Error(message); }
  function key(input, options) { input.dispatchEvent(new KeyboardEvent('keydown', Object.assign({key:'Enter', bubbles:true, cancelable:true}, options || {}))); }
  function wait() { return new Promise(function(resolve) { setTimeout(resolve, 150); }); }
  var input = document.getElementById('message-input');
  var apple = input.placeholder.includes('⌘+⏎ steers');
  var modifier = apple ? {metaKey:true} : {ctrlKey:true};
  var modifierKey = apple ? 'Meta' : 'Control';
  var oldAction = document.getElementById('chat-form-primary-action');
  oldAction.outerHTML = '<div id="chat-form-primary-action" data-composer-running="true" data-active-turn-id="new-turn"><button type="button" aria-label="Stop response" hx-post="/chat/stop" hx-swap="none"><svg data-composer-stop-icon="true"></svg><svg data-composer-steer-icon="true" class="hidden"></svg></button></div>';
  var action = document.querySelector('#chat-form-primary-action button');
  htmx.process(action.parentElement);

  document.dispatchEvent(new KeyboardEvent('keydown', Object.assign({key:modifierKey, bubbles:true}, modifier)));
  if (!action.querySelector('[data-composer-stop-icon]').classList.contains('hidden')) fail('holding modifier did not hide Stop icon');
  if (action.querySelector('[data-composer-steer-icon]').classList.contains('hidden')) fail('holding modifier did not show Send icon');

	  input.value = 'keyboard after send'; key(input, modifier); await wait();
	  input.value = 'click after send';
	  document.querySelector('#chat-form-primary-action button').dispatchEvent(new MouseEvent('click', Object.assign({bubbles:true, cancelable:true}, modifier))); await wait();
	  document.getElementById('browser-result').textContent = 'PASS';
  document.body.setAttribute('data-test-result', 'pass');
})().catch(function(error) { document.body.setAttribute('data-test-result', 'fail'); document.body.setAttribute('data-test-error', error.message); });
</script></body></html>`, form.String())
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	runHeadlessChromeFixture(t, chrome, server.URL+"/", "running action modifier steer", 5000, 20*time.Second)

	mu.Lock()
	defer mu.Unlock()
	if len(records) != 2 {
		t.Fatalf("recorded requests = %d, want 2: %+v", len(records), records)
	}
	wantMessages := []string{"keyboard after send", "click after send"}
	for i := range records {
		if records[i].Path != "/chat/steer" {
			t.Fatalf("request %d path = %q, want /chat/steer: %+v", i, records[i].Path, records)
		}
		if got := records[i].Form.Get("message"); got != wantMessages[i] {
			t.Fatalf("request %d message = %q, want %q", i, got, wantMessages[i])
		}
		if got := records[i].Form.Get("expected_turn_id"); got != "new-turn" {
			t.Fatalf("request %d expected turn = %q, want new-turn", i, got)
		}
	}
}

func TestBrowserFunctional_ChatComposerRunningPrimaryActionSwapsWithInputContentInChrome(t *testing.T) {
	chrome := testChromePath(t)

	renderForm := func(config ChatInputFormConfig) string {
		var buf bytes.Buffer
		if err := ChatInputForm(config).Render(context.Background(), &buf); err != nil {
			t.Fatalf("render composer: %v", err)
		}
		return buf.String()
	}

	chat := renderForm(ChatInputFormConfig{
		FormID:        "chat-form",
		InputID:       "message-input",
		PostEndpoint:  "/chat/send",
		SteerEndpoint: "/chat/steer",
		StopEndpoint:  "/chat/cancel",
		TargetID:      "chat-messages",
		IsRunning:     true,
		ActiveTurnID:  "chat-turn",
	})
	task := renderForm(ChatInputFormConfig{
		FormID:        "task-thread-form",
		InputID:       "task-message-input",
		PostEndpoint:  "/tasks/task-1/thread",
		SteerEndpoint: "/tasks/task-1/thread/steer",
		StopEndpoint:  "/tasks/task-1/cancel?composer_stop=1",
		TargetID:      "task-thread-messages",
		TaskID:        "task-1",
		IsRunning:     true,
		ActiveTurnID:  "task-turn",
	})

	var mu sync.Mutex
	var unexpectedRequests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/htmx.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = w.Write(htmx2011)
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><body data-test-result="pending">
	<script src="/htmx.js"></script>
	<div id="chat-messages" data-chat-transcript><div data-execution-pair="true" data-exec-status="running" data-exec-id="chat-turn"></div></div>%s
	<div id="task-thread-messages" data-chat-transcript><div data-execution-pair="true" data-exec-status="running" data-exec-id="task-turn"></div></div>%s
	<div id="browser-result">pending</div>
	<script>
	(async function() {
	  function fail(message) { document.body.setAttribute('data-test-result', 'fail'); document.body.setAttribute('data-test-error', message); document.getElementById('browser-result').textContent = 'FAIL:' + message; throw new Error(message); }
	  function wait(ms) { return new Promise(function(resolve) { setTimeout(resolve, ms || 80); }); }
	  function dispatchInput(input, inputType) {
	    var event;
	    try { event = new InputEvent('input', {bubbles:true, cancelable:false, inputType: inputType || 'insertText'}); }
	    catch (_) { event = new Event('input', {bubbles:true}); }
	    input.dispatchEvent(event);
	  }
	  function actionLabel(formId) {
	    var button = document.querySelector('#' + formId + '-primary-action button');
	    return button ? button.getAttribute('aria-label') : '';
	  }
	  function expectAction(formId, want, context) {
	    var got = actionLabel(formId);
	    if (got !== want) fail(context + ': action label was ' + got + ', want ' + want);
	  }
	  async function exercise(formId, inputId) {
	    var input = document.getElementById(inputId);
	    expectAction(formId, 'Stop response', 'initial empty running ' + formId);
	    input.value = 'x'; dispatchInput(input, 'insertText');
	    expectAction(formId, 'Send message', 'typed content ' + formId);
	    input.value = ''; dispatchInput(input, 'deleteContentBackward');
	    expectAction(formId, 'Stop response', 'deleted to empty ' + formId);
	    input.value = 'pasted text'; dispatchInput(input, 'insertFromPaste');
	    expectAction(formId, 'Send message', 'pasted content ' + formId);
	    input.value = ''; dispatchInput(input, 'deleteByCut');
	    expectAction(formId, 'Stop response', 'cut to empty ' + formId);
	    input.value = 'queued draft'; dispatchInput(input, 'insertText');
	    document.getElementById(formId + '-primary-action').outerHTML = '<div id="' + formId + '-primary-action" data-composer-running="false" data-active-turn-id=""><button type="submit" aria-label="Send message">Send</button></div>';
	    await wait();
	    expectAction(formId, 'Send message', 'terminal idle OOB ' + formId);
	    input.value = ''; dispatchInput(input, 'deleteContentBackward');
	    expectAction(formId, 'Send message', 'idle empty stays send ' + formId);
	    document.getElementById(formId + '-primary-action').outerHTML = '<div id="' + formId + '-primary-action" data-composer-running="true" data-active-turn-id="restored-turn" data-composer-stop-endpoint="/restored-stop"><button type="button" aria-label="Stop response" hx-post="/restored-stop" hx-swap="none"><svg data-composer-stop-icon="true"></svg><svg data-composer-steer-icon="true" class="hidden"></svg></button></div>';
	    input.value = 'existing draft after OOB'; dispatchInput(input, 'insertText');
	    await wait();
	    expectAction(formId, 'Send message', 'running OOB with existing draft ' + formId);
	  }
	  await exercise('chat-form', 'message-input');
	  await exercise('task-thread-form', 'task-message-input');
	  document.getElementById('browser-result').textContent = 'PASS';
	  document.body.setAttribute('data-test-result', 'pass');
	})().catch(function(error) { document.body.setAttribute('data-test-result', 'fail'); document.body.setAttribute('data-test-error', error && error.stack || error.message || String(error)); });
	</script></body></html>`, chat, task)
		case "/favicon.ico":
			w.WriteHeader(http.StatusNoContent)
		default:
			mu.Lock()
			unexpectedRequests = append(unexpectedRequests, r.Method+" "+r.URL.String())
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()

	runHeadlessChromeFixture(t, chrome, server.URL+"/", "running composer primary action content swap", 10000, 25*time.Second)

	mu.Lock()
	defer mu.Unlock()
	if len(unexpectedRequests) != 0 {
		t.Fatalf("button toggling made network requests: %v", unexpectedRequests)
	}
}
