package pages

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_MenuBackdropCornersAndKeyboard(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path != "/chat" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				content := components.ChatInputForm(components.ChatInputFormConfig{FormID: "picker-form", InputID: "picker-message", TargetID: "messages", PostEndpoint: "/chat/send", ProjectID: "project", ShowModelSelector: true, Agents: []models.LLMConfig{{ID: "model", Name: "Test model", Provider: models.ProviderOpenAI, Model: "test"}}, SelectedAgentID: "model"})
				var page bytes.Buffer
				if err := layout.Base("Backdrop", nil, "project").Render(templ.WithChildren(r.Context(), content), &page); err != nil {
					t.Error(err)
				}
				html := page.String()
				if legacy {
					html = strings.Replace(html, "<head>", `<head><script>delete HTMLElement.prototype.showPopover; delete HTMLElement.prototype.hidePopover;</script>`, 1)
				}
				fmt.Fprint(w, html)
			}))
			defer server.Close()
			runComposerFocusCDP(t, chatNavigationChromePath(t), server.URL+"/chat", "backdrop-corners-keyboard", func(b *composerFocusCDP) {
				b.waitFor("ready", `String(!!window.ovModelPicker && document.readyState==='complete')`, "true")
				// Put a real pointer control beneath a menu, including its transparent corners.
				b.evaluate(`document.body.insertAdjacentHTML('beforeend','<button id="corner-under" style="position:fixed;left:80px;top:80px;width:260px;height:160px;z-index:9990;cursor:pointer" onclick="window.cornerActivated=true">Background</button><div id="corner-menu" class="dropdown dropdown-open" style="position:fixed;left:100px;top:100px;z-index:9991"><ul class="dropdown-content ov-menu" data-menu-content style="position:fixed;left:100px;top:100px;width:200px;height:100px;visibility:visible;opacity:1;border-radius:12px"><li><button id="corner-action" onclick="window.menuActivated=true">Action</button></li></ul></div>');'ready'`)
				b.waitFor("backdrop", `String(!!document.querySelector('#ov-menu-backdrop')?.getClientRects().length)`, "true")
				for _, radius := range []string{"12px", "30% / 40%"} {
					b.evaluate(`document.querySelector('#corner-menu ul').style.borderRadius='` + radius + `';'radius'`)
					for _, point := range [][2]int{{101, 101}, {299, 101}, {101, 199}, {299, 199}} {
						b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": point[0], "y": point[1]}, nil)
						b.waitFor("rounded corner blocks hover", fmt.Sprintf(`String(!document.getElementById('corner-under').matches(':hover') && !!document.elementFromPoint(%d,%d).closest('#ov-menu-backdrop') && getComputedStyle(document.elementFromPoint(%d,%d)).cursor==='default')`, point[0], point[1], point[0], point[1]), "true")
					}
				}
				b.click(`#corner-action`)
				b.waitFor("menu interior receives clicks", `String(!!window.menuActivated && !window.cornerActivated)`, "true")
				// Another visible menu overlapping a rounded corner must remain interactive.
				b.evaluate(`document.body.insertAdjacentHTML('beforeend','<div id="overlap-menu" class="dropdown dropdown-open" style="position:fixed;z-index:9992"><ul class="dropdown-content ov-menu" data-menu-content style="position:fixed;left:90px;top:90px;width:60px;height:60px;visibility:visible;opacity:1;border-radius:0"><li><button id="overlap-action">Other</button></li></ul></div>');'overlap'`)
				b.waitFor("overlapping surfaces stay exposed", `String(!!document.elementFromPoint(101,101).closest('#overlap-menu'))`, "true")
				b.evaluate(`document.getElementById('overlap-menu').remove();document.getElementById('corner-menu').remove();document.getElementById('corner-under').remove();window.ovModelPicker.open(document.querySelector('.chat-model-select'));'model'`)
				b.waitFor("model open", `String(!document.getElementById('conversation-model-picker').hidden)`, "true")
				// Finishing the favorites load re-renders the rows captured below.
				b.waitFor("favorites loaded", `String(!document.getElementById('conversation-model-picker').hasAttribute('aria-busy'))`, "true")
				b.evaluate(`document.getElementById('conversation-model-picker').insertAdjacentHTML('afterend','<button id="keyboard-background">Background action</button>');'background'`)
				tab := func(reverse bool) {
					modifiers := 0
					if reverse {
						modifiers = 8
					}
					b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Tab", "code": "Tab", "windowsVirtualKeyCode": 9, "modifiers": modifiers}, nil)
					b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Tab", "code": "Tab", "windowsVirtualKeyCode": 9, "modifiers": modifiers}, nil)
				}
				for _, provider := range []bool{false, true} {
					if provider {
						b.click(`#conversation-model-picker .ov-mp-provider`)
					}
					b.evaluate(`window.menuTabs=Array.from(document.querySelectorAll('#conversation-model-picker input,#conversation-model-picker button')).filter(el=>el.tabIndex>=0&&!el.disabled&&el.getClientRects().length&&getComputedStyle(el).visibility==='visible');window.menuTabs.at(-1).focus();'last'`)
					tab(false)
					b.waitFor("Tab wraps to first menu control", `String(document.activeElement===window.menuTabs[0] && !document.getElementById('conversation-model-picker').hidden)`, "true")
					tab(true)
					b.waitFor("Shift+Tab wraps to last menu control", `String(document.activeElement===window.menuTabs.at(-1))`, "true")
				}
				// Escape dismisses the model picker and restores the composer trigger.
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape"}, nil)
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape"}, nil)
				b.waitFor("Escape releases boundary and restores focus", `String(document.getElementById('conversation-model-picker').hidden && !document.querySelector('#ov-menu-backdrop')?.getClientRects().length && document.activeElement===document.querySelector('.chat-model-select'))`, "true")
				b.click(`#keyboard-background`)
				b.waitFor("background focus works after dismissal", `String(document.activeElement.id==='keyboard-background')`, "true")
			})

		})
	}
}

