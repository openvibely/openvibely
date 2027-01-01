package components

import (
	"fmt"
	"testing"
)

// Diagnostics use the actual renderer and wall time in Chrome. Timing is reported,
// not asserted: deterministic work counters catch regressions without CI jitter.
func TestBrowserPerformance_RunningGrowthMeasurements(t *testing.T) {
	for _, mode := range []string{"compact", "full"} {
		t.Run(mode, func(t *testing.T) {
			report := runIncrementalChatBrowser(t, fmt.Sprintf(`
 document.documentElement.setAttribute('data-output-detail',%q);
 const messages=document.getElementById('messages');messages.setAttribute('data-chat-transcript','');messages.style.width='640px';
 const parser=window.stripFinalStatusControl, linker=window.linkStreamingToolResults;
 let processedSource=0, linked=0;
 window.stripFinalStatusControl=function(text,...rest){processedSource+=text.length;return parser(text,...rest)};
 window.linkStreamingToolResults=function(segments,...rest){linked+=segments.length;return linker(segments,...rest)};
 const reports=[];
 for(const scenario of ['tools','unmatched','thinking','unfinished']) {
  let node=document.createElement('div');stream.replaceChildren(node);
  let text=scenario==='unmatched'?'[Using tool: read_file | pending]\n':'';
  const call=i=>scenario==='thinking'?'[Thinking]\nReason '+i+'\n[/Thinking]\n':'[Using tool: shell | echo '+i+']\n[Tool shell done]\nresult '+i+'\n[/Tool]\n';
  let count=0;
  for(const size of [200,1000,5000]) {
   while(count<size)text+=call(count++);
   if(scenario==='unfinished')text+='[Using tool: shell | long]\n[Tool shell done]\n'+('output\n').repeat(10000);
   let start=performance.now();await renderLiveChatContent(node,text,false);const initialMS=performance.now()-start;
   if(scenario==='unfinished'){text+='warm output\n';await renderLiveChatContent(node,text,false);}
   processedSource=0;linked=0;start=performance.now();
   text+=scenario==='unfinished'?'more output\n':call(count++);
   await renderLiveChatContent(node,text,false);
   reports.push({scenario,size,initialMS,updateMS:performance.now()-start,processedSource,linked,dom:node.querySelectorAll('*').length,tools:node.querySelectorAll('.stream-tool').length});
   assert(processedSource<256,'completed history was processed again: '+scenario+' '+processedSource);
   assert(linked<12,'completed history was relinked: '+scenario+' '+linked);
   assert(node.querySelectorAll('.stream-tool').length<20,'unbounded mounted tools');
   if(scenario==='unfinished')text+='[/Tool]\n';
  }
 }
 return reports;
 `, mode))
			t.Log(string(report))
		})
	}
}

func TestBrowserFunctional_RunningCheckpointEquivalence(t *testing.T) {
	for _, mode := range []string{"compact", "full"} {
		t.Run(mode, func(t *testing.T) {
			runIncrementalChatBrowser(t, fmt.Sprintf(`
 document.documentElement.setAttribute('data-output-detail',%q);
 const messages=document.getElementById('messages');messages.setAttribute('data-chat-transcript','');

 const referencePair=document.createElement('div');referencePair.dataset.execStatus='completed';messages.appendChild(referencePair);
 const reference=document.createElement('div');referencePair.appendChild(reference);
 const canonical=node=>node._chatVirtualData.sourceModels.map(row=>({kind:row.kind,segments:row.segments.map(seg=>Object.fromEntries(Object.entries(seg).filter(([key])=>key!=='_version').sort(([a],[b])=>a.localeCompare(b))))}));
 let text='';
 const chunks=['Intro **Markdown**.\n\n','[Using tool: Read | pending]\n','[Using tool: shell | next]\n','[Tool shell done]\nopaque '+fence+' [Thinking]\n','[/To','ol]\n','[Thinking]\nReason\n[/Thinking]\n','[Thinking]\nMore\n[/Thinking]\n','[Using tool: shell | echo test]\n','[Tool shell done: okay]\n','[Tool read_file done]\nlate result\n[/Tool]\n','[Compaction started]\n','[Using tool: shell | during compaction]\n','[Compaction done | 1000]\n','Final [reference][id].\n\n[id]: https://example.com\n',fence+'text\n[Using tool: shell | literal]\n',fence+'\n'];
 for(const chunk of chunks) {
  text+=chunk;
  await renderLiveChatContent(stream,text,false);
  await renderStreamingContent(reference,text,false);
  const actual=JSON.stringify(canonical(stream)),expected=JSON.stringify(canonical(reference));
  assert(actual===expected,'checkpoint differs after '+JSON.stringify(chunk)+'\nactual '+actual+'\nexpected '+expected);
 }
 // Revisions are not always appends; a changed provisional result must not leak.
 text='[Using tool: shell | rewrite]\n[Tool shell done]\nold';
 await renderLiveChatContent(stream,text,false);
 text='[Using tool: shell | rewrite]\n[Tool shell done]\nnew\n[/Tool]\n';
 await renderLiveChatContent(stream,text,false);await renderStreamingContent(reference,text,false);
 assert(JSON.stringify(canonical(stream))===JSON.stringify(canonical(reference)),'source replacement reused stale tool state');
 await renderLiveChatContent(stream,text,false,true);
 assert(JSON.stringify(canonical(stream))===JSON.stringify(canonical(reference)),'completion changed output');
 return {};
 `, mode))
		})
	}
}

