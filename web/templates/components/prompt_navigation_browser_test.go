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
        // The first revealed frame must already mark the visible prompt current.
        let revealedCurrent=null;
        const reveal=new MutationObserver(()=>{const n=host.querySelector('[data-prompt-navigation]');
          if(revealedCurrent===null&&n&&!n.hidden)revealedCurrent=!!n.querySelector('.ov-prompt-marker[aria-current="true"]')});
        reveal.observe(host,{subtree:true,childList:true,attributes:true,attributeFilter:['hidden']});
        window.refreshVirtualChatRows(messages);window.initPromptNavigation(messages);
        const nav=host.querySelector('[data-prompt-navigation]'), rail=nav.querySelector('.ov-prompt-rail');
        await until(()=>nav.dataset.rail==='true',id+' rail not shown');
        reveal.disconnect();
        assert(revealedCurrent===true,id+' rail revealed before current marker was known');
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
        await until(()=>new DOMMatrix(getComputedStyle(marker,'::before').transform).a>.99,id+' hover expansion did not animate to full width');
        assert(getComputedStyle(marker,'::before').backgroundImage==='none',id+' hovered tick not solid');
        assert(getComputedStyle(rail.children[2],'::before').backgroundImage.includes('linear-gradient'),id+' neighbor tapered fade gradient missing');
        const nextBounds=rail.children[4].getBoundingClientRect();
        rail.children[4].dispatchEvent(new PointerEvent('pointermove',{bubbles:true,pointerType:'mouse',clientX:nextBounds.left+10,clientY:nextBounds.top+5}));
        if(matchMedia('(prefers-reduced-motion: reduce)').matches){
          assert(!rail.dataset.wave,id+' reduced motion ran liquid wave');
          assert(!nav.dataset.previewGlide,id+' reduced motion glided preview');
        }else{
          await until(()=>rail.dataset.wave==='liquid',id+' liquid wave did not activate');
          assert(nav.dataset.previewGlide==='true',id+' preview did not glide on pointer move');
          assert(rail.children[40].style.getPropertyValue('--prompt-progress')==='',id+' idle marker mutated during liquid wave');
          nav.dispatchEvent(new PointerEvent('pointerleave'));
          assert(nav.querySelector('.ov-prompt-preview').hidden,id+' pointerleave did not hide preview');
          await until(()=>!rail.dataset.wave,id+' trailing wake did not settle');
          // Dragging out of the rail and releasing outside nav must dismiss preview and settle wake.
          const dragStart=rail.children[5].getBoundingClientRect();
          rail.setPointerCapture=()=>{};rail.hasPointerCapture=()=>false;
          rail.children[5].dispatchEvent(new PointerEvent('pointerdown',{button:0,pointerId:9,bubbles:true,clientX:dragStart.left+10,clientY:dragStart.top+5}));
          await until(()=>rail.dataset.wave==='liquid',id+' drag liquid wave did not activate');
          rail.dispatchEvent(new PointerEvent('pointerup',{pointerId:9,bubbles:true,clientX:dragStart.right+500,clientY:dragStart.top+5}));
          assert(nav.querySelector('.ov-prompt-preview').hidden,id+' outside drag release left preview open');
          await until(()=>!rail.dataset.wave,id+' outside drag release left wave stuck');
          // Switching from liquid hover to keyboard focus must clear old liquid progress.
          const hoverBounds=rail.children[4].getBoundingClientRect();
          rail.children[4].dispatchEvent(new PointerEvent('pointermove',{bubbles:true,pointerType:'mouse',clientX:hoverBounds.left+10,clientY:hoverBounds.top+5}));
          assert(!nav.querySelector('.ov-prompt-preview').hidden,id+' pointer movement should open preview immediately');
          await until(()=>rail.dataset.wave==='liquid' && Number(rail.children[4].style.getPropertyValue('--prompt-progress'))>0.2,id+' liquid wave setup failed');
          rail.children[12].focus();
          assert(rail.children[4].style.getPropertyValue('--prompt-progress')==='',id+' keyboard focus left stale liquid marker progress');
          rail.children[12].blur();
        }
        // Synthetic pointer input exercises scrub selection; native capture needs
        // a trusted OS pointer, so only that browser primitive is stubbed here.
        rail.setPointerCapture=()=>{};rail.hasPointerCapture=()=>false;
        rail.children[2].dispatchEvent(new PointerEvent('pointerdown',{button:0,pointerId:1,bubbles:true}));
        const destination=rail.children[4].getBoundingClientRect();
        rail.dispatchEvent(new PointerEvent('pointermove',{pointerId:1,buttons:1,clientY:destination.top+5,bubbles:true}));
        assert(Math.abs(messages.scrollTop-4*292)<5,id+' drag did not scrub');
        rail.dispatchEvent(new PointerEvent('pointerup',{pointerId:1,bubbles:true}));
        rail.children[2].click();assert(Math.abs(messages.scrollTop-4*292)<5,id+' drag release clicked original prompt');
        // The next marker is 292 px away in a 450 px pane. A stationary
        // pointer release should land immediately even within one screen.
        rail.children[5].dispatchEvent(new PointerEvent('pointerdown',{button:0,pointerId:2,bubbles:true}));
        rail.dispatchEvent(new PointerEvent('pointerup',{pointerId:2,bubbles:true}));
        rail.children[5].click();
        assert(Math.abs(messages.scrollTop-5*292)<5,id+' pointer jump still moving');
        assert(rail.children[4].getAttribute('aria-current')==='false' && rail.children[5].getAttribute('aria-current')==='true',id+' pointer marker lagged');
        rail.children[18].click();
        if(matchMedia('(prefers-reduced-motion: reduce)').matches)assert(messages.getAnimations({subtree:true}).length===0,id+' reduced motion ignored');
        await until(()=>messages.scrollTop>4500,id+' distant jump failed');
        assert(tracker.userScrolledUp && !tracker.shouldAutoScroll(),id+' streaming not parked');
        await until(()=>rail.children[18].getAttribute('aria-current')==='true',id+' active marker missing');
        assert(rail.children.length===50,id+' navigation lost virtual prompts');
        rail.children[18].focus();
        rail.children[18].dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowUp',bubbles:true,cancelable:true}));
        assert(document.activeElement===rail.children[17],id+' keyboard navigation');
        // Enter and Space produce a click with detail 0. A nearby prompt
        // must be in position before another key can move the selection.
        rail.children[17].click();
        assert(Math.abs(messages.scrollTop-17*292)<5,id+' keyboard jump still moving');
        assert(document.activeElement===rail.children[17] && tracker.userScrolledUp,id+' keyboard jump lost focus or resumed following');
        rail.children[18].click();
        assert(Math.abs(messages.scrollTop-18*292)<5,id+' repeated keyboard jump lagged');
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
        assert(document.activeElement===rail,id+' removed marker lost fallback focus');
        assert(!nav.querySelector('input') && nav.querySelectorAll('button').length===50,id+' unexpected navigation controls');
        const composer=document.createElement('div');composer.style.height='150px';host.after(composer);
        await until(()=>{const r=rail.getBoundingClientRect(),h=host.getBoundingClientRect();return Math.abs((r.top+r.bottom)/2-(h.top+composer.getBoundingClientRect().bottom)/2)<2},id+' rail not centered over transcript and composer');
        composer.remove();
        await until(()=>{const r=rail.getBoundingClientRect(),h=host.getBoundingClientRect();return Math.abs((r.top+r.bottom)/2-(h.top+h.bottom)/2)<2},id+' rail not recentered after composer removed');
        rail.children[12].click();
        await until(()=>Math.abs(messages.scrollTop-12*292)<5,id+' marker jump');
        host.style.width='380px';
        await until(()=>nav.dataset.rail==='false',id+' narrow rail not hidden');
        rail.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true,cancelable:true}));
        assert(nav.querySelector('.ov-prompt-preview').hidden,id+' escape failed');
        // Swaps keep stable controls and a replacement root gets fresh listeners.
        window.initPromptNavigation(messages);assert(host.querySelectorAll('[data-prompt-navigation]').length===1,id+' duplicate navigation');
        const replacement=host.cloneNode(true);
        window.cloneVirtualChatRows(host,replacement);
        host.replaceWith(replacement);window.initPromptNavigation();
        assert(replacement.querySelectorAll('[data-prompt-navigation]').length===1,id+' cached shell duplicate navigation');
        assert(replacement.querySelectorAll('.ov-prompt-marker').length===50,id+' replacement lost prompts');
        replacement.style.width='700px';await until(()=>replacement.querySelector('[data-prompt-navigation]').dataset.rail==='true',id+' replacement rail hidden');replacement.querySelector('.ov-prompt-marker').focus();
        assert(!replacement.querySelector('.ov-prompt-preview').hidden,id+' replacement listeners missing');
        const warm=document.createElement('section');warm.className='host';
        warm.append(replacement.querySelector('[data-chat-transcript]'));replacement.replaceWith(warm);window.initPromptNavigation();
        assert(warm.querySelectorAll('[data-prompt-navigation]').length===1,id+' preserved transcript lost navigation');
        await until(()=>warm.querySelector('[data-prompt-navigation]').dataset.rail==='true',id+' preserved rail hidden');warm.querySelector('.ov-prompt-marker').focus();assert(!warm.querySelector('.ov-prompt-preview').hidden,id+' preserved transcript controls broken');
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
	var scroll bytes.Buffer
	if err := ChatAutoScrollScript().Render(ctx, &scroll); err != nil {
		t.Fatal(err)
	}
	if err := ThreadControllerScript().Render(ctx, &scroll); err != nil {
		t.Fatal(err)
	}
	scrollPath := t.TempDir() + "/scroll.html"
	if err := os.WriteFile(scrollPath, scroll.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, node, "prompt_history_test.mjs", chrome, scrollPath)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("prompt history: %v\n%s", err, output)
	}
}

func TestPromptHistoryLiveEvents(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, node, "prompt_history_events_test.mjs").CombinedOutput(); err != nil {
		t.Fatalf("prompt history events: %v\n%s", err, output)
	}
}
