package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates"
)

func TestBrowserFunctional_SearchableMenu(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		fmt.Fprintf(w, `<!doctype html><script src="%s"></script>`, static.URL("panel-scroll.js"))
		if err := templates.MenuStyles().Render(r.Context(), w); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `<div class="ov-menu" id="panel">
			<div class="ov-menu-search"><input id="query"></div>
			<div class="ov-menu-scroll" id="results" style="height:70px">
				<button class="ov-menu-option ov-menu-choice" data-value="a" aria-current="true">One [A]</button>
				<button disabled>Two</button><button aria-disabled="true">Three</button>
				<div hidden><button>Four</button></div>
				<button class="ov-menu-option" data-value="b">Five [B]</button>
			</div><p id="empty" hidden>No matches</p>
		</div><button id="outside">Other control</button>
		<script>
		const menu = ovMenuController.searchable({search:query, list:results, options:()=>results.querySelectorAll('button'), empty});
		query.oninput = () => menu.filter();
		panel.onkeydown = e => { menu.keydown(e); };
		results.onclick = e => panel.dataset.chosen = e.target.dataset.value;
		menu.open();
		</script>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "searchable-menu", func(b *composerFocusCDP) {
		press := func(key string, code int, modifiers int) {
			for _, event := range []string{"rawKeyDown", "keyUp"} {
				b.call("Input.dispatchKeyEvent", map[string]any{"type": event, "key": key, "code": key, "windowsVirtualKeyCode": code, "modifiers": modifiers}, nil)
			}
		}
		b.waitFor("autofocus", `String(document.activeElement?.id)`, "query")
		press("Tab", 9, 0)
		b.waitFor("focus visible on selected row", `String(document.activeElement.dataset.value==='a' && getComputedStyle(document.activeElement).backgroundImage!=='none' && getComputedStyle(document.activeElement).outlineStyle==='none')`, "true")
		press("Tab", 9, 8)
		b.waitFor("reverse tab", `String(document.activeElement?.id)`, "query")
		press("ArrowUp", 38, 0)
		b.waitFor("wrap and reveal", `String(document.activeElement.dataset.value==='b' && results.scrollTop>0)`, "true")
		press("ArrowUp", 38, 0)
		b.waitFor("skip disabled and hidden", `document.activeElement.dataset.value`, "a")
		b.evaluate(`query.focus(); 'ready'`)
		b.typeText("Four")
		b.waitFor("a hidden group contributes no matches", `String(!empty.hidden && !menu.items().length)`, "true")
		b.evaluate(`query.select(); 'ready'`)
		b.typeText("[b]")
		press("Enter", 13, 0)
		b.waitFor("literal filter and activation", `panel.dataset.chosen`, "b")
		press("ArrowDown", 40, 0)
		b.evaluate(`menu.refresh(()=>{results.innerHTML=results.innerHTML; menu.filter()}); 'refreshed'`)
		b.waitFor("retain query and focused option", `query.value+document.activeElement.dataset.value`, "[b]b")
		b.evaluate(`menu.refresh(()=>{document.activeElement.remove(); menu.filter()}); 'removed'`)
		b.waitFor("missing result returns focus to search", `String(document.activeElement===query && !empty.hidden)`, "true")
		b.evaluate(`outside.focus(); menu.refresh(()=>menu.filter()); 'done'`)
		b.waitFor("unrelated focus stays put", `String(document.activeElement?.id)`, "outside")
	})
}
