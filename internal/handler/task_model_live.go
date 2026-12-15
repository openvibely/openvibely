package handler

import (
	"context"
	"strings"
	"sync"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/templates/components"
)

// Each browser watches the active server for its signed-in user. A signal
// means reread committed preferences, so a burst of edits needs only one push.
type taskPreferenceHub struct {
	sync.Mutex
	watches map[chan struct{}]remoteSessionKey
}

func (hub *taskPreferenceHub) watch(ctx context.Context, server string) (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	hub.Lock()
	if hub.watches == nil {
		hub.watches = make(map[chan struct{}]remoteSessionKey)
	}
	hub.watches[ch] = remoteSessionKey{persistence.PreferenceUser(ctx), server}
	hub.Unlock()
	return ch, func() { hub.Lock(); delete(hub.watches, ch); hub.Unlock() }
}

func (h *Handler) notifyTaskPreferences(ctx context.Context, server string) {
	h.taskPreferences.notify(persistence.PreferenceUser(ctx), server)
}

func (hub *taskPreferenceHub) notify(user, server string) {
	key := remoteSessionKey{user, server}
	hub.Lock()
	defer hub.Unlock()
	for ch, k := range hub.watches {
		if k == key {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
}

func taskCatalogError(ctx context.Context, cmd liveCommand) liveFrame {
	server := cmd.ServerID
	return liveFrame{ID: cmd.ID, Event: "task_catalog", Data: map[string]any{"server": server, "user": persistence.PreferenceUser(ctx), "error": true}, catalogDone: ctx.Done()}
}

// Only render public picker metadata. LLMConfig itself can contain secrets.
func (h *Handler) pushTaskCatalog(ctx context.Context, cmd liveCommand, changed <-chan struct{}, send func(liveFrame) bool) {
	server, current, defaultID, project := cmd.ServerID, cmd.CurrentID, cmd.DefaultID, cmd.ProjectID
	ctx = remote.WithServer(ctx, server)
	var updates <-chan struct{}
	if server != "" {
		ch, stop := h.remoteCatalogs.watch(ctx, server)
		defer stop()
		updates = ch
	}
	// Aggregate pages can change destinations without loading a project page.
	if project != "" {
		owner, _ := remoteid.ServerOf(project)
		if owner != server {
			send(taskCatalogError(ctx, cmd))
			return
		}
		p, err := h.projectSvc.GetByID(ctx, project)
		if err != nil || p == nil {
			send(taskCatalogError(ctx, cmd))
			return
		}
		defaultID = ""
		if p.DefaultAgentConfigID != nil {
			defaultID = *p.DefaultAgentConfigID
		}
	}
	var agents []models.LLMConfig
	full := true
	for {
		if full {
			next, err := h.llmConfigRepo.ListPickerOptions(ctx)
			for _, id := range []string{current, defaultID, cmd.FollowUpIDs[0], cmd.FollowUpIDs[1]} {
				if id == "" || id == "default" || id == "auto" {
					continue
				}
				owner, _ := remoteid.ServerOf(id)
				if owner != server || err != nil {
					continue
				}
				next, err = h.retainProviderModelOption(ctx, next, id)
			}
			if err != nil {
				send(taskCatalogError(ctx, cmd))
				return
			}
			agents = next
		}
		prefs := h.taskPreferenceContext(ctx, server, agents, defaultID)
		data := map[string]any{"server": server, "user": persistence.PreferenceUser(ctx),
			"selected": components.NewTaskModel(prefs).AgentID, "options": components.TaskOptionsJSON(prefs)}
		if full {
			var html strings.Builder
			if err := components.ComposerModelOptions(agents, defaultID).Render(ctx, &html); err != nil {
				return
			}
			data["html"] = html.String()
			data["current_id"] = current
		}
		if ctx.Err() != nil || !send(liveFrame{ID: cmd.ID, Event: "task_catalog", Data: data, catalogDone: ctx.Done()}) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
			full = false
		case <-updates:
			full = true
		}
	}
}
