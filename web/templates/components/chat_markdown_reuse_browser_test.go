package components

import "testing"

func TestBrowserFunctional_StreamingMarkdownBlockReuse(t *testing.T) {
	for _, mode := range []string{"full", "compact"} {
		t.Run(mode, func(t *testing.T) {
			runIncrementalChatBrowser(t, `
 const messages=document.getElementById('messages');messages.setAttribute('data-chat-transcript','');messages.style.width='640px';
 document.documentElement.setAttribute('data-output-detail','`+mode+`');
 const render=async text=>{await renderLiveChatContent(stream,text,true,false);await paint();};
 const blocks=[['h2','## Heading'],['ul','- first\n- second'],['ol','1. first\n2. second'],['table','| A | B |\n|---|---|\n| 1 | 2 |'],['blockquote','> A quote'],['hr','---'],['pre',fence+'js\nconst value = 42;\n'+fence]];
 for(const [selector,source] of blocks){
  await render(source+'\n\nTail');
  const block=stream.querySelector(selector);assert(block,'missing '+selector);
  await render(source+'\n\nTail grows.');
  assert(stream.querySelector(selector)===block,'replaced unchanged '+selector);
 }
 const codeSource=fence+'js\n'+('const veryLongName = 42; '.repeat(50))+'\n'+fence;
 await render(codeSource+'\n\nTail');
 const pre=stream.querySelector('pre'),button=pre.querySelector('.code-copy-btn');
 let copied=null;window.copyCodeText=async text=>{copied=text;};
 pre.scrollLeft=40;const left=pre.scrollLeft;assert(left>0,'code fixture did not overflow horizontally');button.focus();button.click();await pause(0);
 assert(copied===pre.querySelector('code').textContent,'copy did not use current code');
 await render(codeSource+'\n\nTail grows.');
 assert(stream.querySelector('pre')===pre,'copy feedback prevented reuse');
 assert(pre.querySelector('.code-copy-btn')===button&&document.activeElement===button,'copy button identity/focus lost');
 assert(button.textContent.includes('Copied'),'copy feedback lost');assert(pre.scrollLeft===left,'code scroll lost');
 // New content must still change the last block, including Markdown structure.
 await render('Heading\n');await render('Heading\n---\n');assert(stream.querySelector('h2')?.textContent==='Heading','setext heading stayed paragraph');
 await render('- first\n');await render('- first\n- second\n');assert(stream.querySelectorAll('li').length===2,'growing list stale');
 await render('| A |\n|---|\n| 1 |');await render('| A |\n|---|\n| 1 |\n| 2 |');assert(stream.querySelectorAll('tbody tr').length===2,'growing table stale');
 await render(fence+'js\nconst a');await render(fence+'js\nconst answer = 42;\n'+fence);assert(stream.querySelector('pre code').textContent.includes('answer = 42'),'growing code stale');
 stream.querySelector('.code-copy-btn').click();await pause(0);assert(copied===stream.querySelector('pre code').textContent,'copy uses old code');
 await render('## [reference][target]\n\nTail');await render('## [reference][target]\n\nTail\n\n[target]: https://example.com');assert(stream.querySelector('h2 a')?.getAttribute('href')==='https://example.com','late heading reference stale');
 return {passed:true};
 `)
		})
	}
}
