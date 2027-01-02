package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/web/static"
)

func TestBrowserComponent_TranscriptWheelAndPrependInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<!doctype html><div data-chat-transcript id="task-thread-messages" style="height:500px;width:600px;overflow:auto"><div id="spacer" style="height:10000px"></div><div id="tool" style="position:fixed;left:20px;top:20px;width:100px;height:100px;overflow:auto"><div style="height:2000px">nested</div></div></div><script src="%s"></script><script>
 document.dispatchEvent(new Event('htmx:afterSwap'));
 const m=document.getElementById('task-thread-messages');m.scrollTop=1000;
 window.events=[];
 m.addEventListener('wheel',e=>events.push({trusted:e.isTrusted,cancelled:e.defaultPrevented,dy:e.deltaY,top:m.scrollTop}));
 window.ready=true;
 </script>`, static.URL("chat-virtual-list.js"))
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "transcript-wheel", func(c *composerFocusCDP) {
		c.waitFor("wheel fixture", "String(window.ready)", "true")
		for i := 0; i < 20; i++ {
			if i == 5 {
				c.evaluate(`document.getElementById('spacer').style.height='11000px';m.scrollTop+=1000;'ok'`)
			}
			c.wheel("#task-thread-messages", -2.4)
			c.waitFor("synchronous trusted wheel", fmt.Sprintf(`String(events.length===%d && events.every(e=>e.trusted && e.cancelled))`, i+1), "true")
		}
		if got := c.evaluate(`String(Math.abs(m.scrollTop-(2000+events.reduce((n,e)=>n+e.dy,0)))<=1)`); got != "true" {
			t.Fatalf("wheel movement lost across prepend: %s", c.evaluate(`JSON.stringify({top:m.scrollTop,events})`))
		}
		c.evaluate(`window.outer=m.scrollTop;document.getElementById('tool').scrollTop=100;events=[];'ok'`)
		c.wheel("#tool", 40)
		c.waitFor("nested movement", `String(document.getElementById('tool').scrollTop>100)`, "true")
		if got := c.evaluate(`String(events.length>0 && events.every(e=>e.trusted && !e.cancelled) && m.scrollTop===outer)`); got != "true" {
			t.Fatal("nested wheel intercepted or moved transcript")
		}
	})
}
