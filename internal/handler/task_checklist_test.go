package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/pkg/attachmentcontext"
	"github.com/stretchr/testify/require"
)

func TestTaskChecklistValidation(t *testing.T) {
	item := models.ChecklistItem{ID: "a", Title: "First", Content: "First message"}
	state := models.TaskChecklist{Mutation: "one", Items: []models.ChecklistItem{item}}
	require.True(t, validChecklist(state))
	state.Items = append(state.Items, item)
	require.False(t, validChecklist(state))
	state.Items[1].ID = "b"
	require.False(t, validChecklist(state), "same content without a distinct note or attachment")
	state.Items[1].Note = "mobile"
	require.True(t, validChecklist(state))
	state.Items[1].Note = ""
	state.Items[1].Attachments = []string{"desktop.png"}
	require.True(t, validChecklist(state))
	state.Items[0].Attachments = []string{"desktop.png"}
	require.False(t, validChecklist(state))
	state.Items[0].FileGroup = strings.Repeat("a", 32)
	state.Items[1].FileGroup = strings.Repeat("b", 32)
	require.True(t, validChecklist(state))
	state.Items = state.Items[:1]
	state.Items[0].Content = strings.Repeat("x", checklistLimit)
	require.False(t, validChecklist(state))
}

func TestBrowserFunctional_TaskChecklistBrowser(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	withTaskAttachmentUploadsDir(t)
	b := events.NewBroadcaster()
	st := teststores.New(t, teststores.WithBroadcaster(b))
	env := wireTestHandler(t, st.Stores, testHandlerOptions{broadcaster: b})
	h := env.Handler
	agent := createAgent(t, h.llmConfigRepo)
	project := createProject(t, h, "Checklist test")
	task := createTask(t, h, project.ID, "Review", func(t *models.Task) { t.Status = models.StatusPending; t.Category = models.CategoryActive })
	ex := createExec(t, h, task.ID, agent.ID, func(x *models.Execution) { x.PromptSent = "review this" })
	require.NoError(t, h.execRepo.Complete(testOrgContext(t), ex.ID, models.ExecCompleted, "Found two issues.\n\n1. **First issue.** More details.\n2. **Second issue.** Other details.", "", 0, 0))
	path := "/tasks/" + task.ID
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tasks" && r.Header.Get("HX-Request") == "" {
			r.URL.Path = path
		}
		if r.URL.Path == path+"/thread" && r.Method == http.MethodPost {
			if r.FormValue("attachment_session_id") == "" && r.FormValue("draft_attachment_session_id") == "separate-main" {
				http.Error(w, "unsent draft copy failed", http.StatusConflict)
				return
			}
			if r.FormValue("attachment_session_id") == "failed-transfer" {
				http.Error(w, "transfer failed", http.StatusConflict)
				return
			}
			if strings.HasSuffix(r.FormValue("message"), "\n\nExplain this in plain language. Do not make changes.\nsend after dismissal") && r.FormValue("attachment_session_id") == "dismissed-upload" && r.FormValue("draft_attachment_session_id") == "separate-main" {
				fmt.Fprint(w, "<div id='sent-dismissed'>Accepted</div>")
				return
			}
			if strings.HasSuffix(r.FormValue("message"), "\n\nlook") && isValidPendingAttachmentSessionID(r.FormValue("checklist_group")) && r.FormValue("checklist_item") != "" {
				fmt.Fprint(w, "<div id='sent-attachment'>Accepted</div>")
				return
			}
			if !strings.Contains(r.FormValue("message"), "> First issue. More details.\n> Check this\n\nwhy") {
				http.Error(w, "missing quote", 400)
				return
			}
			fmt.Fprint(w, "<div id='sent-test'>Accepted</div>")
			return
		}
		env.Echo.ServeHTTP(w, r)
	})
	runLiveBoardBrowser(t, chrome, app, project.ID, `<script>
 window.addEventListener('load',async()=>{
 const $=selector=>document.querySelector(selector);
 const pause=ms=>new Promise(resolve=>setTimeout(resolve,ms));
 const wait=async(test,label)=>{for(let i=0;i<200;i++){if(test())return;await pause(35)}throw Error(label)};
 const check=(ok,label)=>{if(!ok)throw Error(label)};
 const finish=body=>fetch('/browser-result',{method:'POST',body});
 try {
 const host=$('ov-task-checklist');
 await wait(()=>host?.store?.ready && $('.chat-markdown p'),'initial socket state');
 const s=host.store;
 let requests=0;
 const original=window.openVibelyHTTP;
 window.openVibelyHTTP=async(url,options)=>{if(String(url).includes('/checklist')){requests++;await pause(100)}return original(url,options)};
 const log=$('#task-thread-messages');
 const centeredOnSelection=()=>{
   const line=getSelection().getRangeAt(0).getClientRects()[0], button=$('.ov-spark').getBoundingClientRect();
   return Math.abs(button.top+button.height/2-line.top-line.height/2)<1;
 };
 await wait(()=>!log.hasAttribute('data-transcript-hydrating') && $('.chat-markdown p').getBoundingClientRect().height,'rendered paragraph');
 await new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve)));
 {
   const list=$('.chat-markdown ol'), [upper, lower]=list.children;
   lower.style.marginTop='20px';
   const a=upper.getBoundingClientRect(), b=lower.getBoundingClientRect();
   const mid=(a.bottom+b.top)/2;
   const hover=async(target,y)=>{
     target.dispatchEvent(new PointerEvent('pointermove',{bubbles:true,clientX:a.left+10,clientY:y}));
     await new Promise(requestAnimationFrame);
     return $('.ov-spark')?.style.top;
   };
   const top=await hover(upper,a.top+4);
   const spark=$('.ov-spark'), icon=spark.querySelector('svg');
   check(icon.clientWidth===14 && icon.clientHeight===14 && spark.offsetWidth===24 && spark.offsetHeight===24,'sparkle icon and hit area');
   check(getComputedStyle(icon).pointerEvents==='none','sparkle artwork must not intercept pointer events');
   const clip=$('#task-thread-form-action-cluster label');
   check(getComputedStyle(icon).fill===getComputedStyle(clip).color && getComputedStyle(spark).opacity===getComputedStyle(clip).opacity,'sparkle should match composer icons');
   const gutter=spark.style.left;
   const bold=upper.querySelector('strong').firstChild;
   getSelection().setBaseAndExtent(bold,5,bold,0);
   upper.dispatchEvent(new PointerEvent('pointerup',{bubbles:true}));
   check($('.ov-spark').style.left===gutter,'bold selection left the bullet gutter');
   check(spark.style.top===top && centeredOnSelection(),'sparkle moved when highlighting bold text');
   getSelection().removeAllRanges();
   await hover(upper,a.top+4);
   check(top && await hover(list,b.top-2)===top,'moving down across gap must keep upper bullet');
   const bottom=await hover(lower,b.top+4);
   check(bottom && bottom!==top && await hover(list,a.bottom+2)===bottom,'moving up across gap must keep lower bullet');
   check(await hover(list,mid)===bottom,'midpoint must preserve previous bullet');
   document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape'}));
   check(await hover(list,mid)===top,'direct midpoint entry must choose upper bullet');
   document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape'}));
   check(await hover(list,b.top-2)===bottom,'direct gap entry must choose nearest bullet');
   document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape'}));
   lower.style.marginTop='';
   const plain=$('.chat-markdown p');
   await hover(plain,plain.getBoundingClientRect().top+4);
   const plainLeft=spark.style.left;
   const quote=document.createElement('blockquote');
   quote.style.paddingLeft='16px';
   quote.innerHTML='<p>Review @Tab expansion</p>';
   plain.after(quote);
   const inner=quote.firstChild, y=inner.getBoundingClientRect().top+4;
   for(const target of [quote,inner]) {
     check(await hover(target,y) && spark.style.left===plainLeft,'sparkle shifted over a blockquote');
   }
   check(gutter===plainLeft,'list and paragraph gutters differ');
   getSelection().setBaseAndExtent(inner.firstChild,3,inner.firstChild,9);
   inner.dispatchEvent(new PointerEvent('pointerup',{bubbles:true}));
   check(spark.style.left===plainLeft && centeredOnSelection(),'indented selection left the gutter');
   getSelection().removeAllRanges();
   document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape'}));
   quote.remove();
 }
 const p=$('.chat-markdown p'),rect=p.getBoundingClientRect();
 log.dispatchEvent(new PointerEvent('pointermove',{bubbles:true,clientX:rect.left-48,clientY:rect.top+6}));
 await wait(()=>$('.ov-spark'),'gutter hover '+document.elementFromPoint(rect.left+150,rect.top+6)?.tagName);
 check(!$('.ov-mini'),'hover opened popup');
 const otherLog=document.createElement('div');
 otherLog.dataset.threadRole='task-thread-messages';document.body.append(otherLog);
 otherLog.dispatchEvent(new Event('scroll'));otherLog.remove();
 check($('.ov-spark'),'other transcript dismissed hover sparkle');
 log.dispatchEvent(new Event('scroll'));
 check(!$('.ov-spark'),'own scroll kept hover sparkle');
 p.dispatchEvent(new PointerEvent('pointermove',{bubbles:true}));await wait(()=>$('.ov-spark'),'hover after scroll');
 const paragraphTop=$('.ov-spark').style.top;
 getSelection().setBaseAndExtent(p.firstChild,0,p.firstChild,5);
 p.dispatchEvent(new PointerEvent('pointerup',{bubbles:true}));
 check($('.ov-spark').style.top===paragraphTop && centeredOnSelection(),'sparkle moved when highlighting paragraph');
 getSelection().removeAllRanges();
 p.dispatchEvent(new PointerEvent('pointermove',{bubbles:true}));await new Promise(requestAnimationFrame);
 $('.ov-spark').click();$('.ov-spark').click();check(!$('.ov-mini'),'sparkle toggle');
 p.dispatchEvent(new PointerEvent('pointermove',{bubbles:true}));await wait(()=>$('.ov-spark'),'paragraph hover');
 $('.ov-spark').click();
 const dropFiles=new DataTransfer();dropFiles.items.add(new File(['test'],'drop.txt'));
 const dropTarget=$('#task-message-input');
 let received=false;
 dropTarget.addEventListener('drop',e=>{
   received=e.dataTransfer.files[0].name==='drop.txt' && !$('.ov-mini');
   e.stopPropagation();e.preventDefault();
 },{once:true});
 dropTarget.dispatchEvent(new DragEvent('drop',{bubbles:true,cancelable:true,dataTransfer:dropFiles}));
 check(received,'outside drop must dismiss popup and reach the composer');
 p.dispatchEvent(new PointerEvent('pointermove',{bubbles:true}));await wait(()=>$('.ov-spark'),'hover after drop');
 $('.ov-spark').click();$('.ov-mini ov-editor').value='Check this';$('.ov-mini .join button').click();
 check(document.querySelectorAll('.ov-list-toggle').length===2,'list not split immediately');
 await wait(()=>s.base.revision===1,'save list');
 const row=$('.ov-list-toggle');row.click();row.click();check(!s.selected,'deselect');row.click();
 await pause(400);check(requests===1 && !s.edits.length,'selection triggered a save');
 $('.ov-list-head').click();check(s.selected && !$('#task-message-input').value,'collapse changed draft');
 await pause(150);check(requests===1,'debounce');
 await wait(()=>s.base.revision===2,'collapse save');
 check(!('selected' in s.base),'selection in shared state');
 await window.reconcileTaskThreadState($('#task-thread-view').dataset.taskId);await pause(150);
 check(row.isConnected && s.view.collapsed && s.selected,'thread refresh replaced checklist');
 const form=$('#task-thread-form');
 // The HTTP thread fixture validates the submitted quote and attachment fields.
 window.addEventListener('htmx:configRequest',e=>{
   if(e.detail.elt===form) delete e.detail.headers['X-OpenVibely-Live-Queue'];
 });
 const old=form._captureChatSubmission({message:'old'});
 ovTaskChecklist.complete(old,false);check(s.selected,'failed send cleared selection');
 $('.ov-list-head').click();$('.ov-list-row:nth-child(2) button').click();
 ovTaskChecklist.complete(old,true);check(s.selected===s.view.items[1].id,'old response cleared newer selection');
 row.click();$('#task-message-input').value='why';form.requestSubmit();
 await wait(()=>$('#sent-test') && !s.selected && !s.busy,'one-shot context');
 check(form._captureChatSubmission({message:'again'}).message==='again','repeated context');
 $('.ov-list-row .btn').click();$('.ov-list-row .btn').click();
 await wait(()=>!s.busy && !host.firstChild && !s.base.items.length,'delete');
 const pickFiles=files=>{const picker=$('#ov-mini-files'),data=new DataTransfer();for(const f of files)data.items.add(f);picker.files=data.files;picker.dispatchEvent(new Event('change'));};
 // One rejected upload shared by two rows must not block a later valid upload.
 const saveFile=async(node,name)=>{
   if(node.matches('strong')){
     getSelection().setBaseAndExtent(node.firstChild,0,node.firstChild,5);
     node.dispatchEvent(new PointerEvent('pointerup',{bubbles:true}));
   }else node.dispatchEvent(new PointerEvent('pointermove',{bubbles:true}));
   await wait(()=>$('.ov-spark'),'file hover');
   $('.ov-spark').click();
   const data=new DataTransfer();data.items.add(new File(['data'],name));
   pickFiles(data.files);await wait(()=>!$('.ov-mini .join button').disabled,'pending upload '+$('.ov-mini output').textContent);$('.ov-mini .join button').click();
 };
 const http=window.openVibelyHTTP;
 let rejected=0,failUpload;
 window.openVibelyHTTP=(url,opts)=>{
   if(typeof opts.body==='string' && JSON.parse(opts.body).attachment_session_id && opts.body.includes('rejected.txt')){
     rejected++;
     if(rejected===1)return Promise.reject(Error('invalid attachment'));
     return new Promise((_,reject)=>{failUpload=reject});
   }
   return http(url,opts);
 };
 await saveFile($('.chat-markdown p'),'rejected.txt');
 await wait(()=>s.error && s.view.items.length===2,'rejection');
 const input=$('#task-message-input');input.value='wait for file';input.dispatchEvent(new Event('input',{bubbles:true}));
 const send=()=>form.querySelector('button[type=submit]');
 $('.ov-list-toggle').click();check(send().disabled,'failed attachment allowed send');
 $('.ov-list-toggle').click();check(!send().disabled,'deselect kept send locked');
 await saveFile($('.chat-markdown li strong'),'valid.txt');
 await wait(()=>s.busy && failUpload,'retry in progress');
 const validRow=$('.ov-list-row:last-child .ov-list-toggle');validRow.click();
 check(send().disabled,'queued upload allowed send');
 let sends=0;
 const countSends=e=>{if(e.detail.elt===form)sends++};
 form.addEventListener('htmx:beforeRequest',countSends);
 input.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));
 form.requestSubmit();
 await pause(100);
 form.removeEventListener('htmx:beforeRequest',countSends);
 check(!sends && input.value==='wait for file' && s.selected && send().disabled,'pending send submitted or lost draft');
 $('.ov-list-row .btn').click();
 check(s.edits[0].sessionID,'discarded shared file too early');
 $('.ov-list-row .btn').click();
 failUpload(Error('invalid attachment'));
 await wait(()=>!s.busy,'resume after deletion');
 check(!s.error && rejected===2 && s.base.items.length===1 && s.base.items[0].attachments[0]==='valid.txt','deleted file blocked later upload');
 check(!send().disabled && s.selected===s.base.items[0].id,'saved file still blocked');
 await saveFile($('.chat-markdown p'),'rejected.txt');
 await wait(()=>rejected===3,'second blocked upload');
 check(!send().disabled,'unselected upload blocked send');
 $('.ov-list-row:last-child .ov-list-toggle').click();check(send().disabled,'upload allowed send');
 validRow.click();check(!send().disabled,'switching to saved item kept send locked');
 $('.ov-list-row:last-child .ov-list-toggle').click();
 failUpload(Error('failed upload'));await wait(()=>s.error,'failed upload');
 check(send().disabled,'failed upload unlocked send');
 window.openVibelyHTTP=http;host.lastElementChild.click();
 await wait(()=>!s.busy && !send().disabled && s.selected,'retry did not unlock send');
 input.value='';input.dispatchEvent(new Event('input',{bubbles:true}));
 $('.ov-list-row .btn').click();$('.ov-list-row .btn').click();
 $('.ov-list-row .btn').click();await wait(()=>!s.busy && !host.firstChild,'cleanup upload');
 // A repeated bold severity prefix must not hide the rest of the first line.
 const findings=document.createElement('ol');
 findings.innerHTML='<li><strong>[P2]</strong> Login fails on mobile<br>More details</li><li><strong>[P2]</strong> Logout fails on desktop</li>';
 $('.chat-markdown').prepend(findings);
 findings.dispatchEvent(new PointerEvent('pointermove',{bubbles:true}));
 await wait(()=>$('.ov-spark'),'findings hover');
 $('.ov-spark').click();$('.ov-mini .join button').click();
 await wait(()=>!s.busy && s.base.items.length===2,'save severity list');
 check(s.base.items[0].title==='[P2] Login fails on mobile' && s.base.items[1].title==='[P2] Logout fails on desktop','indistinguishable finding titles: '+s.base.items.map(i=>i.title));
 check(s.base.items[0].content==='[P2] Login fails on mobile\nMore details','lost detail line');
 findings.remove();$('.ov-list-row .btn').click();$('.ov-list-row .btn').click();
 await wait(()=>!s.busy && !host.firstChild,'cleanup findings');
 // DOM Range.toString() drops rendered breaks, including between adjacent paragraphs.
 const fixture=document.createElement('div');
 fixture.innerHTML='<p>Start Old value: 10<br>New value: 20</p><p>End here</p>';
 $('.chat-markdown').prepend(fixture);
 const firstLine=fixture.firstChild;
 const submitQuote=form._submitQuotedMessage;
 let quoted;
 form._submitQuotedMessage=(payload,captured)=>{quoted=payload.message;captured();return true};
 const choose=label=>{ $('.ov-mini [aria-label="Choose action"]').click(); [...document.querySelectorAll('.ov-mini .ov-menu button')].find(b=>b.textContent===label).click() };
 const openBlock=async()=>{
   firstLine.dispatchEvent(new PointerEvent('pointermove',{bubbles:true}));
   await wait(()=>$('.ov-spark'),'block hover');$('.ov-spark').click();
 };
 await openBlock();choose('Explain');
 $('.ov-mini [aria-label="Send message"]').click();
 check(!$('.ov-mini') && quoted.endsWith('\n\nExplain this in plain language. Do not make changes.'),'empty Explain via Send');
 const explanation=quoted;quoted='';
 await openBlock();
 check($('.ov-mini .join button').textContent==='Explain','forgot split action');
 const instruction=$('.ov-mini ov-editor');
 check(instruction.isContentEditable && instruction.form===form && !$('.ov-mini textarea'),'mini editor missing');
 instruction.value='See ';
 $('.ov-mini [data-mention-trigger]').click();
 await wait(()=>$('#task-mention-dialog[open] [data-searchable-selector-id]'),'mini toolbar picker');
 $('#task-mention-dialog [data-searchable-selector-id]').click();
 await wait(()=>instruction.querySelector('[data-task-mention]'),'mini toolbar insertion');
 check(!input.value,'mini picker changed main draft');
 instruction.value='See @';
 instruction.dispatchEvent(new InputEvent('input',{data:'@',bubbles:true}));
 await wait(()=>$('#task-mention-dialog[open] [data-searchable-selector-id]'),'mini mention search');
 const result=$('#task-mention-dialog [data-searchable-selector-id]');
 result.dispatchEvent(new PointerEvent('pointerdown',{bubbles:true}));result.click();
 check(instruction.isConnected && instruction.querySelector('[data-task-mention]') && instruction.value.includes('](ov://task/'),'mini mention insertion');
 check(new FormData(form).getAll('message').length===1 && !input.value,'mini note leaked into main draft');
 const miniBadge=instruction.querySelector('[data-task-mention]');
 miniBadge.focus();
 check(miniBadge.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true})) && !quoted && instruction.isConnected,'mini composer intercepted Enter on a mention');
 instruction.focus();
 instruction.clear();
 instruction.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',shiftKey:true,bubbles:true}));
 check(!quoted && instruction.isConnected,'Shift+Enter submitted');
 instruction.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true}));
 check(quoted===explanation && !instruction.isConnected,'empty Explain via Enter');
 await openBlock();choose('Plan');$('.ov-mini ov-editor').value='check mobile';
 $('.ov-mini [aria-label="Send message"]').click();
 check(quoted.endsWith('\n\nPlan the implementation. Wait for approval before making changes.\ncheck mobile'),'lost optional instruction');
 const sendQuote=()=>{
   $('.ov-spark').click();
   submitCustomQuote();
 };
 const submitCustomQuote=()=>{
   choose('Custom');$('.ov-mini ov-editor').value='compare';
   $('.ov-mini [aria-label="Send message"]').click();
 };
 firstLine.dispatchEvent(new PointerEvent('pointermove',{bubbles:true}));
 await wait(()=>$('.ov-spark'),'line break hover');sendQuote();
 check(quoted==='> Quoted context\n> Start Old value: 10\n> New value: 20\n\ncompare','block breaks '+quoted);
 // Markdown tables use a row for body cells and the entire table for header cells.
 const table=document.createElement('table');
 table.innerHTML='<thead><tr><th>Severity</th><th>Finding</th></tr></thead><tbody><tr><td>High</td><td><strong>Login fails</strong></td></tr><tr><td>Low</td><td>Typo</td></tr></tbody>';
 fixture.before(table);
 const finding=table.querySelector('strong');
 const quoteCell=async(target,expected)=>{
   target.dispatchEvent(new PointerEvent('pointermove',{bubbles:true}));
   await new Promise(requestAnimationFrame);
   const button=$('.ov-spark');
   check(button && Math.abs(button.getBoundingClientRect().right+10-firstLine.getBoundingClientRect().left)<1,'missing table sparkle in gutter');
   button.click();
   const [highlight]=CSS.highlights.get('ov-passage');
   const scope=target.closest('thead') ? table : target.closest('tr');
   const cells=scope.querySelectorAll('th,td');
   check(highlight.startContainer.nodeType===Node.TEXT_NODE && cells[0].contains(highlight.startContainer) &&
         highlight.endContainer.nodeType===Node.TEXT_NODE && cells[cells.length-1].contains(highlight.endContainer) &&
         highlight.toString()===scope.textContent,'table highlight escaped cell text');
   submitCustomQuote();
   check(quoted==='> Quoted context\n> '+expected+'\n\ncompare','table quote '+quoted);
 };
 await quoteCell(finding,'High\tLogin fails');
 await quoteCell(table.querySelector('th'),'Severity\tFinding\n> High\tLogin fails\n> Low\tTypo');
 getSelection().setBaseAndExtent(finding.firstChild,0,finding.firstChild,5);
 finding.dispatchEvent(new PointerEvent('pointerup',{bubbles:true}));
 sendQuote();
 check(quoted==='> Quoted context\n> Login\n\ncompare','expanded cell selection '+quoted);
 table.tBodies[0].insertRow(1).innerHTML='<td>High</td><td>Logout fails</td>';
 // Let scroll anchoring from the inserted row finish before hovering. Transcript scroll cancels pending hits.
 await new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve)));
 table.querySelector('th').dispatchEvent(new PointerEvent('pointermove',{bubbles:true}));
 await wait(()=>$('.ov-spark'),'table checklist hover');
 $('.ov-spark').click();choose('Add to checklist');$('.ov-mini [aria-label="Send message"]').click();
 await wait(()=>!s.busy && s.base.items.length,'save table rows');
 const rows=s.base.items.map(i=>i.content);
 check(rows.join('\n')==='High\tLogin fails\nHigh\tLogout fails\nLow\tTypo' && rows.length===3,'expected one item per data row '+JSON.stringify(rows));
 table.innerHTML='<thead><tr><th> </th></tr></thead><tbody><tr><td></td></tr></tbody>';
 await new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve)));
 for (const cell of table.querySelectorAll('th,td')) {
   cell.dispatchEvent(new PointerEvent('pointermove',{bubbles:true}));
   await wait(()=>$('.ov-spark'),'empty table hover');
   $('.ov-spark').click();
   check(!CSS.highlights.has('ov-passage'),'empty table or row registered a highlight');
   document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape'}));
 }
 table.remove();
 document.querySelectorAll('.ov-list-row .btn').forEach(button=>button.click());
 await wait(()=>!s.busy && !host.firstChild,'cleanup table rows');
 const selectLines=()=>{
   getSelection().setBaseAndExtent(firstLine.firstChild,6,fixture.lastChild.firstChild,3);
   firstLine.dispatchEvent(new PointerEvent('pointerup',{bubbles:true}));
 };
 getSelection().setBaseAndExtent(firstLine.lastChild,4,firstLine.lastChild,9);
 firstLine.dispatchEvent(new PointerEvent('pointerup',{bubbles:true}));
 check(Math.abs(parseFloat($('.ov-spark').style.left)-(firstLine.getBoundingClientRect().left-34))<1,'partial selection left paragraph gutter');
 check(centeredOnSelection(),'sparkle missed second line');
 selectLines();sendQuote();
 check(/^> Quoted context\n> Old value: 10\n> New value: 20\n(> \n)?> End\n\ncompare$/.test(quoted),'partial quote '+quoted);
 form._submitQuotedMessage=submitQuote;
 selectLines();
 const spark=$('.ov-spark');
 spark.style.top=(innerHeight-32)+'px';
 spark.click();choose('Add to checklist');
 const resizeDraft=$('.ov-mini ov-editor');
 const popupBottom=$('.ov-mini').getBoundingClientRect().bottom;
 resizeDraft.value='One\nTwo\nThree\nFour\nFive\nSix';
 check(Math.abs($('.ov-mini').getBoundingClientRect().bottom-popupBottom)<1,'growing draft pushed controls down');
 resizeDraft.value='Verify totals\nSecond line';
 const beforeResizeRequests=requests;
 // The headless fixture cannot reliably resize its own outer window.
 // Dispatch the resize event to exercise the same popup handler.
 window.dispatchEvent(new Event('resize'));
 window.dispatchEvent(new Event('resize'));
 check($('.ov-mini ov-editor')===resizeDraft && resizeDraft.value==='Verify totals\nSecond line' && $('.ov-mini .join button').textContent==='Add to checklist','resize discarded checklist draft');
 check(requests===beforeResizeRequests && !s.edits.length,'resize submitted checklist draft');
 $('.ov-mini [aria-label="Send message"]').click();
 await wait(()=>!s.busy && s.base.items.length===1,'save multiline selection');
 check(/^Old value: 10\nNew value: 20\n\n?End$/.test(s.base.items[0].content),'saved breaks');
 check(s.base.items[0].note==='Verify totals\nSecond line','resize changed saved note');
 fixture.remove();$('.ov-list-row .btn').click();await wait(()=>!s.busy && !host.firstChild,'cleanup multiline');
 // A manual selection quotes just those words.
 const text=$('.chat-markdown li strong').firstChild;
 getSelection().setBaseAndExtent(text,0,text,5);
 text.parentElement.dispatchEvent(new PointerEvent('pointerup',{bubbles:true}));
 form.dataset.destinationModelsPending='true';
 $('.ov-spark').click();
 const miniSend=$('.ov-mini [aria-label="Send message"]'), action=$('.ov-mini .join button'), draft=$('.ov-mini ov-editor');
 check(!miniSend.disabled && !action.disabled,'saving checklist should not wait for model loading');
 // Each note fits as browser JSON but exceeds the server limit after Go escaping.
 const beforeOversize=requests;
 for(const note of ['<div>&</div>'.repeat(18000),'a'+'\u2028\u2029'.repeat(45000)+'b']){
   draft.value=note;action.click();
   check($('.ov-mini output')?.textContent.includes('Checklist is full') && draft.value===note,'escaped checklist size accepted');
   check(!s.edits.length && !s.view.items.length && requests===beforeOversize,'oversized note entered save queue');
 }
 draft.value='';
 const oversized=new DataTransfer();oversized.items.add(new File([new Uint8Array(10*1024*1024+1)],'big.PNG'));
 pickFiles(oversized.files);
 check($('.ov-mini output')?.textContent.includes('10 MiB') && !s.edits.length,'oversized image entered queue');
 pickFiles([]);choose('Explain');check(action.disabled,'explain bypassed lock');
 draft.value='Keep this draft';
 const transfer=new DataTransfer();transfer.items.add(new File(['example'],'sample.txt',{type:'text/plain'}));
 for(const key of ['destinationOffline','destinationCatalogPending','destinationAttachmentsPending','modelCatalogPending']) {
   form.dataset[key]='true';delete form.dataset.destinationModelsPending;await pause(0);
   check(miniSend.disabled && action.disabled,'missing lock '+key);
   draft.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true}));
   delete form.dataset[key];await pause(0);
   check(!miniSend.disabled && !action.disabled,'stuck lock '+key);
 }
 // A failed upload must leave the draft editable and retry the same batch.
 const realFetch=window.fetch, uploads=[];
 let settleUpload;
 window.fetch=(url,opts)=>{
   if(!String(url).startsWith('/chat/attachments?'))return realFetch(url,opts);
   uploads.push(opts.body.get('upload_id'));
   return new Promise(resolve=>{settleUpload=session=>resolve(session?Response.json({session_id:session,attachments:[{filename:'sample.txt'}]}):new Response('',{status:413}))});
 };
 const savedToast=window.showToast,errors=[];
 window.showToast=(message,type)=>{if(type==='error')errors.push(message)};
 const fourFiles=()=>{
   const data=new DataTransfer();
   for(let i=0;i<4;i++)data.items.add(new File(['test'],i+'.txt'));
   return data.files;
 };
 const mainFiles=form.querySelector('input[type=file]');
 mainFiles.files=fourFiles();mainFiles.dispatchEvent(new Event('change'));
 check(errors[0]==='Maximum 3 files allowed' && !settleUpload,'main file count validation');
 pickFiles(fourFiles());
 check(errors.length===2 && errors[1]===errors[0] && !settleUpload,'mini file count validation');
 check(draft.isConnected && draft.value==='Keep this draft','file count lost draft');
 pickFiles(oversized.files);
 check(errors[2]?.includes('10 MiB') && !settleUpload && draft.isConnected && draft.value==='Keep this draft','oversized Explain lost draft');
 window.showToast=savedToast;
 form.dataset.handoffDestination='true';
 input.value='unrelated main draft';input.dispatchEvent(new Event('input',{bubbles:true}));
 choose('Custom');
 pickFiles(transfer.files);
 check(uploads.length===1 && miniSend.disabled && action.disabled && !send().disabled,'upload not isolated');
 window.dispatchEvent(new Event('resize'));
 check($('.ov-mini ov-editor')===draft && draft.value==='Keep this draft' && action.textContent==='Custom','resize lost custom draft');
 check(uploads.length===1 && miniSend.disabled && action.disabled,'resize restarted or unlocked pending upload');
 choose('Explain');
 draft.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true}));
 settleUpload(null);
 const retry=$('.ov-mini [data-attachment-retry]');
 await wait(()=>!retry.hidden,'retry missing');
 check(draft.isConnected && draft.value==='Keep this draft' && miniSend.disabled && action.disabled && $('.ov-mini output').textContent.includes('sample.txt'),'failed upload lost draft');
 retry.click();check(uploads.length===2 && uploads[0]===uploads[1] && miniSend.disabled,'retry lost upload identity');
 settleUpload('dismissed-upload');await wait(()=>!miniSend.disabled,'retry did not unlock');
 form.elements.attachment_session_id.value='separate-main';
 draft.value='send after dismissal';miniSend.click();
 check(!$('.ov-mini') && uploads.length===2,'send did not reuse upload');
 const selectFirstWord=()=>{
   const node=$('.chat-markdown li strong');
   getSelection().setBaseAndExtent(node.firstChild,0,node.firstChild,5);
   node.dispatchEvent(new PointerEvent('pointerup',{bubbles:true}));
 };
 const openAgain=async()=>{
   selectFirstWord();
   await wait(()=>$('.ov-spark'),'reopen sparkle');$('.ov-spark').click();
 };
 await openAgain();$('.ov-mini ov-editor').value='Keep this draft';
 await wait(()=>$('#sent-dismissed'),'dismissal cancelled send');
 const savedErrorToast=window.showToast;
 let retryQuote=false;
 window.showToast=message=>{if(message.includes('Reopen the same sparkle'))retryQuote=true};
 $('.ov-mini [aria-label="Send message"]').click();
 await wait(()=>retryQuote,'text-only transfer failure notification');
 await openAgain();
 check($('.ov-mini ov-editor').value==='Keep this draft' && !$('.ov-mini output').textContent && form.elements.attachment_session_id.value==='separate-main','text-only popup mixed drafts');
 retryQuote=false;
 pickFiles(transfer.files);settleUpload('failed-transfer');
 await wait(()=>!$('.ov-mini [aria-label="Send message"]').disabled,'transfer upload');
 $('.ov-mini [aria-label="Send message"]').click();
 await wait(()=>retryQuote,'transfer failure notification');
 window.showToast=savedErrorToast;
 await openAgain();
 check($('.ov-mini output').textContent.includes('sample.txt') && !$('.ov-mini [aria-label="Send message"]').disabled,'transfer lost attachment');
 check(form.elements.attachment_session_id.value==='separate-main','lost main attachment');
 form.elements.attachment_session_id.value='';
 delete form.dataset.handoffDestination;
 check(input.value==='unrelated main draft' && $('.ov-mini ov-editor')?.value==='Keep this draft','old send changed a newer draft');
 pickFiles(transfer.files);const stale=settleUpload;
 pickFiles(transfer.files);stale('stale-upload');await pause(30);
 check($('.ov-mini [aria-label="Send message"]').disabled,'stale response unlocked send');
 settleUpload(null);await wait(()=>!$('.ov-mini [data-attachment-retry]').hidden,'replacement failure');
 [...document.querySelectorAll('.ov-mini button')].find(b=>b.textContent==='Remove files').click();
 check(!$('.ov-mini [aria-label="Send message"]').disabled && $('.ov-mini ov-editor').value==='Keep this draft','removing failed upload lost draft');
 document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape'}));
 window.fetch=realFetch;input.value='';
 // A task move owns this composer through the request and destination navigation.
 const switcher=form.querySelector('[data-task-server-switch]');
 check(switcher,'task server switch missing');
 await openAgain();
 switcher._handoffInFlight=true;
 document.body.dispatchEvent(new CustomEvent('htmx:beforeRequest',{bubbles:true,detail:{elt:form}}));
 check(!$('.ov-mini') && !$('.ov-spark'),'transfer left popup open');
 const hoverBlock=async()=>{
   $('.chat-markdown p').dispatchEvent(new PointerEvent('pointermove',{bubbles:true}));
   await new Promise(resolve=>requestAnimationFrame(resolve));
 };
 await hoverBlock();check(!$('.ov-spark'),'hover during transfer');
 selectFirstWord();
 document.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',altKey:true}));
 check(!$('.ov-spark') && !$('.ov-mini'),'selection during transfer');
 getSelection().removeAllRanges();
 switcher._handoffInFlight=false;
 switcher._followingMove=true;
 await hoverBlock();check(!$('.ov-spark'),'hover during navigation');
 switcher._followingMove=false;
 await openAgain();$('.ov-mini ov-editor').value='Keep this draft';
 pickFiles(transfer.files);await wait(()=>!$('.ov-mini .join button').disabled,'sample upload');
 choose('Add to checklist');$('.ov-mini .join button').click();
 await wait(()=>s.base.items.length===1,'save attachment');
 check(s.base.items[0].file_group && s.base.items[0].content==='First' && s.base.items[0].attachments[0]==='sample.txt','selected text or attachment lost');
 $('.ov-list-toggle').click();
 // Main attachments and the selected checklist group share one three-file budget.
 const attachMain=n=>{
   const data=new DataTransfer();
   for(let i=0;i<n;i++)data.items.add(new File(['test'],'draft'+i+'.txt'));
   mainFiles.files=data.files;mainFiles.dispatchEvent(new Event('change'));
 };
 const limits=[];
 window.showToast=(message,type)=>limits.push([message,type]);
 let finishBatch,batches=0;
 window.fetch=(url,opts)=>{
   if(!String(url).startsWith('/chat/attachments?'))return realFetch(url,opts);
   batches++;
   const attachments=opts.body.getAll('files').map(file=>({filename:file.name}));
   return new Promise(resolve=>{finishBatch=()=>resolve(Response.json({session_id:'main-upload',attachments}))});
 };
 input.value='keep my draft';
 const rejectedCount=()=>limits.filter(([msg,type])=>msg==='Maximum 3 files allowed' && type==='error').length;
 attachMain(3);
 check(!batches && rejectedCount()===1 && s.selected,'fourth file uploaded or lost selection');
 attachMain(2);
 check(batches===1 && s.selected,'exactly three files rejected');
 finishBatch();await wait(()=>!send().disabled,'two main files');
 $('.ov-list-toggle').click();attachMain(1);
 $('.ov-list-toggle').click();
 check(!s.selected && rejectedCount()===2 && batches===2,'pending main file ignored');
 finishBatch();await wait(()=>!send().disabled,'three main files');
 $('.ov-list-toggle').click();
 check(!s.selected && rejectedCount()===3 && input.value==='keep my draft' && form.querySelectorAll('[data-pending-attachment]').length===3,'selection changed full draft');
 form.querySelector('[data-clear-func]').click();
 window.showToast=savedToast;window.fetch=realFetch;
 $('.ov-list-toggle').click();
 const selected=form._captureChatSubmission({message:'look'});
 check(selected.parameters.checklist_group===s.base.items[0].file_group && selected.parameters.checklist_item===s.base.items[0].id,'missing attachment selection');
 const holder=host.parentElement;
 host.remove();
 const other=document.createElement('ov-task-checklist');other.dataset.task='other';holder.prepend(other);
 check(!other.firstChild && !form._captureChatSubmission({message:'other'}).checklist,'cross-task context');
 ovTaskChecklist.receive('other',{...s.base,selected:s.selected});
 check(!other.store.selected && !form._captureChatSubmission({message:'other'}).checklist,'inherited selection from snapshot');
 const beforeSend=requests;
 other.replaceWith(host);
 check($('.ov-list-toggle').getAttribute('aria-pressed')==='true','selection lost on return');
 $('#task-message-input').value='look';form.requestSubmit();
 await wait(()=>$('#sent-attachment') && !s.selected,'submitted checklist files');
 await pause(400);check(requests===beforeSend,'successful send persisted deselection');
 // Commit a competing upload first so the pending add must rebase on a newer revision.
 let competing=false;
 window.openVibelyHTTP=async(url,opts)=>{
   if(!competing && typeof opts.body==='string' && opts.body.includes('screen.txt')){
     competing=true;
     const incoming=JSON.parse(opts.body);delete incoming.attachment_session_id;
     incoming.mutation='competing';
     const item=incoming.items.at(-1);
     item.id='other-window';item.file_group='a'.repeat(32);
     const body=new FormData();body.append('state',JSON.stringify(incoming));
     body.append('files',new File(['other image'],'screen.txt'));
     await http(url,{...opts,headers:{},body});
   }
   return http(url,opts);
 };
 await saveFile($('.chat-markdown li strong'),'screen.txt');
 await wait(()=>competing && !s.busy && s.base.items.length===3,'competing upload lost');
 window.openVibelyHTTP=http;
 check(s.base.items.every(i=>i.content==='First') && new Set(s.base.items.map(i=>i.file_group)).size===3,'same-name uploads merged');
 const addNote=async note=>{
   const node=$('.chat-markdown li strong');
   getSelection().setBaseAndExtent(node.firstChild,0,node.firstChild,5);
   node.dispatchEvent(new PointerEvent('pointerup',{bubbles:true}));
   await wait(()=>$('.ov-spark'),'note hover');$('.ov-spark').click();
   $('.ov-mini ov-editor').value=note;$('.ov-mini .join button').click();
   await wait(()=>!s.busy,'note save');
 };
 await addNote('desktop');await addNote('mobile');await addNote('mobile');
 check(s.base.items.length===5 && s.base.items.slice(-2).map(i=>i.note).join(',')==='desktop,mobile','note deduplication');
 finish('pass');
 }catch(e){finish(String(e)+' '+e.stack)}
 });</script>`)
}

