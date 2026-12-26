package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_AutomationBreadcrumbShortcuts(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, mode := range []string{"live", "edit"} {
		t.Run(mode, func(t *testing.T) {
			var lists atomic.Int32
			suffix := ""
			if mode == "edit" {
				suffix = "/builder"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/breadcrumb-selectors/automations" {
					lists.Add(1)
					items := []models.BreadcrumbSelectorItem{}
					for _, id := range []string{"a", "b", "c"} {
						items = append(items, models.BreadcrumbSelectorItem{ID: id, Name: id, URL: "/automations/" + id + suffix + "?project_id=p"})
					}
					_ = components.BreadcrumbSelectorResults("Automation", r.URL.Query().Get("current_id"), items, false, false, "project-1").Render(r.Context(), w)
					return
				}
				if !strings.HasPrefix(r.URL.Path, "/automations/") {
					http.NotFound(w, r)
					return
				}
				id := strings.Split(r.URL.Path, "/")[2]
				fmt.Fprint(w, `<!doctype html><html><body><script>window.openVibelyNavigate=async function(url){var html=await (await fetch(url)).text();var doc=new DOMParser().parseFromString(html,'text/html');document.querySelector('nav').replaceWith(doc.querySelector('nav'));history.pushState({},'',url);document.dispatchEvent(new CustomEvent('htmx:afterSwap'));};</script>`)
				var c templ.Component = automationBreadcrumb("p", id, id, "", false)
				if mode == "edit" {
					c = automationEditableBreadcrumb("p", id, id)
				}
				_ = layout.ConfirmationDialog().Render(r.Context(), w)
				_ = c.Render(r.Context(), w)
				fmt.Fprint(w, `<textarea id="editor"></textarea></body></html>`)
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/automations/a"+suffix+"?project_id=p", "automation-shortcuts-"+mode, func(b *composerFocusCDP) {
				b.waitFor("automation page ready", `String(document.readyState === 'complete' && !!document.querySelector('[data-breadcrumb-selector-button]') && !!document.getElementById('editor'))`, "true")
				key := func(code string) {
					b.evaluate(`document.activeElement.dispatchEvent(new KeyboardEvent('keydown',{code:'` + code + `',key:'` + code + `',shiftKey:true,metaKey:/Mac|iPhone|iPad/.test(navigator.platform),ctrlKey:!/Mac|iPhone|iPad/.test(navigator.platform),bubbles:true,cancelable:true}));'sent'`)
				}

				b.waitFor("remaining shortcut hints", `String((function(){var button=document.querySelector('[data-breadcrumb-selector-button]');return button.title.includes('Last visited (') && button.title.includes(/Mac|iPhone|iPad/.test(navigator.platform)?'Previous (⌘⇧,)':'Previous (Ctrl+Shift+,)') && button.title.includes(/Mac|iPhone|iPad/.test(navigator.platform)?'Next (⌘⇧.)':'Next (Ctrl+Shift+.)') && button.getAttribute('aria-keyshortcuts').includes('Shift+,')})())`, "true")
				// Both directions belong to project tabs, even with a breadcrumb present.
				for _, code := range []string{"ArrowLeft", "ArrowRight"} {
					b.waitFor("breadcrumb leaves project shortcut unhandled", `String((function(){var e=new KeyboardEvent('keydown',{code:'`+code+`',key:'`+code+`',shiftKey:true,metaKey:/Mac|iPhone|iPad/.test(navigator.platform),ctrlKey:!/Mac|iPhone|iPad/.test(navigator.platform),bubbles:true,cancelable:true});document.body.dispatchEvent(e);return !e.defaultPrevented})())`, "true")
				}
				key("Period")
				b.waitFor("visit B", `location.pathname`, "/automations/b"+suffix)
				key("Comma")
				b.waitFor("return to A", `location.pathname`, "/automations/a"+suffix)
				b.evaluate(`document.getElementById('editor').focus();'ready'`)
				key("Period")
				key("KeyL")
				b.waitFor("editor does not navigate", `location.pathname`, "/automations/a"+suffix)
				b.evaluate(`var menu=document.createElement('div');menu.setAttribute('data-automation-live-menu','');menu.innerHTML='<button id="menu-action">Action</button>';document.body.appendChild(menu);document.getElementById('menu-action').focus();'ready'`)
				key("KeyL")
				b.waitFor("menu does not navigate", `location.pathname`, "/automations/a"+suffix)
				b.evaluate(`menu.remove();document.querySelector('[data-breadcrumb-selector-button]').focus();'ready'`)
				if mode == "edit" {
					b.evaluate(`var builder=document.createElement('div');builder.setAttribute('data-automation-yaml-builder','');builder.hasUnsavedAutomationChanges=()=>true;document.body.appendChild(builder);'ready'`)
					key("Period")
					b.waitFor("dirty edit asks before leaving", `String(document.getElementById("app_confirm_modal").open)`, "true")
					b.cancelAppConfirmation()
					b.waitFor("cancel closes dialog", `String(document.getElementById("app_confirm_modal").open)`, "false")
					b.waitFor("cancel preserves page", `location.pathname`, "/automations/a"+suffix)
				}
				key("KeyL")
				if mode == "edit" {
					b.waitFor("discard dialog", `String(document.getElementById("app_confirm_modal").open)`, "true")
					b.click(`#app_confirm_modal [data-confirm-accept]`)
				}
				b.waitFor("last visited B", `location.pathname`, "/automations/b"+suffix)
				b.evaluate(`document.querySelector('[data-automation-yaml-builder]')?.remove();'ready'`)
				key("KeyL")
				b.waitFor("last visited toggles to A", `location.pathname`, "/automations/a"+suffix)
				if lists.Load() != 1 {
					t.Fatal("breadcrumb cycling should fetch its list once")
				}

			})
		})
	}
}

