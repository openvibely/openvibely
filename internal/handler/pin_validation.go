package handler

import (
	"context"
	"time"

	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/web/templates/layout"
)

// pinValidationCatalog distinguishes an unknown remote project list from a
// successfully loaded empty list. It only reads cached snapshots; saving pins
// must never wait for a remote. The returned lists and readiness come from the
// same snapshot so a refresh arriving during validation cannot erase a pin.
func (h *Handler) pinValidationCatalog(ctx context.Context, servers []layout.RemoteServer) ([]layout.RemoteServer, map[string]string, error) {
	waiting, err := h.waitingServers(ctx, servers)
	if err != nil {
		return nil, nil, err
	}
	userID := remote.SessionOwner(ctx)
	r := &h.remoteSessions
	r.Lock()
	defer r.Unlock()
	var loaded []layout.RemoteServer
	for _, server := range servers {
		snapshot, ok := r.projects[remoteSessionKey{userID, server.ID}]
		if !ok || snapshot.at.IsZero() || time.Since(snapshot.at) >= 30*time.Second {
			waiting[server.ID] = server.Name
		}
		if !ok {
			continue
		}
		// A previous snapshot can confirm a new pin while it refreshes.
		// Only a fresh snapshot can confirm absence and remove an old pin.
		server.Projects = remoteProjectNames(snapshot.projects, server.Name)
		loaded = append(loaded, server)
	}
	return loaded, waiting, nil
}
