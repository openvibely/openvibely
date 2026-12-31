package pages

import (
	"os/exec"
	"testing"
)

// Execute the production handlers with controlled event targets, including cases
// that ordinary keyboard-navigation tests do not exercise (IME and modifiers).
func TestKeyboardAuditGuardsAndComposerCleanup(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	script := `
const fs=require('fs'), assert=require('assert');
const read=p=>fs.readFileSync(p,'utf8');
const between=(s,a,b)=>s.split(a)[1].split(b)[0];
const event=(extra={})=>Object.assign({key:'Enter',preventDefault(){this.defaultPrevented=true},target:{closest(){return false}}},extra);
const pickerDocument={addEventListener(){}};
let clicks=0,secondClicks=0,scrolled=null,noDefault=false;
const pickerWindow={addEventListener(){},openVibelyScrollIntoPanel(item){scrolled=item}};
new Function('document','window','MutationObserver',read('../menu_controller.js'))(pickerDocument,pickerWindow,class {observe(){}});
const option={closest(){return null},matches(){return false},click(){clicks++},focus(){pickerDocument.activeElement=this}};
const secondOption={...option,click(){secondClicks++}};
const search={};
const ui=pickerWindow.ovMenuController.searchable({search,options:()=>[option,secondOption]});
let body=between(read('../components/inspector_controls.templ'),"on(picker, 'keydown', function(e) {",'\n  });');
let handler=new Function('ui','picker','search','return function(e,active,optionsState="ready",isBusy){'+body+'}')(ui,{hasAttribute(){return noDefault}},search);
for(const extra of [{isComposing:true},{keyCode:229},{defaultPrevented:true},{metaKey:true},{ctrlKey:true},{altKey:true},{shiftKey:true}]) handler(event({target:search,...extra}),option);
handler(event({target:search}),option,'ready',()=>true);
for(const state of ['loading','missing','failed']) {
 const enter=event({target:search});
 handler(enter,option,state);
 assert.equal(enter.defaultPrevented,true);
}
assert.equal(clicks,0); handler(event({target:search}),option);assert.equal(clicks,1);
handler(event({key:'ArrowDown',target:search}),option);
assert.equal(pickerDocument.activeElement,secondOption);assert.equal(scrolled,secondOption);
handler(event({target:secondOption}),option,'loading');assert.equal(secondClicks,0);
handler(event({target:secondOption}),option,'missing');assert.equal(secondClicks,1);assert.equal(clicks,1);
pickerDocument.activeElement=null;noDefault=true;
handler(event({target:search}),null);assert.equal(clicks,1);
handler(event({key:'ArrowUp',target:search}),null);assert.equal(pickerDocument.activeElement,secondOption);
body=between(read('../../assets/files/file-viewer.js'),"dialog.addEventListener('keydown',event=>{",'\n });');
let zooms=0,navigations=0,closed=0;
handler=new Function('event','currentKind','window','show','index','close',body);
const galleryWindow={OVFileImage:{key(){zooms++}}};
const galleryKey=(extra,kind='image')=>handler(event(extra),kind,galleryWindow,()=>navigations++,0,()=>closed++);
for(const extra of [{metaKey:true},{ctrlKey:true},{altKey:true},{isComposing:true},{defaultPrevented:true}]) galleryKey({...extra,key:'0'});
assert.equal(zooms,0);galleryKey({key:'+',shiftKey:true});assert.equal(zooms,1);
galleryKey({key:'+'},'document');assert.equal(zooms,1);
galleryKey({key:'ArrowRight',target:{closest(){return true}}});assert.equal(navigations,0);
galleryKey({key:'ArrowRight'});assert.equal(navigations,1);
galleryKey({key:'Escape'});assert.equal(closed,1);
body=between(read('task_workspace_script.templ'),"on(panel, 'keydown', function(event) {",'\n\t\t});');
let selectedCount=0;handler=new Function('event','selected','tabNames','selectTab','panel','opener',body);
const panel={dataset:{},querySelector(){return {focus(){}}}};
for(const extra of [{metaKey:true},{ctrlKey:true},{altKey:true},{shiftKey:true}]) handler(event({...extra,key:'ArrowRight',target:{closest(){return {}}}}),'details',['details','schedules'],()=>selectedCount++,panel,{});
assert.equal(selectedCount,0);
body=between(read('../layout/project_tabs.templ'),"var tab = event.target.closest('[data-project-tab],[data-workspace-tab]');\n    if (!tab) return;",'\n   });');
handler=new Function('event','list',body);
handler(event({metaKey:true}),{querySelectorAll(){throw Error('modified arrow reached tab navigation')}});
body=between(read('../layout/base.templ'),"if (event.key !== 'Escape' || event.defaultPrevented || event.isComposing) return;",'\n\t\t\t\t\t\t});');
body="if (event.key !== 'Escape' || event.defaultPrevented || event.isComposing) return;"+body;
let cleared=0;
class MockHTMLElement {}
const escapeHandler=new Function('event','document','closeCardFilterDropdown','HTMLElement',body);
handler=(event,doc,close)=>escapeHandler(event,doc,close,MockHTMLElement);
let menuOpen=true,popoverOpen=false,popoverQueries=0;
const doc={querySelector(selector){
 if(selector==='[popover]:popover-open'){
  assert.equal(typeof MockHTMLElement.prototype.showPopover,'function','unsupported popover selector queried');
  popoverQueries++;return popoverOpen;
 }
 return menuOpen;
},querySelectorAll(selector){if(selector.includes('aria-modal') || selector.includes('.dropdown-open')) return [];return [{closest(){return this},_openVibelyClearSelection(){cleared++}}]}};
handler(event({key:'Escape'}),doc,()=>{});assert.equal(cleared,0);
menuOpen=false;handler(event({key:'Escape',defaultPrevented:true}),doc,()=>{});assert.equal(cleared,0);
handler(event({key:'Escape'}),doc,()=>{});assert.equal(cleared,1);assert.equal(popoverQueries,0);
MockHTMLElement.prototype.showPopover=function(){};
popoverOpen=true;handler(event({key:'Escape'}),doc,()=>{});assert.equal(cleared,1);assert.equal(popoverQueries,1);
popoverOpen=false;handler(event({key:'Escape'}),doc,()=>{});assert.equal(cleared,2);assert.equal(popoverQueries,2);
// Stop at the last modifier listener, not safeSubmit: submission handlers can
// live between these blocks and require a full DOM form outside this audit's scope.
const composer=read('../../assets/chat-composer.js');
const modifierStart='// Dispose global modifier listeners when this composer is replaced.';
const modifierEnd="window.addEventListener('blur', consumeShortcutModifierVisual, {signal: modifierAbort.signal});";
assert(composer.indexOf(modifierStart)>=0,'modifier cleanup start missing');
assert(composer.indexOf(modifierEnd,composer.indexOf(modifierStart))>=0,'modifier cleanup end missing');
body=between(composer,modifierStart,modifierEnd)+modifierEnd;
let observer,updates=0;const form={isConnected:true};const document=new EventTarget(),window=new EventTarget();document.body={};
class Observer{constructor(fn){this.fn=fn;observer=this}observe(){}disconnect(){this.disconnected=true}}
new Function('form','document','window','MutationObserver','isShortcutModifierKey','updatePrimaryActionModifierVisual','consumeShortcutModifierVisual','shortcutModifierHeld',body)(form,document,window,Observer,()=>true,()=>updates++,()=>updates++,false);
document.dispatchEvent(new Event('keydown'));assert.equal(updates,1);
form.isConnected=false;observer.fn();assert(form._modifierAbort.signal.aborted);assert(observer.disconnected);
document.dispatchEvent(new Event('keydown'));document.dispatchEvent(new Event('keyup'));window.dispatchEvent(new Event('blur'));assert.equal(updates,1);
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("keyboard regression: %v\n%s", err, output)
	}
}
