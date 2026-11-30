(()=>{
 if(customElements.get('ov-math'))return;
 let load,ready=false;
 const pending=new Set(),queued=new WeakMap(),selector='[data-math-tex]:not([data-math-ready])';
 // Initial legacy markup has no disconnect callback. Weak references let a
 // failed load retain retry state without keeping removed transcripts alive.
 function enqueue(node){
  let ref=queued.get(node);
  if(!ref){ref=new WeakRef(node);queued.set(node,ref)}
  pending.add(ref);
 }
 function library(){
  if(load)return load;
  for(const ref of pending){const node=ref.deref();if(!node?.isConnected)pending.delete(ref)}
  load=Promise.all([
   new Promise((resolve,reject)=>{const css=document.createElement('link');css.rel='stylesheet';css.href='/static/vendor/katex.min.css';css.onload=resolve;css.onerror=reject;document.head.append(css)}),
   window.katex?Promise.resolve():new Promise((resolve,reject)=>{const script=document.createElement('script');script.src='/static/vendor/katex.min.js';script.onload=resolve;script.onerror=reject;document.head.append(script)})
  ]).then(()=>{
   ready=true;
   for(const ref of pending){const node=ref.deref();if(node?.isConnected)typeset(node)}
   pending.clear();
  }).catch(()=>{load=null});
  return load;
 }
 const key=node=>JSON.stringify([node.dataset.mathDisplay,node.dataset.mathTex]);
 function typeset(node){
  if(!ready||node.dataset.mathReady||node.closest('[data-thread-refresh-preview]'))return;
  try{window.katex.render(node.dataset.mathTex,node,{displayMode:node.dataset.mathDisplay==='block',throwOnError:false,trust:false,maxExpand:1000,maxSize:20});node.dataset.mathReady='true'}
  catch{node.textContent=node.dataset.mathTex;node.dataset.mathReady='failed'}
 }
 // Virtualization keeps existing row DOM where possible. Save equations from
 // the discarded DOM separately, so lazy rows can adopt them without retaining
 // the old response (including potentially large tool outputs).
 window.retainChatMathForVirtualRows=function(owner,source,reused=[]){
  // Repeated refreshes (and append-only streaming) leave pending equations
  // valid. A replacement source must not retain the previous reuse pool.
  const unchanged=typeof source==='string'&&typeof owner._chatMathSource==='string'&&source.startsWith(owner._chatMathSource);
  const saved=unchanged&&owner._chatMathNodes?owner._chatMathNodes:new Map();
  owner.querySelectorAll('[data-math-ready="true"]').forEach(node=>{
   if(reused.some(row=>row.contains(node)))return;
   const id=key(node);if(!saved.has(id))saved.set(id,[]);saved.get(id).push(node);
   node.remove();
  });
  if(saved.size){owner._chatMathNodes=saved;owner._chatMathSource=source}
  else{delete owner._chatMathNodes;delete owner._chatMathSource}
 };
 // Called after sanitization, immediately before committing a streamed fragment.
 // Prefer this row's own equations, then adopt equations from discarded DOM.
 window.prepareChatMath=function(fragment,previous){
  const saved=new Map();
  previous.querySelectorAll('[data-math-ready="true"]').forEach(node=>{const id=key(node);if(!saved.has(id))saved.set(id,[]);saved.get(id).push(node)});
  const owners=[];
  for(let owner=previous;owner;owner=owner.parentElement)if(owner._chatMathNodes)owners.push(owner);
  fragment.querySelectorAll('[data-math-tex]').forEach(node=>{
   const id=key(node);let old=saved.get(id)?.shift();
   if(!old)for(const owner of owners){
    const pool=owner._chatMathNodes;if(!pool)continue;
    old=pool.get(id)?.shift();
    if(!pool.get(id)?.length)pool.delete(id);
    if(!pool.size){delete owner._chatMathNodes;delete owner._chatMathSource}
    if(old)break;
   }
   if(old)node.replaceWith(old);else typeset(node);
  });
 };
 function discover(node){
  if(node.dataset.mathReady||node.closest('[data-thread-refresh-preview]'))return;
  if(ready)typeset(node);
  else{enqueue(node);library()}
 }
 // Native connection callbacks avoid running discovery on unrelated DOM changes.
 // Defer parser-created elements until their fallback text has been parsed.
 const parsing=new Set();
 function connected(node){
  if(!node.isConnected||!node.hasAttribute('data-math-tex'))return;
  if(document.readyState==='loading')parsing.add(node);else discover(node);
 }
 customElements.define('ov-math',class extends HTMLElement{
  connectedCallback(){connected(this)}
  connectedMoveCallback(){connected(this)}
  disconnectedCallback(){pending.delete(queued.get(this));parsing.delete(this)}
 });
 document.addEventListener('DOMContentLoaded',()=>{
  for(const node of parsing)if(node.isConnected)discover(node);
  parsing.clear();
 },{once:true});
 // Keep initial legacy span/div markup working as well as native math elements.
 document.querySelectorAll(selector).forEach(discover);
})();
