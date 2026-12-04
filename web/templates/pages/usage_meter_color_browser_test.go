package pages

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_UsageMeterCompatibleColors(t *testing.T) {
	var rendered bytes.Buffer
	if err := layout.AccountUsageRail().Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	source := rendered.String()
	section := func(start, end string) string {
		a := strings.Index(source, start)
		if a < 0 {
			t.Fatalf("missing %s", start)
		}
		b := strings.Index(source[a:], end)
		if b < 0 {
			t.Fatalf("missing %s", end)
		}
		return source[a : a+b]
	}
	// Simulate a browser that cannot parse OKLCH, including inside custom properties.
	css := strings.ReplaceAll(section("<style>", "</style>"), "oklch(", "unsupported-color(") + "</style>"
	helpers := section("  const limits =", "  const nativePopover")
	renderer := section("  const providerLogoPaths", "  document.dispatchEvent(new CustomEvent(\"openvibely:usage-meter-ready")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!doctype html><html><head>`+css+`</head><body style="color:rgb(170,180,190)"><div id="meters"></div><script src="/static/model-provider-icons.js"></script><script>`+helpers+renderer+`
  for (const cls of ['rail-account','preview']) for (const style of ['logos','circle-dots','circle-dots-number','fill','bars']) {
   const host=document.createElement('div');host.className=cls;
   if(cls==='preview')host.setAttribute('data-meter-preview','');
   host.append(window.openVibelyUsageMeterPreview('openai',style));document.getElementById('meters').append(host);
  }
  function reconnectGeometryValid() {
   for(const provider of ['openai','anthropic','gemini','openvibely']) for(const style of ['logos','circle-dots','circle-dots-number','fill','bars']) {
    const account={provider,data:{limits:[
     {window_minutes:10080,used_percent:55,label:provider==='gemini'?'Gemini Models · weekly limit':'Weekly'},
     {window_minutes:provider==='openvibely'?1440:300,used_percent:58,label:provider==='gemini'?'Gemini Models · 5-hour session':'Daily'}
    ]}};
    const live=svgFor(account,style),offline=svgFor({...account,needsReauth:true},style);
    const logo=live.querySelector('g'), plain=offline.querySelector('g');
    if(offline.children.length!==1 || !plain || plain.getAttribute('transform')!==logo.getAttribute('transform') || plain.innerHTML!==logo.innerHTML) return provider+':'+style;
    if(plain.querySelectorAll('path').length===0) return 'missing logo '+provider;
   }
   return 'ok';
  }
  function paintsValid(color) {
   return Array.from(document.querySelectorAll('[fill^="var(--ov-usage-"],[stroke^="var(--ov-usage-"]')).every(el=>{
    const stroke=el.hasAttribute('stroke'), used=(el.getAttribute(stroke?'stroke':'fill')).includes('-used)');
    const s=getComputedStyle(el);
    return s[stroke?'stroke':'fill']===color && Number(s[stroke?'strokeOpacity':'fillOpacity'])===(used?.12:.75);
   });
  }
  </script></body></html>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chatNavigationChromePath(t), server.URL, "usage-meter-colors", func(b *composerFocusCDP) {
		b.waitFor("all providers preserve logos without usage graphics", `typeof reconnectGeometryValid === "function" ? reconnectGeometryValid() : "loading"`, "ok")
		b.waitFor("all meter styles rendered", `String(document.querySelectorAll('#meters svg').length)`, "10")
		b.waitFor("inherited compatible colors and separate opacity", `String(paintsValid('rgb(170, 180, 190)'))`, "true")
		b.evaluate(`document.body.style.color='rgb(70,80,90)';'light'`)
		b.waitFor("light text colors", `String(paintsValid('rgb(70, 80, 90)'))`, "true")
		b.evaluate(`document.documentElement.style.setProperty('--ov-text','#a04060');'custom'`)
		b.waitFor("imported theme text colors", `String(paintsValid('rgb(160, 64, 96)'))`, "true")
	})
}