func TestBrowserPerformance_RunningHydrationAndMaterialization(t *testing.T) {
	for _, mode := range []string{"compact", "full"} {
		t.Run(mode, func(t *testing.T) {
			runIncrementalChatBrowser(t, fmt.Sprintf(`
 document.documentElement.setAttribute('data-output-detail',%q);
 const messages=document.getElementById('messages');messages.setAttribute('data-chat-transcript','');messages.style.width='640px';
 messages.setAttribute('data-transcript-hydrating','true');
 let text='';for(let i=0;i<1000;i++)text+='[Using tool: shell | echo '+i+']\n[Tool shell done]\nresult '+i+'\n[/Tool]\n';
 text+='[Thinking]\nHidden reasoning\n[/Thinking]\n\nCurrent tail';
 const initial=window.scheduleChatContentRender(stream,text,true);
 const latest=text+' UPDATED DURING HYDRATION';
 const incoming=window.renderLiveChatContent(stream,latest,true);
 await restoreChatTranscriptScroll({messages,defaultPinned:true,renderPromise:Promise.all([initial,incoming])});
 const deadline=performance.now()+10000;
 while(!stream.textContent.includes('UPDATED DURING HYDRATION') && performance.now()<deadline)await pause(20);
 assert(stream.textContent.includes('UPDATED DURING HYDRATION'),'incoming hydration update missing');
 assert(getComputedStyle(messages).visibility==='visible','running transcript stayed hidden');
 assert(stream.querySelectorAll('.stream-tool').length<20,'running hydration eagerly mounted history');
 assert(Math.abs(messages.scrollHeight-messages.scrollTop-messages.clientHeight)<3,'running initial tail not pinned');
 const snapshot=window.captureChatVirtualData(messages)[0];
 const reopened=stream.cloneNode(true);window.cloneVirtualChatRows(stream,reopened);stream.replaceWith(reopened);
 window.findCachedChatVirtualData=()=>snapshot;
 await renderStreamingContent(reopened,latest,false);
 messages.scrollTop=messages.scrollHeight;await renderVisibleChatRows(messages);
 assert(reopened.textContent.includes('UPDATED DURING HYDRATION'),'reopen lost latest source');
 assert(reopened.querySelectorAll('.stream-tool').length<20,'reopen eagerly mounted history');
 // Find materializes the chosen presentation, including an expanded Compact group.
 if(document.documentElement.getAttribute('data-output-detail')==='compact') {
  messages.scrollTop=0;await renderVisibleChatRows(messages);
  reopened.querySelector('.stream-activity-summary').click();await paint();
 }
 document.dispatchEvent(new KeyboardEvent('keydown',{key:'f',ctrlKey:true,bubbles:true}));
 await materializeVirtualChatRows(messages);
 assert(reopened.querySelectorAll('.stream-tool').length===1000,'Find omitted completed calls');
 assert(reopened.textContent.includes('Hidden reasoning'),'Find omitted deferred thinking');
 document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));await paint();
 document.getElementById('pair').dataset.execStatus='completed';
 await renderLiveChatContent(reopened,latest+'\nFinished.',false,true);
 messages.scrollTop=messages.scrollHeight;await renderVisibleChatRows(messages);
 assert(reopened.textContent.includes('Finished.'),'terminal reconciliation missing');
 assert(reopened.querySelectorAll('.stream-tool').length<20,'terminal reconciliation lost row bound');
 return {};
 `, mode))
		})
	}
}

