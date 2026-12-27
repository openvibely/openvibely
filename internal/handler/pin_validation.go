package handler

import (
	"context"
	"maps"
	"slices"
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

// Only a complete catalog can establish that a saved tab is gone.
func (h *Handler) workspaceAvailability(ctx context.Context, servers []layout.RemoteServer) *layout.WorkspaceAvailability {
	loaded, waiting, err := h.pinValidationCatalog(ctx, servers)
	if err != nil {
		return &layout.WorkspaceAvailability{RepositoriesPending: true}
	}
	// A refresh between rendering the selector and checking readiness can
	// make the selector incomplete. Defer cleanup for that server.
	rendered := make(map[string][]layout.RemoteProject, len(servers))
	for _, server := range servers {
		rendered[server.ID] = server.Projects
	}
	for _, server := range loaded {
		if !slices.Equal(server.Projects, rendered[server.ID]) {
			waiting[server.ID] = server.Name
		}
	}
	local := h.repositoryProjects(ctx)
	return &layout.WorkspaceAvailability{
		LocalProjects:       local,
		WaitingServers:      slices.Sorted(maps.Keys(waiting)),
		RepositoriesPending: len(waiting) > 0 || repositoriesPending(local, servers),
	}
}