func TestBrowserFunctional_AutomationMenuOpeningClickSurvivesReleasePaint(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path != "/automations" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				cards := []models.AutomationCard{{Automation: models.Automation{ID: "menu-card", Name: "Menu automation", LifecycleState: models.AutomationActive}}}
				var page bytes.Buffer
				if err := AutomationsPage(nil, "project", cards, false).Render(r.Context(), &page); err != nil {
					t.Error(err)
				}
				html := page.String()
				if legacy {
					html = strings.Replace(html, "<head>", `<head><script>delete HTMLElement.prototype.showPopover; delete HTMLElement.prototype.hidePopover;</script>`, 1)
				}
				fmt.Fprint(w, html)
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/automations", "automation-menu-release", func(b *composerFocusCDP) {
				b.waitFor("ready", `String(!!window.ovMenuBackdrop && document.readyState==='complete')`, "true")
				// Split release and click across paints, as can happen in a desktop
				// WebView. Hit-test the eventual click instead of dispatching directly
				// to the trigger, which would hide backdrop interception.
				b.evaluate(`window.menuTrigger=document.querySelector('[data-automation-card-action] [data-menu-dropdown] > button'); menuTrigger.scrollIntoView(); menuTrigger.dispatchEvent(new PointerEvent('pointerdown',{bubbles:true,button:0,buttons:1})); menuTrigger.dispatchEvent(new MouseEvent('mousedown',{bubbles:true,button:0,buttons:1})); menuTrigger.focus(); menuTrigger.dispatchEvent(new PointerEvent('pointerup',{bubbles:true,button:0})); 'released'`)
				b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('painted'))))`)
				b.waitFor("focus alone leaves menu closed", `String(getComputedStyle(menuTrigger.parentElement.querySelector('[data-menu-content]')).visibility==='hidden')`, "true")
				b.waitFor("opening click still hits trigger", `String((()=>{const r=menuTrigger.getBoundingClientRect();return menuTrigger.contains(document.elementFromPoint(r.x+r.width/2,r.y+r.height/2));})())`, "true")
				b.evaluate(`(()=>{const r=menuTrigger.getBoundingClientRect();document.elementFromPoint(r.x+r.width/2,r.y+r.height/2).dispatchEvent(new MouseEvent('click',{bubbles:true,cancelable:true}));return 'clicked';})()`)
				b.waitFor("menu remains open with backdrop", `String(getComputedStyle(menuTrigger.parentElement.querySelector('[data-menu-content]')).visibility==='visible' && !!document.querySelector('#ov-menu-backdrop')?.getClientRects().length)`, "true")
				b.clickMenuBackdrop(`[data-automation-card-action] [data-menu-dropdown] > button`)
				b.waitFor("outside click dismisses menu", `String(getComputedStyle(menuTrigger.parentElement.querySelector('[data-menu-content]')).visibility==='hidden')`, "true")
				b.click(`[data-automation-card-action] [data-menu-dropdown] > button`)
				b.click(`[data-automation-card-delete="menu-card"]`)
				b.waitFor("menu action works", `String(document.getElementById('delete-automation-card-modal').open)`, "true")
			})
		})
	}
}

func TestBrowserFunctional_CardMenuOpeningClickSurvivesReleasePaint(t *testing.T) {
	runPage := isolatedFixturePages(t, chatNavigationChromePath(t), "automation-menu-release")
	channels := defaultChannelsSettingsView("project")
	channels.HasGitHubChannel = true
	cases := []struct {
		name    string
		content templ.Component
	}{
		{"agents", AgentsContent([]models.Agent{{ID: "agent", Name: "Planner", Enabled: true}}, nil)},
		{"skills", SkillsContent([]SkillCard{{Handle: "skill", Name: "Skill", Scope: "project", Enabled: true}}, true)},
		{"alerts", AlertsContent([]models.AlertSummary{{ID: "alert", Title: "Alert"}}, "project", 1)},
		{"channels", SettingsContent(channels)},
	}
	for _, tc := range cases {
		for _, legacy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/legacy=%t", tc.name, legacy), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if static.ServeAsset(w, r) {
						return
					}
					if r.URL.Path != "/automations" {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					var page bytes.Buffer
					if err := layout.Base("Menus", nil, "project").Render(templ.WithChildren(r.Context(), tc.content), &page); err != nil {
						t.Error(err)
					}
					html := page.String()
					if legacy {
						html = strings.Replace(html, "<head>", `<head><script>delete HTMLElement.prototype.showPopover; delete HTMLElement.prototype.hidePopover;</script>`, 1)
					}
					fmt.Fprint(w, html)
				}))
				defer server.Close()
				runPage(t, server.URL+"/automations", func(b *composerFocusCDP) {
					b.waitFor("ready", `String(!!window.ovMenuBackdrop && document.readyState==='complete')`, "true")
					// Split release and click across paints, as can happen in a desktop
					// WebView. Hit-test the eventual click instead of dispatching directly
					// to the trigger, which would hide backdrop interception.
					b.evaluate(`window.menuTrigger=document.querySelector('[data-menu-dropdown] > button'); menuTrigger.scrollIntoView(); menuTrigger.dispatchEvent(new PointerEvent('pointerdown',{bubbles:true,button:0,buttons:1})); menuTrigger.dispatchEvent(new MouseEvent('mousedown',{bubbles:true,button:0,buttons:1})); menuTrigger.focus(); menuTrigger.dispatchEvent(new PointerEvent('pointerup',{bubbles:true,button:0})); 'released'`)
					b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('painted'))))`)
					b.waitFor("focus alone leaves menu closed", `String(getComputedStyle(menuTrigger.parentElement.querySelector('[data-menu-content]')).visibility==='hidden')`, "true")
					b.waitFor("opening click still hits trigger", `String((()=>{const r=menuTrigger.getBoundingClientRect();return menuTrigger.contains(document.elementFromPoint(r.x+r.width/2,r.y+r.height/2));})())`, "true")
					b.evaluate(`window.menuCard=menuTrigger.closest('.card'); window.closedCardBorder=menuCard && getComputedStyle(menuCard).borderColor; 'captured'`)
					b.evaluate(`(()=>{const r=menuTrigger.getBoundingClientRect();document.elementFromPoint(r.x+r.width/2,r.y+r.height/2).dispatchEvent(new MouseEvent('click',{bubbles:true,cancelable:true}));return 'clicked';})()`)
					b.waitFor("menu remains open with backdrop", `String(getComputedStyle(menuTrigger.parentElement.querySelector('[data-menu-content]')).visibility==='visible' && !!document.querySelector('#ov-menu-backdrop')?.getClientRects().length)`, "true")
					b.waitFor("open menu retains card highlight without pointer hover", `String(!menuCard || !menuCard.classList.contains('hover:border-primary/40') || getComputedStyle(menuCard).borderColor!==closedCardBorder)`, "true")
					b.clickMenuBackdrop(`[data-menu-dropdown] > button`)
					b.waitFor("outside click dismisses menu", `String(getComputedStyle(menuTrigger.parentElement.querySelector('[data-menu-content]')).visibility==='hidden')`, "true")
					b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 0, "y": 0}, nil)
					b.waitFor("closed menu restores card border", `String(!menuCard || getComputedStyle(menuCard).borderColor===closedCardBorder)`, "true")
					for _, key := range []struct {
						key, code string
						virtual   int
					}{{"Enter", "Enter", 13}, {" ", "Space", 32}} {
						b.evaluate(`menuTrigger.focus(); 'focused'`)
						for _, opening := range []bool{true, false} {
							text := key.key
							if key.key == "Enter" {
								text = "\r"
							}
							b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": key.key, "code": key.code, "text": text, "windowsVirtualKeyCode": key.virtual}, nil)
							b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": key.key, "code": key.code, "windowsVirtualKeyCode": key.virtual}, nil)
							b.waitFor(fmt.Sprintf("%s toggles menu to %t", key.code, opening), `menuTrigger.getAttribute('aria-expanded')`, fmt.Sprint(opening))
						}
					}
					b.click(`[data-menu-dropdown] > button`)
					b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape"}, nil)
					b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape"}, nil)
					b.waitFor("Escape closes without focus reopening", `String(menuTrigger.getAttribute('aria-expanded')==='false' && document.activeElement===menuTrigger && getComputedStyle(menuTrigger.parentElement.querySelector('[data-menu-content]')).visibility==='hidden')`, "true")
					b.click(`[data-menu-dropdown] > button`)
					b.evaluate(`window.menuAction=menuTrigger.parentElement.querySelector('[data-menu-content] button:not([disabled]), [data-menu-content] a'); menuAction.id='tested-menu-action'; menuAction.addEventListener('click',event=>{event.preventDefault();event.stopImmediatePropagation();window.menuActionClicked=true;},true); 'armed'`)
					b.click(`#tested-menu-action`)
					b.waitFor("menu action receives click", `String(window.menuActionClicked===true)`, "true")
				})
			})
		}
	}
}
