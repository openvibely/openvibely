package components

import (
	"encoding/json"
	"strings"
	"testing"
)

// Shared by the regression benchmark and the manual revision-comparison runner.
// Each call starts a fresh browser. CPU sampling is owned by the manual runner.
func measureStreamingWorkload(t *testing.T, scenario, displayMode string, sizes []int, algorithms []string, chunkBytes int, productionViewport ...bool) json.RawMessage {
	t.Helper()
	encode := func(value any) string {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	script := `
 const mixedRecord = '## Response section\n\n'+('Deterministic prose with **bold**, *emphasis* and inline '+String.fromCharCode(96)+'code'+String.fromCharCode(96)+'.\n\n').repeat(60)+fence+'js\nconst answer = 42;\n'+fence+'\n\n[Thinking]\nChecking the result.\n[/Thinking]\n[Using tool: bash | echo answer]\n[Tool bash done]\nanswer\n[/Tool]\n'+'Finished this section. '.repeat(8)+'\n\n';
 const textRecord = 'A plain assistant response explaining the result. '.repeat(60)+'\n\n';
 const toolRecord = '[Using tool: shell | echo answer]\n[Tool shell done]\n'+('tool output line\n'.repeat(60))+'[/Tool]\n';
 const productionViewport = PRODUCTION_VIEWPORT;
 if (productionViewport) {
  const viewport = document.getElementById('messages');
  viewport.setAttribute('data-chat-transcript', '');
  viewport.style.width = '640px';
  window._benchmarkFollowStream = true;
 }
 const chunkBytes = CHUNK_BYTES;
 const scenario = SCENARIO;
 const markdownRecords = {
  headings: Array.from({length:20},(_,i)=>'## Heading '+i+' '+('heading text '.repeat(12))).join('\n\n')+'\n\n',
  lists: '- First item with **bold** text\n- Second item\n  - Nested item\n\nEnd of list.\n\n',
  tables: '| Column A | Column B |\n|---|---|\n| First value | Second value |\n| Third value | Fourth value |\n\n',
  blockquotes: '> A quoted explanation.\n> '+('More quoted text. '.repeat(30))+'\n\nEnd of quote.\n\n',
  rules: '---\n\n'+('Section text. '.repeat(30))+'\n\n',
  'code-blocks': fence+'js\n'+('const answer = 42; // code example\n'.repeat(30))+fence+'\n\n'
 };
 markdownRecords['markdown-mixed'] = Object.values(markdownRecords).join('A short paragraph.\n\n');
 const record = scenario === 'text-only' ? textRecord : scenario === 'tools-only' ? toolRecord : scenario === 'mixed' ? mixedRecord : markdownRecords[scenario];
 assert(record, 'unknown streaming scenario');
 document.documentElement.setAttribute('data-output-detail', DISPLAY_MODE);
 const original = window.renderStreamingContent;
 const live = window.renderLiveChatContent;
 window.chatStreamStableBoundary = window.measureStreamTime(window.chatStreamStableBoundary);
 let chars = 0, yielded = 0;
 window.renderStreamingContent = function(container, text, yielding, options) {
  chars += text.length;
  if (yielding !== false && text.length >= 65536) yielded++;
  return original(container, text, yielding, options);
 };
 let report = {};
 for (const size of SIZES) {
  const fixture = record.repeat(Math.ceil(size/record.length)).slice(0,size);
  report[size] = {};
  for (const mode of ALGORITHMS) {
   stream.replaceChildren(); delete stream._incrementalChat;
   window.streamRenderMS = 0; window.streamWorkerReplies = 0; chars = 0; yielded = 0;
   const latencies = [], arrivals = [];
   let pendingPaints = 0;
   window.renderLiveChatContent = function(container, text, yielding, final) {
    const result = mode === 'baseline' ? window.renderStreamingContent(container,text,yielding) : live(container,text,yielding,final);
    return Promise.resolve(result).then(committed=>{
     if (committed !== false && !final) {
      pendingPaints++;
      paint().then(()=>{
       const visible = performance.now();
       arrivals.forEach(delta=>{if (!delta.visible && delta.end <= text.length) {delta.visible = true; latencies.push(visible-delta.received);}});
       pendingPaints--;
      });
     }
     return committed;
    });
   };
   // Same production coalescer in both cases; the baseline uses 250 ms and
   // full-content rendering, whereas the incremental path uses 50 ms.
   const input = makeMeasuredStream(stream, mode === 'baseline' ? 250 : 50);
   window.streamPhase = size+' bytes / '+mode+' / receiving';
   window.streamDiagnostic = () => ({phase:window.streamPhase, ready:document.readyState, visibility:document.visibilityState, coalescer:input.state(), arrivals:arrivals.length, visible:latencies.length, pendingPaints, workerReplies:window.streamWorkerReplies});
   const start = performance.now();
   // Schedule every delta in advance, independently of renderer completion.
   await Promise.all(Array.from({length:size/chunkBytes}, (_,i)=>new Promise(resolve=>{
    setTimeout(()=>{
     const end = (i+1)*chunkBytes;
     arrivals.push({end,received:performance.now(),visible:false});
     input.append(fixture.slice(end-chunkBytes,end));
     resolve();
    }, i*50);
   })));
   window.streamPhase = size+' bytes / '+mode+' / draining renders';
   while (!input.idle() || pendingPaints) await pause(10);
   assert(latencies.length === size/chunkBytes, 'missing delta visibility samples');
   window.streamPhase = size+' bytes / '+mode+' / final reconciliation';
   await input.finish();
   assert(input.state().received === size && input.state().rendered === size, 'incomplete streaming source');
   if (productionViewport) assert(stream._chatVirtualData, 'production virtualization was bypassed');
   const models = stream._chatVirtualData?.sourceModels || stream._chatVirtualData?.models || [];
   const hasTools = productionViewport ? models.some(row=>row.segments.some(segment=>segment.type==='using')) : !!stream.querySelector('.stream-tool');
   assert((scenario === 'tools-only' || scenario === 'mixed') ? hasTools : !hasTools, 'wrong tool content for workload');
   latencies.sort((a,b)=>a-b);
   report[size][mode] = {renderMS:window.streamRenderMS,characters:chars,p95MS:latencies[Math.ceil(latencies.length*.95)-1],yieldedRenders:yielded,workerReplies:window.streamWorkerReplies,chunkBytes, chunkIntervalMS:50, arrivalSpanMS:arrivals.at(-1).received-start};
   // Preserve the original large-batch regression checks. Smaller streaming
   // chunks can stay below worker/yield thresholds even with a long history.
   if (scenario === 'mixed' && chunkBytes === 8192 && size >= 100*1024) {
    assert(yielded > 0, 'production yielding was bypassed');
    assert(window.streamWorkerReplies > 0, 'production code-range workers were bypassed');
   }
  }
 }
 return report;`
	script = strings.NewReplacer("PRODUCTION_VIEWPORT", encode(len(productionViewport) > 0 && productionViewport[0]), "CHUNK_BYTES", encode(chunkBytes), "SCENARIO", encode(scenario), "DISPLAY_MODE", encode(displayMode), "SIZES", encode(sizes), "ALGORITHMS", encode(algorithms)).Replace(script)
	return runIncrementalChatBrowser(t, script)
}
