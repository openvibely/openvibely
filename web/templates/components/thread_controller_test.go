package components

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestThreadControllerViewLifecycle(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	var buf bytes.Buffer
	if err := ThreadControllerScript().Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	source := html[strings.Index(html, "<script>")+len("<script>") : strings.LastIndex(html, "</script>")]
	harness := `
const listeners = {}, streams = [], cacheCalls = [], liveCalls = [], suppressed = [];
global.document = {addEventListener:(name,fn)=>listeners[name]=fn};
global.window = {addEventListener:(name,fn)=>listeners[name]=fn};
function stream(args) { const s={args,closed:0,close(){this.closed++}};streams.push(s);return s; }
window.openVibelyThreadCache={
 execution:(...args)=>{cacheCalls.push(args);return stream(args)},
 suppressReplay:(...args)=>suppressed.push(args)
};
window.openVibelyLive={execution:(...args)=>{liveCalls.push(args);return stream(args)}};
const assert=(ok,msg)=>{if(!ok)throw Error(msg)};
`
	checks := `
const controller=window.openVibelyThreadController;
const first={isConnected:true,dataset:{}}, second={isConnected:true,dataset:{}};
const a=controller.attach('a','project','hé',first,3);
assert(a.args[2]==='hé'&&a.args[4]===3,'seed or UTF8 cursor lost');
const b=controller.attach('a','project','hé!',first,4);
assert(a.closed===1&&b.closed===0,'reattach did not replace view listener');
a.close();assert(b.closed===0,'old close detached current listener');
const c=controller.attach('b','project','',second,0);
first.isConnected=false;listeners['htmx:afterSwap']();
assert(b.closed===1&&c.closed===0,'swap detached a preserved view or leaked a removed one');
listeners['htmx:historyRestore']();assert(b.closed===1,'view close was not idempotent');
controller.detach(second);controller.detach(second);assert(c.closed===1,'explicit detach was not idempotent');
first.isConnected=true;
const leftLease=controller.attach('left','project-left','',first,0);
const rightLease=controller.attach('right','project-right','',second,0);
const leftPane={contains:node=>node===first}, rightPane={contains:node=>node===second};
assert(controller.hasStreams(leftPane)&&controller.hasStreams(rightPane),'pane subscription detection failed');
first._sseConnected=second._sseConnected=true;
controller.detachWithin(leftPane);
assert(!first._sseConnected&&second._sseConnected,'only the refreshed pane should reattach its stream');
assert(leftLease.closed===1&&rightLease.closed===0,'refresh crossed pane ownership');
assert(!controller.hasStreams(leftPane)&&controller.hasStreams(rightPane),'closed pane still counted active');
controller.detachWithin(rightPane);
assert(rightLease.closed===1,'surviving pane could not close independently');
const leases=[0,1,2].map(i=>controller.attach('bulk'+i,'project','',{isConnected:true,dataset:{}},0));
window._chatEventSources=leases.slice();
window._threadEventSources=leases.slice();
window._chatEventSourceByExec={bulk0:leases[0],bulk1:leases[1],bulk2:leases[2]};
const replacement={};window._chatEventSourceByExec.bulk0=replacement;
window._chatEventSources.slice().forEach(s=>s.close());
assert(leases.every(s=>s.closed===1),'bulk cleanup skipped a lease');
assert(window._chatEventSources.length===0&&window._threadEventSources.length===0,'legacy arrays retain closed leases');
assert(Object.keys(window._chatEventSourceByExec).length===1&&window._chatEventSourceByExec.bulk0===replacement,'close removed replacement or retained old lease');
// A short display seed must resume at the full transcript's byte offset.
const bounded={isConnected:true,dataset:{outputWindow:'9000:live-10000-digest'}};
const cachedBefore=cacheCalls.length, liveBefore=liveCalls.length;
const boundedLease=controller.attach('bounded','project','short tail',bounded,10000);
assert(cacheCalls.length===cachedBefore,'bounded output entered full-source cache');
assert(liveCalls.length===liveBefore+1&&boundedLease.args.join(',')==='bounded,10000,project','bounded output replayed from seed length instead of absolute offset');
assert(JSON.stringify(suppressed)==='[["bounded","project"]]','bounded output did not suppress background replay');
const reopened=controller.attach('bounded','project','new tail',bounded,10020);
assert(boundedLease.closed===1&&reopened.closed===0,'bounded reattach leaked old subscription');
assert(reopened.args.join(',')==='bounded,10020,project'&&cacheCalls.length===cachedBefore,'bounded reopen lost offset or used full-source cache');
bounded.isConnected=false;listeners['htmx:afterSwap']();
assert(reopened.closed===1,'removed bounded view leaked subscription');
assert(suppressed.length===2,'bounded reattach did not suppress replay');
// Bounded views also work when the optional snapshot cache is unavailable.
delete window.openVibelyThreadCache;
bounded.isConnected=true;
const uncached=controller.attach('bounded','project','tail',bounded,10040);
assert(uncached.args.join(',')==='bounded,10040,project','uncached bounded offset changed');
controller.detach(bounded);assert(uncached.closed===1,'uncached bounded view did not detach');
const fallback=controller.attach('fallback','project','seed',second,4);
assert(fallback.args.join(',')==='fallback,4,project','transport fallback offset changed');
listeners.pagehide();assert(fallback.closed===1,'pagehide leaked listener');
assert(controller.render===window.renderLiveChatContent&&controller.restore===window.restoreChatTranscriptScroll&&controller.schedule===window.scheduleChatContentRender,'compatibility globals have separate owners');
`
	// Initializing another page must not replace the controller or lose its leases.
	script := harness + source + "\nconst owner=window.openVibelyThreadController;\n" + source + "\nassert(owner===window.openVibelyThreadController,'controller replaced on page initialization');\n" + checks
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("controller lifecycle: %v\n%s", err, output)
	}
}