func TestTaskChecklistRemoteSubscription(t *testing.T) {
	withTaskAttachmentUploadsDir(t)
	caller, e := setupHubHandler(t)
	caller.broadcaster = events.NewBroadcaster()
	caller.remoteHub().OnTask = caller.broadcaster.Publish
	srv, _, owner := fakeRemoteOV(t, "secret")
	owner.broadcaster = events.NewBroadcaster()
	project := createProject(t, owner, "Remote checklist")
	task := createTask(t, owner, project.ID, "Remote task", func(t *models.Task) { t.Status = models.StatusCompleted })
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Cloud"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return owner.broadcaster.SubscriberCount() > 0 }, 5*time.Second, 20*time.Millisecond)
	server := savedServerID(t, caller)
	ref := TaskRef{TaskID: remoteid.ID(server, task.ID), ProjectID: remoteid.ID(server, project.ID)}
	ctx, cancel := context.WithCancel(models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}))
	defer cancel()
	ch := make(chan liveFrame, 8)
	go caller.streamLive(ctx, liveCommand{Op: "live", TaskOnly: true, Checklist: true, TaskID: ref.TaskID, TaskProjectID: ref.ProjectID, ProjectID: ref.ProjectID}, func(f liveFrame) bool {
		select {
		case ch <- f:
			return true
		case <-ctx.Done():
			return false
		}
	})
	next := func() models.TaskChecklist {
		t.Helper()
		for {
			select {
			case f := <-ch:
				if f.Event == "subscribed" {
					continue
				}
				require.Equal(t, "checklist", f.Event)
				return f.Data.(models.TaskChecklist)
			case <-time.After(4 * time.Second):
				t.Fatal("no checklist update")
			}
		}
	}
	require.Empty(t, next().Items)
	save := models.TaskChecklist{Mutation: "first", Items: []models.ChecklistItem{{ID: "local-key", Title: "First", Content: "Quote " + task.ID}}}
	result, err := actChecklist(caller, ctx, checklistArgs{TaskRef: ref, State: save})
	require.NoError(t, err)
	require.Equal(t, save.Items, result.Items)
	require.Equal(t, result, next())
	group := generateSessionID()
	token := generateSessionID()
	_, err = actStageUpload(caller, ctx, stageUploadArgs{TaskID: ref.TaskID, Token: token, Name: "review.txt", Data: []byte("remote draft")})
	require.NoError(t, err)
	result.Items[0].FileGroup = group
	result.Items[0].Attachments = []string{"review.txt"}
	result.Mutation = "upload"
	result, err = actChecklist(caller, ctx, checklistArgs{TaskRef: ref, State: result, Files: []uploadFile{{Token: token, Name: "review.txt", Size: 12}}})
	require.NoError(t, err)
	require.Equal(t, result, next())
	dir := owner.checklistDir(task.ID, group)
	data, err := os.ReadFile(filepath.Join(dir, "0"))
	require.NoError(t, err)
	require.Equal(t, "remote draft", string(data))
	rows, err := owner.attachmentRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Empty(t, rows)
	result.Items = []models.ChecklistItem{}
	result.Mutation = "clear"
	result, err = actChecklist(caller, ctx, checklistArgs{TaskRef: ref, State: result})
	require.NoError(t, err)
	require.Empty(t, result.Items)
	require.Empty(t, next().Items)
	require.NoDirExists(t, dir)

	// A popup upload is project-scoped and already on the owning server.
	session := generateSessionID()
	token = generateSessionID()
	_, err = actStageUpload(caller, ctx, stageUploadArgs{ProjectID: ref.ProjectID, Token: token, Name: "popup.txt", Data: []byte("popup")})
	require.NoError(t, err)
	pending, err := actPendingUpload(caller, ctx, pendingUploadArgs{ProjectID: ref.ProjectID, SessionID: session, UploadID: session, Files: []uploadFile{{Token: token, Name: "popup.txt", Size: 5}}})
	require.NoError(t, err)
	result.Mutation = "promote"
	result.Items = []models.ChecklistItem{{ID: "popup", Title: "Popup", Content: "Popup", FileGroup: generateSessionID(), Attachments: []string{"popup.txt"}}}
	result, err = actChecklist(caller, ctx, checklistArgs{TaskRef: ref, State: result, SessionID: pending.SessionID})
	require.NoError(t, err)
	require.Equal(t, result, next())
	data, err = os.ReadFile(filepath.Join(owner.checklistDir(task.ID, result.Items[0].FileGroup), "0"))
	require.NoError(t, err)
	require.Equal(t, "popup", string(data))
	require.NoDirExists(t, filepath.Join(uploadsDir, "chat", "pending", session))
	rows, err = owner.attachmentRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestTaskChecklistFilesOnlyPublishedOnSend(t *testing.T) {
	withTaskAttachmentUploadsDir(t)
	h, e, configs := setupStreamingHandler(t)
	h.workerSvc = nil
	agent := createAgent(t, configs)
	project := createProject(t, h, "Checklist context")
	task := createTask(t, h, project.ID, "Review", func(task *models.Task) {
		task.AgentID = &agent.ID
		task.Category = models.CategoryCompleted
		task.Status = models.StatusCompleted
	})
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	ref := TaskRef{TaskID: task.ID, ProjectID: project.ID}
	group := generateSessionID()
	file := uploadFile{Name: "login.txt", Token: generateSessionID(), Size: 7}
	_, err := stageUploadChunk(stageUploadArgs{TaskID: task.ID, Token: file.Token, Name: file.Name, Data: []byte("private")}, 1024)
	require.NoError(t, err)
	item := models.ChecklistItem{ID: "one", Content: "Login", Title: "Login", FileGroup: group, Attachments: []string{file.Name}}
	second := item
	second.ID = "two"
	second.Content = "Other"
	args := checklistArgs{TaskRef: ref, State: models.TaskChecklist{Mutation: "save", Items: []models.ChecklistItem{item, second}}, Files: []uploadFile{file}}
	saved, err := actChecklist(h, ctx, args)
	require.NoError(t, err)
	dir := h.checklistDir(task.ID, group)
	require.FileExists(t, filepath.Join(dir, "0"))
	files, err := h.attachmentRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Empty(t, files)
	mock := testutil.NewMockLLMCaller()
	mock.Response = "ok"
	mock.TextOnly = "ok"
	h.llmSvc.SetLLMCaller(mock)
	send := func(form url.Values, count int) {
		rec := htmxPost(e, "/tasks/"+task.ID+"/thread", form)
		assertCode(t, rec, 200)
		require.Eventually(t, func() bool {
			execs, err := h.execRepo.ListByTaskChronological(ctx, task.ID)
			return err == nil && len(execs) == count && execs[count-1].Status == models.ExecCompleted
		}, 5*time.Second, 25*time.Millisecond)
	}
	send(url.Values{"message": {"explain database"}}, 1)
	require.Len(t, mock.AgentRequests, 1)
	require.NotContains(t, attachmentcontext.Text(mock.AgentRequests[0].Ctx), file.Name)
	require.Empty(t, mock.AgentRequests[0].Attachments)
	saved.Items = saved.Items[:1]
	saved.Mutation = "remove-one"
	saved, err = actChecklist(h, ctx, checklistArgs{TaskRef: ref, State: saved})
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(dir, "0"))
	_, err = h.checklistMessageSession(ctx, task, second.ID, group, "")
	require.Error(t, err)
	draft := generateSessionID()
	require.NoError(t, bindPendingProject(draft, project.ID))
	draftDir := filepath.Join(uploadsDir, "chat", "pending", draft)
	require.NoError(t, os.MkdirAll(draftDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(draftDir, "Login.txt"), []byte("draft"), 0600))
	// Case-insensitive volumes need a suffix to preserve both attachments.
	checklistName := file.Name
	if _, err := os.Stat(filepath.Join(draftDir, file.Name)); err == nil {
		checklistName = "login-1.txt"
	} else {
		require.True(t, os.IsNotExist(err), err)
	}
	_, err = actThreadSend(h, ctx, threadSendArgs{TaskRef: ref, Message: "look", AgentID: "unavailable", ManagedModelSelection: true, SessionID: draft, Checklist: checklistSendFiles{Item: item.ID, Group: group}})
	require.Error(t, err)
	require.FileExists(t, filepath.Join(draftDir, "Login.txt"))
	require.FileExists(t, filepath.Join(dir, "0"))
	files, err = h.attachmentRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Empty(t, files)
	send(url.Values{"message": {"check login"}, "checklist_item": {item.ID}, "checklist_group": {group}, "attachment_session_id": {draft}}, 2)
	files, err = h.attachmentRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, files, 2)
	require.NoDirExists(t, draftDir)
	saved.Items = nil
	saved.Mutation = "remove-last"
	_, err = actChecklist(h, ctx, checklistArgs{TaskRef: ref, State: saved})
	require.NoError(t, err)
	require.NoDirExists(t, dir)
	for _, att := range files {
		data, err := os.ReadFile(att.FilePath)
		require.NoError(t, err)
		require.Equal(t, map[string]string{checklistName: "private", "Login.txt": "draft"}[att.FileName], string(data))
	}
}

