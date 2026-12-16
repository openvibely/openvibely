package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_TaskScrollPaneIsolation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><body>`)
		for _, id := range []string{"left", "right"} {
			fmt.Fprintf(w, `<section id="task-thread-view" data-task-id="%s"><div id="task-thread-messages" data-scroll-intent-scope="%s" style="height:100px;overflow:auto"><div style="height:1000px">Messages</div><img data-chat-attachment-image="true"></div><button data-chat-latest-message data-messages-id="task-thread-messages" data-tracker-key="scrollTracker_task-thread-messages">Latest</button></section>`, id, id)
		}
		if err := components.ChatAutoScrollScript().Render(r.Context(), w); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `<script>
   window.left=document.querySelector('[data-task-id=left] #task-thread-messages');
   window.right=document.querySelector('[data-task-id=right] #task-thread-messages');
   window.lt=resolveScrollTracker('scrollTracker_task-thread-messages',left);
   window.rt=resolveScrollTracker('scrollTracker_task-thread-messages',right);
   </script></body>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "task-scroll-pane-isolation", func(b *composerFocusCDP) {
		b.waitFor("separate trackers remain on own elements", `String(window.lt && window.rt && lt!==rt && lt.element===left && rt.element===right)`, "true")
		b.evaluate(`lt.userScrolledUp=true;rt.userScrolledUp=true;markChatSendScrollIntent('task-thread-messages','right');'sent'`)
		b.waitFor("send pins only destination", `String(lt.userScrolledUp && !rt.userScrolledUp && hasChatSendScrollIntent('task-thread-messages','right') && !hasChatSendScrollIntent('task-thread-messages','left'))`, "true")
		b.waitFor("separate latest-message controls", `String(Object.values(_chatLatestMessageControllers).filter(c=>c.messages===left||c.messages===right).length===2)`, "true")
		b.evaluate(`window.scrollCalls=[];chatAutoScroll.scrollToBottom=(el)=>scrollCalls.push(el);bindAttachmentImageSmartScroll(right,'scrollTracker_task-thread-messages',rt);right.querySelector('img').dispatchEvent(new Event('load'));'loaded'`)
		b.waitFor("attachment loads scroll owning transcript", `String(scrollCalls.length>0 && scrollCalls.every(el=>el===right))`, "true")
		b.evaluate(`left.parentElement.remove();installChatLatestMessageButtons();'closed'`)
		b.waitFor("closing left retains right control", `String(Object.values(_chatLatestMessageControllers).length===1 && Object.values(_chatLatestMessageControllers)[0].messages===right && rt.element===right)`, "true")
	})
}
