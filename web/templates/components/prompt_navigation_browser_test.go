package components

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestBrowserFunctional_PromptNavigation(t *testing.T) {
	chrome := testChromePath(t)
	sources := map[string][]byte{}
	for _, name := range []string{"prompt-navigation.js", "prompt-navigation.css", "chat-virtual-list.js"} {
		data, err := os.ReadFile("../../assets/" + name)
		if err != nil {
			t.Fatal(err)
		}
		sources["/"+name] = data
	}
	var scroll bytes.Buffer
	if err := ChatAutoScrollScript().Render(context.Background(), &scroll); err != nil {
		t.Fatal(err)
	}
	fixture := `<!doctype html><html><head><meta charset="utf-8"><link rel="stylesheet" href="/prompt-navigation.css"><style>
    body{margin:0;--b1:98% 0 0;--b2:95% 0 0;font-family:sans-serif}
    .host{position:relative;width:700px;height:450px;margin:10px}
    .messages{height:100%;overflow-y:auto;padding-left:70px;box-sizing:border-box}
    .chat-bubble-user-msg{height:100px;margin:0 0 12px 0;padding:12px;box-sizing:border-box}
    .chat-bubble-assistant-msg{height:180px}
    </style></head><body data-test-result="pending"><div id="browser-result">pending</div>` + scroll.String() + `
    <script src="/chat-virtual-list.js"></script><script src="/prompt-navigation.js"></script><script>
    window.addEventListener('error',event=>{document.body.dataset.testResult='fail';document.body.dataset.testError=event.message+' '+event.filename+':'+event.lineno});
    const wait=ms=>new Promise(resolve=>setTimeout(resolve,ms));
    function assert(ok,message){if(!ok)throw Error(message)}
    async function until(check,message){for(let i=0;i<100;i++){if(check())return;await wait(20)}throw Error(message+'; '+(document.body.dataset.testError||''))}
    function pair(index){const pair=document.createElement('div');pair.dataset.executionPair='true';pair.dataset.execId='exec-'+index;pair.dataset.execStatus='completed';
      const bubble=document.createElement('div');bubble.className='chat-bubble-user-msg';
      const inner=document.createElement('div');inner.className='chat-bubble-inner';
      const text=document.createElement('div');text.className='whitespace-pre-wrap';text.textContent='Prompt '+index+' <img src=x onerror=alert(1)>';
      inner.append(text);bubble.append(inner);pair.append(bubble);
      const response=document.createElement('div');response.className='chat-bubble-assistant-msg';response.innerHTML='<div class="chat-bubble-inner">Response '+index+'</div>';pair.append(response);return pair;
    }
    (async()=>{try{
      for(const id of ['chat-messages','task-thread-messages']){
        const host=document.createElement('section');host.className='host';
        const messages=document.createElement('div');messages.className='messages';messages.id=id;messages.dataset.chatTranscript='';
        for(let i=0;i<50;i++)messages.append(pair(i));host.append(messages);document.body.append(host);
        const tracker=window.resolveScrollTracker('scrollTracker_'+id,messages);
        window.refreshVirtualChatRows(messages);window.initPromptNavigation(messages);
        const nav=host.querySelector('[data-prompt-navigation]'), rail=nav.querySelector('.ov-prompt-rail');
        await until(()=>nav.dataset.rail==='true',id+' rail not shown');
        await until(()=>messages.querySelector('[data-virtual-chat-row]'),id+' virtualizer did not detach rows');
        assert(rail.children.length===50,id+' offscreen prompts lost');
        const rows=window.getChatPromptRows(messages);
        assert(rows.length===50 && rows.some(row=>!row.bubble.isConnected),id+' missing virtual prompt rows');
        const originalCount=messages.querySelectorAll('.chat-bubble-user-msg').length;
        const marker=rail.children[3];marker.dispatchEvent(new PointerEvent('pointerover',{bubbles:true}));
        assert(marker.style.getPropertyValue('--prompt-progress')==='1',id+' hovered marker not expanded');
        assert(rail.children[2].style.getPropertyValue('--prompt-progress')==='0.7',id+' first neighbor');
        assert(rail.children[1].style.getPropertyValue('--prompt-progress')==='0.4',id+' second neighbor');
        assert(rail.children[0].style.getPropertyValue('--prompt-progress')==='0.2',id+' third neighbor');
        await until(()=>!nav.querySelector('.ov-prompt-preview').hidden,id+' preview did not open');
        assert(nav.querySelector('.ov-prompt-preview-title').textContent.includes('Prompt 3'),id+' wrong prompt preview');
        assert(!nav.querySelector('img'),id+' prompt interpreted as HTML');
        assert(messages.querySelectorAll('.chat-bubble-user-msg').length<=originalCount,id+' preview mounted history');
        await wait(30);
        assert(new DOMMatrix(getComputedStyle(marker,'::before').transform).a>.99,id+' hover expansion did not animate to full width');
        // Synthetic pointer input exercises scrub selection; native capture needs
        // a trusted OS pointer, so only that browser primitive is stubbed here.
        rail.setPointerCapture=()=>{};rail.hasPointerCapture=()=>false;
        rail.children[2].dispatchEvent(new PointerEvent('pointerdown',{button:0,pointerId:1,bubbles:true}));
        const destination=rail.children[4].getBoundingClientRect();
        rail.dispatchEvent(new PointerEvent('pointermove',{pointerId:1,buttons:1,clientY:destination.top+5,bubbles:true}));
        assert(Math.abs(messages.scrollTop-4*292)<5,id+' drag did not scrub');
        rail.dispatchEvent(new PointerEvent('pointerup',{pointerId:1,bubbles:true}));
        rail.children[2].click();assert(Math.abs(messages.scrollTop-4*292)<5,id+' drag release clicked original prompt');
        rail.children[18].click();
        if(matchMedia('(prefers-reduced-motion: reduce)').matches)assert(messages.getAnimations({subtree:true}).length===0,id+' reduced motion ignored');
        await until(()=>messages.scrollTop>4500,id+' distant jump failed');
        assert(tracker.userScrolledUp && !tracker.shouldAutoScroll(),id+' streaming not parked');
        await until(()=>rail.children[18].getAttribute('aria-current')==='true',id+' active marker missing');
        assert(rail.children.length===50,id+' navigation lost virtual prompts');
        rail.children[18].focus();
        rail.children[18].dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowUp',bubbles:true,cancelable:true}));
        assert(document.activeElement===rail.children[17],id+' keyboard navigation');
        // Native focus scrolling must keep the selected prompt preview visible.
        const keyboardPreview=nav.querySelector('.ov-prompt-preview');
        for(const [key,index] of [['End',49],['Home',0]]){
          const scrolled=new Promise(resolve=>rail.addEventListener('scroll',resolve,{once:true}));
          document.activeElement.dispatchEvent(new KeyboardEvent('keydown',{key,bubbles:true,cancelable:true}));
          await Promise.race([scrolled,wait(1000).then(()=>{throw Error(id+' keyboard did not scroll rail')})]);
          await wait(30);
          assert(document.activeElement===rail.children[index],id+' '+key+' focus');
          assert(!keyboardPreview.hidden,id+' '+key+' scroll hid preview');
          assert(nav.querySelector('.ov-prompt-preview-title').textContent.startsWith('Prompt '+index+' '),id+' '+key+' wrong preview');
          const markerBounds=rail.children[index].getBoundingClientRect(), previewBounds=keyboardPreview.getBoundingClientRect();
          assert(Math.abs(previewBounds.top+previewBounds.height/2-markerBounds.top)<2,id+' '+key+' preview position');
        }
        rail.children[17].focus();
        const focusedMarker=document.activeElement;
        const railAdded=pair(-3);messages.prepend(railAdded);
        await until(()=>rail.children.length===51,id+' rail insertion missing');
        assert(document.activeElement===focusedMarker,id+' rail insertion lost focus');
        railAdded.remove();await until(()=>rail.children.length===50,id+' rail removal missing');
        assert(document.activeElement===focusedMarker,id+' rail removal lost focus');
        const removedFocus=pair(-4);messages.prepend(removedFocus);
        await until(()=>rail.children.length===51,id+' focused removal setup missing');
        rail.children[0].focus();removedFocus.remove();
        await until(()=>rail.children.length===50,id+' focused marker not removed');
        assert(document.activeElement===nav.querySelector('.ov-prompt-toggle'),id+' removed marker lost fallback focus');
        nav.querySelector('.ov-prompt-toggle').click();
        const search=nav.querySelector('input');search.value='Prompt 12 ';search.dispatchEvent(new Event('input'));
        assert(nav.querySelectorAll('.ov-prompt-list-item').length===1,id+' filter');
        const selected=nav.querySelector('.ov-prompt-list-item');selected.focus();
        const selectedID=selected.dataset.promptId;
        document.dispatchEvent(new CustomEvent('htmx:afterSwap'));
        assert(document.activeElement.dataset.promptId===selectedID,id+' swap lost list focus');
        const added=pair(-2);messages.prepend(added);
        await until(()=>rail.children.length===51,id+' added prompt missing');
        assert(document.activeElement.dataset.promptId===selectedID,id+' new prompt lost list focus');
        added.remove();await until(()=>rail.children.length===50,id+' removed prompt remains');
        assert(document.activeElement.dataset.promptId===selectedID,id+' removal lost list focus');
        // If the focused entry no longer matches, focus returns to the filter.
        search.value='not a prompt';search.dispatchEvent(new Event('input'));
        assert(document.activeElement===search,id+' missing entry did not restore filter focus');
        search.value='Prompt 12 ';search.dispatchEvent(new Event('input'));
        nav.querySelector('.ov-prompt-list-item').click();
        await until(()=>Math.abs(messages.scrollTop-12*292)<5,id+' list jump');
        assert(nav.querySelector('.ov-prompt-panel').hidden,id+' list did not close');
        assert(document.activeElement===nav.querySelector('.ov-prompt-toggle'),id+' focus not restored');
        // Earlier pages use the existing request event. The response is simulated
        // here; cursor loading and anchor restoration have their own fixtures.
        const loader=document.createElement('div');loader.dataset.earlierLoader='true';messages.prepend(loader);
        let attempt=0;loader.addEventListener('ov:load-earlier',()=>{if(++attempt===1){loader.dispatchEvent(new CustomEvent('htmx:afterRequest',{detail:{successful:false}}));return}setTimeout(()=>{
          messages.prepend(pair(-1));loader.remove();
          loader.dispatchEvent(new CustomEvent('htmx:afterRequest',{detail:{successful:true}}));
        },30)});
        nav.querySelector('.ov-prompt-toggle').click();search.value='';search.dispatchEvent(new Event('input'));
        nav.querySelector('.ov-prompt-older').click();
        await until(()=>nav.querySelector('.ov-prompt-status').textContent.includes('Try again'),id+' missing load error');
        assert(!nav.querySelector('.ov-prompt-older').disabled,id+' retry disabled');
        nav.querySelector('.ov-prompt-older').click();
        await until(()=>rail.children.length===51,id+' earlier prompt missing');
        await until(()=>nav.querySelector('.ov-prompt-older').hidden,id+' exhausted history still offered');
        nav.querySelector('.ov-prompt-list-item').click();
        await until(()=>messages.scrollTop<5,id+' earlier prompt jump failed');
        host.style.width='380px';
        await until(()=>nav.dataset.rail==='false',id+' narrow rail not hidden');
        assert(!nav.hidden,id+' narrow prompt selector missing');
        nav.querySelector('.ov-prompt-toggle').click();
        search.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true,cancelable:true}));
        assert(nav.querySelector('.ov-prompt-panel').hidden,id+' escape failed');
        // Swaps keep stable controls and a replacement root gets fresh listeners.
        window.initPromptNavigation(messages);assert(host.querySelectorAll('[data-prompt-navigation]').length===1,id+' duplicate navigation');
        const replacement=host.cloneNode(true);
        window.cloneVirtualChatRows(host,replacement);
        host.replaceWith(replacement);window.initPromptNavigation();
        assert(replacement.querySelectorAll('[data-prompt-navigation]').length===1,id+' cached shell duplicate navigation');
        assert(replacement.querySelectorAll('.ov-prompt-marker').length===51,id+' replacement lost prompts');
        replacement.querySelector('.ov-prompt-toggle').click();
        assert(!replacement.querySelector('.ov-prompt-panel').hidden,id+' replacement listeners missing');
        const warm=document.createElement('section');warm.className='host';
        warm.append(replacement.querySelector('[data-chat-transcript]'));replacement.replaceWith(warm);window.initPromptNavigation();
        assert(warm.querySelectorAll('[data-prompt-navigation]').length===1,id+' preserved transcript lost navigation');
        warm.querySelector('.ov-prompt-toggle').click();assert(!warm.querySelector('.ov-prompt-panel').hidden,id+' preserved transcript controls broken');
        warm.remove();window.initPromptNavigation();tracker.destroy();
        assert(!nav.isConnected,id+' navigation leaked on unmount');
      }
      document.body.dataset.testResult='pass';document.getElementById('browser-result').textContent='PASS';await fetch('/report',{method:'POST',body:JSON.stringify({})});
    }catch(error){document.body.dataset.testResult='fail';document.body.dataset.testError=error.stack||String(error);await fetch('/report',{method:'POST',body:JSON.stringify({error:error.stack||String(error)})})}})();
    </script></body></html>`
	type report struct {
		Error string `json:"error"`
	}
	results := make(chan report, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/report" {
			var result report
			if err := json.NewDecoder(r.Body).Decode(&result); err != nil {
				result.Error = err.Error()
			}
			results <- result
			return
		}
		if data, ok := sources[r.URL.Path]; ok {
			if r.URL.Path == "/prompt-navigation.css" {
				w.Header().Set("Content-Type", "text/css")
			} else {
				w.Header().Set("Content-Type", "text/javascript")
			}
			_, _ = w.Write(data)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(fixture))
	}))
	defer server.Close()
	for _, motion := range []bool{false, true} {
		args := []string{"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-background-timer-throttling", "--disable-renderer-backgrounding", "--window-size=1100,900", "--no-first-run", server.URL}
		if motion {
			args = append(args, "--force-prefers-reduced-motion")
		}
		cmd := exec.Command(chrome, args...)
		configureTestBrowserProcess(cmd)
		if err := startTestBrowserProcess(t, cmd); err != nil {
			t.Fatal(err)
		}
		defer stopTestBrowserProcess(cmd)
		select {
		case result := <-results:
			if result.Error != "" {
				t.Fatal(result.Error)
			}
		case <-time.After(35 * time.Second):
			t.Fatal("prompt navigation browser timed out")
		}
	}
}

func TestBrowserFunctional_PromptNavigationNativePointer(t *testing.T) {
	chrome := testChromePath(t)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required for native browser pointer input")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "prompt_navigation_pointer_test.mjs", chrome)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("native prompt pointer regression: %v\n%s", err, output)
	}
}

func TestBrowserFunctional_PromptHistory(t *testing.T) {
	chrome := testChromePath(t)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "prompt_history_test.mjs", chrome)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("prompt history: %v\n%s", err, output)
	}
}
