package handler

import (
	"context"

	"github.com/openvibely/openvibely/web/templates/layout"
)

// navigationServers adds unavailable servers only to picker presentation. These
// cached names must not become shared-project members or authorize operations.
func (h *Handler) navigationServers(ctx context.Context, reachable []layout.RemoteServer) []layout.RemoteServer {
	out := append([]layout.RemoteServer(nil), reachable...)
	seen := map[string]bool{}
	for _, server := range out {
		seen[server.ID] = true
	}
	saved, _ := h.loadSavedServers(ctx)
	user := principalUserID(ctx)
	for _, server := range saved {
		if !server.Enabled || seen[server.ID] {
			continue
		}
		session := h.remoteSessions.get(user, server.ID)
		if session == nil || session.expired {
			continue
		}
		projects := h.remoteProjects(ctx, user, server)
		out = append(out, layout.RemoteServer{ID: server.ID, Name: server.Name, Offline: true, Projects: projects})
	}
	return out
}
