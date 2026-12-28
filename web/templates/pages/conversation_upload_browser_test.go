package pages

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_ConversationUploadsAfterSettings(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "first", Name: "First"}
	var failReturn atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		var content templ.Component
		switch r.URL.Path {
		case "/agents":
			content = templ.Raw(`<div id="agents-container">Agents</div>`)
		case "/chat":
			content = ChatContent(nil, nil, r.URL.Query().Get("project_id"), nil, nil, nil, false, false, 30)
		case "/tasks/one", "/tasks/two", "/tasks/one/thread", "/tasks/two/thread":
			task := &models.Task{ID: strings.Split(r.URL.Path, "/")[2], ProjectID: project.ID, Title: "Task", Category: models.CategoryActive, Status: models.StatusCompleted}
			thread := components.TaskThreadView(task, nil, nil, nil, nil, nil, false, 30)
			if r.URL.Path == "/tasks/"+task.ID {
				// GetTask embeds the initial thread for the chat tab and Settings
				// refreshes. A lazy shell would briefly remove the restored composer.
				content = TaskDetailContent(task, nil, nil, nil, nil, nil, nil, "chat", nil, thread)
			} else {
				content = thread
			}
		default:
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Header.Get("HX-Request") == "true" {
			if r.URL.Path != "/agents" && failReturn.Swap(false) {
				// A 5xx keeps the restored composer visible. A 429 shows the retry screen.
				http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
				return
			}
		}
		var rendered bytes.Buffer
		var err error
		if r.Header.Get("HX-Request") == "true" {
			err = content.Render(r.Context(), &rendered)
		} else {
			err = layout.Base("Uploads", []models.Project{project}, project.ID).Render(templ.WithChildren(r.Context(), content), &rendered)
		}
		if err != nil {
			t.Error(err)
			return
		}
		// Navigation can cancel a background refresh. Check template rendering
		// independently of delivery to a browser that may already have left.
		_, _ = w.Write(rendered.Bytes())
	}))
	defer server.Close()
	for _, view := range []struct{ name, url, other, form string }{
		{"chat", "/chat?project_id=first", "/chat?project_id=second", "chat-form"},
		{"task", "/tasks/one", "/tasks/two", "task-thread-form"},
	} {
		scenarios := []string{"back", "retry", "while-away", "switch", "image"}
		if view.name == "task" {
			scenarios = append(scenarios, "scroll")
		}
		for _, scenario := range scenarios {
			t.Run(view.name+"-"+scenario, func(t *testing.T) {
				runComposerFocusCDP(t, chrome, server.URL+view.url, "upload-"+view.name+scenario, func(b *composerFocusCDP) {
					b.waitFor("ready", `String(document.readyState==='complete'&&!!document.getElementById('`+view.form+`')&&!document.querySelector('.htmx-settling'))`, "true")
					b.evaluate(`window.composer = () => document.getElementById('` + view.form + `');
window.owner = composer().dataset.attachmentStateKey;
window.uploads = [];
const originalFetch = window.fetch;
window.fetch = function(url, options) {
    if (!String(url).startsWith('/chat/attachments')) return originalFetch(url,options);
    // Deliberately allow a late response even after Clear All aborts the request.
    return new Promise((resolve, reject) => uploads.push({
        disconnect: () => reject(new TypeError('Connection lost')),
        body: options.body,
        finish(ok) {
            const attachments = options.body.getAll('files').map(file => ({filename:file.name, size:file.size, media_type:file.type, session_id:"ready"}));
            resolve(new Response(JSON.stringify({session_id:'ready', attachments}), {status:ok ? 200 : 503}));
        }
    }));
};
window.attach = (name, fileToUpload) => {
    const dt = new DataTransfer();
    dt.items.add(fileToUpload || new File(['hello'], name, {type:'text/plain'}));
    const file = composer().querySelector('input[type=file]');
    file.files = dt.files;
    file.dispatchEvent(new Event('change', {bubbles:true}));
};
window.statusOfUpload = () => JSON.stringify([
    new FormData(composer()).get('attachment_session_id'),
    composer().innerText.includes('draft.txt'),
    composer().dataset.destinationAttachmentsPending === 'true'
]);
'installed'`)
					if scenario == "image" {
						b.evaluate(`const canvas = document.createElement('canvas');
canvas.width=32; canvas.height=16;
const bytes=Uint8Array.from(atob(canvas.toDataURL().split(',')[1]), c=>c.charCodeAt(0));
attach('capture.png',new File([bytes],'capture.png',{type:'image/png'}));
window.thumb=composer().querySelector('[data-pending-attachment] img'); 'started'`)
						b.waitFor("image decoded before server reply", `String(thumb?.naturalWidth===32 && thumb.offsetWidth>0 && !thumb.closest('a'))`, "true")
						b.waitFor("send still blocked", `statusOfUpload()`, `["",false,true]`)
						b.evaluate(`uploads[0].disconnect();'failed'`)
						b.waitFor("retry keeps preview", `String(thumb.isConnected && thumb.naturalWidth===32 && !composer().querySelector('[data-attachment-retry]').hidden)`, "true")
						b.evaluate(`composer().querySelector('[data-attachment-retry]').click();'retry'`)
						b.waitFor("retry started", `String(uploads.length)`, "2")
						b.evaluate(`uploads[1].finish(true);'finish'`)
						b.waitFor("uploaded image keeps preview and uses server gallery link", `String(thumb.naturalWidth===32 && thumb.isConnected && thumb.closest('a')?.pathname==='/chat/attachments/pending/ready/capture.png')`, "true")
						b.waitFor("saved draft has no object URL", `String(sessionStorage.getItem(owner)?.includes('blob:'))`, "false")
						b.evaluate(`composer().querySelector('[data-clear-func]').click();'clear'`)
						b.waitFor("preview cleared", `String(thumb.isConnected)`, "false")
						return
					}
					b.evaluate(`attach('draft.txt');'started'`)
					b.waitFor("upload started", `String(uploads.length)`, "1")
					if scenario == "scroll" {
						b.waitFor("transcript scroll helper loaded", `typeof window.chatAutoScroll?.scrollToBottom`, "function")
						b.evaluate(`// Isolate the upload target from initial transcript scrolling.
const messages=document.createElement('div');
messages.id='upload-scroll-test';
messages.style.cssText='position:fixed;top:0;left:0;height:150px;width:100px;overflow:auto;scroll-behavior:auto';
const body=document.createElement('div');
body.style.height='1500px';
messages.appendChild(body);
document.body.appendChild(messages);
composer().setAttribute('hx-target','#upload-scroll-test');
const scroll=messages.scrollTo.bind(messages);
messages.scrollTo=options=>{
    scroll(options);
    window.uploadJumped=options.behavior==='auto' && messages.scrollTop>0 &&
        messages.scrollHeight-messages.scrollTop-messages.clientHeight<2;
};
uploads[0].finish(true);'finish'`)
						b.waitFor("long upload jump reaches latest without animation", `String(!!window.uploadJumped)`, "true")
						return
					}
					if scenario == "switch" {
						b.evaluate(`window.openVibelyNavigate('` + view.other + `');'other'`)
						b.waitFor("other conversation", `String(!!composer()&&composer().dataset.attachmentStateKey!==owner&&!document.querySelector('.htmx-settling'))`, "true")
						b.evaluate(`uploads[0].finish(true);'finish'`)
						b.waitFor("original session stored", `String(sessionStorage.getItem(owner)?.includes('ready'))`, "true")
						b.waitFor("isolated", `statusOfUpload()`, `["",false,false]`)
						b.evaluate(`window.openVibelyNavigate('` + view.url + `');'return'`)
					} else {
						b.evaluate(`document.querySelector('[data-settings-entry]').click();'open'`)
						b.waitFor("settings", `String(!!document.getElementById('agents-container')&&!document.querySelector('.htmx-settling'))`, "true")
						failReturn.Store(scenario != "back")
						b.evaluate(`document.querySelector('[data-settings-back]').click();'back'`)
						if scenario != "back" {
							b.waitFor("failed return", `String(!!document.querySelector('[data-page-load-error] button:enabled')&&!document.querySelector('.htmx-settling'))`, "true")
							if scenario == "while-away" {
								b.evaluate(`uploads[0].finish(true);'finish'`)
								b.waitFor("completed on error screen", `String(sessionStorage.getItem(owner)?.includes('ready'))`, "true")
							}
							b.evaluate(`document.querySelector('[data-page-load-error] button').click();'retry'`)
						}
						b.waitFor("returned", `String(!!composer()&&!document.querySelector('#settings-retained-workspace,.htmx-settling,[data-page-loading]'))`, "true")
						if scenario == "while-away" {
							b.waitFor("restored completed upload", `statusOfUpload()`, `["ready",true,false]`)
							return
						}
						b.waitFor("send blocked", `String(composer().querySelector('button[type=submit]')?.disabled)`, "true")
						if got := b.evaluate(`statusOfUpload()`); got != `["",true,true]` {
							t.Fatalf("pending draft = %s", got)
						}
						if scenario == "retry" {
							b.evaluate(`uploads[0].finish(false);'failed'`)
							b.waitFor("upload retry", `String(composer().innerText.includes('Attachments unavailable'))`, "true")
							b.evaluate(`composer().querySelector('[data-attachment-retry]').click();'retry'`)
							b.waitFor("second upload", `String(uploads.length)`, "2")
							b.waitFor("retry reuses the original upload ID", `String(/^[a-f0-9]{32}$/.test(uploads[0].body.get('upload_id')) && uploads[0].body.get('upload_id')===uploads[1].body.get('upload_id'))`, "true")
						}
						b.evaluate(`uploads.at(-1).finish(true);'finish'`)
					}
					b.waitFor("ready to submit", `composer()&&composer().dataset.attachmentStateKey===owner?statusOfUpload():''`, `["ready",true,false]`)
					if scenario == "back" {
						b.evaluate(`window.showToast=(msg,type)=>window.uploadToast=[msg,type];attach('second.txt');attach('third.txt');attach('fourth.txt');'queued'`)
						b.waitFor("three file limit", `JSON.stringify(window.uploadToast)`, `["Maximum 3 files allowed","error"]`)
						b.waitFor("append to session", `JSON.stringify([uploads.length,uploads[1]?.body.get('attachment_session_id')])`, `[2,"ready"]`)
						b.evaluate(`uploads[1].disconnect();'lost confirmation'`)
						b.waitFor("append retry", `String(!composer().querySelector('[data-attachment-retry]').hidden)`, "true")
						b.evaluate(`composer().querySelector('[data-attachment-retry]').click();'retry'`)
						b.waitFor("retry only the failed batch", `JSON.stringify(uploads[2]?.body.getAll('files').map(f=>f.name))`, `["second.txt"]`)
						b.evaluate(`uploads[2].finish(true);'finish'`)
						b.waitFor("serialized third upload", `String(uploads.length)`, "4")
						b.waitFor("distinct IDs across intentional drops", `String(new Set(uploads.map(u=>u.body.get('upload_id'))).size===3 && uploads[1].body.get('upload_id')===uploads[2].body.get('upload_id'))`, "true")
						b.evaluate(`composer().querySelector('[data-clear-func]').click();uploads[3].finish(true);'clear'`)
						b.waitFor("clear canceled upload", `statusOfUpload()`, `["",false,false]`)
						b.waitFor("cleared session", `String(!sessionStorage.getItem(owner)&&!composer().querySelector('[data-pending-attachment]'))`, "true")
					}
				})
			})
		}
	}
}
