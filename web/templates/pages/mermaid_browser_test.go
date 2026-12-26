package pages

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_MermaidCompletedMessagesAndGallery(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	base := renderTerminalBrowserComponent(t, layout.Base("Mermaid fixture", nil, ""))
	shared := renderTerminalBrowserComponent(t, components.ChatAutoScrollScript())
	fixture := strings.Replace(base, "</body>", shared+`<div id="chat-messages"></div><div id="task-thread-messages"></div></body>`, 1)
	var failedLoads atomic.Int32
	var loadAttempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/static/vendor/mermaid.min.js" {
			loadAttempts.Add(1)
			if failedLoads.Add(-1) >= 0 {
				http.Error(w, "temporary failure", http.StatusServiceUnavailable)
				return
			}
		}
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(fixture))
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "mermaid", func(browser *composerFocusCDP) {
		browser.waitFor("shared renderer", `typeof window.renderStreamingContent`, "function")
		got := browser.evaluateAwait("(async()=>{" + `
   const assert=(ok,message)=>{if(!ok)throw new Error(message)};
   const fence=String.fromCharCode(96).repeat(3);
   const source=fence+'mermaid\nflowchart LR\n A[Start] --> B[Finish]\n'+fence;
   function message(parent,status,raw) {
    const pair=document.createElement('div'); pair.dataset.executionPair='true';pair.dataset.execStatus=status;
    pair.innerHTML='<div class="chat-bubble-assistant-msg"><div class="chat-stream-content"></div></div>';
    const content=pair.querySelector('.chat-stream-content');content.dataset.rawContent=raw;
    document.getElementById(parent).appendChild(pair);
    return {pair,content};
   }
   for (const parent of ['chat-messages','task-thread-messages']) {
    const live=message(parent,'running',source);
    await window.renderLiveChatContent(live.content,source);
    await window.renderMermaidDiagrams(live.pair);
    assert(!live.pair.querySelector('.chat-mermaid'),'stream rendered early');
    assert(live.content.querySelector('code').textContent.includes('Start'),'stream source missing');
    window.applyChatExecutionTerminalStatus(live.pair,'completed');
    await window.renderMermaidDiagrams(live.pair);
    assert(live.pair.querySelector('.chat-mermaid img'),'completion did not render');
    const saved=message(parent,'completed',source);
    await window.cleanAssistantMessages(document.getElementById(parent));
    assert(saved.pair.querySelector('.chat-mermaid img'),'saved diagram missing');
    const invalid=message(parent,'completed',fence+'mermaid\nflowchart LR\n A --> [');
    await window.cleanAssistantMessages(document.getElementById(parent));
    assert(invalid.content.querySelector('code').textContent.includes('A --> ['),'invalid unclosed source lost');
    assert(!invalid.content.querySelector('.chat-mermaid'),'invalid diagram rendered');
    const unclosed=message(parent,'completed',source.slice(0,-3));
    await window.cleanAssistantMessages(document.getElementById(parent));
    assert(unclosed.content.querySelector('.chat-mermaid'),'valid unclosed fence not rendered');
    // Terminal status may precede the authoritative final render (live Chat path).
    const final=message(parent,'running','partial');
    window.applyChatExecutionTerminalStatus(final.pair,'completed');
    await window.renderLiveChatContent(final.content,source);
    await window.renderMermaidDiagrams(final.pair);
    assert(final.content.querySelector('.chat-mermaid'),'terminal-before-final-render missed');
   }
   const large=message('chat-messages','completed','Context '.repeat(9500)+'\n\n'+source);
   await window.cleanAssistantMessages(document.getElementById('chat-messages'));
   assert(large.content.querySelector('.chat-mermaid'),'async Markdown worker missed diagram');
   const raw=message('chat-messages','completed','<svg onload="window.mermaidUnsafe=true"><script>window.mermaidUnsafe=true</script></svg>');
   await window.cleanAssistantMessages(document.getElementById('chat-messages'));
   const rawContent=raw.content.cloneNode(true);
   rawContent.querySelectorAll('.code-copy-btn').forEach(button=>button.remove());
   assert(!rawContent.querySelector('svg,script')&&!window.mermaidUnsafe,'raw SVG accepted');
   const configured=message('chat-messages','completed',fence+'mermaid\n%%{init: {"securityLevel":"loose","htmlLabels":true,"flowchart":{"htmlLabels":true},"themeCSS":"body{color:red}"}}%%\nflowchart LR\n A[Safe] --> B[Node]\nclick A "javascript:alert(1)"\n'+fence);
   await window.cleanAssistantMessages(document.getElementById('chat-messages'));
   assert(configured.content.querySelector('.chat-mermaid'),'directive fixture failed');
   const exported=await (await fetch(configured.content.querySelector('.chat-mermaid').href)).text();
   const exportedDOM=new DOMParser().parseFromString(exported,'image/svg+xml');
   assert(!exportedDOM.querySelector('script,foreignObject,a[href]'),'active exported SVG content');
   assert(!Array.from(exportedDOM.querySelectorAll('*')).some(el=>Array.from(el.attributes).some(a=>/^on/i.test(a.name)||/javascript:/i.test(a.value))),'unsafe SVG attribute');
   const config=document.querySelector('iframe[data-mermaid-renderer]').contentWindow.mermaid.mermaidAPI.getConfig();
   assert(config.securityLevel==='strict'&&config.htmlLabels===false&&config.flowchart.htmlLabels===false,'security override accepted');
   assert(config.themeCSS!=='body{color:red}','theme CSS override accepted');
   for (const diagram of ['sequenceDiagram\n Alice->>Bob: Hello', 'classDiagram\n Animal <|-- Duck', '---\nconfig:\n  securityLevel: loose\n  htmlLabels: true\n---\nflowchart LR\n A --> B']) {
    const extra=message('chat-messages','completed',fence+'mermaid\n'+diagram+'\n'+fence);
    await window.cleanAssistantMessages(document.getElementById('chat-messages'));
    assert(extra.content.querySelector('.chat-mermaid'),'additional diagram missing');
    assert(document.querySelector('iframe[data-mermaid-renderer]').contentWindow.mermaid.mermaidAPI.getConfig().securityLevel==='strict','frontmatter security override');
   }
   // A render finishing after navigation must not replace or resurrect old DOM.
   const staleSource=source.replace('Start','Detached');
   const stale=message('chat-messages','completed',staleSource);
   const originalRender=document.querySelector('iframe[data-mermaid-renderer]').contentWindow.mermaid.render;
   let started,release;
   const began=new Promise(resolve=>started=resolve), gate=new Promise(resolve=>release=resolve);
   document.querySelector('iframe[data-mermaid-renderer]').contentWindow.mermaid.render=async(...args)=>{started();await gate;return originalRender(...args)};
   await window.renderStreamingContent(stale.content,staleSource);
   const pending=window.renderMermaidDiagrams(stale.pair);
   await began;stale.pair.remove();release();await pending;
   document.querySelector('iframe[data-mermaid-renderer]').contentWindow.mermaid.render=originalRender;
   assert(!stale.pair.querySelector('.chat-mermaid'),'detached render committed');
   assert(!document.querySelector('[id^="ov-mermaid-"]'),'temporary render DOM leaked');
   // History serialization drops handlers and JS properties. Retry must use restored DOM.
   const historySource=source.replace('Start','HistoryRetry');
   const history=message('chat-messages','completed',historySource);
   const renderer=document.querySelector('iframe[data-mermaid-renderer]').contentWindow.mermaid;
   const realRender=renderer.render;
   renderer.render=async()=>{throw new Error('temporary render failure')};
   await window.renderStreamingContent(history.content,historySource);
   await window.renderMermaidDiagrams(history.pair);
   const snapshot=history.pair.outerHTML;
   history.pair.outerHTML=snapshot;
   const restoredFailure=document.getElementById('chat-messages').lastElementChild;
   assert(restoredFailure.querySelector('[data-mermaid-retry]'),'restored retry missing');
   renderer.render=realRender;
   restoredFailure.querySelector('[data-mermaid-retry]').click();
   await window.renderMermaidDiagrams(restoredFailure);
   assert(restoredFailure.querySelector('.chat-mermaid'),'restored retry did not render');
   assert(!restoredFailure.querySelector('[data-mermaid-error]'),'restored retry left stale error');
   // Automatic history hydration must also remove the serialized error on success.
   const holder=document.createElement('div');holder.innerHTML=snapshot;
   document.getElementById('chat-messages').appendChild(holder);
   document.dispatchEvent(new Event('htmx:historyRestore'));
   await window.renderMermaidDiagrams(holder);
   assert(holder.querySelector('.chat-mermaid'),'history hydration did not render');
   assert(!holder.querySelector('[data-mermaid-error]'),'history hydration left stale error');
   const link=document.querySelector('.chat-mermaid');
   async function assertTransparentCanvas(url) {
    const text=await (await fetch(url)).text();
    const svgRoot=new DOMParser().parseFromString(text,'image/svg+xml').documentElement;
    assert(svgRoot.style.backgroundColor==='transparent','SVG canvas is opaque');
   }
   await assertTransparentCanvas(link.href);
   const svg=await (await fetch(link.href)).text();
   assert(svg.includes('<svg')&&svg.includes('Start'),'SVG download contents');
   const before=document.querySelectorAll('.chat-mermaid').length;
   await window.cleanAssistantMessages(document.getElementById('chat-messages'));
   assert(document.querySelectorAll('.chat-mermaid').length===before,'duplicate diagrams');
   link.click();
   const gallery=document.getElementById('image-gallery');
   assert(gallery.open,'gallery did not open');
   await gallery.querySelector('img').decode();
   assert(gallery.querySelector('[data-gallery-download]').download.endsWith('.svg'),'download filename');
   assert(gallery.querySelector('[data-gallery-download]').href===link.href,'download URL');
   gallery.querySelector('[data-gallery-plus]').click();
   assert(gallery.querySelector('img').style.transform.includes('scale(1.5)'),'zoom unavailable');
   const originalTheme=document.documentElement.getAttribute('data-theme');
   const originalURL=link.href;
   // A failed theme render must not pin a settled promise to the diagram.
   const themeRenderer=document.querySelector('iframe[data-mermaid-renderer]').contentWindow.mermaid;
   const renderBeforeFailure=themeRenderer.render;
   themeRenderer.render=async()=>{throw new Error('Simulated theme render failure')};
   document.documentElement.setAttribute('data-theme',originalTheme==='light'?'dark':'light');
   await window.renderMermaidDiagrams(document);
   assert(link.nextElementSibling?.hasAttribute('data-mermaid-error'),'theme failure notice missing');
   assert(link.href===originalURL,'failed refresh replaced working image');
   themeRenderer.render=renderBeforeFailure;
   document.documentElement.setAttribute('data-theme',originalTheme);
   await window.renderMermaidDiagrams(document);
   assert(!link.nextElementSibling?.hasAttribute('data-mermaid-error'),'returning to original theme retained error');
   document.documentElement.setAttribute('data-theme',originalTheme==='light'?'dark':'light');
   for (let i=0;i<200 && link.href===originalURL;i++) await new Promise(resolve=>setTimeout(resolve,10));
   assert(link.href!==originalURL,'theme did not change SVG');
   await assertTransparentCanvas(link.href);
   assert(gallery.querySelector('img').src===link.href,'open gallery theme stale');
   assert(gallery.querySelector('[data-gallery-download]').href===link.href,'download theme stale');
   assert(gallery.querySelector('img').style.transform.includes('scale(1.5)'),'theme reset zoom');
   document.documentElement.setAttribute('data-theme',originalTheme);
   await window.renderMermaidDiagrams(document);
   assert(link.href===originalURL,'cached theme not reused');
   document.documentElement.setAttribute('data-theme','light');
   document.documentElement.setAttribute('data-theme','dark');
   document.documentElement.setAttribute('data-theme',originalTheme);
   await window.renderMermaidDiagrams(document);
   assert(link.href===originalURL,'rapid theme changes left stale image');
   gallery.querySelector('[data-gallery-fit]').click();
   assert(gallery.querySelector('img').style.transform.includes('scale(1)'),'fit unavailable');
   const closed=new Promise(resolve=>gallery.addEventListener('close',resolve,{once:true}));
   window.imageGallery.close();await closed;
   // Serialized history retains usable image/download URLs without object-URL leaks.
   const restored=document.createElement('div');restored.innerHTML=document.getElementById('chat-messages').innerHTML;
   document.body.appendChild(restored);
   const restoredImage=restored.querySelector('.chat-mermaid img');await restoredImage.decode();
   assert(restoredImage.naturalWidth>0,'restored SVG unavailable');
   link.click();await gallery.querySelector('img').decode();
   for(let i=0;i<6;i++)gallery.querySelector('[data-gallery-plus]').click();
   return 'pass';
  })()`)
		if got != "pass" {
			t.Fatalf("Mermaid browser coverage: %s", got)
		}
		var point struct{ X, Y float64 }
		coords := browser.evaluate(`(()=>{const r=document.querySelector('[data-gallery-stage]').getBoundingClientRect();return JSON.stringify({X:r.left+r.width/2,Y:r.top+r.height/2})})()`)
		if err := json.Unmarshal([]byte(coords), &point); err != nil {
			t.Fatal(err)
		}
		before := browser.evaluate(`document.querySelector('[data-gallery-image]').style.transform`)
		for _, params := range []map[string]any{
			{"type": "mousePressed", "x": point.X, "y": point.Y, "button": "left", "buttons": 1, "clickCount": 1},
			{"type": "mouseMoved", "x": point.X + 80, "y": point.Y + 30, "button": "left", "buttons": 1},
			{"type": "mouseReleased", "x": point.X + 80, "y": point.Y + 30, "button": "left", "buttons": 0, "clickCount": 1},
		} {
			browser.call("Input.dispatchMouseEvent", params, nil)
		}
		if after := browser.evaluate(`document.querySelector('[data-gallery-image]').style.transform`); after == before {
			t.Fatal("gallery pan did not move the diagram")
		}
		if got := browser.evaluateAwait(`(async()=>{
   const image=document.querySelector('[data-gallery-image]'),transform=image.style.transform;
   const oldURL=image.src;
   const theme=document.documentElement.getAttribute('data-theme');
   document.documentElement.setAttribute('data-theme',theme==='light'?'dark':'light');
   await window.renderMermaidDiagrams(document);
   await image.decode();
   if(image.src===oldURL)throw Error('theme did not refresh the open image');
   if(document.querySelector('[data-gallery-image]')!==image||image.style.transform!==transform)throw Error('theme reset zoom or pan');
   return 'pass';
  })()`); got != "pass" {
			t.Fatalf("gallery refresh: %s", got)
		}
	})
	// A fresh page tests automatic retry, exhausted retry recovery, and queue progress.
	for _, failures := range []int32{1, 2} {
		failedLoads.Store(failures)
		loadAttempts.Store(0)
		runComposerFocusCDP(t, chrome, server.URL, "mermaid-recovery", func(browser *composerFocusCDP) {
			browser.waitFor("shared renderer", `typeof window.renderStreamingContent`, "function")
			// Both retry paths reach a working renderer. Exercise the real
			// ten-second deadline once, after the manual recovery path.
			result := browser.evaluateAwait(`(async(failures)=>{
    const assert=(ok,message)=>{if(!ok)throw new Error(message)};
    function message(source) {
     const pair=document.createElement('div');pair.dataset.executionPair='true';pair.dataset.execStatus='completed';
     pair.className='chat-bubble-assistant-msg';
     const pre=document.createElement('pre'),code=document.createElement('code');
     code.className='language-mermaid';code.textContent=source;pre.appendChild(code);pair.appendChild(pre);document.body.appendChild(pair);
     return pair;
    }
    const first=message('flowchart LR; A --> B');
    await window.renderMermaidDiagrams(first);
    if(!first.querySelector('.chat-mermaid')) {
     assert(first.querySelector('code').textContent.includes('A --> B'),'failed load lost source');
     const button=Array.from(first.querySelectorAll('button')).find(b=>b.textContent==='Retry diagram');
     assert(button,'failed load missing retry');button.click();
     await window.renderMermaidDiagrams(first);
    }
    assert(first.querySelector('.chat-mermaid'),'library did not recover');
    if(failures===1)return 'pass';
    const oldFrame=document.querySelector('iframe[data-mermaid-renderer]');
    let lateResolve;
    oldFrame.contentWindow.mermaid.render=()=>new Promise(resolve=>lateResolve=resolve);
    const stalled=message('flowchart LR; Stalled --> Diagram');
    const later=message('flowchart LR; Later --> Diagram');
    const start=Date.now(), monotonicStart=performance.now();
    let stalledAt, laterAt;
    await Promise.all([window.renderMermaidDiagrams(stalled).then(()=>{stalledAt=performance.now()-monotonicStart}),window.renderMermaidDiagrams(later).then(()=>{laterAt=performance.now()-monotonicStart})]);
    assert(Date.now()-start>=9900 && Date.now()-start<20000,'render deadline not bounded '+JSON.stringify({elapsed:Date.now()-start,monotonic:performance.now()-monotonicStart,stalledAt,laterAt,stalled:stalled.textContent,later:later.textContent}));
    assert(!oldFrame.isConnected,'timed out renderer retained');
    assert(stalled.querySelector('code'),'timeout lost source');
    assert(stalled.textContent.includes('timed out'),'timeout message missing');
    assert(later.querySelector('.chat-mermaid'),'timeout blocked next diagram');
    lateResolve({svg:'<svg xmlns="http://www.w3.org/2000/svg"></svg>'});
    await new Promise(resolve=>setTimeout(resolve,20));
    assert(!stalled.querySelector('.chat-mermaid'),'late render committed');
    stalled.querySelector('button').click();await window.renderMermaidDiagrams(stalled);
    assert(stalled.querySelector('.chat-mermaid'),'timed out diagram could not retry');
    assert(!stalled.querySelector('[role="status"]'),'retry error notice retained');
    return 'pass';
   })(` + strconv.Itoa(int(failures)) + `)`)
			if result != "pass" {
				t.Fatalf("recovery: %s", result)
			}
		})
		// Failed responses are retried; the successful local asset is cached for replacement frames.
		if got := loadAttempts.Load(); got != failures+1 {
			t.Fatalf("library attempts=%d, want %d", got, failures+1)
		}
	}

}
