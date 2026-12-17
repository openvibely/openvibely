package components

import (
	"os"
	"os/exec"
	"testing"
)

func TestWindowedThreadResumesWithoutFullSnapshot(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	source, err := os.ReadFile("../../assets/thread-snapshots.js")
	if err != nil {
		t.Fatal(err)
	}
	harness := `
const assert=(v,m)=>{if(!v)throw Error(m)}, calls=[];
global.document={querySelectorAll(){return []},addEventListener(){},getElementById(){return null}};
global.window={addEventListener(){},dispatchEvent(){},openVibelyLive:{execution(...args){
 calls.push(args);return {offset:args[1],listeners:{},addEventListener(k,f){this.listeners[k]=f},close(){this.closed=true}};
}}};
global.location={search:''};global.setInterval=()=>0;
`
	checks := `
(async()=>{
const cache=window.openVibelyThreadCache;
cache.execution('execution','project','visible suffix',{closest:()=>null,getAttribute:n=>n==='data-output-window'?'cursor':null},9000000);
assert(calls.length===1&&calls[0][1]===9000000,'must resume from absolute offset');
assert(cache.runs.size===0,'must not cache suffix as complete history');
cache.discover([{id:'execution',project_id:'project',task_id:'task'}]);
assert(calls.length===1,'background discovery must not replay omitted history');
const left={},right={},pane=pair=>({closest:sel=>sel==='[data-execution-pair]'?pair:null});
const attach=(pair,offset)=>cache.windowExecution('execution','project',offset,pane(pair));
const a=attach(left,9000000), b=attach(right,9000000);
assert(a!==b&&calls.length===3&&calls.slice(1).every(c=>c[1]===9000000&&c[3]),'expected independent bounded subscriptions with inputs');
const html=pair=>cache.inputState(pair,'project','execution').inputs.html;
a.listeners.input_snapshot({data:'left'});b.listeners.input_snapshot({data:'right'});
assert(html(left)==='left'&&html(right)==='right','input snapshots leaked across windows');
a.close();const resumed=attach(left,9000042);
resumed.listeners.input_snapshot({data:'new'});a.listeners.input_snapshot({data:'stale'});
assert(!b.closed&&b.offset===9000000&&resumed.offset===9000042,'reopen changed sibling offset or connection');
assert(html(left)==='new'&&html(right)==='right'&&cache.runs.size===0,'stale snapshot or full replay on reopen');
})().catch(e=>{console.error(e);process.exitCode=1});`
	if out, err := exec.Command(node, "-e", harness+string(source)+checks).CombinedOutput(); err != nil {
		t.Fatalf("windowed cache: %v\n%s", err, out)
	}
}
