package components

import "testing"

func TestBrowserFunctional_SelectAllResumesVirtualization(t *testing.T) {
	for _, id := range []string{"chat-messages", "task-thread-messages"} {
		for _, modifier := range []string{"metaKey", "ctrlKey"} {
			t.Run(id+"/"+modifier, func(t *testing.T) {
				runIncrementalChatBrowser(t, `
 const messages=document.getElementById('messages');messages.id='`+id+`';
 // Production transcripts opt into virtualization through this marker.
 messages.setAttribute('data-chat-transcript','');
 document.getElementById('pair').dataset.execStatus='completed';
 let source='';for(let i=0;i<80;i++)source+='Message '+i+'\n[Using tool: shell | echo '+i+']\n[Tool shell done]\nresult '+i+'\n[/Tool]\n';
 await renderStreamingContent(stream,source,false);await paint();
 const count=()=>stream.querySelectorAll('.stream-tool').length;
 const key=k=>document.dispatchEvent(new KeyboardEvent('keydown',{key:k,`+modifier+`:true,bubbles:true}));
 const selection=window.getSelection();
 const select=()=>{key('a');selection.selectAllChildren(messages);document.dispatchEvent(new Event('selectionchange'));};
 const clear=()=>{selection.removeAllRanges();document.dispatchEvent(new Event('selectionchange'));};
 assert(count()>0&&count()<25,'fixture not virtualized');
 select();await paint();assert(count()===80,'Select All omitted history');
 clear();await paint();await renderVisibleChatRows(messages);await paint();
 assert(count()>0&&count()<25,'clearing selection left '+count()+' mounted tools');
 // Find must remain active even if its selected text is cleared.
 key('f');await materializeVirtualChatRows(messages);await paint();
 select();await paint();clear();await paint();
 assert(count()===80,'deselection cancelled active Find');
 key('Escape');await paint();assert(count()<25,'Escape did not resume windowing');
 // Context-menu selection also works without a keyboard suspension.
 selection.selectAllChildren(messages);document.dispatchEvent(new Event('selectionchange'));await paint();
 assert(count()===80,'selection-only path omitted history');
 clear();await paint();assert(count()<25,'selection-only path did not resume');
 return {};
 `)
			})
		}
	}
}

