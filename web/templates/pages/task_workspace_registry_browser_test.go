package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/web/static"
)

func TestBrowserFunctional_TaskWorkspaceOwnership(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><script src="%s"></script><main data-task-pane-group>
<div><section id="a"><button id="task-details-opener--a">A details</button><textarea>A draft</textarea></section></div>
<div><section id="b"><button id="task-details-opener--b">B details</button><textarea>B draft</textarea></section></div>
</main><script>
window.controllers={};window.unregister={};window.calls=[];
for(const id of ['a','b']){
 const root=document.getElementById(id);
 const c={open:false,destroyed:false,openPanel(){this.open=true;calls.push(id+':open');openVibelyTaskWorkspaces.panelChanged(root,true)},closePanel(){this.open=false;calls.push(id+':close');openVibelyTaskWorkspaces.panelChanged(root,false)},isPanelOpen(){return this.open},destroy(){this.destroyed=true;unregister[id]()}};
 controllers[id]=c;unregister[id]=openVibelyTaskWorkspaces.register(root,c);
 root.querySelector('button').onclick=()=>openVibelyTaskWorkspaces.toggle(root);
}
openVibelyTaskWorkspaces.syncToggle(document.querySelector('main'));
</script>`, static.URL("task-workspaces.js"))
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "task-workspace-ownership", func(b *composerFocusCDP) {
		b.waitFor("two mounted controllers survive", `String(!!window.controllers && controllers.a && controllers.b && !controllers.a.destroyed && !controllers.b.destroyed)`, "true")
		b.click("[data-task-group-toggle]")
		b.waitFor("first inspector", `String(controllers.a.open && !controllers.b.open)`, "true")
		b.click("#b textarea")
		b.waitFor("focus switches panel owner", `String(!controllers.a.open && controllers.b.open && taskWorkspace===controllers.b)`, "true")
		b.click("[data-task-group-toggle]")
		b.waitFor("owner toggle closes", `String(!controllers.a.open && !controllers.b.open)`, "true")
		b.click("#a textarea")
		b.waitFor("focus preserves closed panel", `String(!controllers.a.open && !controllers.b.open && taskWorkspace===controllers.a)`, "true")
		b.click("[data-task-group-toggle]")
		b.click("#b textarea")
		b.waitFor("typing focus follows inspector", `String(!controllers.a.open && controllers.b.open)`, "true")
		b.evaluate(`controllers.b.destroy();document.getElementById('b').parentElement.remove();'closed'`)
		b.waitFor("closing one view retains the other controller and draft", `String(!controllers.a.destroyed && controllers.a.open && taskWorkspace===controllers.a && document.querySelector('#a textarea').value==='A draft')`, "true")
		b.evaluate(`controllers.a.destroy();'destroyed'`)
		b.waitFor("cleanup releases active reference", `String(taskWorkspace===null)`, "true")
	})
}