func TestBrowserFunctional_RunningPartialControls(t *testing.T) {
	runIncrementalChatBrowser(t, `
 const messages=document.getElementById('messages');messages.setAttribute('data-chat-transcript','');messages.setAttribute('data-transcript-hydrating','true');
 const pair=document.createElement('div');pair.dataset.execStatus='completed';messages.appendChild(pair);
 const reference=document.createElement('div');pair.appendChild(reference);
 const shape=node=>JSON.stringify(node._chatVirtualData.sourceModels.map(row=>({kind:row.kind,segments:row.segments.map(seg=>Object.fromEntries(Object.entries(seg).filter(([key])=>key!=='_version').sort(([a],[b])=>a.localeCompare(b))))})));
 const source='Before.\n\n'+fence+'text\n[Using tool: shell | literal]\n'+fence+'\n'+
 '[Thinking]\nAnother thought\n[/Thinking]\n'+
 '[Using tool: shell | first]\n[Using tool: Shell | second]\n[Tool shell done]\nfirst result\n[/Tool]\n[Tool Shell error: second result]\n'+
 '[Using tool: shell | echo test]\n[Tool shell done]\n'+('opaque output\n').repeat(100)+'[/Tool]\nFinal paragraph.';
 for(const step of [1,7,31]) {
  const node=document.createElement('div');stream.replaceChildren(node);
  for(let end=step;end<source.length+step;end+=step) {
   const text=source.slice(0,end);await renderStreamingContent(node,text,false);await renderStreamingContent(reference,text,false);
   assert(shape(node)===shape(reference),'partial control mismatch at '+step+':'+end+' '+JSON.stringify(text.slice(-50))+'\nactual '+shape(node)+'\nexpected '+shape(reference));
  }
 }
 // Once an opaque large result is cached, a split closing marker must invalidate
 // only that suffix and still pair with the original invocation.
 const node=document.createElement('div');stream.replaceChildren(node);
 let text='[Using tool: shell | large]\n[Tool shell done]\n'+('opaque\n').repeat(20000);
 await renderStreamingContent(node,text,false);text+='warm\n';await renderStreamingContent(node,text,false);
 const snapshot=captureChatVirtualData(stream)[0], snapshotBefore=JSON.stringify(snapshot);
 for(const chunk of ['more\n','[/T','ool]\n','[Using tool: shell | after]\n']) {
  text+=chunk;await renderStreamingContent(node,text,false);await renderStreamingContent(reference,text,false);
  assert(shape(node)===shape(reference),'cached opaque result changed pairing at '+chunk);
  assert(JSON.stringify(snapshot)===snapshotBefore,'live result mutated an older navigation snapshot');
 }
 return {};
 `)
}

// A later closing backtick can make an apparent tool opener literal Markdown.
// Never seal that opener into the pending-result ledger before it is stable.
func TestBrowserFunctional_RunningCheckpointUnclosedCodeSpan(t *testing.T) {
	for _, mode := range []string{"compact", "full"} {
		t.Run(mode, func(t *testing.T) {
			runIncrementalChatBrowser(t, fmt.Sprintf(`
 document.documentElement.setAttribute('data-output-detail',%q);
 const messages=document.getElementById('messages');messages.setAttribute('data-chat-transcript','');
 const pair=document.createElement('div');pair.dataset.execStatus='completed';messages.appendChild(pair);
 const reference=document.createElement('div');pair.appendChild(reference);
 const tools=node=>node._chatVirtualData.sourceModels.flatMap(row=>row.segments).filter(seg=>seg.type==='using').map(seg=>({name:seg.secondary,output:seg.resultOutput}));
 const tick=String.fromCharCode(96);
 for(const delimiter of [tick,tick+tick]) {
  const node=document.createElement('div');stream.replaceChildren(node);
  const prefix='[Using tool: shell | earlier]\n[Tool shell done]\nearlier output\n[/Tool]\n';
  await renderLiveChatContent(node,prefix,false);
  const checkpoint=node._chatParseCheckpoint.offset;
  let text=prefix+delimiter+'example\n[Using tool: shell | fake]\n';
  await renderLiveChatContent(node,text,false);
  assert(node._chatParseCheckpoint.offset===checkpoint,'unfinished code span advanced checkpoint');
  text+=delimiter+'\n[Using tool: shell | real]\n[Tool shell done]\nreal output\n[/Tool]\n';
  await renderLiveChatContent(node,text,false);await renderStreamingContent(reference,text,false);
  assert(JSON.stringify(tools(node))===JSON.stringify(tools(reference)),'result attached to code example: '+JSON.stringify(tools(node)));
  assert(tools(node).length===2 && tools(node)[1].output==='real output\n','real tool lost its result');
  assert(node._chatParseCheckpoint.offset>checkpoint,'closed code span prevented checkpoint progress');
 }
 // Backticks in tool data, complete code spans, and escaped literals must not
 // keep ordinary completed history in the provisional suffix.
 for(const prose of ['Complete '+tick+'code'+tick+'.\n','Escaped '+String.fromCharCode(92)+tick+'.\n']) {
  const node=document.createElement('div');stream.replaceChildren(node);
  const text=prose+'[Using tool: shell | echo '+tick+']\n[Tool shell done]\nopaque '+tick+'\n[/Tool]\n';
  await renderLiveChatContent(node,text,false);
  assert(node._chatParseCheckpoint?.offset===text.length,'safe Markdown or opaque tool data blocked checkpoint');
 }
 return {};
 `, mode))
		})
	}
}

