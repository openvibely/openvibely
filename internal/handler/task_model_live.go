package handler

import (
	"context"
	"strings"
	"sync"

	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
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

// Only render public picker metadata. LLMConfig itself can contain secrets.
func (h *Handler) pushTaskCatalog(ctx context.Context, server string, changed <-chan struct{}, send func(liveFrame) bool) {
	ctx = remote.WithServer(ctx, server)
	var updates <-chan struct{}
	if server != "" {
		ch, stop := h.remoteCatalogs.watch(ctx, server)
		defer stop()
		updates = ch
	}
	agents, err := h.llmConfigRepo.ListPickerOptions(ctx)
	if err != nil {
		return
	}
	full := true
	for {
		prefs := h.taskPreferenceContext(ctx, server, agents, "")
		data := map[string]any{"server": server, "user": persistence.PreferenceUser(ctx),
			"selected": components.NewTaskModel(prefs).AgentID, "options": components.TaskOptionsJSON(prefs)}
		if full {
			var html strings.Builder
			if err := components.ComposerModelOptions(agents, "").Render(ctx, &html); err != nil {
				return
			}
			data["html"] = html.String()
		}
		if ctx.Err() != nil || !send(liveFrame{Event: "task_catalog", Data: data, catalogDone: ctx.Done()}) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
			full = false
		case <-updates:
			next, err := h.llmConfigRepo.ListPickerOptions(ctx)
			full = err == nil
			if full {
				agents = next
			}
		}
	}
}
