package components

import "testing"

func TestBrowserFunctional_StreamingParagraphReuse(t *testing.T) {
	runIncrementalChatBrowser(t, `
 const messages=document.getElementById('messages');
 messages.setAttribute('data-chat-transcript','');messages.style.width='640px';
 document.documentElement.setAttribute('data-output-detail','full');
 const render=async text=>{await renderLiveChatContent(stream,text,true,false);await paint();};
 await render('First **unchanged** paragraph.\n\nSecond');
 const first=stream.querySelector('p'), selected=first.firstChild;
 const range=document.createRange();range.setStart(selected,0);range.setEnd(selected,5);
 const selection=getSelection();selection.removeAllRanges();selection.addRange(range);
 await render('First **unchanged** paragraph.\n\nSecond paragraph grows.');
 assert(first===stream.querySelector('p'),'unchanged paragraph was replaced');
 assert(selection.toString()==='First','selection in unchanged paragraph was lost');
 assert(stream.textContent.includes('Second paragraph grows.'),'changed tail missing');
 selection.removeAllRanges();
 await render('First **unchanged** paragraph.\n\nSecond paragraph grows.\n\n'+fence+'js\nconst x = 1;\n'+fence);
 assert(first===stream.querySelector('p'),'adding code replaced paragraph');
 assert(stream.querySelector('pre code').textContent.includes('const x = 1;'),'code block missing');
 await render('First **changed** paragraph.\n\nSecond paragraph grows.');
 assert(stream.querySelector('p')!==first,'changed paragraph was incorrectly retained');
 assert(stream.querySelector('strong').textContent==='changed','formatting stale');
 // A definition arriving later must be able to change an earlier paragraph.
 await render('A [reference][target].\n\nTail.');
 await render('A [reference][target].\n\nTail.\n\n[target]: https://example.com');
 assert(stream.querySelector('a')?.getAttribute('href')==='https://example.com','reference definition did not update earlier paragraph');
 return {passed:true};
 `)
}