func TestBrowserPerformance_RunningFullRowUpdatesStayBounded(t *testing.T) {
	report := runIncrementalChatBrowser(t, `
 document.documentElement.setAttribute('data-output-detail','full');
 const messages=document.getElementById('messages');messages.setAttribute('data-chat-transcript','');messages.style.width='640px';
 const call=i=>'[Using tool: shell | echo '+i+']\n[Tool shell done]\nresult '+i+'\n[/Tool]\n';
 let text='[Using tool: read_file | pending]\n';
 let count=0, reads=0, geometry=0, comparisons=0, collections=0;
 const position=Node.prototype.compareDocumentPosition;
 Node.prototype.compareDocumentPosition=function(other){comparisons++;return position.call(this,other)};
 const query=Element.prototype.querySelectorAll;
 Element.prototype.querySelectorAll=function(selector){if(this===messages && selector==='[data-chat-virtual-owner]')collections++;return query.call(this,selector)};
 const rect=Element.prototype.getBoundingClientRect;
 Element.prototype.getBoundingClientRect=function(){if(this.hasAttribute('data-virtual-chat-row')||this.hasAttribute('data-chat-lazy-row'))geometry++;return rect.call(this)};
 const reports=[];
 for(const size of [200,1000,5000]) {
  while(count<size)text+=call(count++);
  await renderLiveChatContent(stream,text,false);
  messages.scrollTop=messages.scrollHeight;await renderVisibleChatRows(messages);await paint();
  const old=stream._chatVirtualRows[20], model=old.model;
  // Count model visits as well as geometry, including scheduled frames after
  // the render promise resolves. Neither should enumerate completed history.
  stream._chatVirtualRows.forEach(row=>{
   if(row.auditWatched)return;row.auditWatched=true;
   let value=row.model;
   Object.defineProperty(row,'model',{get(){reads++;return value},set(next){value=next},configurable:true});
  });
  reads=0;geometry=0;comparisons=0;collections=0;const started=performance.now();
  text+=call(count++);await renderLiveChatContent(stream,text,false);
  const updateMS=performance.now()-started;
  await paint();await paint();
  reports.push({size,reads,geometry,comparisons,collections,updateMS});
  assert(comparisons===0 && collections===0,'live update rebuilt the viewport index: '+JSON.stringify(reports));
  assert(reads<150,'live update visited completed row models: '+JSON.stringify(reports));
  assert(geometry<1800,'live update scanned offscreen geometry: '+JSON.stringify(reports));
  assert(stream._chatVirtualRows[20]===old && old.model===model,'completed row was replaced');
  assert(Math.abs(messages.scrollHeight-messages.scrollTop-messages.clientHeight)<3,'append lost bottom following');
 }
 // Render the earlier invocation before returning to the tail, so a late
 // result must invalidate retained DOM as well as updating its source model.
 messages.scrollTop=0;await renderVisibleChatRows(messages);await paint();
 const earlier=stream._chatVirtualRows[0];
 assert(earlier.ready && !earlier.node.textContent.includes('late file contents'),'invalid late-result fixture');
 messages.scrollTop=messages.scrollHeight;await renderVisibleChatRows(messages);await paint();
 text+='[Tool read_file done]\nlate file contents\n[/Tool]\n';
 await renderLiveChatContent(stream,text,false);
 assert(earlier.model.segments[0].resultOutput==='late file contents\n','late result missing from earlier row');
 assert(!earlier.ready,'offscreen row was not invalidated for its late result');
 messages.scrollTop=0;await renderVisibleChatRows(messages);await paint();
 assert(earlier.node.textContent.includes('late file contents'),'earlier row kept stale DOM');
 const anchor=earlier.node.getBoundingClientRect().top;
 text+=call(count++);await renderLiveChatContent(stream,text,false);await paint();
 assert(Math.abs(earlier.node.getBoundingClientRect().top-anchor)<3,'update moved reader away from history');
 assert(stream.querySelectorAll('.stream-tool').length<20,'live path lost mounted-row bound');
 await materializeVirtualChatRows(messages);
 assert(stream.querySelectorAll('.stream-tool').length===count+1,'materialization skipped completed history');
 // A sibling execution arriving between frames must still be collected.
 messages.scrollTop=messages.scrollHeight;await renderVisibleChatRows(messages);await paint();
 const sibling=document.createElement('div');sibling.setAttribute('data-execution-pair','true');sibling.dataset.execStatus='completed';
 sibling.innerHTML='<div class="chat-markdown">New sibling execution</div>';messages.prepend(sibling);
 await Promise.resolve(); // Deliver the observer callback, before its scheduled frame.
 text+=call(count++);await renderLiveChatContent(stream,text,false);await paint();
 assert(!sibling.querySelector('.chat-markdown'),'new offscreen execution was omitted from row collection');
 return reports;
 `)
	t.Log(string(report))
}

