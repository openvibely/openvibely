package pages

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

// Instrument the shipped math callbacks and observers. Only the paired timing
// profile needs the rest of the shell and its long transcript.
func mathDiscoveryServer(t *testing.T, profile bool, initial string, afterScript ...string) *httptest.Server {
	t.Helper()

	script := `<script src="` + static.URL("file-math.js") + `"></script>`
	var transcript strings.Builder
	transcript.WriteString(`<div id="math-transcript">`)
	for i := 0; profile && i < 400; i++ {
		fmt.Fprintf(&transcript, `<article><header>User %d</header><div><p>Plain text with <strong>formatting</strong>.</p><pre><code>example output</code></pre></div></article>`, i)
	}
	transcript.WriteString(`</div><div id="math-fragment"></div>`)
	instrumentation := `<script>
 window.mathStats={queries:0,queryTime:0,discovery:0};
 const mathQuery=document.querySelectorAll.bind(document);
 document.querySelectorAll=function(s){if(!s.includes('data-math-tex'))return mathQuery(s);const start=performance.now();const result=mathQuery(s);mathStats.queries++;mathStats.queryTime+=performance.now()-start;return result};
 const mathElementQuery=Element.prototype.querySelectorAll;
 Element.prototype.querySelectorAll=function(s){if(!s.includes('data-math-tex'))return mathElementQuery.call(this,s);const start=performance.now();const result=mathElementQuery.call(this,s);mathStats.queryTime+=performance.now()-start;return result};
 window.NativeMathObserver=window.MutationObserver;window.mathObservers=0;
 window.MutationObserver=class extends NativeMathObserver{constructor(callback){super(records=>{const start=performance.now();try{callback(records)}finally{mathStats.discovery+=performance.now()-start}});mathObservers++}};
 window.mathBaselineObserver=new NativeMathObserver(()=>{const start=performance.now();Array.from(document.querySelectorAll('[data-math-tex]:not([data-math-ready])')).filter(node=>!node.closest('[data-thread-refresh-preview]'));mathStats.discovery+=performance.now()-start});
 window.mathDefine=customElements.define.bind(customElements);
 customElements.define=(name,element,...options)=>{
  if(name==='ov-math')for(const key of ['connectedCallback','connectedMoveCallback','disconnectedCallback']){
   const callback=element.prototype[key];if(!callback)continue;
   element.prototype[key]=function(...args){const start=performance.now();try{return callback.apply(this,args)}finally{mathStats.discovery+=performance.now()-start}};
  }
  return mathDefine(name,element,...options);
 };
 window.mathAttempts=0;window.mathRenders=[];
 const mathAppend=document.head.append.bind(document.head);
 document.head.append=(...nodes)=>{const script=nodes.find(n=>n.src?.includes('katex.min.js'));if(script){mathAttempts++;if(location.search.includes('retry')&&mathAttempts===1){queueMicrotask(()=>script.dispatchEvent(new Event('error')));return}const loaded=script.onload;script.onload=()=>{const render=katex.render;katex.render=(tex,node,options)=>{mathRenders.push({tex,options});return render(tex,node,options)};loaded()}}mathAppend(...nodes)};
 </script>`
	replacement := transcript.String() + initial + instrumentation + script + `<script>window.MutationObserver=window.NativeMathObserver;customElements.define=window.mathDefine;</script>` + strings.Join(afterScript, "")
	if !profile {
		loader, err := conversationLoader()
		if err != nil {
			t.Fatal(err)
		}
		return fragmentFixture(t, templ.Raw(loader+replacement), http.NotFoundHandler())
	}
	base := renderBrowserComponent(t, layout.Base("Math discovery", nil, ""))
	if !strings.Contains(base, script) {
		t.Fatal("math script missing from production shell")
	}
	fixture := strings.Replace(base, script, replacement, 1)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/" {
			w.WriteHeader(204)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, fixture)
	}))
}

