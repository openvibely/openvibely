package pages

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_MermaidRendersAfterLiveChatCompletion(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	htmxJS, err := os.ReadFile(filepath.Join("..", "components", "testdata", "htmx-2.0.11.min.js"))
	if err != nil {
		t.Fatalf("read pinned HTMX fixture: %v", err)
	}
	project := models.Project{ID: "project-mermaid-live", Name: "Mermaid live"}
	execID := "chat-mermaid-live"
	output := "Here:\n\n```mermaid\nflowchart TD\n A[Start] --> B[End]\n```\n"
	var phase atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/htmx-2.0.11.min.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write(htmxJS)
		case "/chat":
			var executions []models.Execution
			switch phase.Load() {
			case 1:
				executions = []models.Execution{{ID: execID, Status: models.ExecRunning, PromptSent: "diagram", Output: ""}}
			case 2:
				executions = []models.Execution{{ID: execID, Status: models.ExecCompleted, PromptSent: "diagram", Output: output}}
			}
			if r.Header.Get("HX-Request") == "true" {
				_, _ = w.Write([]byte(renderTerminalBrowserComponent(t, ChatContent(nil, executions, project.ID, nil, nil, nil, false, false, 30))))
				return
			}
			document := renderTerminalBrowserComponent(t, Chat([]models.Project{project}, project.ID, nil, executions, nil, nil, nil, false, false, 30))
			_, _ = w.Write([]byte(installTerminalBrowserPrelude(document)))
		case "/chat/send":
			phase.Store(1)
			_, _ = w.Write([]byte(renderTerminalBrowserComponent(t, components.ChatFollowupResponse("diagram", execID, "chat-messages", "", false, nil, project.ID))))
		case "/chat/input-requests":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"input_requests":[]}`))
		case "/auth/me":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	outputJSON, _ := json.Marshal(output)
	scenarios := []struct {
		name, finish string
		serverPhase  int32
	}{
		{"stream done", `S.emit('done','completed')`, 2},
		{"global done first", `fire({type:'chat_response_done',project_id:P,exec_id:E,status:'completed',completed_output:OUT});S.emit('done','completed')`, 2},
		{"stream done then global", `S.emit('done','completed');fire({type:'chat_response_done',project_id:P,exec_id:E,status:'completed',completed_output:OUT})`, 2},
		{"global done only", `fire({type:'chat_response_done',project_id:P,exec_id:E,status:'completed',completed_output:OUT})`, 2},
	}
	// The message container and Mermaid helper exist before the page's live-event
	// listener is registered. Wait for initialization before sending fixture events.
	t.Run("composer send", func(t *testing.T) {
		phase.Store(0)
		runComposerFocusCDP(t, chrome, server.URL+"/chat?project_id="+project.ID, "mermaid-live-chat-send", func(browser *composerFocusCDP) {
			browser.waitFor("chat page", `String(document.readyState==='complete'&&!!document.getElementById('chat-form')&&typeof window.renderMermaidDiagrams==='function'&&typeof window._chatLiveEventHandlers?.chatEvent==='function')`, "true")
			browser.evaluate(`(function(){htmx.ajax('POST','/chat/send?project_id=` + project.ID + `',{target:'#chat-messages',swap:'beforeend'});return 'ok';})()`)
			browser.waitFor("live stream", `String(!!window.__terminalStreamFor('`+execID+`'))`, "true")
			browser.evaluate(`(function(){window.__terminalStreamFor('` + execID + `').emit('message',` + string(outputJSON) + `);return 'ok';})()`)
			browser.waitFor("streamed diagram", `String(!!document.querySelector('#streaming-message-`+execID+` code.language-mermaid, #streaming-message-`+execID+` .chat-mermaid'))`, "true")
			phase.Store(2)
			browser.evaluate(`(function(){var S=window.__terminalStreamFor('` + execID + `');S.emit('done','completed');window.dispatchEvent(new CustomEvent('sse-chat-live-event',{detail:{type:'chat_response_done',project_id:'` + project.ID + `',exec_id:'` + execID + `',status:'completed',completed_output:` + string(outputJSON) + `}}));return 'ok';})()`)
			browser.waitFor("diagram rendered without refresh", `(function(){var c=document.getElementById('streaming-message-`+execID+`');var p=c&&c.closest('[data-execution-pair]');return c&&c.querySelector('.chat-mermaid img')?'rendered':'pair='+(p?p.getAttribute('data-exec-status'):'none');})()`, "rendered")
		})
	})
	t.Run("renders when fence closes mid-stream", func(t *testing.T) {
		phase.Store(0)
		runComposerFocusCDP(t, chrome, server.URL+"/chat?project_id="+project.ID, "mermaid-live-chat-fence", func(browser *composerFocusCDP) {
			browser.waitFor("chat page", `String(document.readyState==='complete'&&!!document.getElementById('chat-messages')&&typeof window.renderMermaidDiagrams==='function'&&typeof window._chatLiveEventHandlers?.chatEvent==='function')`, "true")
			phase.Store(1)
			browser.evaluate(`(function(){window.dispatchEvent(new CustomEvent('sse-chat-live-event',{detail:{type:'chat_new_message',project_id:'` + project.ID + `',exec_id:'` + execID + `',message:'diagram',source:'web'}}));return 'ok';})()`)
			browser.waitFor("live stream", `String(!!window.__terminalStreamFor('`+execID+`'))`, "true")
			pair := `document.getElementById('chat-execution-` + execID + `')`
			emit := func(text string) {
				j, _ := json.Marshal(text)
				browser.evaluate(`(function(){window.__terminalStreamFor('` + execID + `').emit('message',` + string(j) + `);return 'ok';})()`)
			}
			emit("Here:\n\n```mermaid\nflowchart TD\n A[Start] --> B[End]\n")
			browser.waitFor("open fence shown as code", `String(!!`+pair+`.querySelector('code.language-mermaid'))`, "true")
			emit("```")
			browser.waitFor("partial closing line stays code", `String(!!`+pair+`.querySelector('code.language-mermaid'))`, "true")
			if got := browser.evaluateAwait(`(async function(){await new Promise(r=>setTimeout(r,500));return String(!!` + pair + `.querySelector('.chat-mermaid'))})()`); got != "false" {
				t.Fatalf("unclosed fence rendered as diagram: %s", got)
			}
			emit("\n\nMore text")
			browser.waitFor("diagram rendered while running", `(function(){var p=`+pair+`;return p.getAttribute('data-exec-status')+':'+!!p.querySelector('.chat-mermaid img')})()`, "running:true")
			browser.evaluate(`(function(){window.__mermaidFlashes=0;new MutationObserver(function(){if(` + pair + `.querySelector('code.language-mermaid'))window.__mermaidFlashes++;}).observe(` + pair + `,{childList:true,subtree:true});return 'ok';})()`)
			for i := 0; i < 5; i++ {
				emit(" and more")
			}
			emit("\n\n```js\nconst open = true;\n")
			browser.waitFor("later text streamed", `String(!!`+pair+`.querySelector('code.language-js'))`, "true")
			if got := browser.evaluate(`(function(){var p=` + pair + `;return !!p.querySelector('.chat-mermaid img')+':'+window.__mermaidFlashes})()`); got != "true:0" {
				t.Fatalf("diagram did not survive live redraws (rendered:flashes) = %s", got)
			}
		})
	})
	nested := []struct{ name, open, close string }{
		{"list item", "1. Step one\n\n    ```mermaid\n    flowchart TD\n     A[Start] --> B[End]\n", "    ```\n\n2. Step two"},
		{"list marker", "1. ```mermaid\n   flowchart TD\n    A[Start] --> B[End]\n", "   ```\n\n2. Step two"},
		{"blockquote", "> ```mermaid\n> flowchart TD\n>  A[Start] --> B[End]\n", "> ```\n\nAfter"},
		{"four-space fence inside", "```mermaid\nflowchart TD\n A[\"Start\n    ```\n\"] --> B[End]\n", "```\n\nAfter"},
		{"list-marker fence inside", "```mermaid\nflowchart TD\n A[\"Start\n- ```\n\"] --> B[End]\n", "```\n\nAfter"},
		// Markdown measures the closing fence from the list item's content, not the opening fence.
		{"list fence indented from content", "1. Step one\n\n      ```mermaid\n      flowchart TD\n       A[\"Start\n         ```\n      \"] --> B[End]\n", "      ```\n\n2. Step two"},
		{"lazy list line before fence", "1. Step one\ncontinued lazily\n\n    ```mermaid\n    flowchart TD\n     A[Start] --> B[End]\n", "    ```\n\n2. Step two"},
		{"tab after list marker", "1.\t```mermaid\n    flowchart TD\n     A[Start] --> B[End]\n", "    ```\n\nAfter"},
	}
	// Each fence gets a separate live execution in one conversation. Reuse
	// the page and renderer, but always check the current execution's DOM.
	t.Run("nested fences", func(t *testing.T) {
		phase.Store(0)
		runComposerFocusCDP(t, chrome, server.URL+"/chat?project_id="+project.ID, "mermaid-live-chat-nested", func(browser *composerFocusCDP) {
			browser.waitFor("chat page", `String(document.readyState==='complete'&&!!document.getElementById('chat-messages')&&typeof window.renderMermaidDiagrams==='function'&&typeof window._chatLiveEventHandlers?.chatEvent==='function')`, "true")
			phase.Store(1)
			for i, nc := range nested {
				t.Run(nc.name, func(t *testing.T) {
					parent := browser.t
					browser.t = t
					defer func() { browser.t = parent }()
					execID := fmt.Sprintf("nested-%d", i)
					browser.evaluate(`(function(){window.dispatchEvent(new CustomEvent('sse-chat-live-event',{detail:{type:'chat_new_message',project_id:'` + project.ID + `',exec_id:'` + execID + `',message:'diagram',source:'web'}}));return 'ok';})()`)
					browser.waitFor("live stream", `String(!!window.__terminalStreamFor('`+execID+`'))`, "true")
					pair := `document.getElementById('chat-execution-` + execID + `')`
					emit := func(text string) {
						j, _ := json.Marshal(text)
						browser.evaluate(`(function(){window.__terminalStreamFor('` + execID + `').emit('message',` + string(j) + `);return 'ok';})()`)
					}
					emit(nc.open)
					browser.waitFor("open nested fence shown as code", `String(!!`+pair+`.querySelector('code.language-mermaid'))`, "true")
					if got := browser.evaluateAwait(`(async function(){await new Promise(r=>setTimeout(r,500));var p=` + pair + `;return !!p.querySelector('.chat-mermaid')+':'+!!p.querySelector('[data-mermaid-error]')})()`); got != "false:false" {
						t.Fatalf("open nested fence rendered or errored (diagram:error) = %s", got)
					}
					emit(nc.close)
					browser.waitFor("nested diagram rendered while running", `(function(){var p=`+pair+`;return p.getAttribute('data-exec-status')+':'+!!p.querySelector('.chat-mermaid img')+':'+!!p.querySelector('[data-mermaid-error]')})()`, "running:true:false")
				})
			}
		})
	})
	t.Run("cached diagrams get unique image names", func(t *testing.T) {
		phase.Store(0)
		runComposerFocusCDP(t, chrome, server.URL+"/chat?project_id="+project.ID, "mermaid-live-chat-names", func(browser *composerFocusCDP) {
			browser.waitFor("chat page", `String(document.readyState==='complete'&&!!document.getElementById('chat-messages')&&typeof window.renderMermaidDiagrams==='function'&&typeof window._chatLiveEventHandlers?.chatEvent==='function')`, "true")
			phase.Store(1)
			browser.evaluate(`(function(){window.dispatchEvent(new CustomEvent('sse-chat-live-event',{detail:{type:'chat_new_message',project_id:'` + project.ID + `',exec_id:'` + execID + `',message:'diagram',source:'web'}}));return 'ok';})()`)
			browser.waitFor("live stream", `String(!!window.__terminalStreamFor('`+execID+`'))`, "true")
			pair := `document.getElementById('chat-execution-` + execID + `')`
			diagram := "```mermaid\nflowchart TD\n A[Start] --> B[End]\n```\n\n"
			j, _ := json.Marshal(diagram + "Again:\n\n" + diagram + "After")
			browser.evaluate(`(function(){window.__terminalStreamFor('` + execID + `').emit('message',` + string(j) + `);return 'ok';})()`)
			browser.waitFor("both diagrams rendered", `String(`+pair+`.querySelectorAll('.chat-mermaid img').length)`, "2")
			names := browser.evaluate(`(function(){var n=Array.from(` + pair + `.querySelectorAll('a.chat-mermaid')).map(function(a){return a.dataset.imageName});return n.length+':'+new Set(n).size})()`)
			if names != "2:2" {
				t.Fatalf("diagram image names not unique (count:unique) = %s", names)
			}
			bad := browser.evaluate(`(function(){return Array.from(` + pair + `.querySelectorAll('a.chat-mermaid')).map(function(a){return a.dataset.imageName}).filter(function(n){return !/^diagram-[a-z0-9]{8}\.svg$/.test(n)}).join(',')})()`)
			if bad != "" {
				t.Fatalf("diagram image names not diagram-<8 chars>.svg: %s", bad)
			}
		})
	})
	t.Run("stray fence in tool output", func(t *testing.T) {
		phase.Store(0)
		runComposerFocusCDP(t, chrome, server.URL+"/chat?project_id="+project.ID, "mermaid-live-chat-tool", func(browser *composerFocusCDP) {
			browser.waitFor("chat page", `String(document.readyState==='complete'&&!!document.getElementById('chat-messages')&&typeof window.renderMermaidDiagrams==='function'&&typeof window._chatLiveEventHandlers?.chatEvent==='function')`, "true")
			phase.Store(1)
			browser.evaluate(`(function(){window.dispatchEvent(new CustomEvent('sse-chat-live-event',{detail:{type:'chat_new_message',project_id:'` + project.ID + `',exec_id:'` + execID + `',message:'diagram',source:'web'}}));return 'ok';})()`)
			browser.waitFor("live stream", `String(!!window.__terminalStreamFor('`+execID+`'))`, "true")
			pair := `document.getElementById('chat-execution-` + execID + `')`
			emit := func(text string) {
				j, _ := json.Marshal(text)
				browser.evaluate(`(function(){window.__terminalStreamFor('` + execID + `').emit('message',` + string(j) + `);return 'ok';})()`)
			}
			emit("[Using tool: bash | $ cat notes.md]\n[Tool bash done]\n~~~~ unclosed\n[/Tool]\n\nHere:\n\n```mermaid\nflowchart TD\n A[Start] --> B[End]\n")
			browser.waitFor("open fence shown as code", `String(!!`+pair+`.querySelector('.chat-markdown code.language-mermaid'))`, "true")
			if got := browser.evaluateAwait(`(async function(){await new Promise(r=>setTimeout(r,500));var p=` + pair + `;return !!p.querySelector('.chat-mermaid')+':'+!!p.querySelector('[data-mermaid-error]')})()`); got != "false:false" {
				t.Fatalf("open fence after tool output rendered or errored (diagram:error) = %s", got)
			}
			emit("```\n\nAfter")
			browser.waitFor("diagram rendered while running", `(function(){var p=`+pair+`;return p.getAttribute('data-exec-status')+':'+!!p.querySelector('.chat-mermaid img')+':'+!!p.querySelector('[data-mermaid-error]')})()`, "running:true:false")
		})
	})
	t.Run("thinking block waits for closing fence", func(t *testing.T) {
		phase.Store(0)
		runComposerFocusCDP(t, chrome, server.URL+"/chat?project_id="+project.ID, "mermaid-live-chat-thinking", func(browser *composerFocusCDP) {
			browser.waitFor("chat page", `String(document.readyState==='complete'&&!!document.getElementById('chat-messages')&&typeof window.renderMermaidDiagrams==='function'&&typeof window._chatLiveEventHandlers?.chatEvent==='function')`, "true")
			phase.Store(1)
			browser.evaluate(`(function(){window.dispatchEvent(new CustomEvent('sse-chat-live-event',{detail:{type:'chat_new_message',project_id:'` + project.ID + `',exec_id:'` + execID + `',message:'diagram',source:'web'}}));return 'ok';})()`)
			browser.waitFor("live stream", `String(!!window.__terminalStreamFor('`+execID+`'))`, "true")
			pair := `document.getElementById('chat-execution-` + execID + `')`
			emit := func(text string) {
				j, _ := json.Marshal(text)
				browser.evaluate(`(function(){window.__terminalStreamFor('` + execID + `').emit('message',` + string(j) + `);return 'ok';})()`)
			}
			emit("Intro\n\n[Thinking]\nPlan:\n\n```mermaid\nflowchart TD\n A[Start] --> B[End]\n")
			browser.waitFor("thinking summary", `String(typeof `+pair+`.querySelector('.stream-activity-summary')?.onclick === 'function')`, "true")
			browser.evaluate(`(function(){` + pair + `.querySelector('.stream-activity-summary').click();return 'ok';})()`)
			// Expanding the activity group reveals the thinking disclosure. Its
			// Markdown body is now lazy until that disclosure is opened too.
			browser.waitFor("thinking disclosure", `String(!!`+pair+`.querySelector('details.stream-thinking'))`, "true")
			browser.evaluate(`(function(){` + pair + `.querySelector('details.stream-thinking').open=true;return 'ok';})()`)
			browser.waitFor("open fence shown as code", `String(!!`+pair+`.querySelector('code.language-mermaid'))`, "true")
			if got := browser.evaluateAwait(`(async function(){await new Promise(r=>setTimeout(r,500));var p=` + pair + `;return !!p.querySelector('.chat-mermaid')+':'+!!p.querySelector('[data-mermaid-error]')})()`); got != "false:false" {
				t.Fatalf("open fence in thinking rendered or errored (diagram:error) = %s", got)
			}
		})
	})
	t.Run("incremental fence check matches full parse", func(t *testing.T) {
		phase.Store(0)
		runComposerFocusCDP(t, chrome, server.URL+"/chat?project_id="+project.ID, "mermaid-fence-parity", func(browser *composerFocusCDP) {
			// Evaluate a private copy of the page's own fence check instead of exposing it globally.
			loadFenceCheck := `(function(){var src=Array.from(document.scripts).map(function(s){return s.textContent}).find(function(t){return t.indexOf('function endsInsideFence')!==-1})||'';var a=src.indexOf('const fenceState'),b=src.indexOf('function streamingFenceClosed');if(a<0||b<a)return null;return new Function(src.slice(a,b)+';return endsInsideFence;')();})()`
			browser.waitFor("fence check", `String(typeof `+loadFenceCheck+`+':'+typeof (window.marked&&window.marked.lexer))`, "function:function")
			samples := []string{
				"Intro\n\n```mermaid\nflowchart TD\n A --> B\n```\n\nAfter\n",
				"1. Step one\ncontinued lazily\n\n    ```mermaid\n    flowchart TD\n    ```\n\n2. Two\n",
				"1.\t```mermaid\n\tflowchart TD\n\t```\nDone\n",
				"- item\n\n  more\n\n  ```mermaid\n  graph LR\n  ```\n",
				"> quote\n>\n> ```mermaid\n> graph LR\n> ```\n\ntext\n",
				"<!-- a\n\nb -->\n\n~~~mermaid\ngraph LR\n```\n~~~\n",
				"Line\r\n\r\n```mermaid\r\ngraph LR\r\n```\r\n",
				"```js\nx\n```\n\n```mermaid\ngraph LR\n    ```\n- ```\n```\n",
			}
			raw, _ := json.Marshal(samples)
			got := browser.evaluate(`(function(){var f=` + loadFenceCheck + `,samples=` + string(raw) + `;
for(var s=0;s<samples.length;s++){var owner={},text=samples[s];for(var size=1;size<=7;size+=3){owner={};for(var i=0;i<=text.length;i+=size){var part=text.slice(0,i);if(f(owner,part)!==f({},part))return 'mismatch sample '+s+' size '+size+' at '+i;}
for(var r=0;r<samples.length;r++){if(f(owner,samples[r])!==f({},samples[r]))return 'mismatch after rewrite '+s+' to '+r;}}}
return 'ok';})()`)
			if got != "ok" {
				t.Fatalf("incremental fence check differs from full parse: %s", got)
			}
		})
	})
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			phase.Store(0)
			runComposerFocusCDP(t, chrome, server.URL+"/chat?project_id="+project.ID, "mermaid-live-chat", func(browser *composerFocusCDP) {
				browser.waitFor("chat page", `String(document.readyState==='complete'&&!!document.getElementById('chat-messages')&&typeof window.renderMermaidDiagrams==='function'&&typeof window._chatLiveEventHandlers?.chatEvent==='function')`, "true")
				phase.Store(1)
				prelude := `var P='` + project.ID + `',E='` + execID + `',OUT=` + string(outputJSON) + `;function fire(d){window.dispatchEvent(new CustomEvent('sse-chat-live-event',{detail:d}))}`
				browser.evaluate(`(function(){` + prelude + `;fire({type:'chat_new_message',project_id:P,exec_id:E,message:'diagram',source:'web'});return 'ok';})()`)
				browser.waitFor("live stream", `String(!!window.__terminalStreamFor('`+execID+`'))`, "true")
				browser.evaluate(`(function(){window.__terminalStreamFor('` + execID + `').emit('message',` + string(outputJSON) + `);return 'ok';})()`)
				browser.waitFor("streamed diagram", `String(!!document.querySelector('#chat-execution-`+execID+` code.language-mermaid, #chat-execution-`+execID+` .chat-mermaid'))`, "true")
				phase.Store(sc.serverPhase)
				browser.evaluate(`(function(){` + prelude + `;var S=window.__terminalStreamFor(E);` + sc.finish + `;return 'ok';})()`)
				browser.waitFor("diagram rendered without refresh", `(function(){var p=document.getElementById('chat-execution-`+execID+`');return p&&p.querySelector('.chat-mermaid img')?'rendered':'status='+p.getAttribute('data-exec-status')+' code='+!!p.querySelector('code.language-mermaid')+' pending='+!!(p.querySelector('code.language-mermaid')||{})._mermaidRender;})()`, "rendered")
			})
		})
	}
}