func TestBrowserFunctional_RunningProvisionalResultRollback(t *testing.T) {
	for _, mode := range []string{"compact", "full"} {
		t.Run(mode, func(t *testing.T) {
			runIncrementalChatBrowser(t, fmt.Sprintf(`
 document.documentElement.setAttribute('data-output-detail',%q);
 const messages=document.getElementById('messages');messages.setAttribute('data-chat-transcript','');
 const pair=document.createElement('div');pair.dataset.execStatus='completed';messages.appendChild(pair);
 const reference=document.createElement('div');pair.appendChild(reference);
 const tools=node=>node._chatVirtualData.sourceModels.flatMap(row=>row.segments).filter(seg=>seg.type==='using');
 const shape=node=>JSON.stringify(tools(node).map(seg=>({name:seg.secondary,completed:seg.completed,linked:seg.resultLinked,status:seg.resultStatus,output:seg.resultOutput})));
 const tick=String.fromCharCode(96);
 for(const history of [0,100]) {
  const node=document.createElement('div');stream.replaceChildren(node);
  let text='[Using tool: read_file | actual]\n';
  for(let i=0;i<history;i++)text+='[Using tool: shell | echo '+i+']\n[Tool shell done]\nresult '+i+'\n[/Tool]\n';
  await renderLiveChatContent(node,text,false);
  // Mount the earlier call before the provisional suffix changes it, so the
  // rollback must refresh existing DOM as well as its model and Compact label.
  messages.scrollTop=0;await renderVisibleChatRows(messages);
  const committed=node._chatParseCheckpoint.segments.find(seg=>seg.type==='using');
  const saved=JSON.stringify(committed);
  text+=tick+'example\n[Tool read_file error]\nnot a real result\n[/Tool]\n';
  await renderLiveChatContent(node,text,false);await renderStreamingContent(reference,text,false);
  assert(shape(node)===shape(reference),'provisional display differs from fresh parse');
  assert(JSON.stringify(committed)===saved,'provisional matching mutated a committed call');
  const snapshot=captureChatVirtualData(stream)[0], snapshotBefore=JSON.stringify(snapshot);
  text+=tick+'\n';
  await renderLiveChatContent(node,text,false);await renderStreamingContent(reference,text,false);
  assert(shape(node)===shape(reference),'code example left a result on the real call: '+shape(node));
  assert(!tools(node)[0].resultLinked,'fake result remained attached');
  if(document.documentElement.getAttribute('data-output-detail')==='compact')assert(node._chatVirtualData.models[0].activitySummary.failures===0,'Compact retained fake failure count');
  else {
   messages.scrollTop=0;await renderVisibleChatRows(messages);
   assert(!node._chatVirtualRows[0].node.textContent.includes('not a real result'),'retained row still displayed fake output');
  }
  // A genuine unfinished result must stay visible while growing, then commit
  // to the original call exactly once. Snapshots retain their old revision.
  for(const chunk of ['[Tool read_file done]\nreal',' output\n','[/Tool]\n']) {
   text+=chunk;await renderLiveChatContent(node,text,false);await renderStreamingContent(reference,text,false);
   assert(shape(node)===shape(reference),'genuine result pairing changed after '+chunk);
   assert(JSON.stringify(snapshot)===snapshotBefore,'provisional overlay mutated navigation snapshot');
  }
  assert(tools(node)[0].resultOutput==='real output\n','actual result lost');
  assert(node._chatParseCheckpoint.segments.find(seg=>seg.type==='using').resultOutput==='real output\n','closed result did not commit');
 }
 return {};
 `, mode))
		})
	}
}