func TestBrowserComponent_MathDiscovery(t *testing.T) {
	server := mathDiscoveryServer(t, false, `<span id="initial-inline" data-math-tex="x=1"></span><div id="initial-display" data-math-tex="y=2" data-math-display="block"></div><div data-thread-refresh-preview><span data-math-tex="excluded"></span></div>`)
	defer server.Close()
	runFragmentCDP(t, chatNavigationChromePath(t), server.URL+"/?retry", "math-discovery", func(b *composerFocusCDP) {
		b.waitFor("failed initial load", `String(document.readyState==='complete'&&mathAttempts===1)`, "true")
		b.evaluate(`document.getElementById('math-fragment').innerHTML='<div><ov-math data-math-tex="z=3">z=3</ov-math></div>'; 'ok'`)
		b.waitFor("retry renders all queued equations", `String(mathRenders.length===3 && !!document.querySelector('#initial-display .katex-display'))`, "true")
		result := b.evaluateAwait(`(async()=>{
   if(mathAttempts!==2)throw Error('wrong load attempt count');
   if(mathObservers!==0)throw Error('page-wide math observer installed');
   if(mathRenders.map(r=>r.tex).sort().join(',')!=='x=1,y=2,z=3'||!document.querySelector('#initial-inline .katex')||!document.querySelector('#math-fragment .katex'))throw Error('queued equations not rendered once');
   if(mathStats.queries!==1)throw Error('load completion rescanned document');
   for(const {tex,options} of mathRenders){if(options.throwOnError!==false||options.trust!==false||options.maxExpand!==1000||options.maxSize!==20||options.displayMode!==(tex==='y=2'))throw Error('render options changed')}
   document.querySelector('[data-thread-refresh-preview]').insertAdjacentHTML('beforeend','<ov-math data-math-tex="dynamic-preview"></ov-math>');
   if(document.querySelector('[data-thread-refresh-preview] [data-math-ready]'))throw Error('preview typeset');
   const fragment=document.getElementById('math-fragment');
   for(let i=0;i<20;i++){fragment.replaceChildren(document.createTextNode('stream '+i));await new Promise(resolve=>queueMicrotask(resolve))}
   const direct=document.createElement('ov-math');direct.dataset.mathTex='a=4';fragment.append(direct);
   await new Promise(resolve=>setTimeout(resolve,0));
   if(!direct.querySelector('.katex')||mathRenders.length!==4)throw Error('added root not rendered');
   fragment.replaceChildren();fragment.append(direct);
   await new Promise(resolve=>setTimeout(resolve,0));
   if(mathRenders.length!==4||mathStats.queries!==1)throw Error('duplicate rendering or full scan');
   return 'pass';
  })()`)
		if result != "pass" {
			t.Fatal(result)
		}
		b.call("Page.navigate", map[string]any{"url": server.URL}, nil)
		b.waitFor("initial inline and display equations", `String(window.mathRenders?.length===2 && mathAttempts===1 && !!document.querySelector('#initial-inline .katex') && !!document.querySelector('#initial-display .katex-display'))`, "true")
	})
}

func TestBrowserComponent_MathElementLifecycle(t *testing.T) {
	server := mathDiscoveryServer(t, false, "", `<ov-math id="parsed-equation" data-math-tex="x=1">x=1</ov-math>`)
	defer server.Close()
	runFragmentCDP(t, chatNavigationChromePath(t), server.URL+"/?retry", "math-element-lifecycle", func(b *composerFocusCDP) {
		b.waitFor("initial native equation starts loading", `String(document.readyState==='complete' && mathAttempts===1)`, "true")
		b.evaluate(`window.removedEquation=document.getElementById('parsed-equation');removedEquation.remove();document.getElementById('math-fragment').innerHTML='<ov-math data-math-tex="y=2">y=2</ov-math>'; 'ok'`)
		b.waitFor("retry ignores disconnected equations", `String(mathAttempts===2 && mathRenders.length===1 && mathRenders[0].tex==='y=2' && !!document.querySelector('#math-fragment .katex'))`, "true")
		if result := b.evaluate(`document.getElementById('math-fragment').append(removedEquation);String(mathRenders.length===2 && mathRenders[1].tex==='x=1' && !!removedEquation.querySelector('.katex'))`); result != "true" {
			t.Fatal(result)
		}
		b.call("Page.navigate", map[string]any{"url": server.URL}, nil)
		b.waitFor("parser-created equation rendered once", `String(document.readyState==='complete' && window.mathRenders?.length===1 && !!document.querySelector('#parsed-equation .katex'))`, "true")
		// Keep the promise reachable in this document while CDP awaits the worker.
		result := b.evaluateAwait(`window.mathWorkerCheck=(async()=>{
   const parsed=document.getElementById('parsed-equation');
   if(Array.from(parsed.childNodes).some(n=>n.nodeType===3&&n.textContent.trim()))throw Error('fallback text appended after typesetting');
   await ensureConversationRenderer();
   const fragment=await renderChatMarkdownAsync(('Paragraph without equations.\n\n').repeat(4000)+'Equation \\(w=3\\).',{});
   const root=document.getElementById('math-fragment');root.replaceChildren(fragment);
   if(!root.querySelector('ov-math .katex')||mathRenders.filter(r=>r.tex==='w=3').length!==1)throw Error('worker math did not survive sanitization and connection');
   if(mathObservers!==0||mathStats.queries!==1)throw Error('global math discovery returned');
   return 'pass';
  })()`)
		if result != "pass" {
			t.Fatal(result)
		}
	})
}

