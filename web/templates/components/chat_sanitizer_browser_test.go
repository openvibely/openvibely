package components

import "testing"

func TestBrowserFunctional_AsyncChatSanitizer(t *testing.T) {
	runIncrementalChatBrowser(t, `
 const unsafe = '<script>bad()<\/script><svg onload="bad()"></svg><math></math><iframe></iframe>' +
   '<a href="java&#x09;script:bad()" style="color:red" onclick="bad()">link</a><img src="data:text/html,unsafe" onerror="bad()">';
 const html = marked.parse('**abc**\n\n'.repeat(1000)) + unsafe;
 const expected = sanitizeChatHTMLFragment(html);
 for (const fallback of [false, true]) {
   if (fallback) Object.defineProperty(window, 'scheduler', {value: undefined, configurable: true});
   const result = await sanitizeChatHTMLFragmentAsync(html);
   assert(result.isEqualNode(expected), 'async sanitizer diverged from synchronous DOM');
   assert(!result.querySelector('script,svg,math,iframe,[onclick],[onerror],[style],[src],[href]'), 'unsafe element or attribute survived');
   let checks = 0;
   const cancelled = await sanitizeChatHTMLFragmentAsync(html, () => ++checks === 4);
   assert(cancelled === null && checks === 4, 'cancelled sanitizer returned partial content');
 }
 return {};
 `)
}

func TestBrowserFunctional_LargeMarkdownListChunks(t *testing.T) {
	runIncrementalChatBrowser(t, `
 const text = '- abcdefgh\n'.repeat(7400);
 const result = await renderChatMarkdownAsync(text, {});
 assert(result.querySelectorAll('ul > li').length === 7400, 'large list lost formatting');
 assert(result.isEqualNode(sanitizeChatHTMLFragment(marked.parse(text))), 'list whitespace or content changed');
 const html = '<p>before</p><ol start="7">\n' + '<li>&lt;img onerror=bad()&gt; 🧪</li>\n'.repeat(5000) + '</ol>\n<p>after</p>';
 const ordered = await sanitizeChatHTMLFragmentAsync(html);
 assert(ordered.isEqualNode(sanitizeChatHTMLFragment(html)), 'ordered list, escapes or surrounding blocks changed');
 const huge = 'a'.repeat(128 * 1024 + 1);
 for (const block of ['<p>'+huge+'</p>', '<ul>\n<li>'+huge+'</li>\n</ul>', html.replace('<li>', '<li onclick="bad()">')]) {
   assert(await sanitizeChatHTMLFragmentAsync(block) === null, 'oversized or unsupported block bypassed guard');
 }
 const fallback = await renderChatMarkdownAsync('- '+huge+'\n', {});
 assert(fallback.querySelector('[data-chat-markdown-fallback]').textContent === '- '+huge+'\n', 'unsafe fallback');
 return {};
 `)
}