func TestTaskChecklistQueuedAndSteeredFilesSurviveItemRemoval(t *testing.T) {
	h, e, configs := setupStreamingHandler(t)
	agent := createAgent(t, configs)
	project := createProject(t, h, "Pending checklist")
	task := createTask(t, h, project.ID, "Review", func(task *models.Task) {
		task.AgentID = &agent.ID
		task.Category = models.CategoryActive
		task.Status = models.StatusRunning
	})
	active := createOwnerExecution(t, h, task.ID, agent.ID, func(ex *models.Execution) {
		ex.Status = models.ExecRunning
		ex.PromptSent = "active turn"
		ex.IsFollowup = true
	})
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	ref := TaskRef{TaskID: task.ID, ProjectID: task.ProjectID}
	group := generateSessionID()
	file := uploadFile{Name: "draft.txt", Token: generateSessionID(), Size: 7}
	_, err := stageUploadChunk(stageUploadArgs{TaskID: task.ID, Token: file.Token, Name: file.Name, Data: []byte("private")}, 1024)
	require.NoError(t, err)
	item := models.ChecklistItem{ID: "one", Content: "Login", Title: "Login", FileGroup: group, Attachments: []string{file.Name}}
	saved, err := actChecklist(h, ctx, checklistArgs{TaskRef: ref, State: models.TaskChecklist{Mutation: "save", Items: []models.ChecklistItem{item}}, Files: []uploadFile{file}})
	require.NoError(t, err)
	for _, path := range []string{"/thread", "/thread/steer"} {
		form := url.Values{"message": {path}, "checklist_item": {item.ID}, "checklist_group": {group}, "expected_turn_id": {active.ID}}
		rec := htmxPost(e, "/tasks/"+task.ID+path, form)
		assertCode(t, rec, 200)
	}
	saved.Items = nil
	saved.Mutation = "remove"
	_, err = actChecklist(h, ctx, checklistArgs{TaskRef: ref, State: saved})
	require.NoError(t, err)
	require.NoDirExists(t, h.checklistDir(task.ID, group))
	inputs, err := h.threadInputRepo.ListPendingForTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, inputs, 2)
	require.NotEqual(t, inputs[0].AttachmentSessionID, inputs[1].AttachmentSessionID)
	for _, input := range inputs {
		data, err := os.ReadFile(filepath.Join(uploadsDir, "chat", "pending", input.AttachmentSessionID, file.Name))
		require.NoError(t, err)
		require.Equal(t, "private", string(data))
	}
}
