// Native pointer regression: keep browser pointer capture enabled.
import {spawn} from 'node:child_process';
import {createServer} from 'node:http';
import {readFile, mkdtemp, rm} from 'node:fs/promises';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import assert from 'node:assert/strict';

const source = await readFile(new URL('../../assets/prompt-navigation.js', import.meta.url), 'utf8');
const history = await readFile(new URL('../../assets/prompt-history.js', import.meta.url), 'utf8');
const css = await readFile(new URL('../../assets/prompt-navigation.css', import.meta.url), 'utf8');
const loadingCSS = await readFile(new URL('./picker_loading.css', import.meta.url), 'utf8');
const composerCSS = await readFile(new URL('./conversation_model_picker.css', import.meta.url), 'utf8');
const navigation = await readFile(new URL('../../assets/thread-navigation.js', import.meta.url), 'utf8');
const scrollHelpers = process.argv[3] ? await readFile(process.argv[3], 'utf8') : '';
const renderer = await readFile(new URL('../../assets/conversation-renderer.js', import.meta.url), 'utf8');
const htmx = await readFile(new URL('../../static/dist/vendor/htmx.min.js', import.meta.url), 'utf8');
const virtual = await readFile(new URL('../../assets/chat-virtual-list.js', import.meta.url), 'utf8');
// Keep each surface's requests separate: the previous document can still
// have a request in transit when the next surface starts.
const surfaceRequests = new Map();
let requests = [];
let previewFailure = true, windowFailure = true, pagingFailure = true, releasePage = null;
let holdReplacement = false, releaseReplacement = null, releaseOldPage = null;
let indexFailure = 0, indexDelay = 0;
let holdLatest = false, releaseLatest = null, latestAborted = false;
const item = i => ({id:String(i), label:'Prompt '+i, show_prompt:true});
const pair = i => `<div id="chat-execution-${i}" class="pair" data-execution-pair="true" data-exec-id="${i}"><div class="chat-bubble-user-msg"><div class="chat-bubble-inner"><div class="whitespace-pre-wrap">Prompt ${i}</div></div></div></div>`;
const server = createServer((req, res) => {
    const url = new URL(req.url, 'http://localhost');
    if (url.pathname === '/latest') {
        const id=url.searchParams.get('surface');
        res.setHeader('Content-Type','text/html');
        const respond = () => res.end(`<div id="${id}" class="messages" data-transcript-hydrating="true" data-chat-transcript data-prompt-project-id="${id}" data-earlier-url-base="/latest?surface=${id}">${[120,121,122,123,124].map(pair).join('')}</div>`);
        if (holdLatest) {
            res.on('close', () => { if (!res.writableEnded) latestAborted = true; });
            releaseLatest = respond;
        } else respond();
        return;
    }
    if (url.pathname === '/api') {
        const mode = url.searchParams.get('mode'), anchor = Number(url.searchParams.get('anchor') || 125);
        surfaceRequests.get(url.searchParams.get('surface')).push({mode,anchor});
        res.setHeader('Content-Type','application/json');
        if (mode === 'index' && indexFailure) {res.statusCode=indexFailure;res.end('{}');return;}
        if ((mode === 'preview' && anchor === 19 && previewFailure) || (mode === 'window' && anchor === 40 && windowFailure)) {
            if (mode === 'preview') previewFailure=false; else windowFailure=false;
            res.statusCode=503;res.end('{}');return;
        }
        if (mode === 'newer' && anchor === 29 && pagingFailure) {pagingFailure=false;res.statusCode=503;res.end('{}');return;}
        if (mode === 'window' && anchor === 18) {res.statusCode=404;res.end('{}');return;}
        if (mode === 'window' && anchor === 17) {res.end(JSON.stringify({items:[]}));return;}
        if (mode === 'preview') {res.end(JSON.stringify({prompt:'Prompt '+anchor,response:'Response '+anchor})); return;}
        let start, end;
        if (mode === 'index') {end=anchor;start=Math.max(0,end-100);}
        else if (mode === 'older') {start=Math.max(0,anchor-5);end=anchor;}
        else if (mode === 'newer') {start=anchor+1;end=Math.min(125,anchor+6);}
        else {start=Math.max(0,anchor-4);end=Math.min(125,anchor+5);}
        const items=Array.from({length:end-start},(_,i)=>mode==='index'?{id:String(start+i)}:item(start+i));
        const respond = () => res.end(JSON.stringify({items,has_earlier:start>0,has_newer:end<125,html:mode==='index'?undefined:items.map(x=>pair(x.id)).join('')}));
        if (holdReplacement && mode === 'window' && anchor === 80) {releaseReplacement=respond;return;}
        if (holdReplacement && mode === 'older' && anchor === 96) {releaseOldPage=respond;return;}
        if (mode === 'newer' && anchor === 24) {releasePage=respond;return;}
        if(mode==='index' && indexDelay) {setTimeout(respond,indexDelay);return;}
        if((mode==='window' && anchor===30) || (mode==='newer' && (anchor===29 || anchor===54))) setTimeout(respond,200); else respond();
        return;
    }
    res.setHeader('Content-Type', 'text/html; charset=utf-8');
    const id=url.searchParams.get('surface') || 'chat-messages';
    res.end(`<style>${css}${loadingCSS}${composerCSS}.ov-prompt-navigation{line-height:1.5;--ov-text:#eef0ff;--ov-text-muted:#979db5}[data-transcript-hydrating="true"]{visibility:hidden}body{margin:0}.host{position:relative;width:800px;height:500px}.messages{height:500px;overflow:auto;padding-left:80px}.pair{height:300px}</style><main id="main-content"><div id="${id.includes("--") ? "task-thread-view--example" : "task-thread-view"}" data-task-thread-view data-task-id="example"><div class="host"><div id="${id}" class="messages" data-chat-transcript data-prompt-project-id="${id}" data-earlier-url-base="/latest?surface=${id}">${[120,121,122,123,124].map(pair).join('')}</div></div><button data-chat-latest-message data-messages-id="${id}" data-tracker-key="scrollTracker_${id}">Latest message</button><form><button type="submit">Send</button></form></div></main><script>window.openVibelyThreadCache={pages:new Map(),prompts:new Map(),sweep(){},threadKey(){return "example"}}</script><script>${htmx}</script><script>${navigation}</script><script>window.lastToast='';window.showToast=message=>window.lastToast=message;
// This fixture isolates history rendering; the transport has separate socket tests.
window.openVibelyLive={promptNavigation:async(scope,mode,anchor,signal)=>{
if(scope.task_id!=='example')throw Error('Prompt history lost task owner');
const url=new URL('/api',location.origin);url.searchParams.set('surface',scope.project_id);url.searchParams.set('mode',mode);if(anchor)url.searchParams.set('anchor',anchor);
const response=await fetch(url,{signal});if(!response.ok)throw Error('Prompt request failed');return response.json();}};
window.failedPromptRequests=[];const originalFetch=window.fetch;window.fetch=async(...args)=>{const response=await originalFetch(...args);if(!response.ok)window.failedPromptRequests.push(String(args[0]));return response;};</script><script>${renderer}</script><script>${virtual}</script>${scrollHelpers}<script>${history}</script><script>${source}</script><script>document.getElementById("${id}").scrollTop=100000;
window.railFrames=[];function sampleRail(){const count=document.querySelectorAll('.ov-prompt-marker').length;window.railFrames.push(count);if(count!==125)requestAnimationFrame(sampleRail);}requestAnimationFrame(sampleRail);</script>`);
});
await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
const profile = await mkdtemp(join(tmpdir(), 'prompt-pointer-'));
const chrome = spawn(process.argv[2], ['--headless=new', '--no-sandbox', '--no-first-run', '--disable-gpu', '--force-prefers-reduced-motion', '--remote-debugging-pipe', `--user-data-dir=${profile}`, '--window-size=1100,900'], {stdio:['ignore', 'ignore', 'ignore', 'pipe', 'pipe']});
let nextID = 0, buffer = '';
const pending = new Map();
chrome.stdio[4].on('data', chunk => {
    buffer += chunk.toString();
    let end;
    while ((end = buffer.indexOf('\0')) !== -1) {
        const message = JSON.parse(buffer.slice(0, end)); buffer = buffer.slice(end + 1);
        const request = pending.get(message.id);
        if (request) { pending.delete(message.id); message.error ? request.reject(Error(JSON.stringify(message.error))) : request.resolve(message.result); }
    }
});
function send(method, params = {}, sessionId) {
    return new Promise((resolve, reject) => {
        const id = ++nextID; pending.set(id, {resolve, reject});
        chrome.stdio[3].write(JSON.stringify({id, method, params, sessionId}) + '\0');
    });
}
try {
    const {targetId} = await send('Target.createTarget', {url:'about:blank'});
    const {sessionId} = await send('Target.attachToTarget', {targetId, flatten:true});
    const evaluate = async expression => {
        const result = await send('Runtime.evaluate', {expression, awaitPromise:true, returnByValue:true}, sessionId);
        if (result.exceptionDetails) throw Error(JSON.stringify(result.exceptionDetails));
        return result.result.value;
    };
    const waitFor = async expression => {
        for (let i=0;i<150;i++) {if(await evaluate(expression))return;await new Promise(r=>setTimeout(r,20));}
        throw Error('Timed out: '+expression+' '+JSON.stringify(await evaluate(`({toast:window.lastToast,rows:[...document.querySelectorAll('[data-prompt-history] [data-execution-pair]')].map(r=>r.dataset.execId),scroll:document.querySelector('[data-prompt-history]')?.scrollTop})`))+' requests '+JSON.stringify(requests));
    };
    for (const surface of ['chat-messages','task-thread-messages','task-thread-messages--example']) {
        requests=[];surfaceRequests.set(surface,requests);previewFailure=true;windowFailure=true;pagingFailure=true;
        for (const status of [500, 501, 503]) {
            indexFailure=status;
            await send('Page.navigate',{url:`http://127.0.0.1:${server.address().port}/tasks/example?surface=${surface}`},sessionId);
            await waitFor(`window.failedPromptRequests?.some(url=>url.includes('mode=index'))`);
            assert.equal(await evaluate(`window.lastToast`),'','failed index stays silent: '+status);
            assert.equal(await evaluate(`document.querySelectorAll('[data-execution-pair]').length`),5,'failed index preserves conversation');
        }
        indexFailure=0;indexDelay=100;requests.length=0;
        await send('Page.navigate',{url:`http://127.0.0.1:${server.address().port}/tasks/example?surface=${surface}`},sessionId);
        await waitFor(`document.querySelectorAll('.ov-prompt-marker').length===125`);
        await waitFor(`(()=>{const r=document.querySelector('.ov-prompt-rail');return r.scrollHeight>r.clientHeight && r.scrollHeight-r.clientHeight-r.scrollTop<=1})()`);
        assert.equal(await evaluate(`document.querySelector('.ov-prompt-rail').hasAttribute('data-fade-bottom')`),false,'newest tick is exposed on opening');
        assert.equal(await evaluate(`document.querySelectorAll('[data-execution-pair]').length`),5);
        assert.equal(await evaluate(`document.querySelector('[data-prompt-navigation]').querySelectorAll('button').length`),125,'only marker buttons');
        assert.equal(requests.filter(x=>x.mode==='index').length,2);
        assert.deepEqual(await evaluate(`[...document.querySelectorAll('.ov-prompt-marker')].map(m=>m.dataset.promptId)`),
            Array.from({length:125},(_,i)=>i+':0'),'jump targets stay chronological across the page boundary');
        assert.equal(await evaluate('window.railFrames.every(count=>count===0||count===125)'),true,'first load never renders a partial rail');
        // Late composer controls consume transcript space without changing the
        // full pane. The rail's outer geometry must remain unchanged.
        const railBounds = await evaluate(`(()=>{const r=document.querySelector('.ov-prompt-rail').getBoundingClientRect();return {top:r.top,height:r.height}})()`);
        const firstResizeFrame = await evaluate(`new Promise(resolve=>requestAnimationFrame(()=>{
            const m=document.getElementById('${surface}'),host=m.parentElement;
            const controls=document.createElement('div');controls.id='late-diff-controls';controls.style.height='100px';host.after(controls);
            host.style.height='400px';m.style.height='400px';
            // Sample before the resize observer's deferred positioning callback.
            requestAnimationFrame(()=>{const r=document.querySelector('.ov-prompt-rail').getBoundingClientRect();resolve({top:r.top,height:r.height});m.scrollTop=m.scrollHeight;});
        }))`);
        assert.deepEqual(firstResizeFrame,railBounds,'composer growth must not move the rail for even one frame');
        await new Promise(r=>setTimeout(r,100));
        const grownComposerRailBounds = await evaluate(`(()=>{const r=document.querySelector('.ov-prompt-rail').getBoundingClientRect();return {top:r.top,height:r.height}})()`);
        assert.deepEqual(grownComposerRailBounds,railBounds,'composer growth must not resize or move the rail');
        await evaluate(`(()=>{const m=document.getElementById('${surface}');document.getElementById('late-diff-controls').remove();m.parentElement.style.height='500px';m.style.height='500px';m.scrollTop=m.scrollHeight;})()`);
        await new Promise(r=>setTimeout(r,100));
        // A late viewport resize must not hide the latest accented ticks.
        await evaluate(`(()=>{const m=document.getElementById('${surface}');m.style.height='400px';m.scrollTop=m.scrollHeight;})()`);
        await new Promise(r=>setTimeout(r,100));
        assert.ok(await evaluate(`(()=>{const r=document.querySelector('.ov-prompt-rail');return r.scrollHeight-r.clientHeight-r.scrollTop<=1})()`),'resized rail keeps newest ticks visible');
        await evaluate(`(()=>{const m=document.getElementById('${surface}');m.style.height='500px';m.scrollTop=m.scrollHeight;})()`);
        await new Promise(r=>setTimeout(r,100));
        // Composer controls load after the rail; transcript bottom restoration
        // happens separately, after the viewport has already become smaller.
        await evaluate(`document.getElementById('${surface}').style.height='400px'`);
        await new Promise(r=>setTimeout(r,100));
        await evaluate(`(()=>{const m=document.getElementById('${surface}');m.scrollTop=m.scrollHeight;})()`);
        await new Promise(r=>setTimeout(r,100));
        assert.ok(await evaluate(`(()=>{const r=document.querySelector('.ov-prompt-rail');return r.scrollHeight-r.clientHeight-r.scrollTop<=1})()`),'rail follows delayed bottom restoration after composer growth');
        await evaluate(`(()=>{const m=document.getElementById('${surface}');m.style.height='500px';m.scrollTop=m.scrollHeight;})()`);
        await new Promise(r=>setTimeout(r,100));
        // Rebuild the mounted view as same-project sidebar navigation does.
        // Cached metadata must be available on the first paint without a fetch.
        await evaluate(`window.savedThread=document.querySelector('#${surface}').outerHTML`);
        for(let revisit=0;revisit<3;revisit++) {
            await evaluate(`document.querySelector('#${surface}').remove();window.initPromptNavigation();
                document.querySelector('.host').insertAdjacentHTML('afterbegin',window.savedThread);
                document.querySelector('#${surface}').scrollTop=100000;
                window.initPromptNavigation();
                window.cachedRailVisible=!document.querySelector('[data-prompt-navigation]').hidden;`);
            await waitFor(`document.querySelectorAll('.ov-prompt-marker').length===125`);
            assert.equal(requests.filter(x=>x.mode==='index').length,2,'return uses the complete cached index');
            assert.equal(await evaluate('window.cachedRailVisible'),true,'cached rail is visible before the first paint');
        }
        const accentFrames = await evaluate(`new Promise(async resolve=>{
            const m=document.getElementById('${surface}');
            const expected=()=>Array.from(m.querySelectorAll('[data-execution-pair]')).filter(node=>{
                const r=node.getBoundingClientRect(),b=m.getBoundingClientRect();
                return r.bottom>b.top+16&&r.top<b.bottom&&r.height>0;
            }).map(node=>node.dataset.execId+':0');
            const frames=[];
            // Reopen a cached pane after its observer has reported it hidden.
            m.parentElement.style.display="none";
            await new Promise(r=>setTimeout(r,60));
            m.parentElement.style.display="";
            let remaining=8;
            function sample(){
                frames.push({expected:expected(),actual:Array.from(document.querySelectorAll('.ov-prompt-marker[aria-current="true"]')).map(n=>n.dataset.promptId)});
                if(--remaining)requestAnimationFrame(sample);else resolve(frames);
            }
            requestAnimationFrame(sample);
        })`);
        assert.ok(accentFrames.every(f=>JSON.stringify(f.actual)===JSON.stringify(f.expected)),
            'reopened transcript must keep its visible accents: '+JSON.stringify(accentFrames));
        for (const missing of [18,17]) {
            await evaluate(`window.lastToast='';document.querySelectorAll('.ov-prompt-marker')[${missing}].click()`);
            await new Promise(r=>setTimeout(r,200));
            assert.ok(requests.some(x=>x.mode==='window'&&x.anchor===missing));
            assert.equal(await evaluate(`window.lastToast`),'','missing prompt stays silent');
            assert.equal(await evaluate(`!!document.querySelector('[data-prompt-history]')`),false,'missing prompt keeps live view');
        }
        await new Promise(r=>setTimeout(r,100));
        const motion = surface === 'chat-messages' ? 'no-preference' : 'reduce';
        await send('Emulation.setEmulatedMedia', {features:[{name:'prefers-reduced-motion',value:motion}]}, sessionId);
        const sweep = indices => evaluate(`(() => {
            const markers = document.querySelectorAll('.ov-prompt-marker');
            return ${JSON.stringify(indices)}.map(i => {
                markers[i].dispatchEvent(new PointerEvent('pointerover', {bubbles:true,pointerType:'mouse',clientX:10,clientY:50}));
                const box = document.querySelector('.ov-prompt-preview');
                const loading = box.querySelector('.ov-prompt-preview-loading');
                if (loading.offsetHeight) {
                    const bars = [...loading.children].map(bar => Math.round(100*bar.getBoundingClientRect().width/loading.getBoundingClientRect().width));
                    const style = getComputedStyle(loading.firstElementChild);
                    return [box.hidden, bars, style.height, style.animationName, style.backgroundImage.includes('gradient'), loading.offsetHeight];
                }
                return [box.hidden, box.querySelector('.ov-prompt-preview-title').innerText, box.querySelector('.ov-prompt-preview-excerpt').innerText];
            });
        })()`);
        const skeleton = [false, [50,100,80,60], '12px', motion==='reduce' ? 'none' : 'ov-model-shimmer', true, 84];
        assert.deepEqual(await sweep([12,13,14]), Array(3).fill(skeleton));
        await send('Emulation.setEmulatedMedia', {features:[]}, sessionId);
        await waitFor(`document.querySelector('.ov-prompt-preview-excerpt').textContent==='Response 14'`);
        const visibleExcerpt = () => evaluate(`document.querySelector('.ov-prompt-preview').innerText`);
        assert.match(await visibleExcerpt(), /Response 14/, 'loaded text replaces shimmer');
        const previewRequests = () => requests.filter(x=>x.mode==='preview' && x.anchor>=12 && x.anchor<=16).map(x=>x.anchor);
        assert.deepEqual(previewRequests(), [14], 'only the settled marker fetches a preview');
        assert.deepEqual((await sweep([15,14]))[1], [false, 'Prompt 14', 'Response 14'], 'cached preview appears immediately');
        await sweep([16]);
        await evaluate(`document.querySelector('.ov-prompt-rail').dispatchEvent(new PointerEvent('pointerleave'))`);
        await new Promise(r=>setTimeout(r,200));
        assert.deepEqual(previewRequests(), [14], 'switching to cache or leaving cancels pending requests');
        await sweep([16]);
        await evaluate(`document.querySelector('.ov-prompt-rail').dispatchEvent(new PointerEvent('pointerleave'));
            document.querySelector('.ov-prompt-preview').dispatchEvent(new PointerEvent('pointerenter'))`);
        await waitFor(`document.querySelector('.ov-prompt-preview-excerpt').textContent==='Response 16'`);
        assert.deepEqual(previewRequests(), [14,16], 'moving into the preview resumes the fetch');
        await evaluate(`document.querySelectorAll('.ov-prompt-marker')[19].dispatchEvent(new PointerEvent('pointerover',{bubbles:true}))`);
        await waitFor(`document.querySelector('.ov-prompt-preview-excerpt').textContent.includes('unavailable')`);
        assert.match(await visibleExcerpt(), /unavailable/, 'failed request replaces shimmer with retry text');
        await evaluate(`document.querySelector('[data-prompt-navigation]').dispatchEvent(new PointerEvent('pointerleave'));document.querySelectorAll('.ov-prompt-marker')[19].dispatchEvent(new PointerEvent('pointerover',{bubbles:true}))`);
        await waitFor(`document.querySelector('.ov-prompt-preview-excerpt').textContent==='Response 19'`);
        assert.match(await visibleExcerpt(), /Response 19/, 'retry displays the response');
        await evaluate(`document.querySelectorAll('.ov-prompt-marker')[20].focus()`);
        await waitFor(`document.querySelector('.ov-prompt-preview-excerpt').textContent==='Response 20'`);
        await evaluate(`document.querySelectorAll('.ov-prompt-marker')[21].focus();document.querySelectorAll('.ov-prompt-marker')[20].focus()`);
        assert.equal(requests.filter(x=>x.mode==='preview'&&x.anchor===20).length,1,'preview cache');
        await evaluate(`document.querySelectorAll('.ov-prompt-marker')[30].click();document.querySelectorAll('.ov-prompt-marker')[122].click()`);
        await new Promise(r=>setTimeout(r,250));
        assert.equal(await evaluate(`!!document.querySelector('[data-prompt-history]')`),false,'loaded prompt cancels outstanding jump');
        // Returning via the newest tick must reveal the server's cold transcript.
        await evaluate(`document.querySelectorAll('.ov-prompt-marker')[70].click()`);
        await waitFor(`document.querySelector('[data-prompt-history]')?.firstElementChild.dataset.execId==='66'`);
        await evaluate(`document.querySelectorAll('.ov-prompt-marker')[124].click()`);
        await waitFor(`!document.querySelector('[data-prompt-history]')`);
        // Replacing the live transcript reuses the complete cached prompt index.
        await waitFor(`document.querySelectorAll('.ov-prompt-marker').length===125`);
        await waitFor(`getComputedStyle(document.getElementById('${surface}')).visibility==='visible'`);
        assert.ok(await evaluate(`document.getElementById('${surface}').textContent.includes('Prompt 124')`),'newest prompt remains visible');
        // The existing Latest control must fetch the live tail, not scroll the old window.
        await evaluate(`document.querySelectorAll('.ov-prompt-marker')[70].click()`);
        await waitFor(`document.querySelector('[data-prompt-history]')?.firstElementChild.dataset.execId==='66'`);
        await evaluate(`window.installChatLatestMessageButtons()`);
        await waitFor(`!document.querySelector('[data-chat-latest-message]').hidden`);
        await evaluate(`document.querySelector('[data-chat-latest-message]').click()`);
        await waitFor(`!document.querySelector('[data-prompt-history]')`);
        // Replacing the live transcript reuses the complete cached prompt index.
        await waitFor(`document.querySelectorAll('.ov-prompt-marker').length===125`);
        assert.equal(await evaluate(`document.getElementById('${surface}').firstElementChild.dataset.execId`),'120','Latest fetches newest messages directly');
        assert.ok(await evaluate(`window.chatAutoScroll.isNearBottom(document.getElementById('${surface}'))`),'Latest reaches bottom');
        await evaluate(`document.querySelectorAll('.ov-prompt-marker')[40].click()`);
        await waitFor(`window.failedPromptRequests.some(url=>url.includes('mode=window')&&url.includes('anchor=40'))`);
        assert.equal(await evaluate(`window.lastToast`),'','failed jump stays silent');
        assert.equal(await evaluate(`document.getElementById('${surface}').style.display`),'','failed jump preserves live view');
        await evaluate(`window.closedStreams=0;openVibelyThreadCache.execution=()=>({close(){window.closedStreams++}});openVibelyThreadController.attach('124','project','',document.querySelector('[data-exec-id="124"]'),0);document.querySelectorAll('.ov-prompt-marker')[20].click()`);
        await waitFor(`document.querySelector('[data-prompt-history]')?.querySelectorAll('[data-execution-pair]').length===9`);
        await waitFor(`document.querySelector('[data-prompt-history]')?.parentElement.querySelectorAll('.ov-prompt-marker').length===125`);
        assert.equal(await evaluate(`document.querySelector('[data-prompt-history]').firstElementChild.dataset.execId`),'16');
        assert.equal(requests.filter(x=>x.mode==='window'&&x.anchor===20).length,1,'direct bounded jump');
        assert.equal(await evaluate(`document.querySelectorAll('[data-chat-transcript]').length`),1,'only one transcript');
        assert.equal(await evaluate(`document.querySelectorAll('[data-execution-pair]').length`),9,'old rows released');
        assert.equal(await evaluate(`document.getElementById('${surface}').hasAttribute('data-prompt-history')`),true,'same transcript receives history');
        assert.equal(await evaluate(`window.closedStreams`),1,'old stream lease released');
        // Scrolling extends both edges without replacing the existing window.
        await evaluate(`(()=>{const v=document.querySelector('[data-prompt-history]');v.scrollTop=v.scrollHeight-v.clientHeight;v.dispatchEvent(new Event('scroll'))})()`);
        for (let i=0;i<150&&!releasePage;i++) await new Promise(r=>setTimeout(r,20));
        assert.ok(releasePage, 'newer request is held in flight');
        // Move to the opposite edge while the newer page is still loading.
        await evaluate(`(()=>{const v=document.querySelector('[data-prompt-history]');v.scrollTop=0;v.dispatchEvent(new Event('scroll'))})()`);
        assert.equal(requests.filter(x=>x.mode==='older').length,0,'paging stays sequential');
        releasePage();releasePage=null;
        await waitFor(`document.querySelector('[data-prompt-history]')?.firstElementChild.dataset.execId==='11'`);
        assert.equal(await evaluate(`document.querySelector('[data-prompt-history]').scrollTop`),1500,'prepend preserves reading position');
        assert.equal(await evaluate(`(()=>{const rows=[...document.querySelector('[data-prompt-history]').querySelectorAll('[data-execution-pair]')];return new Set(rows.map(r=>r.dataset.execId)).size===rows.length})()`),true);
        assert.equal(requests.filter(x=>x.mode==='newer'&&x.anchor===24).length,1);
        // A failed page keeps the current rows and can retry on the next scroll.
        await evaluate(`window.lastToast='';(()=>{const v=document.querySelector('[data-prompt-history]');v.scrollTop=v.scrollHeight-v.clientHeight;v.dispatchEvent(new Event('scroll'))})()`);
        await waitFor(`window.failedPromptRequests.some(url=>url.includes('mode=newer')&&url.includes('anchor=29'))`);
        assert.equal(await evaluate(`window.lastToast`),'','failed page stays silent');
        await new Promise(r=>setTimeout(r,250));
        assert.equal(requests.filter(x=>x.mode==='newer'&&x.anchor===29).length,1,'failed pages do not automatically retry');
        assert.equal(await evaluate(`document.querySelector('[data-prompt-history]').lastElementChild.dataset.execId`),'29');
        await evaluate(`document.querySelector('[data-prompt-history]').dispatchEvent(new WheelEvent('wheel',{deltaY:100}))`);
        await waitFor(`document.querySelector('[data-prompt-history]')?.lastElementChild.dataset.execId==='34'`);
        // Paging keeps a bounded set of rows without discarding the prompt index.
        for (let i=0;i<8 && await evaluate(`document.querySelector('[data-prompt-history]').firstElementChild.dataset.execId!=='0'`);i++) {
            await evaluate(`(()=>{const viewport=document.querySelector('[data-prompt-history]');viewport.scrollTop=0;viewport.dispatchEvent(new Event('scroll'))})()`);
            await new Promise(r=>setTimeout(r,100));
        }
        // Rows are inserted before asynchronous rendering and trimming finish.
        // The committed range is published only after the page is bounded.
        await waitFor(`JSON.parse(document.querySelector('[data-prompt-history]')?.dataset.promptWindow || 'null')?.first==='0'`);
        assert.ok(await evaluate(`document.querySelectorAll('[data-execution-pair]').length<=30`),'history rows stay bounded');
        assert.equal(await evaluate(`document.querySelectorAll('.ov-prompt-marker').length`),125,'pruning retains prompt index');
        // Polling cannot replace the reading window or trigger body cleanup handlers.
        assert.equal(await evaluate(`(()=>{const target=document.querySelector('[data-task-thread-view]');const detail={target,shouldSwap:true,requestConfig:{elt:target,path:'/thread?poll=1'}};target.dispatchEvent(new CustomEvent('htmx:beforeSwap',{bubbles:true,cancelable:true,detail}));return detail.shouldSwap})()`),false);
        // A delayed adjacent page cannot contaminate a newly selected window.
        await evaluate(`document.querySelector('[data-prompt-history]').parentElement.querySelectorAll('.ov-prompt-marker')[50].click()`);
        await waitFor(`document.querySelector('[data-prompt-history]')?.firstElementChild.dataset.execId==='46'`);
        await evaluate(`(()=>{const v=document.querySelector('[data-prompt-history]');v.scrollTop=v.scrollHeight-v.clientHeight;v.dispatchEvent(new Event('scroll'))})()`);
        // Later clicks cancel an older request before it can replace the chosen window.
        await evaluate(`(()=>{const nav=document.querySelector('[data-prompt-history]').parentElement;nav.querySelectorAll('.ov-prompt-marker')[30].click();nav.querySelectorAll('.ov-prompt-marker')[118].click()})()`);
        await waitFor(`document.querySelector('[data-prompt-history]')?.firstElementChild.dataset.execId==='114'`);
        await new Promise(r=>setTimeout(r,250));
        assert.equal(await evaluate(`document.querySelector('[data-prompt-history]').firstElementChild.dataset.execId`),'114');
        assert.equal(await evaluate(`(()=>{const ids=[...document.querySelectorAll('[id]')].map(x=>x.id);return ids.length===new Set(ids).size})()`),true,'overlapping windows have unique IDs');
        for (let i=0;i<10 && await evaluate(`!!document.querySelector('[data-prompt-history]')`);i++) {
            await evaluate(`(()=>{const v=document.querySelector('[data-prompt-history]');if(v){v.scrollTop=v.scrollHeight;v.dispatchEvent(new Event('scroll'))}})()`);
            await new Promise(r=>setTimeout(r,100));
        }

        await waitFor(`!document.querySelector('[data-prompt-history]')`);
        // Replacing the live transcript reuses the complete cached prompt index.
        await waitFor(`document.querySelectorAll('.ov-prompt-marker').length===125`);
        assert.equal(await evaluate(`document.getElementById('${surface}').style.display`),'');
        assert.equal(await evaluate(`document.getElementById('${surface}').children.length`),5,'latest window fetched fresh');
        await evaluate(`document.querySelectorAll('.ov-prompt-marker')[40].click()`);
        await waitFor(`document.querySelector('[data-prompt-history]')?.firstElementChild.dataset.execId==='36'`);
        await evaluate(`window.showCachedThreadNavigation({target:document.getElementById('main-content'),requestConfig:{verb:'get',path:'/tasks/other'},xhr:{setRequestHeader(){}},elt:document.body})`);
        assert.equal(await evaluate(`openVibelyThreadCache.pages.size`),0,'historical window is not cached as live');
        await evaluate(`document.querySelectorAll('.ov-prompt-marker')[41].click()`);
        await waitFor(`document.querySelector('[data-prompt-history]')?.scrollTop===1500`);
        await evaluate(`(()=>{const form=document.querySelector('form');form.dispatchEvent(new CustomEvent('htmx:confirm',{bubbles:true,cancelable:true,detail:{elt:form,issueRequest:()=>{window.sendResumed=true}}}))})()`);
        await waitFor(`!document.querySelector('[data-prompt-history]')`);
        // Replacing the live transcript reuses the complete cached prompt index.
        await waitFor(`document.querySelectorAll('.ov-prompt-marker').length===125`);
        await waitFor(`window.sendResumed===true`);
        // A new rail selection cancels an in-flight return to live messages,
        // whether the selected prompt is already mounted or needs a new window.
        for (const selected of [120,60]) {
            holdLatest=true;releaseLatest=null;latestAborted=false;
            await evaluate(`document.querySelectorAll('.ov-prompt-marker')[118].click()`);
            await waitFor(`document.querySelector('[data-prompt-history]')?.firstElementChild.dataset.execId==='114'`);
            for (let i=0;i<100 && !releaseLatest;i++) {
                await evaluate(`(()=>{const v=document.querySelector('[data-prompt-history]');v.scrollTop=v.scrollHeight;v.dispatchEvent(new Event('scroll'));})()`);
                await new Promise(r=>setTimeout(r,20));
            }
            assert.ok(releaseLatest,'latest request held');
            await evaluate(`window.lastToast='';document.querySelectorAll('.ov-prompt-marker')[${selected}].click()`);
            await waitFor(`document.querySelector('[data-prompt-history]')?.firstElementChild.dataset.execId==='${selected===120?114:56}'`);
            for (let i=0;i<100 && !latestAborted;i++) await new Promise(r=>setTimeout(r,20));
            assert.ok(latestAborted,'new selection aborts the latest request');
            releaseLatest();holdLatest=false;
            await new Promise(r=>setTimeout(r,100));
            assert.equal(await evaluate(`document.querySelector('[data-prompt-history]')?.firstElementChild.dataset.execId`),selected===120?'114':'56','late response cannot overwrite selection');
            assert.equal(await evaluate(`window.lastToast`),'','cancellation stays silent');
        }

        // Sending during an existing latest request must wait for that request,
        // and repeated presses while waiting must not send the same form twice.
        holdLatest=true;releaseLatest=null;
        await evaluate(`document.querySelectorAll('.ov-prompt-marker')[118].click()`);
        await waitFor(`document.querySelector('[data-prompt-history]')?.firstElementChild.dataset.execId==='114'`);
        for (let i=0;i<100 && !releaseLatest;i++) {
            await evaluate(`(()=>{const v=document.querySelector('[data-prompt-history]');v.scrollTop=v.scrollHeight;v.dispatchEvent(new Event('scroll'));})()`);
            await new Promise(r=>setTimeout(r,20));
        }
        assert.ok(releaseLatest,'latest request is already in progress before Send');
        await evaluate(`(()=>{window.waitingSends=0;const form=document.querySelector('form');for(let i=0;i<2;i++)form.dispatchEvent(new CustomEvent('htmx:confirm',{bubbles:true,cancelable:true,detail:{elt:form,issueRequest:()=>{window.waitingSends++}}}));})()`);
        await new Promise(r=>setTimeout(r,50));
        assert.equal(await evaluate(`window.waitingSends`),0,'Send waits for latest messages');
        releaseLatest();holdLatest=false;
        await waitFor(`!document.querySelector('[data-prompt-history]')`);
        // Replacing the live transcript reuses the complete cached prompt index.
        await waitFor(`document.querySelectorAll('.ov-prompt-marker').length===125`);
        await waitFor(`window.waitingSends===1`);
        await new Promise(r=>setTimeout(r,50));
        assert.equal(await evaluate(`window.waitingSends`),1,'pending send issued exactly once');

        // A loaded marker remains usable while a history window is rendering.
        // Cancelling its original jump must not cancel the window's paging setup.
        await evaluate(`(()=>{const controller=openVibelyThreadController;const prepare=controller.prepareTranscript;controller.prepareTranscript=function(v){controller.prepareTranscript=prepare;return Promise.resolve(prepare.call(controller,v)).then(()=>new Promise(resolve=>{window.releasePromptRender=resolve}));};document.querySelectorAll('.ov-prompt-marker')[60].click();})()`);
        await waitFor(`typeof window.releasePromptRender==='function'`);
        await evaluate(`document.querySelectorAll('.ov-prompt-marker')[61].click()`);
        const selectedScroll = await evaluate(`document.querySelector('[data-prompt-history]').scrollTop`);
        await evaluate(`window.releasePromptRender();delete window.releasePromptRender`);
        await waitFor(`typeof document.querySelector('[data-prompt-history]').onscroll==='function'`);
        assert.equal(await evaluate(`document.querySelector('[data-prompt-history]').scrollTop`),selectedScroll,'finish rendering without overriding the new selection');
        await evaluate(`(()=>{const v=document.querySelector('[data-prompt-history]');v.scrollTop=v.scrollHeight;v.dispatchEvent(new Event('scroll'));})()`);
        await waitFor(`document.querySelector('[data-prompt-history]')?.lastElementChild.dataset.execId==='69'`);
        // A replaced window must never reattach its own paging cursors later.
        await evaluate(`(()=>{const controller=openVibelyThreadController;const prepare=controller.prepareTranscript;controller.prepareTranscript=function(v){controller.prepareTranscript=prepare;return Promise.resolve(prepare.call(controller,v)).then(()=>new Promise(resolve=>{window.releasePromptRender=resolve}));};document.querySelectorAll('.ov-prompt-marker')[80].click();})()`);
        await waitFor(`typeof window.releasePromptRender==='function'`);
        await evaluate(`document.querySelectorAll('.ov-prompt-marker')[100].click()`);
        await waitFor(`document.querySelector('[data-prompt-history]')?.dataset.promptWindow?.includes('104')`);
        await evaluate(`window.releasePromptRender();delete window.releasePromptRender`);
        await new Promise(r=>setTimeout(r,50));
        assert.equal(await evaluate(`JSON.parse(document.querySelector('[data-prompt-history]').dataset.promptWindow).last`),'104','obsolete render cannot restore old paging cursors');

        // The old window starts paging after a replacement request has begun.
        holdReplacement=true;releaseReplacement=null;releaseOldPage=null;
        await evaluate(`(()=>{const style=document.createElement('style');style.textContent='.pair{height:20px}';document.head.append(style);document.querySelectorAll('.ov-prompt-marker')[80].click()})()`);
        for (let i=0;i<150&&!releaseReplacement;i++) await new Promise(r=>setTimeout(r,20));
        assert.ok(releaseReplacement,'replacement request is held in flight');
        await evaluate(`(()=>{const v=document.querySelector('[data-prompt-history]');v.scrollTop=0;v.dispatchEvent(new Event('scroll'))})()`);
        for (let i=0;i<150&&!releaseOldPage;i++) await new Promise(r=>setTimeout(r,20));
        assert.ok(releaseOldPage,'old window starts paging during replacement fetch');
        releaseReplacement();holdReplacement=false;
        await waitFor(`(()=>{const v=document.querySelector('[data-prompt-history]');return v && v.scrollHeight>v.clientHeight && v.querySelectorAll('[data-execution-pair]').length>9})()`);
        releaseOldPage();
    }
    console.log('Prompt index, previews, bidirectional paging, cancellation and live reconnection passed');
} finally {
    // Let Chrome shut down its cache-writing children before removing the profile.
    const exited = new Promise(resolve => chrome.once('exit', resolve));
    await send('Browser.close');
    await exited;
    server.close();
    await rm(profile, {recursive:true, force:true});
}