func TestBrowserFunctional_AutomationNodeProjectShortcuts(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	projects := []models.Project{{ID: "a", Name: "A"}, {ID: "b", Name: "B"}, {ID: "c", Name: "C"}}
	candidate := models.AutomationDraftCandidate{
		SchemaVersion: 1, Name: "Review", AutomationType: "custom", AdapterKey: "custom",
		Nodes: []models.AutomationDraftNode{{Key: "review", Name: "Review", Type: models.AutomationNodeAgentTask, Role: "task", Position: &models.AutomationDraftPoint{X: 100, Y: 50}}},
	}
	page := models.AutomationBuilderPage{AutomationID: "review", Source: "edit", Result: models.AutomationDraftResult{Candidate: candidate}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/wails/runtime.js":
			w.Header().Set("Content-Type", "text/javascript")
			fmt.Fprint(w, `export const Window = {};`)
		case "/automations/review/builder":
			pins := []string{"a", "b", "c"}
			if r.URL.Query().Has("single") {
				pins = pins[:1]
			}
			ctx := layout.WithUIPreferences(layout.WithDesktopMode(r.Context(), true), layout.UIPreferences{PinnedProjectIDs: pins})
			if err := AutomationBuilder(projects, "a", page).Render(ctx, w); err != nil {
				t.Error(err)
			}
		case "/tasks":
			fmt.Fprint(w, `<div>Tasks</div>`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	for _, tc := range []struct {
		modifier, key, project string
		x                      int
	}{
		{"ctrl", "ArrowRight", "b", 100}, {"ctrl", "ArrowLeft", "c", 100},
		{"meta", "ArrowRight", "b", 100}, {"meta", "ArrowLeft", "c", 100},
		{"alt", "ArrowRight", "a", 100}, {"plain", "ArrowRight", "a", 110}, {"plain", "ArrowLeft", "a", 90},
	} {
		for _, single := range []bool{false, true} {
			if single && tc.project == "a" {
				continue
			}
			t.Run(fmt.Sprintf("%s-%s/single=%t", tc.modifier, tc.key, single), func(t *testing.T) {
				url := server.URL + "/automations/review/builder?project_id=a"
				tabs, want := "abc", tc.project
				if single {
					url += "&single"
					tabs, want = "a", "a"
				}
				runComposerFocusCDP(t, chrome, url, "automation-node", func(b *composerFocusCDP) {
					b.waitFor("clean graph and visible project tabs", `String(document.readyState === 'complete' && document.querySelector('#automation-builder')?.hasUnsavedAutomationChanges?.() === false && Array.from(document.querySelectorAll('[data-project-tab]')).filter(t=>t.getClientRects().length).map(t=>t.dataset.projectTab).join(''))`, tabs)
					got := b.evaluate(fmt.Sprintf(`(function(){
						const builder=document.querySelector('#automation-builder'), node=builder.querySelector('.automation-draft-node');
						const selector=document.querySelector('#project-selector'), field=builder.querySelector('[name=candidate_json]');
						function state(){
							const pos=JSON.parse(field.value).nodes[0].position;
							return [node.getAttribute('transform'),pos.x,pos.y,builder.hasUnsavedAutomationChanges()].join(',');
						}
						node.focus();
						if(document.activeElement!==node || selector.value!=='a') return 'wrong initial focus or project';
						window.switches=[];
						window.prompts=0;
						window.openVibelyConfirm=()=>{window.prompts++;return Promise.resolve(false)};
						selector.addEventListener('change',()=>window.switches.push(selector.value+':'+state()),true);
						const mod=%q,key=%q;
						const e=new KeyboardEvent('keydown',{key,code:key,bubbles:true,cancelable:true,ctrlKey:mod==='ctrl',metaKey:mod==='meta',altKey:mod==='alt',shiftKey:mod==='ctrl'||mod==='meta'});
						node.dispatchEvent(e);
						return state()+','+e.defaultPrevented;
					})()`, tc.modifier, tc.key))
					state := fmt.Sprintf("translate(%d 50),%d,50,%t", tc.x, tc.x, tc.x != 100)
					if expected := fmt.Sprintf("%s,%t", state, want != "a" || tc.modifier == "plain"); got != expected {
						t.Fatalf("after keydown got %q, want %q", got, expected)
					}
					changes := ""
					if want != "a" {
						changes = want + ":" + state
					}
					b.waitFor("selected project", `document.querySelector('[data-project-tab][aria-selected=true]')?.dataset.projectTab`, want)
					if got := b.evaluate(`window.switches.join('|')+','+window.prompts`); got != changes+",0" {
						t.Fatalf("switches and prompts = %q, want %q", got, changes+",0")
					}
				})
			})
		}
	}
}