// Opt in: 30 paired runs of 500 animation frames take about nine minutes.
func TestBrowserPerformance_MathDiscovery(t *testing.T) {
	if os.Getenv("OPENVIBELY_MATH_PROFILE") != "1" {
		t.Skip("set OPENVIBELY_MATH_PROFILE=1 for the 30 x 500-frame profile")
	}
	server := mathDiscoveryServer(t, true, "")
	defer server.Close()
	runComposerFocusCDP(t, chatNavigationChromePath(t), server.URL, "math-discovery-profile", func(b *composerFocusCDP) {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
		defer cancel()
		b.ctx = ctx
		b.waitFor("page ready without loading KaTeX", `String(document.readyState==='complete' && mathAttempts===0 && !window.katex && mathObservers===0)`, "true")
		b.evaluate(`window.profileMathUpdates=async function(baseline){
   mathBaselineObserver.disconnect();
   if(baseline)mathBaselineObserver.observe(document.body,{childList:true,subtree:true});
   window.mathStats={queries:0,queryTime:0,discovery:0};const durations=[];
   const transcript=document.getElementById('math-transcript'),fragment=document.getElementById('math-fragment');
   for(let i=0;i<500;i++)await new Promise(resolve=>requestAnimationFrame(()=>{
    const start=performance.now(),p=document.createElement('p');p.textContent='Streaming update '+i;
    if(i%10===0)fragment.replaceChildren(p);else transcript.lastElementChild.replaceChildren(p);
    queueMicrotask(()=>{durations.push(performance.now()-start);resolve()});
   }));
   mathBaselineObserver.disconnect();durations.sort((a,b)=>a-b);return {...mathStats,p95:durations[Math.ceil(durations.length*.95)-1]};
  };window.mathResults={before:[],after:[]};'ok'`)
		for i := 0; i < 30; i++ {
			result := b.evaluateAwait(fmt.Sprintf(`(async()=>{for(const baseline of %s){const r=await profileMathUpdates(baseline);mathResults[baseline?'before':'after'].push(r)}return JSON.stringify(mathResults)})()`, map[bool]string{true: "[true,false]", false: "[false,true]"}[i%2 == 0]))
			t.Logf("pair %d: %s", i+1, result)
		}
		result := b.evaluate(`JSON.stringify(Object.fromEntries(Object.entries(mathResults).map(([key,runs])=>{const median=k=>{const values=runs.map(r=>r[k]).sort((a,b)=>a-b);return (values[14]+values[15])/2};return [key,{queries:runs.reduce((n,r)=>n+r.queries,0),queryTime:median('queryTime'),discovery:median('discovery'),p95:median('p95')}]})))`)
		t.Logf("median profile: %s", result)
		var stats map[string]struct {
			Queries                   int
			QueryTime, Discovery, P95 float64
		}
		if err := json.Unmarshal([]byte(result), &stats); err != nil {
			t.Fatal(err)
		}
		// Discovery includes entire observer/element callbacks, not just selectors.
		// Eliminating document queries alone does not meet the 90% reduction target.
		if stats["before"].Queries != 15000 || stats["after"].Queries != 0 || stats["before"].Discovery <= 0 || stats["after"].Discovery > stats["before"].Discovery*.1 || stats["after"].P95 > stats["before"].P95 {
			t.Fatalf("discovery acceptance failed: %s", result)
		}
	})
}