func TestBrowserFunctional_RunningInterruptedLateResult(t *testing.T) {
	runIncrementalChatBrowser(t, `
 document.documentElement.setAttribute('data-output-detail','full');
 const messages=document.getElementById('messages');messages.setAttribute('data-chat-transcript','');
 let text='[Using tool: read_file | pending]\n';
 for(let i=0;i<30;i++)text+='[Using tool: shell | echo '+i+']\n[Tool shell done]\nokay\n[/Tool]\n';
 await renderLiveChatContent(stream,text,false);messages.scrollTop=0;await renderVisibleChatRows(messages);
 const first=stream._chatVirtualRows[0];assert(first.ready,'initial first row not mounted');
 const original=window.linkStreamingToolResults;let followup=null;
 const result='LATE RESULT '+('x'.repeat(70000));
 const update=text+'[Tool read_file done]\n'+result+'\n[/Tool]\n';
 window.linkStreamingToolResults=function(segments,options){
  const value=original(segments,options);
  if(!followup&&options?.linkState&&segments.some(s=>s.type==='tool_result'&&s.name==='read_file')) {
   followup=Promise.resolve().then(()=>renderLiveChatContent(stream,update+'\nFollowing prose.',false));
  }
  return value;
 };
 await renderLiveChatContent(stream,update,true);assert(followup,'followup not triggered');await followup;
 await renderVisibleChatRows(messages);
 assert(stream._chatVirtualRows[0].model.segments[0].resultOutput?.trim()===result,'model result missing');
 assert(stream._chatVirtualRows[0].node.textContent.includes('LATE RESULT'),'cancelled update left first row stale');
 assert(stream._chatDirtyTools.size===0,'installed tool changes retained');
 const current=stream._chatVirtualRows[0].node.querySelector('.stream-tool');
 await renderLiveChatContent(stream,update+'\nFollowing prose. More.',false);
 assert(stream._chatVirtualRows[0].node.querySelector('.stream-tool')===current,'settled tool row rebuilt on unrelated append');
 assert(stream._chatDirtyTools.size===0,'unrelated update created dirty tools');
 return {};
 `)
}

func TestBrowserPerformance_RunningCheckpointSourceStorage(t *testing.T) {
	runIncrementalChatBrowser(t, `
 const messages=document.getElementById('messages');messages.setAttribute('data-chat-transcript','');
 for(const mode of ['compact','full']){
  document.documentElement.setAttribute('data-output-detail',mode);
  const node=document.createElement('div');stream.replaceChildren(node);
  const prefix='[Using tool: shell | echo first]\n[Tool shell done]\nfirst\n[/Tool]\n';
  let text=prefix+'[Using tool: read_file | pending]\n[Tool read_file done]\n'+('large output\n').repeat(10000);
  await renderLiveChatContent(node,text,false);
  text+='more output 🧪\n';await renderLiveChatContent(node,text,false);
  const checkpoint=node._chatParseCheckpoint;
  assert(checkpoint.offset<text.length/10,'unfinished result was committed');
  assert(checkpoint.normalizedPrefix===null,'unchanged prefix retained a source substring');
  assert(!('raw' in checkpoint)&&!('normalized' in checkpoint),'checkpoint retained source buffers');
  assert(node._chatVirtualData.normalized===text,'unchanged source content differs');
  text+='[/Tool]\n[Using tool: shell | echo 再见]\n[Tool shell done]\nsecond result\n[/Tool]\n\n[STATUS: SUCCESS]';await renderLiveChatContent(node,text,false);
  const saved=node._chatParseCheckpoint.segments.filter(seg=>seg.type==='using');
  assert(saved[1].resultOutput.trim()===('large output\n').repeat(10000)+'more output 🧪','closing a split result changed its contents');
  assert(saved[2].secondary==='echo 再见'&&saved[2].resultOutput.trim()==='second result','new checkpoint lost tool pairing');
  assert(node._chatVirtualData.sourceModels.some(row=>row.segments.includes(saved[2])),'row and checkpoint disagree on the committed tool');
  assert(!node._chatVirtualData.normalized.endsWith('[STATUS: SUCCESS]'),'terminal status was not stripped');
  text+='\nFollowing prose.';await renderLiveChatContent(node,text,false);
  assert(node._chatVirtualData.normalized===text,'provisional status removal corrupted later text');
  const replacement='[Using tool: shell | replacement]\n[Tool shell done]\nreplaced\n[/Tool]\n';
  await renderLiveChatContent(node,replacement,false);
  const calls=node._chatVirtualData.sourceModels.flatMap(row=>row.segments).filter(seg=>seg.type==='using');
  assert(calls.length===1&&calls[0].secondary==='replacement'&&calls[0].resultOutput.trim()==='replaced','source replacement retained old checkpoint state');
 }
 return {};
 `)
}