func TestBrowserFunctional_VirtualSelectionPinsAndCopy(t *testing.T) {
	runIncrementalChatBrowser(t, `
 const box=document.getElementById('messages');box.dataset.chatTranscript='';box.style.width='600px';
 // Reserve the scrollbar before measuring models so 100px rows keep their width and height estimates.
 box.style.overflowY='scroll';
 const sibling=box.cloneNode(false);sibling.id='other';document.body.append(sibling);
 const second=document.createElement('div');box.append(second);
 async function populate(owner,start){
  const models=Array.from({length:100},()=>({kind:'text',height:100,width:box.clientWidth,segments:[{type:'text',content:'SECRET RAW'}]}));
  await installChatVirtualRows(owner,{models,ungrouped:true},(node,m,i)=>{
   node.style.height='100px';
   node.innerHTML='<p>Line '+(start+i)+' <strong>bold</strong><br>next</p><pre><code>x  y\n z</code></pre><details><summary>Tool</summary>SECRET CLOSED</details><span hidden>SECRET HIDDEN</span><div style="display:none">SECRET DISPLAY</div>';
  });
 }
 const other=document.createElement('div');sibling.append(other);await populate(other,500);
 await populate(stream,0);await populate(second,100);await paint();
 const count=el=>el.querySelectorAll('p').length, initial=count(sibling);
 const rows=stream._chatVirtualRows.concat(second._chatVirtualRows);
 const text=i=>rows[i].node.querySelector('p').firstChild;
 const s=getSelection(), change=()=>document.dispatchEvent(new Event('selectionchange'));
 const jump=async i=>{
  // Row margins and placeholder estimates vary with the browser's font metrics.
  const row=rows[i], target=row.node?.isConnected?row.node:row.placeholder;
  box.scrollTop+=target.getBoundingClientRect().top-box.getBoundingClientRect().top;
  await renderVisibleChatRows(box);await paint();
  assert(row.node?.isConnected,'row '+i+' not mounted after scrolling');
 };
 const copy=()=>{const data=new DataTransfer();const ev=new ClipboardEvent('copy',{clipboardData:data,bubbles:true,cancelable:true});box.dispatchEvent(ev);return ev.defaultPrevented?data.getData('text/plain'):s.toString()};
 await jump(0);s.setBaseAndExtent(text(0),1,text(0),2);change();await paint();
 assert(count(box)<24&&count(sibling)===initial&&copy()==='i','one character expanded list or other pane');
 await jump(50);s.extend(text(50),4);change();await paint();
 assert(rows.slice(0,51).every(row=>row.node?.isConnected),'51 inclusive not pinned');
 s.extend(text(51),4);change();await paint();
 assert(!rows[25].node&&rows[0].node.isConnected&&rows[51].node.isConnected,'52 retained middle or lost endpoint');
 await jump(180);s.extend(text(180),6);change();await paint();
 const before=count(box),retained=rows.filter(r=>r.node).length,top=box.scrollTop;
 const forward=copy();
 assert(forward.startsWith('ine 0')&&forward.endsWith('Line 1')&&!forward.includes('SECRET')&&forward.includes('x  y\n z')&&forward.includes('Line 114 bold\nnext'),'bad gap text '+JSON.stringify(forward.slice(0,210)));
 assert(before===count(box)&&retained===rows.filter(r=>r.node).length&&top===box.scrollTop&&count(sibling)===initial,'copy changed viewport or retained temporary rows');
 s.setBaseAndExtent(text(180),6,text(0),1);change();await jump(0);
 assert(s.anchorNode===text(180)&&s.focusNode===text(0)&&copy()===forward,'backward copy differs');
 s.removeAllRanges();change();await paint();assert(count(box)<20&&!rows[180].node.isConnected,'pins not released');
 // A partial selection can cross either transcript edge in either direction.
 const title=document.createTextNode('Task title'),footer=document.createTextNode('Task footer');
 box.before(title);box.after(footer);
 const cross=async(a,b)=>{
  s.setBaseAndExtent(a,2,b,4);change();await paint();
  const mounted=count(box),saved=rows.filter(r=>r.node).length,value=copy();
  assert(mounted<30&&count(box)===mounted&&rows.filter(r=>r.node).length===saved,'boundary copy retained rows');
  assert(value.includes('Line 114 bold')&&!value.includes('SECRET')&&!value.includes('Line 500'),'incomplete or leaked boundary copy');
  s.setBaseAndExtent(b,4,a,2);change();await paint();
  assert(copy()===value&&count(sibling)===initial,'reverse boundary copy changed text or other pane');
  s.removeAllRanges();change();await paint();return value;
 };
 const below=await cross(text(0),footer);
 await jump(180);
 const above=await cross(title,text(180));
 await materializeVirtualChatRows(box);
 s.setBaseAndExtent(title,2,text(180),4);assert(above===s.toString(),'title copy differs from native');
 s.setBaseAndExtent(text(0),2,footer,4);assert(below===s.toString(),'footer copy differs from native');
 title.remove();footer.remove();
 s.setBaseAndExtent(text(0),1,text(180),6);
 assert(forward===s.toString(),'copy differs from native fully rendered selection');
 s.removeAllRanges();change();await paint();
 document.dispatchEvent(new KeyboardEvent('keydown',{key:'a',ctrlKey:true,bubbles:true}));
 document.execCommand('selectAll');await paint();
 assert(count(box)===200&&count(sibling)===100,'native Select All lost rows');
 s.removeAllRanges();change();await paint();assert(count(box)<20&&count(sibling)<20,'native selection did not clear');
 return {};
 `)
}

func TestBrowserFunctional_VirtualSelectionRendererCopy(t *testing.T) {
	for _, mode := range []string{"full", "compact"} {
		t.Run(mode, func(t *testing.T) {
			runIncrementalChatBrowser(t, `
 const mode='`+mode+`';document.documentElement.setAttribute('data-output-detail',mode);
 const box=document.getElementById('messages');box.dataset.chatTranscript='';
 document.getElementById('pair').dataset.execStatus='completed';
 let source='';for(let i=0;i<90;i++)source+='Message **'+i+'**\n\n'+fence+'js\nlet value = '+i+';\n'+fence+'\n[Using tool: shell | echo '+i+']\n[Tool shell done]\nresult '+i+'\n[/Tool]\n';
 await renderStreamingContent(stream,source,false);await paint();
 const s=getSelection(),p=()=>stream.querySelectorAll('.chat-markdown p');
 box.scrollTop=0;await renderVisibleChatRows(box);await paint();
 const first=p()[0].firstChild;s.setBaseAndExtent(first,2,first,3);document.dispatchEvent(new Event('selectionchange'));
 box.scrollTop=box.scrollHeight;await renderVisibleChatRows(box);await paint();
 const last=Array.from(p()).at(-1).firstChild;s.extend(last,4);document.dispatchEvent(new Event('selectionchange'));await paint();
 const dt=new DataTransfer(),event=new ClipboardEvent('copy',{bubbles:true,cancelable:true,clipboardData:dt});box.dispatchEvent(event);
 const copied=dt.getData('text/plain');assert(event.defaultPrevented&&copied.includes('Message 45')&&copied.includes('let value = 45;')&&copied.includes('result 45')===(mode==='full'),'wrong visible tool output '+JSON.stringify(copied.slice(0,300)));
 await materializeVirtualChatRows(box);const native=s.toString();
 assert(copied===native,'copy differs from rendered transcript '+copied.length+' vs '+native.length);
 return {};
 `)
		})
	}
}
