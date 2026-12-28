package pages

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_TaskPaneRequestQueues(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	release := make(chan struct{})
	server := taskCatalogServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Query().Has("model_options") {
			id := "added-project-left"
			if strings.HasPrefix(r.URL.Query().Get("project_id"), "r-") {
				id = "added-project-right"
			}
			options := components.ComposerModelOptions([]models.LLMConfig{{ID: id, Name: id, Model: id, Provider: models.ProviderOpenAI}}, "")
			if err := options.Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		if r.URL.Path == "/test/block" {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			w.WriteHeader(204)
			return
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) >= 2 && parts[0] == "tasks" && (parts[1] == "left" || parts[1] == "right") {
			id := parts[1]
			task := &models.Task{ID: id, ProjectID: map[string]string{"left": "project-left", "right": "r-0123456789abcdef-project-right"}[id], Title: id, Status: models.StatusCompleted, Category: models.CategoryCompleted}
			ctx := r.Context()
			if r.Header.Get("X-Task-Pane") == "1" {
				ctx = components.WithTaskPane(ctx)
			}
			if len(parts) == 2 {
				thread := components.TaskThreadView(task, nil, nil, nil, nil, nil, false, 30)
				if err := TaskDetailContent(task, nil, nil, nil, nil, nil, nil, "chat", nil, thread).Render(ctx, w); err != nil {
					t.Error(err)
				}
				return
			}
			if len(parts) == 3 && parts[2] == "changes" {
				if r.Header.Get("X-Task-Pane") != "1" || r.URL.Query().Get("project_id") != task.ProjectID {
					http.Error(w, "wrong request owner", 400)
					return
				}
				fmt.Fprintf(w, `<p data-loaded-changes="%s">Changes for %s</p>`, id, id)
				return
			}
		}
		if r.URL.Path != "/" {
			w.WriteHeader(204)
			return
		}
		children := templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
			_, err := fmt.Fprint(w, `<div id="pane-host"></div><div id="blocked-response"></div>`)
			return err
		})
		if err := layout.Base("Request queues", nil, "").Render(templ.WithChildren(r.Context(), children), w); err != nil {
			t.Error(err)
		}
	}))
	defer func() { close(release); server.Close() }()
	runComposerFocusCDP(t, chrome, server.URL, "pane-request-queues", func(b *composerFocusCDP) {
		b.waitFor("pane host ready", `String(!!window.openVibelyTaskPaneHost && !!document.getElementById('pane-host'))`, "true")
		b.evaluate(`window.catalogIDs=new Map();const send=WebSocket.prototype.send;
		 WebSocket.prototype.send=function(payload){
		  const cmd=JSON.parse(payload);
		  if(cmd.op==='task_catalog' && cmd.task_pane)catalogIDs.set(cmd.id,cmd.server_id);
		  if(cmd.op==='unsubscribe')catalogIDs.delete(cmd.id);
		  return send.call(this,payload);
		 };'track catalog lifetime'`)
		b.evaluate(`window.host=openVibelyTaskPaneHost.create(document.getElementById('pane-host'));host.show({tasks:[{task_id:'left',project_id:'project-left'},{task_id:'right',project_id:'r-0123456789abcdef-project-right'}]});'mount'`)
		b.waitFor("both workspaces loaded", `String(document.querySelectorAll('[data-task-pane][data-task-workspace-root]').length===2)`, "true")
		for _, event := range []string{"openvibely:provider-models-updated", "openvibely:workspace-restored"} {
			b.evaluate(`document.dispatchEvent(new CustomEvent('` + event + `'));'refresh models'`)
			b.waitFor("both panes can send with their own models after "+event, `String(['left','right'].every(id=>{
			 const pane=document.querySelector('[data-task-pane][data-task-id="'+id+'"]');
			 const form=pane.querySelector('form[id^="task-thread-form"]');
			 const menu=pane.querySelector('[data-options="agent_id"]');
			 return !form.dataset.modelCatalogPending && form.querySelector('[id$="-primary-action"] button[type=submit]:enabled') &&
			   [form,menu].every(el=>el?.querySelectorAll('[data-value^="added-project-"]').length===1 && el.querySelector('[data-value="added-project-'+id+'"]'));
			}))`, "true")
		}
		modifier := 2 // Control
		if b.evaluate(`String(/Mac|iPhone|iPad|iPod|iOS/i.test(navigator.userAgentData?.platform || navigator.platform || navigator.userAgent))`) == "true" {
			modifier = 4 // Meta
		}
		for _, id := range []string{"right", "left"} {
			b.click(`[data-task-pane][data-task-id="` + id + `"] [data-chat-transcript]`)
			b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "m", "code": "KeyM", "modifiers": modifier}, nil)
			if got := b.evaluate(`document.querySelector('.chat-model-select[aria-expanded=true]')?.closest('[data-task-pane]')?.dataset.taskId || 'none'`); got != id {
				t.Fatalf("Models shortcut opened %s after clicking %s transcript", got, id)
			}
			b.evaluate(`ovModelPicker.close(false);'closed'`)
		}
		b.evaluate(`window.left=document.querySelector('[data-task-pane][data-task-id=left]');window.right=document.querySelector('[data-task-pane][data-task-id=right]');window.blockDone=false;htmx.ajax('GET','/test/block',{target:document.getElementById('blocked-response'),swap:'innerHTML'}).then(()=>blockDone=true);'body request held'`)
		b.evaluate(`taskWorkspaceFor(right).openChanges();taskWorkspaceFor(left).openChanges();for(const id of ['left','right'])window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{task_id:id,type:'task_status_changed',status:'running'}}));'concurrent controls'`)
		b.waitFor("both changes and action updates bypass page-wide queue", `String(!blockDone && [left,right].every(root=>root.querySelector('[data-loaded-changes="'+root.dataset.taskId+'"]') && root.querySelector('[data-run-url]')?.disabled))`, "true")
		b.waitFor("responses preserve unique action IDs", `String(taskPaneElement(left,'task-detail-actions')!==taskPaneElement(right,'task-detail-actions') && !document.getElementById('task-detail-actions'))`, "true")
		b.waitFor("both catalogs subscribed", `String(catalogIDs.size===2)`, "true")
		b.evaluate(`window.siblings=[0,1].map(()=>{
		 const pane=document.createElement('div');pane.dataset.projectId='other';document.body.append(pane);
		 watchTaskCatalog({server:'local',defaultID:'other-model'},pane).catch(()=>{});return pane;
		});'subscribe matching owners'`)
		b.waitFor("matching panes add only one watch", `String(catalogIDs.size)`, "3")
		b.evaluate(`htmx.swap(siblings[0],'',{swapStyle:'delete',settleDelay:0});'release first'`)
		b.waitFor("second owner keeps the shared watch", `String(!siblings[0].isConnected && catalogIDs.size===3)`, "true")
		b.evaluate(`htmx.swap(siblings[1],'',{swapStyle:'delete',settleDelay:0});'release second'`)
		b.waitFor("last owner releases shared watch", `String(catalogIDs.size)`, "2")
		b.evaluate(`host.retain(['right']);'close left'`)
		b.waitFor("closed pane retained with both catalogs", `String(left.isConnected && !!left.closest('[data-retained-thread]') && catalogIDs.size===2)`, "true")
		b.evaluate(`host.clearInactive();'evict left'`)
		b.waitFor("only remote pane and catalog remain", `String(!left.isConnected && right.isConnected && catalogIDs.size===1 && [...catalogIDs.values()][0]==='0123456789abcdef')`, "true")
		b.evaluate(`host.destroy();'close host'`)
		b.waitFor("pane catalogs released", `String(catalogIDs.size)`, "0")
	})
}
