package pages

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/web/static"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_DraftCatalogReconnect(t *testing.T) {
	runPage := isolatedFixturePages(t, chatNavigationChromePath(t), "draft-catalog")
	var initialPages fixtureMarkup
	for _, scenario := range []struct{ chat, remote, dirty, remembered, pending, pasted, agent bool }{
		{dirty: true}, {chat: true, dirty: true}, {remote: true}, {chat: true, remote: true},
		{remote: true, dirty: true}, {chat: true, remote: true, dirty: true},
		{remembered: true}, {chat: true, remembered: true}, {chat: true, dirty: true, pending: true},
		{remote: true, pasted: true}, {chat: true, remote: true, pasted: true},
		{remembered: true, pasted: true}, {chat: true, remembered: true, pasted: true},
		{remote: true, agent: true}, {remembered: true, agent: true},
	} {
		chat := scenario.chat
		t.Run(fmt.Sprint("chat=", chat, "/remote=", scenario.remote, "/dirty=", scenario.dirty, "/remembered=", scenario.remembered, "/pending=", scenario.pending, "/pasted=", scenario.pasted, "/agent=", scenario.agent), func(t *testing.T) {
			projects := []models.Project{{ID: "local-one", Name: "Foo"}, {ID: "r-1234567890abcdef-remote-one", Name: "Foo"}}
			initial := 0
			if scenario.remote {
				initial = 1
			}
			group := layout.SharedProject{ID: "__repo_1234567890abcdef", Name: "Foo", Members: []layout.SharedMember{{ID: projects[0].ID, Name: "Foo", Machine: "Local"}, {ID: projects[1].ID, Name: "Foo", Machine: "Remote"}}}
			var regrouped atomic.Bool
			page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path == "/wails/runtime.js" {
					w.Header().Set("Content-Type", "application/javascript")
					fmt.Fprint(w, `export const Window={};`)
					return
				}
				if r.URL.Path == "/ui/preferences" {
					w.WriteHeader(204)
					return
				}
				ctx := layout.WithUIPreferences(layout.WithDesktopMode(context.Background(), true), layout.UIPreferences{PinnedProjectIDs: []string{"local-one"}})
				if r.URL.Path == "/ui/project-catalog" {
					if !regrouped.Load() {
						_ = layout.ProjectCatalog(projects, projects[initial].ID).Render(ctx, w)
						return
					}
					_ = layout.ProjectCatalog(projects, "local-one").Render(layout.WithSharedProjects(ctx, []layout.SharedProject{group}), w)
					return
				}
				if r.URL.Path != "/tasks/new" && r.URL.Path != "/chat" {
					w.WriteHeader(204)
					return
				}
				if r.URL.Query().Get("model_options") != "" {
					if err := components.ComposerModelOptions(nil, "").Render(ctx, w); err != nil {
						t.Error(err)
					}
					return
				}
				if r.URL.Query().Get("agent_options") != "" {
					w.WriteHeader(204)
					return
				}
				if r.URL.Query().Get("project_id") == group.ID {
					if r.URL.Path == "/chat" {
						_ = SharedChat(projects, group.ID, nil, projects).Render(layout.WithSharedProjects(ctx, []layout.SharedProject{group}), w)
						return
					}
					ctx = templateui.WithProjectNames(ctx, projects)
					_ = NewTaskContent(&models.Project{ID: group.ID}, nil, nil, projects...).Render(ctx, w)
					return
				}
				if r.Header.Get("HX-Request") == "true" {
					owner := 0
					if r.URL.Query().Get("project_id") == projects[1].ID {
						owner = 1
					}
					if r.URL.Path == "/chat" {
						_ = SharedChatContent(nil, projects[owner].ID, projects[owner:owner+1]).Render(ctx, w)
						return
					}
					_ = NewTaskContent(&projects[owner], nil, nil, projects[owner]).Render(ctx, w)
					return
				}
				if chat {
					initialPages.serve(t, w, "chat/"+projects[initial].ID, ctx, SharedChat(projects, projects[initial].ID, nil, projects[initial:initial+1]))
				} else {
					initialPages.serve(t, w, "task/"+projects[initial].ID, ctx, NewTask(projects, &projects[initial], nil, []persistence.AgentTaskUIOption{{ID: "chosen-agent", Name: "Chosen Agent", Enabled: true, SelectableAsPrimary: true}}))
				}
			})
			var server *httptest.Server
			if chat {
				server = httptest.NewServer(page)
			} else {
				server = taskCatalogServer(t, page).Server
			}
			defer server.Close()
			path := "/tasks/new"
			if chat {
				path = "/chat"
			}
			runPage(t, server.URL+path+"?project_id="+projects[initial].ID, func(b *composerFocusCDP) {
				// The main content exposes composer APIs before the workspace and
				// sidebar scripts install the Details and server-change handlers.
				b.waitFor("page ready", `document.readyState`, "complete")
				b.waitFor("composer ready", `String(!!document.querySelector('[data-project-input]') && typeof window.restoreChatPendingAttachmentState === 'function')`, "true")
				b.waitFor("single-server picker hidden", `String(document.querySelector('[data-project-input]').getClientRects().length === 0)`, "true")
				if !chat {
					b.click("#task-details-opener")
					b.waitFor("Details panel open", `document.getElementById('task-details-opener').getAttribute('aria-expanded')`, "true")
					b.waitFor("single-server Details row hidden", `String(document.querySelector('[data-detail-property="destination_project"]').getClientRects().length === 0)`, "true")
				}
				if scenario.remembered {
					b.evaluate(`localStorage.setItem("ov.composer.destination.__repo_1234567890abcdef","r-1234567890abcdef-remote-one");"saved"`)
				}
				if scenario.agent {
					b.click(`#tab-details [data-detail-property="agent_definition_id"]`)
					b.click(`#task-property-picker [data-options="agent_definition_id"] button[data-value="chosen-agent"]`)
					b.waitFor("Agent selected", `document.querySelector('[data-draft-property="agent_definition_id"]').value`, "chosen-agent")
				}
				if scenario.dirty {
					b.evaluate(`document.querySelector('[name="message"]').value='keep this draft';'typed'`)
				}
				if scenario.pasted {
					b.evaluate(`var dt=new DataTransfer();dt.setData('text/plain','keep this pasted draft '.repeat(300));document.querySelector('[name="message"]').dispatchEvent(new ClipboardEvent('paste',{clipboardData:dt,bubbles:true,cancelable:true}));'pasted'`)
					b.waitFor("pasted card created with empty message", `String(document.querySelector('[data-pasted-text-cards]').children.length === 1 && document.querySelector('[name="message"]').value === '')`, "true")
				}
				attachmentCase := chat && !scenario.remote && scenario.dirty
				if attachmentCase {
					b.evaluate(`var f=document.getElementById('shared-chat-form');var k=f.dataset.attachmentStateKey;sessionStorage.setItem(k,JSON.stringify({sessionID:'draft-upload',projectID:'local-one',attachments:[{filename:'screenshot.png',size:12,media_type:'image/png',session_id:'draft-upload'}]}));window.restoreChatPendingAttachmentState(f);'attached'`)
				}
				if scenario.pending {
					b.evaluate(`var f=document.getElementById('shared-chat-form');var realFetch=window.fetch;window.fetch=function(url,options){if(String(url).startsWith('/chat/attachments?'))return new Promise(function(){});return realFetch(url,options)};var dt=new DataTransfer();dt.items.add(new File(['new file'],'second.txt',{type:'text/plain'}));var fi=f.querySelector('input[type=file]');fi.files=dt.files;fi.dispatchEvent(new Event('change'));'attached'`)
				}
				if scenario.pending {
					b.waitFor("upload pending before regrouping", `String(document.getElementById('shared-chat-form').dataset.destinationAttachmentsPending === 'true' && document.querySelector('#shared-chat-form [name="attachment_session_id"]').value === '')`, "true")
				}
				regrouped.Store(true)
				b.evaluate(`window.dispatchEvent(new Event('openvibely-servers-changed'));'sent'`)
				b.waitFor("picker updated", `String(document.querySelector('[data-project-input]').dataset.destinationScope==='__repo_1234567890abcdef' && !document.querySelector('[data-project-input]').parentElement.hidden)`, "true")
				b.waitFor("shared picker visible", `String(document.querySelector('[data-project-input]').getClientRects().length > 0)`, "true")
				if !chat {
					b.waitFor("shared Details row visible", `String(document.querySelector('[data-detail-property="destination_project"]').getClientRects().length > 0)`, "true")
				}
				expected := projects[0].ID
				if scenario.remembered {
					expected = projects[1].ID
				}
				if scenario.dirty || scenario.pasted || scenario.agent {
					expected = projects[initial].ID
				}
				b.waitFor("destination preserved or defaulted", fmt.Sprintf(`String(document.getElementById(document.querySelector('[data-project-input]').dataset.projectInput).value===%q)`, expected), "true")
				if scenario.dirty {
					b.waitFor("text preserved", `document.querySelector('[name="message"]').value`, "keep this draft")
				}
				if scenario.pasted {
					b.waitFor("pasted card preserved", `String(document.querySelector('[data-pasted-text-cards]').children.length === 1)`, "true")
					b.evaluate(`document.querySelector('[data-pasted-text-cards] .ov-paste-show').click();'expanded'`)
					b.waitFor("pasted content preserved", `String(document.querySelector('[name="message"]').value === 'keep this pasted draft '.repeat(300))`, "true")
				}
				if scenario.agent {
					b.waitFor("Agent preserved", `document.querySelector('[data-draft-property="agent_definition_id"]').value`, "chosen-agent")
					b.waitFor("Agent label preserved", `document.querySelector('#tab-details [data-detail-property="agent_definition_id"] [data-property-label]').textContent`, "Chosen Agent")
				}
				if scenario.remote && scenario.dirty {
					b.evaluate(`window.originalCatalogFetch=window.fetch;window.fetch=async function(url,opts){var response=await window.originalCatalogFetch(url,opts);if(String(url).startsWith('/tasks/new?project_id=')){var doc=new DOMParser().parseFromString(await response.text(),'text/html');doc.querySelectorAll('[data-value="r-1234567890abcdef-remote-one"]').forEach(function(el){el.remove()});return new Response(doc.documentElement.outerHTML,{status:200});}return response;};window.openVibelySharedProjects.__repo_1234567890abcdef=['local-one'];window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'disconnected'`)
					if chat {
						b.waitFor("offline destination blocks sending", `String(document.querySelector('form[data-destination-offline="true"]')?.querySelector('[id$="-primary-action"] button[type="submit"]').disabled)`, "true")
						b.waitFor("offline label", `String(document.querySelector('[data-project-input] .chat-custom-select-label').textContent.includes('Offline'))`, "true")
						b.waitFor("offline draft preserved", `document.querySelector('[name="message"]').value`, "keep this draft")
					} else {
						b.waitFor("fallback to Local", `document.getElementById("new-task-project").value`, projects[0].ID)
						b.waitFor("draft preserved", `document.querySelector('[name="message"]').value`, "keep this draft")
					}

					b.evaluate(`window.fetch=window.originalCatalogFetch;window.openVibelySharedProjects.__repo_1234567890abcdef=['local-one','r-1234567890abcdef-remote-one'];window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'reconnected'`)
					b.waitFor("reconnected destination enables sending", `String(document.querySelector('form[data-destination-offline="false"]')?.querySelector('[id$="-primary-action"] button[type="submit"]').disabled === false)`, "true")
					want := projects[0].ID
					if chat {
						want = projects[1].ID
					}
					b.waitFor("available destination remains selected", `document.getElementById(document.querySelector('[data-project-input]').dataset.projectInput).value`, want)
				}
				if attachmentCase {
					b.waitFor("attachment stays with Local", `String(!!sessionStorage.getItem('openvibely-chat-attachments-local-one') && !sessionStorage.getItem('openvibely-chat-attachments-__repo_1234567890abcdef'))`, "true")
					b.call("Page.navigate", map[string]any{"url": server.URL + "/chat?project_id=" + group.ID}, nil)
					b.waitFor("attachment restored after reopening", `String(!!document.querySelector('#shared-chat-form[data-attachment-state-key="openvibely-chat-attachments-local-one"] [data-pending-attachment-filename="screenshot.png"]'))`, "true")
				}
				if !chat {
					b.waitFor("details updated", `String(!document.querySelector('[data-detail-property="destination_project"]').hidden && document.querySelector('[data-detail-property="destination_project"] span').textContent==='Server')`, "true")
				}
			})
		})
	}
}
