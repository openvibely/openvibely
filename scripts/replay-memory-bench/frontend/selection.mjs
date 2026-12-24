// Node 22+. Pass the baseline and candidate chat-virtual-list.js paths, then repeats.
import {spawn} from 'node:child_process';
import {mkdtemp,readFile,rm} from 'node:fs/promises';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {once} from 'node:events';
import {setTimeout as wait} from 'node:timers/promises';

const [before,after,repeats='5']=process.argv.slice(2);
const sources={before:await readFile(before,'utf8'),after:await readFile(after,'utf8')};
const dir=await mkdtemp(join(tmpdir(),'ov-select-'));
const chrome=spawn(process.env.CHROME || '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
    ['--headless=new','--no-first-run','--disable-gpu','--remote-debugging-pipe','--user-data-dir='+dir,'about:blank'],
    {stdio:['ignore','ignore','ignore','pipe','pipe']});
let id=0,buffer='',sessionId;
const pending=new Map();
chrome.stdio[4].setEncoding('utf8').on('data',chunk=>{
    const messages=(buffer+chunk).split('\0');buffer=messages.pop();
    for(const str of messages){const msg=JSON.parse(str);pending.get(msg.id)?.(msg);pending.delete(msg.id);}
});
function send(method,params={}) {
    return new Promise((resolve,reject)=>{
        const timer=setTimeout(()=>reject(Error('timeout '+method)),30000);
        pending.set(++id,msg=>{clearTimeout(timer);msg.error?reject(Error(msg.error.message)):resolve(msg.result)});
        chrome.stdio[3].write(JSON.stringify({id,method,params,sessionId})+'\0');
    });
}
async function evaluate(expression){
    const r=await send('Runtime.evaluate',{expression,awaitPromise:true,returnByValue:true});
    if(r.exceptionDetails)throw Error(r.exceptionDetails.exception?.description||r.exceptionDetails.text);
    return r.result.value;
}
// Same 500px transcript, models and formatted rows as the selection fixture.
async function fixture(n){
    const box=document.createElement('div'),owner=document.createElement('div');
    document.body.append(box);box.append(owner);box.style='height:500px;width:600px;overflow:auto';box.dataset.chatTranscript='';
    await installChatVirtualRows(owner,{models:Array.from({length:n},()=>({kind:'text',segments:[{type:'text',content:'sample message'}]}))},
        (node,m,i)=>{node.innerHTML='<p>Sample <strong>reply</strong> number '+i+'</p>'});
    return {box,owner};
}
async function trial(n,action){
    const {box,owner}=await fixture(n),rows=owner._chatVirtualRows;
    const counts=()=>[owner.querySelectorAll('p').length,rows.filter(r=>r.node).length];
    const initial=counts(),s=getSelection(),change=()=>document.dispatchEvent(new Event('selectionchange'));
    const text=(action==='char'?owner:rows[n-1].node).querySelector('p').firstChild;
    const end=action==='short'?n-31:0;
    const offset=action==='char'?0:1;
    const start=performance.now();s.setBaseAndExtent(text,offset,text,offset+1);change();void box.scrollHeight;
    const handlerMS=performance.now()-start;
    await renderVisibleChatRows(box);
    if(action!=='char'){
        // Extend a real DOM selection after scrolling to the destination window.
        const dest=rows[end];(dest.node?.isConnected?dest.node:dest.placeholder).scrollIntoView({block:'center'});
        await renderVisibleChatRows(box);
        s.extend(dest.node.querySelector('p').firstChild,4);change();await renderVisibleChatRows(box);
    }
    void box.scrollHeight;
    const selectMS=performance.now()-start,selected=counts(),data=new DataTransfer();
    const copyStart=performance.now();
    const event=new ClipboardEvent('copy',{clipboardData:data,cancelable:true,bubbles:true});box.dispatchEvent(event);
    const value=event.defaultPrevented?data.getData('text/plain'):s.toString();void box.scrollHeight;
    const copyMS=performance.now()-copyStart,copied=counts();
    const clearStart=performance.now();s.removeAllRanges();change();await renderVisibleChatRows(box);void box.scrollHeight;
    const clearMS=performance.now()-clearStart,cleared=counts();
    resetChatVirtualTranscript(box);box.remove();
    return {initial,handlerMS,selectMS,selected,copyMS,copied,clearMS,cleared,value};
}
// Real mouse drag past the scrollport edges. Do not script scrolling during it.
async function drag(up){
    await evaluate(`(async()=>{const {box,owner}=await fixture(1000);window.box=box;window.owner=owner;
        box.scrollTop=${up?'box.scrollHeight':'0'};await renderVisibleChatRows(box);})()`);
    const y=up?420:90;
    const mouse=(type,y,buttons)=>send('Input.dispatchMouseEvent',{type,x:60,y,button:'left',buttons,clickCount:1});
    await mouse('mouseMoved',y,0);await mouse('mousePressed',y,1);
    await mouse('mouseMoved',y+(up?-45:45),1);await wait(100);
    await evaluate('window.originTop=box.scrollTop;window.anchor=getSelection().anchorNode');
    for(let i=0;i<35;i++){await mouse('mouseMoved',up?1:570,1);await wait(30);}
    await mouse('mouseReleased',up?1:570,0);await wait(80);
    const result=await evaluate(`({dy:box.scrollTop-originTop,anchor:anchor===getSelection().anchorNode,selected:!getSelection().isCollapsed,mounted:owner.querySelectorAll('p').length})`);
    await evaluate('getSelection().removeAllRanges();resetChatVirtualTranscript(box);box.remove()');
    if(!result.anchor||!result.selected||(up?-result.dy:result.dy)<100||result.mounted>80)throw Error('autoscroll '+JSON.stringify(result));
    return result;
}
try {
    const results=[],reference=new Map();
    for(let run=0;run<Number(repeats);run++)for(const version of run%2?['after','before']:['before','after']){
        const {targetId}=await send('Target.createTarget',{url:'about:blank'});
        ({sessionId}=await send('Target.attachToTarget',{targetId,flatten:true}));
        await evaluate(sources[version]+'\n'+fixture.toString()+'\n'+trial.toString());
        for(const n of [100,1000,5000])for(const action of ['char','short','long']){
            const {value,...metrics}=await evaluate(`trial(${n},'${action}')`);
            const key=action+n;
            if(!reference.has(key))reference.set(key,value);
            if(!value||reference.get(key)!==value)throw Error('copy mismatch '+key+' '+value.length+' '+reference.get(key).length);
            results.push({run,version,n,action,...metrics,characters:value.length});
        }
        if(run===0&&version==='after')console.error('down',await drag(false),'up',await drag(true));
        sessionId=undefined;await send('Target.closeTarget',{targetId});
    }
    console.log(JSON.stringify(results,null,2));
} finally {
    chrome.kill();if(chrome.exitCode===null&&chrome.signalCode===null)await once(chrome,'exit');
    await rm(dir,{recursive:true,force:true,maxRetries:3});
}