func TestBrowserFunctional_RunningWindowToolIdentity(t *testing.T) {
	for _, mode := range []string{"compact", "full"} {
		t.Run(mode, func(t *testing.T) {
			report := runIncrementalChatBrowser(t, fmt.Sprintf(`
 document.documentElement.setAttribute('data-output-detail',%q);
 const messages=document.getElementById('messages');messages.setAttribute('data-chat-transcript','');
 async function showTools() {
 for (const toggle of stream.querySelectorAll('.stream-activity-summary')) if(toggle.getAttribute('aria-expanded')!=='true') toggle.click();
 await paint();await materializeVirtualChatRows(messages);
 }
 const call=name=>'[Using tool: shell | '+name+']\n[Tool shell done]\n'+('result line\n').repeat(100)+'[/Tool]\n';
 const recent=call('recent'), older='Earlier café 🌍\n'+call('older!');
 const encoder=new TextEncoder();
 const pending='[Using tool: read_file | pending]\n';
 stream.dataset.outputWindow=String(encoder.encode(pending+older).length)+':live-test';
 stream.dataset.outputContext=pending;
 stream.dataset.outputContextOffsets=JSON.stringify({0:0});
 stream._outputWindowSeed={text:pending+recent};
 await renderStreamingContent(stream,pending+recent,false);
 await showTools();
 const first=stream.querySelector('.stream-tool-output-toggle');
 assert(first,'output toggle missing'); first.click(); await paint();
 assert(first.getAttribute('aria-expanded')==='true','setup did not expand');
 await renderLiveChatContent(stream,pending+recent+call('newest'),false);
 await showTools();
 const before=Array.from(stream.querySelectorAll('.stream-tool')).map(x=>({id:x.dataset.toolRenderId,text:x.textContent.slice(0,60),expanded:x.querySelector('.stream-tool-output-toggle')?.getAttribute('aria-expanded')}));
 stream.dataset.outputWindow='0:live-test';
 stream.dataset.outputContext='';stream.dataset.outputContextOffsets='{}';
 await renderStreamingContent(stream,pending+older+recent+call('newest'),false);
 await showTools();
 const after=Array.from(stream.querySelectorAll('.stream-tool')).map(x=>({id:x.dataset.toolRenderId,text:x.textContent.slice(0,60),expanded:x.querySelector('.stream-tool-output-toggle')?.getAttribute('aria-expanded')}));
 assert(after.find(x=>x.text.includes('INrecent'))?.expanded==='true', 'expanded state moved to wrong tool: '+JSON.stringify({before,after}));
 assert(after.find(x=>x.text.includes('INnewest'))?.expanded==='false', 'new tool inherited expansion');
 const toolIDs=stream._chatVirtualData.sourceModels.flatMap(row=>row.segments.filter(seg=>seg.type==='using').map(seg=>seg.toolRenderID));
 assert(before.every(x=>toolIDs.includes(x.id)), 'paging renamed a tool: '+JSON.stringify({before,after,toolIDs}));
 return {before,after};
 `, mode))
			t.Log(string(report))
		})
	}
}

func TestBrowserFunctional_RunningWindowThinkingIdentity(t *testing.T) {
	for _, mode := range []string{"compact", "full"} {
		t.Run(mode, func(t *testing.T) {
			report := runIncrementalChatBrowser(t, fmt.Sprintf(`
 document.documentElement.setAttribute('data-output-detail',%q);
 const messages=document.getElementById('messages');messages.setAttribute('data-chat-transcript','');
 const old='[Thinking]\nolder thinking\n[/Thinking]\n\n'+'Older café 🌍 prose. '.repeat(20)+'\n\n';
 const recent='[Thinking]\nrecent thinking\n[/Thinking]\n\n'+'Recent prose. '.repeat(20)+'\n\n';
 const newest='[Thinking]\nnewest thinking\n[/Thinking]\n';
 stream.dataset.outputWindow=String(new TextEncoder().encode(old).length)+':live-test';
 stream.dataset.outputContext='';stream.dataset.outputContextOffsets='{}';stream._outputWindowSeed={text:recent};
 async function show(){await paint();for(const t of stream.querySelectorAll('.stream-activity-summary'))if(t.getAttribute('aria-expanded')!=='true')t.click();await materializeVirtualChatRows(messages);await paint();}
 await renderStreamingContent(stream,recent,false);await show();
 const thinking=stream.querySelector('details.stream-thinking');assert(thinking,'missing thinking');thinking.open=true;await paint();
 const originalID=thinking.dataset.activityId;
 await renderLiveChatContent(stream,recent+newest,false);await show();
 stream.dataset.outputWindow='0:live-test';
 await renderStreamingContent(stream,old+recent+newest,false);await show();
 const rows=Array.from(stream.querySelectorAll('details.stream-thinking')).map(d=>({source:d._thinkingSource,open:d.open,id:d.dataset.activityId}));
 assert(rows.find(d=>d.source.includes('recent thinking'))?.open,'recent thinking collapsed: '+JSON.stringify(rows));
 assert(!rows.find(d=>d.source.includes('older thinking'))?.open,'older thinking inherited state: '+JSON.stringify(rows));assert(rows.find(d=>d.source.includes('recent thinking'))?.id===originalID,'recent ID changed');
 assert(!rows.find(d=>d.source.includes('newest thinking'))?.open,'new thinking inherited state');
 const reopened=Array.from(stream.querySelectorAll('details.stream-thinking')).find(d=>d._thinkingSource.includes('recent thinking'));
 reopened.open=false;await paint();
 await renderLiveChatContent(stream,old+recent+newest+'\nFinal prose.',false);await show();
 assert(!Array.from(stream.querySelectorAll('details.stream-thinking')).find(d=>d._thinkingSource.includes('recent thinking'))?.open,'closed section reopened');
 return rows;
 `, mode))
			t.Log(string(report))
		})
	}
}

