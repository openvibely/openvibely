package pages

import (
	"net/http"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserComponent_ModalInitialFocusKeepsCloseKeyboardAccessible(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := fragmentFixture(t, templ.Join(
		layout.ModalInitialFocus(),
		templ.Raw(`<button id="open" onclick="editor.showModal()">Open editor</button>`),
		components.InspectorDialog("editor", "Edit goal"),
		templ.Raw(`<dialog id="input-dialog"><button class="ov-modal-close">Close</button><h3>Input editor</h3><input autofocus></dialog>`),
	), http.NotFoundHandler())
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL, "modal-initial-focus", func(browser *composerFocusCDP) {
		for i := 0; i < 2; i++ {
			browser.click("#open")
			browser.waitFor("initial heading focus", `String(document.activeElement === document.querySelector('#editor h3'))`, "true")
			// Shift+Tab from the heading reaches the X preceding it in DOM order.
			browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Tab", "code": "Tab", "windowsVirtualKeyCode": 9, "modifiers": 8}, nil)
			browser.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Tab", "code": "Tab", "windowsVirtualKeyCode": 9, "modifiers": 8}, nil)
			browser.waitFor("keyboard close focus", `String(document.activeElement === document.querySelector('#editor .ov-modal-close') && document.activeElement.matches(':focus-visible'))`, "true")
			browser.pressEnter()
			browser.waitFor("editor closed", `String(!editor.open && document.activeElement===document.getElementById('open'))`, "true")
		}
		browser.evaluate(`document.getElementById('input-dialog').showModal(); 'opened'`)
		browser.waitFor("explicit autofocus preserved", `String(document.activeElement === document.querySelector('#input-dialog input'))`, "true")
	})
}
