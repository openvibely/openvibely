package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/web/static"
)

func TestBrowserFunctional_WorkspaceTabTransitions(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><script src="%s"></script>`, static.URL("workspace-tabs.js"))
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "workspace-tab-transitions", func(b *composerFocusCDP) {
		b.waitFor("tab store loaded", `String(!!window.openVibelyWorkspaceTabs)`, "true")
		b.evaluate(`(() => {
const assert=(condition,message)=>{if(!condition)throw Error(message)};
let writes=0;
const tabs=openVibelyWorkspaceTabs.create({version:1,selected:'p',tabs:[{id:'p',kind:'project',project_id:'p'}]},()=>writes++);
const a={task_id:'a',project_id:'p'},b={task_id:'r-0123456789abcdef-b',project_id:'r-0123456789abcdef-project'},c={task_id:'c',project_id:'p'};
assert(!tabs.owner('a'),'unopened task has no tab owner');
assert(tabs.snapshot().tabs.length===1,'project only');
assert(tabs.openTask(a)&&tabs.openTask(b),'open explicit tabs');
const destinationID=tabs.owner('a').id;
assert(tabs.combine(b,a),'cross-project combine');
let state=tabs.snapshot();
assert(state.tabs.length===2 && state.selected===destinationID,'combine removes source and keeps destination slot');
assert(tabs.owner('a').id===tabs.owner(b.task_id).id,'pair has one owner');
assert(tabs.select(tabs.owner('a').id,'a') && tabs.owner('a').focused_task_id==='a','select existing half');
assert(!tabs.combine(c,a),'no silent third-pane replacement');
assert(tabs.openTask(a) && tabs.snapshot().tabs.length===2,'opening existing task deduplicates');
const before=JSON.stringify(tabs.snapshot());
assert(!tabs.reorder(['p','p']) && JSON.stringify(tabs.snapshot())===before,'reject ambiguous reorder atomically');
assert(!tabs.close('p'),'retain final project tab');
assert(tabs.reorder([destinationID,'p']),'reorder split and project');
assert(tabs.swap(destinationID) && tabs.owner('a').tasks[0].task_id===b.task_id,'swap retains ownership');
assert(tabs.separate(destinationID),'separate pair');
assert(tabs.snapshot().tabs.length===3 && tabs.owner('a').id!==tabs.owner(b.task_id).id,'separate adjacent tabs');
assert(tabs.combine(b,a),'recombine');
const pair=tabs.owner('a');
assert(tabs.close(pair.id,'a'),'close one half');
assert(tabs.owner(b.task_id).kind==='task' && !tabs.owner('a'),'collapse to remaining thread');
const restored=openVibelyWorkspaceTabs.create(tabs.snapshot());
assert(JSON.stringify(restored.snapshot())===JSON.stringify(tabs.snapshot()),'refresh restores order and selection');
assert(restored.close(restored.owner(b.task_id).id,b.task_id) && restored.snapshot().selected==='p','closing last thread falls back to project');
assert(writes>0,'mutations persisted through callback');
const old={task_id:'b',project_id:'p'};
assert(restored.combine(b,a) && restored.openTask(old),'standalone source and paired destination');
assert(restored.moveTask('b',b.task_id,b.project_id) && !restored.owner('b') && restored.snapshot().selected===restored.owner('a').id && restored.owner('a').focused_task_id===b.task_id,'follow selected source without replacing destination pair');
assert(restored.combine(old,c) && restored.select(restored.owner('c').id,'c'),'select source partner');
assert(restored.moveTask('b',b.task_id,b.project_id) && restored.owner('c').kind==='task' && restored.snapshot().selected===restored.owner('c').id,'keep selected partner');
assert(restored.openTask(old) && restored.combine(b,old),'both locations in one split');
assert(restored.moveTask('b',b.task_id,b.project_id) && restored.owner(b.task_id).kind==='task' && !restored.owner('b'),'collapse matching split');
const pinned=Array.from({length:65},(_,i)=>({id:'project:p'+i,kind:'project',project_id:'p'+i}));
let saved;
const large=openVibelyWorkspaceTabs.create({version:1,selected:pinned[0].id,tabs:pinned},state=>saved=JSON.stringify(state));
assert(large.openProject('another') && large.openTask(a) && large.openTask(b),'open beyond 64 pinned projects');
assert(large.combine(b,a) && !large.combine(c,a),'large layouts still allow only two tasks per pair');
assert(large.separate(large.owner('a').id),'separate beyond 64 tabs');
assert(large.snapshot().tabs.length===68 && JSON.stringify(openVibelyWorkspaceTabs.create(JSON.parse(saved)).snapshot())===saved,'restore large layout');
return 'passed';
})()`)
	})
}