func TestBrowserFunctional_RunningWindowIndentedToolIdentity(t *testing.T) {
	for _, mode := range []string{"compact", "full"} {
		t.Run(mode, func(t *testing.T) {
			report := runIncrementalChatBrowser(t, fmt.Sprintf(`
 document.documentElement.setAttribute('data-output-detail',%q);
 const messages=document.getElementById('messages');messages.setAttribute('data-chat-transcript','');
 async function showTools() {
 await materializeVirtualChatRows(messages);
 for (const toggle of stream.querySelectorAll('.stream-activity-summary')) if(toggle.getAttribute('aria-expanded')!=='true') toggle.click();
 await paint();await materializeVirtualChatRows(messages);
 }
 const call=name=>'[Using tool: shell | '+name+']\n[Tool shell done]\n'+('result line\n').repeat(100)+'[/Tool]\n';
 const recent=call('recent')+'[Tool read_file done]\n'+('late pending result\n').repeat(100)+'[/Tool]\n', older=call('older café 🌍!');
 const encoder=new TextEncoder();
 const pending='  [Using tool: read_file | pending]\n';
 stream.dataset.outputWindow=String(encoder.encode(pending+older).length)+':live-test';
 stream.dataset.outputContext=pending;
 stream.dataset.outputContextOffsets=JSON.stringify({0:0});
 stream._outputWindowSeed={text:pending+recent};
 await renderStreamingContent(stream,pending+recent,false);
 await showTools();
 const first=stream.querySelector('.stream-tool-output-toggle');
 assert(first,'output toggle missing'); first.click(); await paint();
 assert(first.getAttribute('aria-expanded')==='true','setup did not expand');
 await renderLiveChatContent(stream,pending+recent+call('newest'),false);
 await showTools();
 const before=Array.from(stream.querySelectorAll('.stream-tool')).map(x=>({id:x.dataset.toolRenderId,text:x.textContent.slice(0,60),expanded:x.querySelector('.stream-tool-output-toggle')?.getAttribute('aria-expanded')}));
 stream.dataset.outputWindow='0:live-test';
 stream.dataset.outputContext='';stream.dataset.outputContextOffsets='{}';
 await renderStreamingContent(stream,pending+older+recent+call('newest'),false);
 await showTools();
 const after=Array.from(stream.querySelectorAll('.stream-tool')).map(x=>({id:x.dataset.toolRenderId,text:x.textContent.slice(0,60),expanded:x.querySelector('.stream-tool-output-toggle')?.getAttribute('aria-expanded')}));
 assert(after.find(x=>x.id===before[0].id)?.expanded==='true', 'expanded pending tool lost its state: '+JSON.stringify({before,after}));
 assert(after.find(x=>x.text.includes('INnewest'))?.expanded==='false', 'new tool inherited expansion');
 const toolIDs=stream._chatVirtualData.sourceModels.flatMap(row=>row.segments.filter(seg=>seg.type==='using').map(seg=>seg.toolRenderID));
 assert(before.every(x=>toolIDs.includes(x.id)), 'paging renamed a tool: '+JSON.stringify({before,after,toolIDs}));
 return {before,after};
 `, mode))
			t.Log(string(report))
		})
	}
}
