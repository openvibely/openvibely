package components

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/stretchr/testify/require"
)

func TestBrowserFunctional_TaskMentions(t *testing.T) {
	chrome := testChromePath(t)
	var page bytes.Buffer
	ctx := context.Background()
	page.WriteString(`<!doctype html><html><head><meta charset="utf-8"><link rel="stylesheet" href="/static/app.css"><link rel="stylesheet" href="/static/app-utilities.css"><style>.ov-mention-editor{white-space:break-spaces;cursor:text}form{width:500px;margin-top:220px}</style><script src="/static/vendor/htmx.min.js"></script><script src="/static/task-mentions.js"></script></head><body data-test-result="pending"><script>
window.webkitSpeechRecognition = undefined;
window.SpeechRecognition = class {
 start() { window.testSpeech = this; }
 stop() {}
};
</script><div id="chat-page-root"><div id="messages"></div>`)
	require.NoError(t, ChatInputForm(ChatInputFormConfig{FormID: "chat-form", InputID: "message-input", ProjectID: "p", PostEndpoint: "/send", TargetID: "messages"}).Render(ctx, &page))
	require.NoError(t, layout.MentionBadgeStyles().Render(ctx, &page))
	page.WriteString(`</div><div id="sent-mentions" style="--p:60% 0.2 265">`)
	require.NoError(t, taskMentionText("[alice](ov://user/person1) [alice](ov://task/same)").Render(ctx, &page))
	page.WriteString(`</div><div id="task-thread-view">`)
	require.NoError(t, ChatInputForm(ChatInputFormConfig{FormID: "task-thread-form", InputID: "task-message-input", ProjectID: "p", TaskID: "other", AllowTaskServerMove: true, PostEndpoint: "/send", TargetID: "messages"}).Render(ctx, &page))
	page.WriteString(`</div><input name="destination_project" type="hidden" form="new-form" id="new-task-project">`)
	require.NoError(t, ChatInputForm(ChatInputFormConfig{FormID: "new-form", InputID: "new-input", ProjectInputID: "new-task-project", DestinationScope: "p", PostEndpoint: "/send", TargetID: "messages"}).Render(ctx, &page))
	require.NoError(t, templateui.TaskMentionPicker().Render(ctx, &page))
	page.WriteString(`<div id="browser-result">pending</div><script>
 window.openVibelyNavigate = url => window.visited=url;
 window.addEventListener('load',async()=>{
 const $=s=>document.querySelector(s), input=$('#message-input'), thread=$('#task-message-input'), dialog=$('#task-mention-dialog');
 const key=(el,key)=>el.dispatchEvent(new KeyboardEvent('keydown',{key,bubbles:true,cancelable:true}));
 const set=(el,text)=>{el.focus();el.value=text;el.dispatchEvent(new InputEvent('input',{data:text.slice(-1),bubbles:true}))};
 const check=(value,msg)=>{if(!value)throw Error(msg)};
 async function wait(fn){for(let i=0;i<200;i++){if(fn())return;await new Promise(r=>setTimeout(r,15))}throw Error('timeout '+fn)}
 try {
 for(const editor of [input,thread,$('#new-input')]) {
  const at=editor.form.querySelector('[data-mention-trigger]'), clip=editor.form.querySelector('label[aria-label="Attach files"]');
  check(at.className===clip.className && at.querySelector('svg').getAttribute('class')==='h-4 w-4','mismatched toolbar icon');
 }
 input.form.querySelector('[data-mention-trigger]').click();
 const searchTop=()=>$('#task-mention-search').getBoundingClientRect().top;
 const openingTop=searchTop();
 await wait(()=>dialog.open && dialog.querySelector('[data-searchable-selector-id]'));
 const mentionList=$('#task-mention-results');
 check(getComputedStyle(mentionList).overscrollBehavior==='none','mention list allows rubber-banding');
 mentionList.scrollTop=40;
 check(mentionList.scrollTop>0,'mention list cannot scroll');
 // Simulate a displaced list when another application took focus.
 const listbox=mentionList.querySelector('[role=listbox]');
 listbox.style.width='900px';
 mentionList.scrollLeft=55;
 check(mentionList.scrollLeft===55,'fixture needs horizontal overflow');
 const searchInput=$('#task-mention-search');
 searchInput.value='ui';
 window.dispatchEvent(new Event('blur'));
 window.dispatchEvent(new Event('focus'));
 check(mentionList.scrollLeft===0 && mentionList.scrollTop===40,'window focus lost list alignment or reading position');
 check(dialog.open && document.activeElement===searchInput && searchInput.value==='ui','window focus interrupted mention search');
 listbox.style.width='';
 set(searchInput,'Task');
 await wait(()=>!mentionList.inert && !mentionList.contains(listbox));
 check(mentionList.scrollTop===0,'new search retained old scroll position');
 check(searchTop()===openingTop,'mention search jumped when results loaded: '+openingTop+' to '+searchTop());
 check(!dialog.querySelector('[data-mention-username]') && $('#task-mention-search').placeholder==='Search Tasks','project Chat exposed people');
 key($('#task-mention-search'),'Escape');await wait(()=>!dialog.open);
 const trigger=thread.form.querySelector('[data-mention-trigger]');
 set(thread,'Review this');thread.setSelectionRange(7,11);trigger.focus();trigger.click();
 await wait(()=>dialog.open && dialog.querySelector('[data-mention-username]'));
 check(thread.value==='Review this','opening toolbar picker changed draft');
 set($('#task-mention-search'),'alice');key($('#task-mention-search'),'Escape');
 await wait(()=>!dialog.open && document.activeElement===thread);
 check(thread.value==='Review this' && thread.selectionStart===7 && thread.selectionEnd===11,'cancel lost draft selection '+thread.value+' '+thread.getSelection());
 trigger.click();
 await wait(()=>dialog.open && dialog.querySelector('[data-mention-username]'));
 check([...dialog.querySelectorAll('[data-breadcrumb-selector-section]')].map(n=>n.textContent.trim()).join(',')==='People,Tasks','section headings');
 const personSearch=$('#task-mention-search');
 set(personSearch,'alice');key(personSearch,'Enter');await wait(()=>!dialog.open);
 check(thread.querySelector('[data-user-mention]')?.textContent==='alice' && thread.value==='Review [alice](ov://user/person1) ','person chip '+thread.value);
 check(new FormData(thread.form).get('message')===thread.value,'plain username submission');
 document.execCommand('insertText',false,'@');await wait(()=>dialog.open && dialog.querySelector('[data-mention-username]'));
 dialog.querySelector('[data-searchable-selector-id="same"]').click();await wait(()=>!dialog.open);
 check(thread.value==='Review [alice](ov://user/person1) [alice](ov://task/same) ' && thread.querySelector('[data-user-mention]') && thread.querySelector('[data-task-mention]'),'mixed chips '+thread.value);
 for(const container of [thread,$('#sent-mentions')]){
   const user=container.querySelector('[data-user-mention]'), task=container.querySelector('[data-task-mention]');
   check(user.textContent==='alice','unexpected badge label '+user.textContent);
   const u=getComputedStyle(user), t=getComputedStyle(task);
   check(u.backgroundColor!=='rgba(0, 0, 0, 0)' && u.borderRadius!=='0px','missing badge styling '+container.id);
   for(const prop of ['backgroundColor','color','borderRadius','padding','fontWeight','lineHeight']) check(u[prop]===t[prop],'different '+prop+' in '+container.id);
   check(user.matches('span') && u.cursor!=='pointer' && task.matches('button') && t.cursor==='pointer','mention interactions '+container.id);
 }
 thread.setSelectionRange(7,7+'[alice](ov://user/person1)'.length);
 const personClip=new DataTransfer();
 thread.dispatchEvent(new ClipboardEvent('cut',{bubbles:true,cancelable:true,clipboardData:personClip}));
 check(personClip.getData('text/plain')==='@alice' && thread.value==='Review  [alice](ov://task/same) ','cut lost username or adjacent task '+thread.value);
 thread.dispatchEvent(new ClipboardEvent('paste',{bubbles:true,cancelable:true,clipboardData:personClip}));
 check(thread.value==='Review [alice](ov://user/person1) [alice](ov://task/same) ' && thread.querySelector('[data-user-mention]')?.textContent==='alice','person paste '+thread.value);
 set(input,'');input.dispatchEvent(new ClipboardEvent('paste',{bubbles:true,cancelable:true,clipboardData:personClip}));
 check(!input.querySelector('[data-user-mention]') && input.value==='@alice','project Chat should get plain text '+input.value);
 thread.focus();thread.setSelectionRange(0,thread.value.length);
 const mixedClip=new DataTransfer();
 thread.dispatchEvent(new ClipboardEvent('copy',{bubbles:true,cancelable:true,clipboardData:mixedClip}));
 set(input,'');input.dispatchEvent(new ClipboardEvent('paste',{bubbles:true,cancelable:true,clipboardData:mixedClip}));
 check(input.value==='Review @alice [alice](ov://task/same) ' && !input.querySelector('[data-user-mention]') && input.querySelector('[data-task-mention="same"]'),'mixed project Chat paste '+input.value);
 const plainClip=new DataTransfer(),plainMessage='@alice @lalalla npm install @types/node';
 plainClip.setData('text/plain', plainMessage);
 set(thread,'');thread.dispatchEvent(new ClipboardEvent('paste',{bubbles:true,cancelable:true,clipboardData:plainClip}));
 check(thread.value===plainMessage && !thread.querySelector('[data-user-mention]'),'plain text became a mention '+thread.value);
 set(thread,'[alice](ov://user/person1)');check(thread.querySelector('[data-user-mention="person1"]'),'restored draft lost mention');
 set(thread,'');
 set(input,'a@');check(!dialog.open,'email opened picker');
 for(let i=0;i<2;i++) {
   set(input,'@');await wait(()=>dialog.open && dialog.querySelector('[data-selector-active]'));
   const search=$('#task-mention-search');set(search,'Tab');key(search,i?'Tab':'Enter');
   check(!dialog.open && document.activeElement===input,'unique task did not complete immediately');
   await wait(()=>!dialog.open);check(input.value==='[Tab expansion](ov://task/t2) ','stale search result '+input.value);
 }
 // Let the server decide if more than one task matches a rapid confirmation.
 set(input,'@');await wait(()=>dialog.open && dialog.querySelector('[data-selector-active]'));
 const fast=$('#task-mention-search');
 set(fast,'Task 1');key(fast,'Enter');
 check(dialog.open && input.value==='@','guessed an ambiguous task');
 await wait(()=>!dialog.open);
 check(input.value==='[Task 13](ov://task/t13) ','wrong server choice');
 // Verify a refresh can remove or rename a task before it is accepted.
 set(input,'@');await wait(()=>dialog.open && dialog.querySelector('[data-selector-active]'));
 set(fast,'Task 8');
 await wait(()=>dialog.querySelector('[data-searchable-selector-empty]'));
 check(!dialog.querySelector('[data-searchable-selector-option]'),'deleted task still available');
 key(fast,'Enter');check(dialog.open && input.value==='@','deleted task inserted');
 set(fast,'Renamed');
 await wait(()=>dialog.querySelector('[data-searchable-selector-id="t1"]'));
 key(fast,'Enter');
 check(input.value==='[Renamed](ov://task/t1) ','stale title');
 const pastedTitle=$('#task-mention-search');
 set(input,'Review\n@');await wait(()=>dialog.open && dialog.querySelector('[data-selector-active]'));
 window.dispatchEvent(new Event('openvibely-project-catalog-updated'));
 check(dialog.open && document.activeElement===pastedTitle,'catalog refresh dismissed picker');
 const pasteTitle=value=>{
   pastedTitle.value=value;
   pastedTitle.dispatchEvent(new InputEvent('input',{inputType:'insertFromPaste',bubbles:true}));
 };
 pasteTitle('Tab');
 await wait(()=>dialog.querySelectorAll('[data-searchable-selector-option]').length===1);
 check(dialog.open && input.value==='Review\n@','partial match inserted');
 pasteTitle('Tab expansion');
 await wait(()=>dialog.querySelectorAll('[data-searchable-selector-option]').length===2);
 check(dialog.open && document.activeElement===pastedTitle && dialog.querySelector('[data-selector-active]')?.dataset.searchableSelectorId==='t2','exact title should be highlighted');
 key(pastedTitle,'ArrowUp');
 check(document.activeElement===pastedTitle && dialog.querySelector('[data-selector-active]')?.dataset.searchableSelectorId==='t1','arrow navigation moved focus out of mention search');
 key(pastedTitle,'Enter');
 check(input.value==='Review\n[Debug JSON error in Tab expansion](ov://task/t1) ','could not choose partial match');
 set(input,'@');await wait(()=>dialog.open && dialog.querySelector('[data-selector-active]'));
 pasteTitle('One');await wait(()=>!dialog.open);
 check(input.value==='[One](ov://task/t1) ','sole exact title not inserted');
 set(input,'Review\n@');await wait(()=>dialog.open && dialog.querySelector('[data-selector-active]'));
 pasteTitle('Tab expansion');
 await wait(()=>dialog.querySelectorAll('[data-searchable-selector-option]').length===2);
 key(pastedTitle,'Enter');
 const line='Review\n[Tab expansion](ov://task/t2)';
 check(input.value===line+' ','exact pasted title lost to partial match '+input.value);
 for(const tail of [' ', '', '\nnext']) {
   set(input,line+tail);window.ovTaskMentions.focus(input,0);
   const editor=input,rect=editor.querySelector('[data-task-mention]').getBoundingClientRect();
   editor.dispatchEvent(new MouseEvent('click',{bubbles:true,detail:1,clientX:rect.right+20,clientY:rect.top+rect.height/2}));
   document.execCommand('insertText',false,'!');
   check(input.value===line+(tail===' '?' !':'!'+tail),'click after badge '+JSON.stringify(input.value));
 }
 const lines='[One](ov://task/t1)\n[Tab expansion](ov://task/t2) ';
 for(const mode of ['text','boundary','wrong line','unsupported']) {
   set(input,lines);window.ovTaskMentions.focus(input,0);
   const editor=input,[one,two]=editor.querySelectorAll('[data-task-mention]');
   const rect=two.getBoundingClientRect();
   let measuredFirst=false;
   one.getBoundingClientRect=()=>{measuredFirst=true;return Element.prototype.getBoundingClientRect.call(one)};
   document.caretPositionFromPoint=mode==='unsupported'?undefined:()=>mode==='boundary'
     ? {offsetNode:editor,offset:Array.from(editor.childNodes).indexOf(two)+1}
     : {offsetNode:(mode==='text'?two:one).nextSibling,offset:0};
   try {
     editor.dispatchEvent(new MouseEvent('click',{bubbles:true,detail:1,clientX:rect.right+20,clientY:rect.top+rect.height/2}));
   } finally { delete document.caretPositionFromPoint; }
   if(mode==='text'||mode==='boundary')check(!measuredFirst,'scanned unrelated tag '+mode);
   document.execCommand('insertText',false,'!');
   check(input.value===lines+'!','multiple tags '+mode+' '+JSON.stringify(input.value));
 }
 set(input,'@');await wait(()=>dialog.open && dialog.querySelector('[data-selector-active]'));
 pasteTitle('Duplicate');
 await wait(()=>dialog.querySelectorAll('.truncate').length===2 && dialog.querySelector('.truncate').textContent==='Duplicate');
 check(dialog.open && input.value==='@','ambiguous title inserted');
 dialog.querySelector('[data-searchable-selector-id="t2"]').click();
 check(input.value==='[Duplicate](ov://task/t2) ','could not choose duplicate');
 set(input,'');
 const draft=$('#new-input'), destination=$('#new-task-project');
 set(draft,'@');check(!dialog.open,'unscoped new task picker');
 destination.value='p';
 set(draft,'');draft.dispatchEvent(new ClipboardEvent('paste',{bubbles:true,cancelable:true,clipboardData:personClip}));
 check(draft.querySelector('[data-user-mention="person1"]') && draft.value==='[alice](ov://user/person1)','new task paste '+draft.value);
 for(const suffix of ['', ' now', '?']) {
   draft.focus();draft.value='See @'+suffix;draft.setSelectionRange(5,5);
   draft.dispatchEvent(new InputEvent('input',{data:'@',bubbles:true}));
   await wait(()=>dialog.open && dialog.querySelector('[data-selector-active]'));
   dialog.querySelector('[data-searchable-selector-id="t1"]').click();await wait(()=>!dialog.open);
   const ref='See [One](ov://task/p/t1)';
   check(draft.querySelector('[data-task-mention]') && draft.value===ref+(suffix||' '),'new task insertion '+draft.value);
   check(draft.selectionStart===ref.length+(suffix==='?'?0:1),'caret after mention');
   set(draft,'');
 }
 // New Task saves the draft locally, while the thread renders the server-local link.
 const historyKey=thread.form.dataset.messageHistoryKey, saved='See [alice](ov://user/person1) [One](ov://task/p/t1) ';
 localStorage.setItem(historyKey,JSON.stringify(['Earlier',saved]));
 const historyRow=document.createElement('div');historyRow.className='chat-bubble-user-msg';
 historyRow.innerHTML='<div class="chat-bubble-inner"><div>See <span data-user-mention="person1">alice</span> <button data-task-mention="t1">One</button></div></div>';
 $('#task-thread-view').prepend(historyRow);
 thread.focus();key(thread,'ArrowUp');
 check(thread.value===saved && thread.querySelector('[data-user-mention]') && thread.querySelector('[data-origin-project="p"]'),'recall lost draft origin: '+thread.value);
 key(thread,'ArrowUp');check(thread.value==='Earlier','duplicate initial prompt: '+thread.value);
 key(thread,'Escape');
 const foreign='See [alice](ov://user/person1) [One](ov://task/other-project/t1)';
 localStorage.setItem(historyKey,JSON.stringify([foreign,saved]));
 key(thread,'ArrowUp');check(thread.value===saved,'same task ID from a different project matched');
 key(thread,'ArrowUp');check(thread.value===foreign,'different project lost from history');
 key(thread,'Escape');historyRow.remove();localStorage.removeItem(historyKey);
 window.scrollTo(0,0);
 const tick=String.fromCharCode(96);
 set(input,tick+'Review @');await wait(()=>dialog.open && dialog.querySelector('[data-selector-active]'));
 key(document.activeElement,'Enter');await wait(()=>!dialog.open);
 check(input.querySelector('[data-task-mention]'),'opening backtick suppressed badge');
 set(input,tick.repeat(3)+'\n'+input.value+tick+'\n'+tick.repeat(3));
 check(input.querySelector('[data-task-mention]'),'backticks hid badge');
 input.form.style.marginTop='380px';window.scrollTo(0,0);
 set(input,'Review @');await wait(()=>dialog.open && dialog.querySelector('[data-selector-active]'));
 const results=$('#task-mention-results');
 check(dialog.offsetHeight<=304 && results.scrollHeight>results.clientHeight,'long picker should scroll at 304px: '+dialog.offsetHeight);
 results.scrollTop=results.scrollHeight;check(results.scrollTop>0,'cannot scroll to later tasks');results.scrollTop=0;
 const form=input.form;check(dialog.offsetWidth===form.offsetWidth,'wrong width');form.style.width='330px';window.dispatchEvent(new Event('resize'));
 await wait(()=>dialog.offsetWidth===330);check(dialog.getBoundingClientRect().bottom<=form.getBoundingClientRect().top,'popup below '+dialog.getBoundingClientRect().bottom+' form '+form.getBoundingClientRect().top+' '+dialog.style.cssText);
 key(document.activeElement,'ArrowDown');key(document.activeElement,'Tab');
 await wait(()=>input.querySelector('[data-task-mention]'));const first='Review [Tab expansion](ov://task/t2)';check(input.value===first+' ',input.value);
 const undo=(el,redo=false)=>el.dispatchEvent(new KeyboardEvent('keydown',{key:'z',ctrlKey:true,shiftKey:redo,bubbles:true,cancelable:true}));
 undo(input);check(input.value==='Review @'&&!input.querySelector('[data-task-mention]'),'undo insertion');
 undo(input,true);check(input.value===first+' '&&input.querySelector('[data-task-mention]'),'redo insertion');
 check(!key(input,'Backspace'),'picker space fell through to native deletion');
 check(input.value==='Review ' && input.selectionStart===7 && input.selectionEnd===7,'caret jumped after deleting picker badge');
 undo(input);check(input.value===first+' ' && input.selectionStart===input.value.length,'undo picker badge deletion');
 set(input,first+'  ');check(key(input,'Backspace'),'extra space deleted the badge');
 set(input,first+' now');input.setSelectionRange(first.length+1,first.length+1);
 check(key(input,'Backspace'),'word separator deleted the badge');
 set(input,first);
 const selection=getSelection(),range=document.createRange();range.selectNodeContents(input);selection.removeAllRanges();selection.addRange(range);
 const data=new DataTransfer();input.dispatchEvent(new ClipboardEvent('copy',{bubbles:true,cancelable:true,clipboardData:data}));
 thread.focus();thread.dispatchEvent(new ClipboardEvent('paste',{bubbles:true,cancelable:true,clipboardData:data}));
 check(thread.value===first && thread.querySelector('[data-task-mention]'),'clipboard lost mention');
 const cut=new DataTransfer();
 selection.selectAllChildren(thread);
 thread.dispatchEvent(new ClipboardEvent('cut',{bubbles:true,cancelable:true,clipboardData:cut}));
 check(thread.value==='' && !thread.querySelector('[data-task-mention]'),'cut left content behind');
 check(cut.getData('text/plain')==='Review Tab expansion','cut exposed reference markup');
 undo(thread);check(thread.value===first && thread.querySelector('[data-task-mention]'),'undo cut lost mention');
 undo(thread,true);
 thread.dispatchEvent(new ClipboardEvent('paste',{bubbles:true,cancelable:true,clipboardData:cut}));
 check(thread.value===first && thread.querySelector('[data-task-mention="t2"]'),'cut and paste lost task ID');
 key(thread,'Backspace');check(thread.value==='Review ' && !thread.querySelector('[data-task-mention]'),'deletion failed');
 undo(thread);check(thread.value===first&&thread.querySelector('[data-task-mention]'),'undo badge deletion');
 undo(thread,true);check(thread.value==='Review '&&!thread.querySelector('[data-task-mention]'),'redo badge deletion');
 undo(thread);
 const newline=()=>thread.dispatchEvent(new InputEvent('beforeinput',{inputType:'insertLineBreak',bubbles:true,cancelable:true}));
 for(const suffix of ['', ' now']) {
   const base=first+suffix;
   set(thread,base);window.ovTaskMentions.focus(thread,base.length);
   newline();document.execCommand('insertText',false,'abc');
   for(let i=0;i<3;i++)document.execCommand('delete');
   check(thread.value===base+'\n','expected one intentional newline '+JSON.stringify(thread.value));
   document.execCommand('delete');
   check(thread.value===base,'left trailing newline '+JSON.stringify(thread.value));
   document.execCommand('insertText',false,'!');
   check(thread.value===base+'!','typing after removing a line');
 }
 set(thread,first);window.ovTaskMentions.focus(thread,first.length);
 newline();document.execCommand('insertText',false,'next');
 check(thread.value===first+'\nnext','newline after badge '+JSON.stringify(thread.value));
 newline();newline();document.execCommand('insertText',false,'last');
 check(thread.value===first+'\nnext\n\nlast','consecutive newlines '+JSON.stringify(thread.value));
 selection.collapse(thread.firstChild,2);
 await wait(()=>thread.selectionStart===2 && thread.selectionEnd===2);
 selection.collapse(thread.firstChild,0);
 await wait(()=>thread.selectionStart===0);
 const mic=thread.form.querySelector('.stt-btn');
 mic.click();
 window.testSpeech.onresult({resultIndex:0,results:[{isFinal:true,0:{transcript:'Start'}}]});
 check(thread.value==='Start '+first+'\nnext\n\nlast','dictation ignored leading caret');
 mic.click();
 selection.selectAllChildren(thread);
 document.execCommand('delete');
 check(thread.value==='' && !thread.querySelector('[data-task-mention]'),'clear left hidden content '+JSON.stringify(thread.value));
 document.execCommand('insertText',false,'fresh');
 check(thread.value==='fresh','unexpected newline after clearing');
 const row=$('#messages');
 const longTitle='Speed up uncached task opens with a reusable interface, WebSocket snapshots and on-demand Details';
 const mention='['+longTitle+'](ov://task/t1)';
 window.ovTaskMentions.render(row,'send '+mention+' for verification');
 const longBadge=row.querySelector('[data-task-mention]');
 check(longBadge.title===longTitle && window.ovTaskMentions.serialize(row)==='send '+mention+' for verification','lost full task title');
 for(const width of [600,120]){
   row.style.width=width+'px';
   const style=getComputedStyle(longBadge);
   check(longBadge.offsetWidth<=width && longBadge.scrollWidth>longBadge.clientWidth && style.textOverflow==='ellipsis' && style.whiteSpace==='nowrap' && style.overflow==='hidden','task mention should truncate at '+width);
 }
 row.style.width='';
 const title='🙂'.repeat(255);
 window.ovTaskMentions.render(row,'['+title+'ab](ov://task/t1)');
 check(window.ovTaskMentions.serialize(row)==='['+title+'…](ov://task/t1)','truncated Unicode title '+window.ovTaskMentions.serialize(row).slice(-24));
 row.replaceChildren();
 set(thread,first);check(thread.textContent==='Review Tab expansion','draft restore');
 set(input,first+' and @');await wait(()=>dialog.open && dialog.querySelector('[data-selector-active]'));
 dialog.querySelector('[data-searchable-selector-id="t1"]').click();await wait(()=>input.value.includes('ov://task/t1'));
 const draftBadge=input.querySelector('[data-task-mention]');
 draftBadge.focus();
 check(key(draftBadge,'Enter'),'composer intercepted Enter on a mention');
 input.focus();
 key(input,'Enter');await wait(()=>$('#messages')?.querySelectorAll('[data-task-mention]').length===2);
 check(!input.value&&!input.querySelector('[data-task-mention]'),'accepted draft retained');check(!$('#messages').textContent.includes('ov://'),'raw reference shown');
 $('#messages [data-task-mention]').click();check(window.visited==='/tasks/t2?project_id=p','badge navigation');
 // A copy event for transcript text can target the body, outside the source pane.
 const sent=$('#messages [data-task-mention]');
 const copySent=(element=sent,plainText='Tab expansion')=>{
   const r=document.createRange();r.selectNode(element);selection.removeAllRanges();selection.addRange(r);
   const clip=new DataTransfer();document.body.dispatchEvent(new ClipboardEvent('copy',{bubbles:true,cancelable:true,clipboardData:clip}));
   check(clip.getData('text/plain')===plainText,'plain text clipboard');
   return clip;
 };
 const pasteSent=(target,clip)=>target.dispatchEvent(new ClipboardEvent('paste',{bubbles:true,cancelable:true,clipboardData:clip}));
 const sentPerson=copySent($('#sent-mentions [data-user-mention]'),'@alice');
 set(thread,'');pasteSent(thread,sentPerson);
 check(thread.value==='[alice](ov://user/person1)' && thread.querySelector('[data-user-mention="person1"]'),'sent person paste '+thread.value);
 const localClip=copySent();
 set(thread,'');pasteSent(thread,localClip);
 check(thread.value==='[Tab expansion](ov://task/t2)','same project paste '+thread.value);
 destination.value='r-1234567890abcdef-p';pasteSent(draft,localClip);
 window.visited='';draft.querySelector('[data-task-mention]').click();
 check(window.visited==='/tasks/t2?project_id=p','copied badge changed computers '+window.visited);
 input.dataset.mentionProject=destination.value;
 const remoteClip=copySent();
 let warning='';window.showToast=msg=>warning=msg;
 set(thread,'Keep this');pasteSent(thread,remoteClip);
 check(thread.value==='Keep this' && warning.includes('@Tab expansion'),'foreign paste should warn and preserve text');
 // A task follow-up can search the whole repository without changing its destination.
 window.openVibelySharedProjects={__repo_1234567890abcdef:['second-copy','p',destination.value]};
 window.openVibelyProjectTab=id=>window.openVibelySharedProjects.__repo_1234567890abcdef.includes(id)?'__repo_1234567890abcdef':id;
 set(thread,'delete @');await wait(()=>dialog.open);
 const query=$('#task-mention-search');set(query,'1+1');key(query,'Enter');
 await wait(()=>!dialog.open);
 check(thread.value==='delete [1+1=](ov://task/r-1234567890abcdef-p/t3) ','remote selection '+thread.value);
 thread.querySelector('[data-task-mention]').click();
 check(window.visited==='/tasks/r-1234567890abcdef-t3?project_id=r-1234567890abcdef-p','remote task navigation '+window.visited);
 const send=()=>{
   const detail={elt:thread.form,parameters:{message:thread.value},verb:'post'};
   return thread.form.dispatchEvent(new CustomEvent('htmx:configRequest',{bubbles:true,cancelable:true,detail})) && detail.parameters.message;
 };
 const cross='delete [1+1=](ov://task/p/r-1234567890abcdef-t3) ';
 warning='';check(send()===cross && !warning,'local send lost remote identity');
 thread.form.querySelector('[name=server_id]').value='1234567890abcdef';
 const beforeCut=thread.value, remoteCut=new DataTransfer();
 selection.selectAllChildren(thread);
 thread.dispatchEvent(new ClipboardEvent('cut',{bubbles:true,cancelable:true,clipboardData:remoteCut}));
 check(thread.value==='', 'remote cut left text behind');
 warning='';pasteSent(thread,remoteCut);
 check(!warning && thread.value===beforeCut && thread.querySelector('[data-task-mention]'),'remote paste lost origin '+warning+' '+thread.value);
 check(send()==='delete [1+1=](ov://task/t3) ','remote send should use owner ID');
 const mixed='[Self](ov://task/other) [Sibling](ov://task/t2) [Target](ov://task/r-1234567890abcdef-p/t3)';
 set(thread,mixed);
 check(send()==='[Self](ov://task/other) [Sibling](ov://task/p/t2) [Target](ov://task/t3)' && thread.value===mixed,'move must retain the source of sibling tasks');
 thread.dataset.mentionProject='r-1234567890abcdef-p';
 thread.form.dataset.conversationTaskId='r-1234567890abcdef-other';
 thread.form.querySelector('[name=server_id]').value='local';
 set(thread,'[Self](ov://task/other) [Sibling](ov://task/t3)');
 check(send()==='[Self](ov://task/other) [Sibling](ov://task/p/r-1234567890abcdef-t3)','return move must qualify remote sibling only');
 thread.dataset.mentionProject='p';
 thread.form.dataset.conversationTaskId='other';
 set(thread,beforeCut);
 thread.form.querySelector('[name=server_id]').value='local';
 warning='';check(send()===cross && !warning,'pasted remote badge lost identity');
 set(thread,cross);window.visited='';thread.querySelector('[data-task-mention]').click();
 check(window.visited==='/tasks/r-1234567890abcdef-t3?project_id=r-1234567890abcdef-p','stored remote navigation '+window.visited);
 check(send()===cross,'replayed mention changed destination');
 const previousCopies=window.openVibelySharedProjects.__repo_1234567890abcdef;
 window.openVibelySharedProjects.__repo_1234567890abcdef=['p'];warning='';
 check(!send() && warning.includes('@1+1=') && thread.value===cross,'disconnected server must preserve the draft');
 set(thread,'delete [1+1=](ov://task/pending-p/t3) ');
 let offlineBadge=thread.querySelector('[data-task-mention]');
 window.visited='';warning='';offlineBadge.click();
 check(!window.visited && warning.includes('unavailable') && !send(),'offline badge must not target local task');
 thread.focus();selection.selectAllChildren(thread);
 const offlineCut=new DataTransfer();warning='';
 thread.dispatchEvent(new ClipboardEvent('cut',{bubbles:true,cancelable:true,clipboardData:offlineCut}));
 check(thread.value==='' && !thread.querySelector('[data-task-mention]'),'offline cut left text behind '+thread.value);
 check(offlineCut.getData('text/plain').includes('1+1=') && !offlineCut.getData('text/plain').includes('ov://') && warning.includes('@1+1='),'offline cut clipboard '+offlineCut.getData('text/plain')+' '+warning);
 undo(thread);
 check(thread.value==='delete [1+1=](ov://task/pending-p/t3) ' && thread.querySelector('[data-task-mention]'),'undo offline cut lost pending link '+thread.value);
 undo(thread,true);
 check(thread.value==='' && !thread.querySelector('[data-task-mention]'),'redo offline cut kept text '+thread.value);
 const selectBeforeAfter=()=>{
   const beforeText=thread.firstChild, afterText=thread.querySelector('[data-task-mention]').nextSibling;
   const rangeAround=document.createRange();rangeAround.setStart(beforeText,5);rangeAround.setEnd(afterText,0);
   selection.removeAllRanges();selection.addRange(rangeAround);
 };
 const offlineDraft='Keep before [1+1=](ov://task/pending-p/t3) and after';
 set(thread,offlineDraft);selectBeforeAfter();
 const rangeCut=new DataTransfer();warning='';
 thread.dispatchEvent(new ClipboardEvent('cut',{bubbles:true,cancelable:true,clipboardData:rangeCut}));
 check(thread.value==='Keep  and after' && !thread.querySelector('[data-task-mention]'),'offline range cut removed wrong text '+thread.value);
 check(rangeCut.getData('text/plain').includes('before') && rangeCut.getData('text/plain').includes('1+1=') && !rangeCut.getData('text/plain').includes('ov://') && warning.includes('@1+1='),'offline range clipboard '+rangeCut.getData('text/plain')+' '+warning);
 undo(thread);
 check(thread.value===offlineDraft && thread.querySelector('[data-task-mention]'),'undo offline range cut lost pending link '+thread.value);
 undo(thread,true);
 check(thread.value==='Keep  and after' && !thread.querySelector('[data-task-mention]'),'redo offline range cut kept text '+thread.value);
 set(thread,offlineDraft);selectBeforeAfter();
 const offlineCopy=new DataTransfer();warning='';
 thread.dispatchEvent(new ClipboardEvent('copy',{bubbles:true,cancelable:true,clipboardData:offlineCopy}));
 check(thread.value===offlineDraft && thread.querySelector('[data-task-mention]'),'offline copy changed draft '+thread.value);
 check(offlineCopy.getData('text/plain').includes('1+1=') && !offlineCopy.getData('text/plain').includes('ov://') && warning.includes('@1+1='),'offline copy clipboard '+offlineCopy.getData('text/plain')+' '+warning);
 const mixedDraft='Keep [1+1=](ov://task/pending-p/t3) [Tab](ov://task/t2) end';
 set(thread,mixedDraft);thread.focus();selection.selectAllChildren(thread);
 const mixedCopy=new DataTransfer();warning='';
 thread.dispatchEvent(new ClipboardEvent('copy',{bubbles:true,cancelable:true,clipboardData:mixedCopy}));
 const mixedLinks=mixedCopy.getData('application/x-openvibely-task-mentions');
 check(thread.value===mixedDraft && mixedLinks.includes('t2') && !mixedLinks.includes('pending-p') && warning.includes('@1+1='),'mixed copy dropped connected link '+mixedLinks+' '+warning);
 set(thread,'delete [1+1=](ov://task/pending-p/t3) ');
 offlineBadge=thread.querySelector('[data-task-mention]');
 window.openVibelySharedProjects.__repo_1234567890abcdef=previousCopies;
 offlineBadge.click();
 check(window.visited==='/tasks/r-1234567890abcdef-t3?project_id=r-1234567890abcdef-p' && send()===cross,'reconnected badge lost remote identity');
 const restoredCut=new DataTransfer();warning='';
 thread.focus();selection.selectAllChildren(thread);
 thread.dispatchEvent(new ClipboardEvent('cut',{bubbles:true,cancelable:true,clipboardData:restoredCut}));
 check(thread.value==='' && !thread.querySelector('[data-task-mention]'),'reconnected cut left text behind '+thread.value);
 pasteSent(thread,restoredCut);
 check(!warning && thread.value==='delete [1+1=](ov://task/r-1234567890abcdef-p/t3) ' && send()===cross,'reconnected cut and paste lost task identity '+warning+' '+thread.value);
 set(thread,cross);
 const xhr={status:400,responseText:'Remote task unavailable in this project'};
 document.dispatchEvent(new CustomEvent('htmx:responseError',{detail:{xhr}}));
 check(warning.includes('permissions') && xhr._mentionErrorHandled && thread.value===cross,'denied mention must preserve the draft');
 set(thread,'[Other checkout](ov://task/second-copy/t4) ');
 warning='';check(!send() && warning.includes('@Other checkout'),'same computer, wrong checkout must warn');
 set(thread,'[Current checkout](ov://task/p/t5) ');
 check(send()==='[Current checkout](ov://task/t5) ','same computer must use active checkout');
 set(input,'Keep this');warning='';pasteSent(input,localClip);
 check(input.value==='Keep this' && warning.includes('@Tab expansion'),'fixed composer accepted another computer');
 // A boundary deletion can fire beforeinput without ever changing the draft
 // or firing input. Neither an empty undo entry nor redo loss should result.
 for (const editor of [input,thread]) {
   set(editor,'');
   const draft='Please review';
   const insertText=text=>{
     editor.dispatchEvent(new InputEvent('beforeinput',{inputType:'insertText',data:text,bubbles:true,cancelable:true}));
     document.execCommand('insertText',false,text);
   };
   insertText(draft);
   check(editor.value===draft,'draft insertion failed');
   undo(editor);check(editor.value==='','draft undo failed');
   for (const type of ['deleteContentBackward','deleteContentForward','deleteContentBackward']) {
     editor.dispatchEvent(new InputEvent('beforeinput',{inputType:type,bubbles:true,cancelable:true}));
   }
   undo(editor,true);check(editor.value===draft && editor.selectionStart===draft.length,'boundary deletion lost redo');
   undo(editor);check(editor.value==='','boundary deletion polluted undo history');
   insertText('New');
   undo(editor,true);check(editor.value==='New','new edit did not clear redo');
 }
 $('#browser-result').textContent='PASS';document.body.dataset.testResult='pass';
 }catch(error){document.body.dataset.testError=error.message+' '+input.value+' active='+document.activeElement.id;document.body.dataset.testResult='fail';$('#browser-result').textContent='FAIL:'+error.message}
 });</script></body></html>`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/":
			_, _ = w.Write(page.Bytes())
		case "/breadcrumb-selectors/tasks":
			if r.FormValue("project_id") == "__repo_1234567890abcdef" && r.FormValue("mention_project") == "p" && r.FormValue("search") == "1+1" {
				items := []models.BreadcrumbSelectorItem{{ID: "r-1234567890abcdef-t3", Name: "1+1=", ProjectID: "r-1234567890abcdef-p"}}
				_ = BreadcrumbSelectorResults("Task", "", items, false, true, r.FormValue("project_id")).Render(ctx, w)
				return
			}
			if r.FormValue("people") == "1" && (r.FormValue("search") == "alice" || r.FormValue("search") == "") && r.FormValue("project_id") == "p" {
				_ = MentionResults([]models.MentionPerson{{UserID: "person1", Username: "alice", DisplayName: "Alice Chen"}}, []models.BreadcrumbSelectorItem{{ID: "same", Name: "alice", ProjectID: "p"}, {ID: "t1", Name: "One", ProjectID: "p"}}, false, "p").Render(ctx, w)
				return
			}
			if r.FormValue("project_id") != "p" {
				http.Error(w, "missing scope", 400)
				return
			}
			items := []models.BreadcrumbSelectorItem{{ID: "t1", Name: "One"}, {ID: "t2", Name: "Tab expansion"}}
			if r.FormValue("search") == "Task 8" {
				items = nil
			} else if r.FormValue("search") == "Task 1" {
				items = []models.BreadcrumbSelectorItem{{ID: "t13", Name: "Task 13"}}
			} else if r.FormValue("search") == "Renamed" {
				items = []models.BreadcrumbSelectorItem{{ID: "t1", Name: "Renamed"}}
			} else if r.FormValue("search") == "One" {
				items = items[:1]
			} else if r.FormValue("search") == "Tab" {
				items = items[1:]
			} else if r.FormValue("search") == "Tab expansion" {
				items[0].Name = "Debug JSON error in Tab expansion"
			} else if r.FormValue("search") == "Duplicate" {
				items[0].Name, items[1].Name = "Duplicate", "Duplicate"
			} else {
				for i := 3; i <= 20; i++ {
					items = append(items, models.BreadcrumbSelectorItem{ID: fmt.Sprintf("t%d", i), Name: fmt.Sprintf("Task %d", i)})
				}
			}
			for i := range items {
				items[i].ProjectID = "p"
			}
			_ = BreadcrumbSelectorResults("Task", "", items, false, r.FormValue("search") != "", "p").Render(ctx, w)
		case "/send":
			_ = ChatBubble("User", r.FormValue("message")).Render(ctx, w)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	runHeadlessChromeFixture(t, chrome, server.URL+"/", "task mentions", 8000, 25*time.Second)
}

func TestTaskMentionProjectComposer(t *testing.T) {
	var html bytes.Buffer
	config := ChatInputFormConfig{FormID: "example-form", InputID: "example-input", ProjectID: "p"}
	require.NoError(t, ChatInputForm(config).Render(t.Context(), &html))
	require.Contains(t, html.String(), `data-mention-project="p"`)
}

func TestTaskMentionTranscript(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, taskMentionText("Ask @alice @lalalla npm install @types/node [alice](ov://user/person1) about [@bob](ov://task/t1) and `@code`").Render(t.Context(), &buf))
	require.Contains(t, buf.String(), `Ask @alice @lalalla npm install @types/node <span data-user-mention="person1">alice</span> about `)
	require.Contains(t, buf.String(), `title="@bob" data-task-mention="t1">@bob</button>`)
	require.Equal(t, 1, bytes.Count(buf.Bytes(), []byte("data-user-mention")))
}
