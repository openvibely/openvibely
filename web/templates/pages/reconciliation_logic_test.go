package pages

import (
	"testing"

	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserLogic_WorkspaceRestorePlan(t *testing.T) {
	controller := logicAsset(t, "workspace-tab-controller.js")
	runBrowserLogic(t, logicAsset(t, "workspace-tabs.js")+"\n"+logicSection(t, controller, "function withoutDeleted(", "function initial("), `
const options={project:()=> 'p2'}, moves=new Map(), deletedTasks=new Set();
const saved={version:1,selected:'pair',tabs:[
    {id:'project:p1',kind:'project',project_id:'p1'},
    {id:'pair',kind:'split',focused_task_id:'a',tasks:[{task_id:'a',project_id:'p1'},{task_id:'b',project_id:'p2'}]}
]};
const original=JSON.stringify(saved);
if (availableTabs(saved,()=>true)!==saved) throw Error('unnecessary preference write');
const recovered=availableTabs(saved,id=>id==='p2');
if (recovered.selected!=='pair' || recovered.tabs.length!==2 ||
    !recovered.tabs.some(t=>t.kind==='project' && t.project_id==='p2') ||
    recovered.tabs.find(t=>t.id==='pair').tasks[0].task_id!=='b') throw Error('lost available split member');
moves.set('a',{task_id:'c',project_id:'p2'});
deletedTasks.add('a');
if (withoutDeleted(saved).tabs[1].focused_task_id!=='c') throw Error('applied tombstone before move');
deletedTasks.add('c');
const remaining=withoutDeleted(saved).tabs[1];
if (remaining.kind!=='task' || remaining.tasks[0].task_id!=='b' || JSON.stringify(saved)!==original)
    throw Error('incorrect moved task deletion');
`)
}

func TestBrowserLogic_MergeDeliveryDecision(t *testing.T) {
	sidebar := renderBrowserComponent(t, layout.Sidebar(nil, ""))
	// Keep the actual revision and deduplication stores. Record the effects that
	// the full merge workflows check against the mounted board and workspace.
	source := logicSection(t, sidebar, "function completeMergeRequest(", "window.acceptMergeRevision =") +
		logicSection(t, sidebar, "function applyMerge(", "function updateMergedTask(")
	runBrowserLogic(t, source, `
const effects=[],pendingMerges=new Map();
function updateMergedTask(data){effects.push('update:'+data.task_id)}
function showMergeToast(data,key){effects.push('toast:'+key)}
function finishMerge(id,ok){effects.push('finish:'+ok)}
function expect(...want){if(effects.join()!==want.join())throw Error('merge effects '+effects+' expected '+want);effects.length=0}
function deliver(id,token,revision){applyMerge({project_id:'p',task_id:id,merge:{token,target_branch:'main',merge_revision:revision}})}
deliver('a','',1);expect();
deliver('a','one',4);deliver('a','one',4);expect('update:a','toast:a:one');
deliver('b','one',1);expect('update:b','toast:b:one');
acceptMergeRevision('a',6,'confirmed');
deliver('a','stale',5);expect();
deliver('a','confirmed',5);deliver('a','confirmed',5);expect('toast:a:confirmed');
deliver('a','equal',6);expect('update:a','toast:a:equal');
deliver('a','legacy',0);expect('update:a','toast:a:legacy');
const ack={status:204,getResponseHeader:h=>h.endsWith('Token')?'equal':'6'};
pendingMerges.set('a',ack);
window.addEventListener('task-merge-acknowledged',()=>effects.push('ack'));
completeMergeRequest('a',{...ack});expect();
completeMergeRequest('a',ack);expect('finish:true');
acceptMergeRevision('a',7,'new');completeMergeRequest('a',ack);expect('finish:false');
for(let i=0;i<129;i++) deliver('owner'+i,'token',1);
if(seenMerges.size!==128 || mergeRevisions.size!==128 || mergeRevisions.has('owner0') || seenMerges.has('owner0:token'))
    throw Error('merge history must evict oldest entries');`)
}

func chatLogicSource(t *testing.T) string {
	t.Helper()
	return renderBrowserComponent(t, ChatContent(nil, nil, "chat", nil, nil, nil, false, false, 30))
}

func TestBrowserLogic_ComposerActionOwnership(t *testing.T) {
	chat := chatLogicSource(t)
	source := logicSection(t, chat, "window.refreshChatComposerAction = function()", "var drafts = window.ovThreadDrafts") +
		logicSection(t, chat, "async function syncSocketChat(", "window.syncChatTranscriptRevision =")
	runBrowserLogic(t, source, `
const pending=[],swaps=[],button={},messages={dataset:{windowLimit:30},hasAttribute:()=>false,querySelectorAll:()=>[]};
const root={isConnected:true,dataset:{projectId:'p'},getAttribute:()=> 'p',contains:()=>true,
    querySelector:id=>id==='#chat-messages'?messages:button};
const document={getElementById:id=>id==='chat-page-root'?root:button};
const htmx={swap:(_,html)=>swaps.push(html)};
window.openVibelyLive={chatSnapshots:true,taskSnapshot:()=>new Promise(resolve=>pending.push(resolve))};
window._chatRevisionSyncGeneration=1;
for(const order of [[0,1],[1,0]]){
    const send=window.refreshChatComposerAction(),stop=syncSocketChat(root,1,'next','execution');
    const releases=pending.splice(0);
    for(const index of order){
        releases[index]({html:index?'Stop':'Send',state:{pairs:[]}});
        await (index?stop:send);
    }
    if(swaps.splice(0).join()!=='Stop')throw Error('stale Send won '+order);
}
const old=window.refreshChatComposerAction(), current=window.refreshChatComposerAction();
pending.shift()({html:'old'});pending.shift()({html:'current'});await old;await current;
if(swaps.splice(0).join()!=='current')throw Error('superseded composer request');
const late=syncSocketChat(root,1,'late','execution');window._chatRevisionSyncGeneration++;
pending.shift()({html:'late'});await late;
if(swaps.length)throw Error('action survived navigation');`)
}

// Exercise the actual recovery entry point. Record a full transcript request
// as a miss, without attempting a DOM replacement in this blank target.
func TestBrowserLogic_ChatSnapshotMatch(t *testing.T) {
	source := logicSection(t, logicAsset(t, "live-transport.js"), "function outputHash(", "function applySnapshotAction(") +
		logicSection(t, chatLogicSource(t), "async function syncSocketChat(", "window.syncChatTranscriptRevision =")
	runBrowserLogic(t, source, `
const pair={dataset:{execId:'e',executionRevision:'r',execStatus:'failed'},querySelector:key=>({
    '[data-raw-content]':{dataset:{rawContent:'✓ output'}}, '[data-terminal-error]':{textContent:'bad'}
})[key]};
const state={pairs:['r'],revision:'new',expectedStatus:'failed',outputHash:'95bb1484237c5965',errorHash:'391e19133920b8'};
window._chatRevisionSyncGeneration=1;
for(const [rows,changes,id,hit] of [
 [[],{},null,false],[[pair],{},null,true],[[pair],{pairs:['other']},null,false],
 [[pair,pair],{},null,false],[[pair,pair],{earlier:true},null,true],
 [[pair],{pairs:['new']},'e',true],[[pair],{outputHash:''},'e',false],
 [[pair],{outputHash:'partial'},'e',false],[[pair],{errorHash:'other'},'e',false],
 [[pair],{expectedStatus:'completed'},'e',false]
]){
 const messages={dataset:{windowLimit:30},hasAttribute:()=>false,querySelectorAll:()=>rows};
 const root={isConnected:true,dataset:{projectId:'p'},contains:()=>true,querySelector:key=>key==='#chat-messages'?messages:null};
 const fallback=Error('requested transcript');
 window.openVibelyLive={streamMatches,taskSnapshot:(_,mode)=>{if(mode==='thread')throw fallback;return {state:{...state,...changes}}}};
 let accepted=false;
 try {accepted=await syncSocketChat(root,1,id,'revision')} catch(e){if(e!==fallback)throw e}
 if(accepted!==hit || (root.dataset.chatRevision==='new')!==hit)throw Error('snapshot '+JSON.stringify(changes));
}`)
}

func TestBrowserLogic_MovedDraftOwnership(t *testing.T) {
	source := logicSection(t, logicAsset(t, "task-mentions.js"), "window.ovThreadDrafts =", "// The editable DOM")
	// Blank targets have no origin. Model storage failure as well as success.
	runBrowserLogic(t, source, `
const saved=new Map(), drafts=window.ovThreadDrafts;
let blocked=false;
const sessionStorage={getItem:k=>saved.get(k)??null,setItem:(k,v)=>saved.set(k,v),removeItem:k=>{if(blocked)throw Error('blocked');saved.delete(k)}};
window.openVibelyWorkspacePrefix='scope:';
for(const key of [drafts.task('t'),drafts.chat('p')]){
 drafts.save(key,'original');window._taskThreadDrafts={};
 if(drafts.read(key)!=='original')throw Error('lost stored draft');
 drafts.save(key,'edited');drafts.removeIfUnchanged(key,'original');
 if(drafts.read(key)!=='edited')throw Error('overwrote later edit');
 blocked=true;drafts.removeIfUnchanged(key,'edited');blocked=false;
 if(drafts.read(key)!=='edited')throw Error('lost source after storage failure');
 drafts.removeIfUnchanged(key,'original','edited');
 if(drafts.read(key)!==undefined||saved.size)throw Error('moved draft retained');
}`)
}