func TestThreadControllerWaitingForOutput(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	var buf bytes.Buffer
	if err := ThreadControllerScript().Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	source := html[strings.Index(html, "<script>")+len("<script>") : strings.LastIndex(html, "</script>")]
	harness := `
const assert = require('node:assert/strict');
let now = 100000, timers = new Map(), announcements = 0, row;
Date.now = () => now;
global.setTimeout = (fn, ms) => { timers.set(fn, now + ms); return fn; };
global.clearTimeout = fn => timers.delete(fn);
function advance(ms) {
    now += ms;
    for (const [fn, due] of timers) if (due <= now) { timers.delete(fn); fn(); }
}
global.document = {addEventListener(){}, createElement(){return {
    dataset:{}, setAttribute(k,v){this[k]=v}, append(...children){this.children=children},
    remove(){this.isConnected=false; row=null},
    get textContent(){return this.text || ''},
    set textContent(v){if(this.role==='status' && v) announcements++; this.text=v}
}}};
global.window = {addEventListener(){}, openVibelyLive:{execution(){return {
    addEventListener(name,fn){this[name]=fn}, close(){}
}}}};
`
	checks := `
const c = window.openVibelyThreadController;
const bubble = {querySelector(){return row}, appendChild(el){row=el; el.isConnected=true}};
const pair = {dataset:{startedAt:new Date(now-60000).toISOString()}};
const view = {dataset:{},parentElement:bubble,closest:()=>pair};
const attach = () => c.attach('id','project','',view,0);
let stream = attach();
advance(4999); stream.message({data:'quick'}); stream.close(); advance(5000);
assert.equal(announcements,0); assert.equal(timers.size,0);
stream = attach(); advance(5000);
const [label, clock] = row.children;
assert.equal(label.textContent,'Waiting for output');
assert.equal(clock['aria-hidden'],'true'); assert.equal(clock.textContent,' · 1m 14s elapsed');
advance(1000); assert.equal(clock.textContent,' · 1m 15s elapsed'); assert.equal(announcements,1);
stream.message({data:'tool'}); assert.equal(label.textContent+clock.textContent,'');
advance(4000); stream.message({data:'result'}); advance(1000); assert.equal(announcements,1);
advance(4000); assert.equal(announcements,2);
stream = attach(); assert.equal(row.children[0].textContent,''); assert.equal(timers.size,1);
advance(5000); assert.equal(row.children[1].textContent,' · 1m 29s elapsed');
stream.reset({data:'new output'}); assert.equal(row.children[0].textContent,'');
advance(5000); c.detach(view); assert.equal(row,null); assert.equal(timers.size,0);
`
	if output, err := exec.Command(node, "-e", harness+source+checks).CombinedOutput(); err != nil {
		t.Fatalf("stream waiting status: %v\n%s", err, output)
	}
}
