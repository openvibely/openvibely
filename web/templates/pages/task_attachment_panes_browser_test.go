package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_TaskAttachmentPaneIsolation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><body><script>window.uploads=[];window.alerts=[];window.alert=x=>alerts.push(x);window.fetch=(url,options)=>new Promise((resolve,reject)=>{uploads.push({url,options,resolve,reject});options.signal?.addEventListener('abort',()=>reject(new DOMException('Aborted','AbortError')));});</script>`)
		for _, id := range []string{"left", "right"} {
			fmt.Fprintf(w, `<section data-task-pane id="task-detail-content" data-project-id="project-%s"><div id="task-thread-view" data-task-id="%s"><div id="messages-%s"></div>`, id, id, id)
			err := components.ChatInputForm(components.ChatInputFormConfig{FormID: "form-" + id, InputID: "input-" + id, TargetID: "messages-" + id, PostEndpoint: "/tasks/" + id + "/thread/send", TaskID: id}).Render(r.Context(), w)
			if err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, `</div></section>`)
		}
		fmt.Fprint(w, `<script>window.uploadTo=id=>{const input=document.querySelector('#form-'+id+' input[type=file]');const data=new DataTransfer();data.items.add(new File(['hello'],id+'.txt',{type:'text/plain'}));input.files=data.files;input.dispatchEvent(new Event('change',{bubbles:true}));};</script></body>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "task-attachment-pane-isolation", func(b *composerFocusCDP) {
		b.waitFor("composers loaded", `String(typeof window.uploadTo==='function')`, "true")
		b.evaluate(`uploadTo('left');uploadTo('right');'uploading'`)
		b.waitFor("both independent uploads start", `String(uploads.length===2)`, "true")
		b.waitFor("uploads use their own project", `String(uploads[0].url==='/chat/attachments?project_id=project-left' && uploads[1].url==='/chat/attachments?project_id=project-right')`, "true")
		b.evaluate(`const f=document.getElementById('form-left').closest('[data-task-pane]');f.dispatchEvent(new CustomEvent('htmx:beforeCleanupElement',{bubbles:true,detail:{elt:f}}));f.remove();'closed'`)
		b.waitFor("closing only aborts its own upload", `String(uploads[0].options.signal.aborted && !uploads[1].options.signal.aborted && alerts.length===0)`, "true")
		b.evaluate(`uploads[1].resolve({ok:true,json:async()=>({session_id:'session-right',attachments:[{filename:'right.txt',size:5,media_type:'text/plain'}]})});'accepted'`)
		b.waitFor("surviving composer receives attachment session", `String(document.getElementById('form-right-session-id').value==='session-right' && document.querySelectorAll('#form-right [data-pending-attachment]').length===1)`, "true")
	})
}
