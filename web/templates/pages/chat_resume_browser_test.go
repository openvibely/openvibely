package pages

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_SharedChatResumesSelectedConversation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, mode := range []string{"local", "remote", "empty", "switch", "reconnect", "draft"} {
		t.Run(mode, func(t *testing.T) {
			const groupID = "__repo_1234567890abcdef"
			const remoteID = "r-1234567890abcdef-remote-one"
			projects := []models.Project{{ID: "local-one", Name: "Project"}, {ID: remoteID, Name: "Project"}}
			group := layout.SharedProject{ID: groupID, Name: "Project", Members: []layout.SharedMember{{ID: "local-one", Name: "Project", Machine: "Local"}, {ID: remoteID, Name: "Project", Machine: "Oldmac"}}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path == "/wails/runtime.js" {
					w.Header().Set("Content-Type", "application/javascript")
					fmt.Fprint(w, `export const Window={};`)
					return
				}
				if r.URL.Path == "/seed" {
					selected := "local-one"
					if mode == "remote" {
						selected = remoteID
					}
					fmt.Fprintf(w, `<script>localStorage.setItem('ov.composer.destination.%s','%s');location.replace('/chat?project_id=%s');</script>`, groupID, selected, groupID)
					return
				}
				ctx := layout.WithSharedProjects(layout.WithUIPreferences(layout.WithDesktopMode(context.Background(), true), layout.UIPreferences{PinnedProjectIDs: []string{groupID}}), []layout.SharedProject{group})
				if r.URL.Path == "/ui/project-catalog" {
					_ = layout.ProjectCatalog(projects, groupID).Render(ctx, w)
					return
				}
				if r.URL.Path == "/tasks/new" {
					if r.URL.Query().Get("model_options") != "" || r.URL.Query().Get("agent_options") != "" {
						w.WriteHeader(204)
						return
					}
					_ = NewTaskContent(&models.Project{ID: groupID}, nil, nil, projects...).Render(ctx, w)
					return
				}
				if r.URL.Path != "/chat" {
					w.WriteHeader(204)
					return
				}
				id := r.URL.Query().Get("project_id")
				hasHistory := mode == "local" || mode == "remote" || id == remoteID
				if id != groupID && hasHistory {
					fmt.Fprintf(w, `<div id="chat-page-root" data-project-id="%s">Existing conversation</div>`, id)
					return
				}
				_ = SharedChat(projects, groupID, nil, projects).Render(ctx, w)
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/seed", "chat-resume", func(b *composerFocusCDP) {
				if mode == "local" || mode == "remote" {
					expected := "local-one"
					if mode == "remote" {
						expected = remoteID
					}
					b.waitFor("existing conversation restored", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, expected)
					return
				}
				b.waitFor("empty destination selected", `document.getElementById('shared-chat-project')?.value || ''`, "local-one")
				b.waitFor("catalog settled", `document.getElementById('shared-chat-form')?.dataset.destinationCatalogPending || ''`, "false")
				if mode == "empty" {
					return
				}
				if mode == "draft" {
					b.evaluate(`document.querySelector('#shared-chat-form textarea').value='keep my unsent message';'set'`)
				}
				if mode == "reconnect" {
					b.evaluate(`var f=document.getElementById('shared-chat-form');f.dataset.destinationOffline='true';document.getElementById('shared-chat-project').value='r-1234567890abcdef-remote-one';'offline'`)
					b.waitFor("offline composer retained", `String(!!document.getElementById('shared-chat-form'))`, "true")
					b.evaluate(`document.getElementById('shared-chat-form').dataset.destinationOffline='false';'online'`)
				} else {
					b.evaluate(`document.getElementById('shared-chat-form-project-select').dispatchEvent(new CustomEvent('chat-select-change',{detail:{value:'r-1234567890abcdef-remote-one'}}));'selected'`)
				}
				if mode == "draft" {
					b.waitFor("draft retained", `document.querySelector('#shared-chat-form textarea')?.value || ''`, "keep my unsent message")
				} else {
					b.waitFor("remote conversation resumed", `document.querySelector('#chat-page-root')?.dataset.projectId || ''`, remoteID)
				}
			})
		})
	}
}
