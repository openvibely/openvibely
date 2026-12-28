package handler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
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
	hub.watches[ch] = remoteSessionKey{remote.SessionOwner(ctx), server}
	hub.Unlock()
	return ch, func() { hub.Lock(); delete(hub.watches, ch); hub.Unlock() }
}

func (hub *taskPreferenceHub) notify(user, server string) {
	key := remoteSessionKey{user, server}
	hub.Lock()
	defer hub.Unlock()
	for ch, k := range hub.watches {
		if k != key {
			continue
		}
		select {
		case ch <- struct{}{}:
		default: // A pending notification already triggers a full preference read.
		}
	}
}

func taskCatalogError(ctx context.Context, cmd liveCommand) liveFrame {
	server := cmd.ServerID
	return liveFrame{ID: cmd.ID, Event: "task_catalog", Data: map[string]any{"server": server, "user": persistence.PreferenceUser(ctx), "error": true}, catalogDone: ctx.Done()}
}

// The visible models are shared, but project defaults and task overrides are
// contextual. Always send those even when the browser has the same model list.
func addModelCatalog(data map[string]any, agents []models.LLMConfig, defaultID, known string) {
	rows, _ := json.Marshal(components.PickerModels(agents))
	revision := fmt.Sprintf("%x", sha256.Sum256(rows))
	data["catalog_revision"] = revision
	data["project_default"] = defaultID
	if known != revision {
		data["models"] = json.RawMessage(rows)
	}
}

func (h *Handler) addInheritedControls(ctx context.Context, data map[string]any, agents []models.LLMConfig, defaultID, project, taskID string) error {
	if taskID == "" {
		return nil
	}
	var controls conversationModelResult
	if id := taskThreadDefaultID(agents, defaultID); id != "" {
		var err error
		controls, err = actConversationModel(h, ctx, conversationModelArgs{
			ProjectID: project, TaskID: taskID, Request: conversationModelRequest{AgentID: id},
		})
		if err != nil {
			return err
		}
	}
	data["inherited"] = controls
	return nil
}

// Only render public picker metadata. LLMConfig itself can contain secrets.
func (h *Handler) pushTaskCatalog(ctx context.Context, cmd liveCommand, changed <-chan struct{}, order *sync.Mutex, send func(liveFrame) bool) {
	server, current, defaultID, project := cmd.ServerID, cmd.CurrentID, cmd.DefaultID, cmd.ProjectID
	ctx = remote.WithServer(ctx, server)
	var updates <-chan struct{}
	if server != "" {
		ch, stop := h.remoteCatalogs.watch(ctx, server)
		defer stop()
		updates = ch
	}
	owner, _ := remoteid.ServerOf(project)
	taskOwner, _ := remoteid.ServerOf(cmd.TaskID)
	if (project != "" && owner != server) || (cmd.TaskID != "" && (project == "" || taskOwner != server)) {
		send(taskCatalogError(ctx, cmd))
		return
	}
	var agents []models.LLMConfig
	full := true
	for {
		if full {
			// A subscription can outlive the project's default selection.
			if project != "" {
				if (cmd.TaskPane || cmd.TaskID != "") && server == "" && h.requireActionProject(ctx, project, authz.View) != nil {
					send(taskCatalogError(ctx, cmd))
					return
				}
				p, err := h.projectSvc.GetByID(ctx, project)
				if err != nil || p == nil {
					send(taskCatalogError(ctx, cmd))
					return
				}
				defaultID = optionalString(p.DefaultAgentConfigID)
			}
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
			agents = service.SupportedSelectionConfigs(next)
		}
		data := map[string]any{"server": server, "user": persistence.PreferenceUser(ctx)}
		if full {
			addModelCatalog(data, agents, defaultID, cmd.CatalogRevision)
			data["current_id"] = current
			if err := h.addInheritedControls(ctx, data, agents, defaultID, project, cmd.TaskID); err != nil {
				send(taskCatalogError(ctx, cmd))
				return
			}
		}
		// Keep provider discovery and rendering outside the save critical section.
		order.Lock()
		data["selected"], data["options"] = h.taskModelPreferences(ctx, server, agents)
		sent := ctx.Err() == nil && send(liveFrame{ID: cmd.ID, Event: "task_catalog", Data: data, catalogDone: ctx.Done()})
		order.Unlock()
		if !sent {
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

// The socket accepts only composer edits, never Chat imports or Send recovery.
type liveModelSave struct {
	User           string `json:"user"`
	RememberModel  bool   `json:"remember_model"`
	RememberEffort bool   `json:"remember_effort"`
	RememberTier   bool   `json:"remember_tier"`
	components.TaskModelPreference
}

func (h *Handler) saveLiveTaskModel(ctx context.Context, cmd liveCommand) error {
	s, server := cmd.ModelSave, cmd.ServerID
	if s == nil || s.User != persistence.PreferenceUser(ctx) || s.AgentID == "" {
		return authz.ErrDenied
	}
	if server != "" && (!validServerID(server) || !h.remoteSignedIn(ctx, server)) {
		return authz.ErrDenied
	}
	if cmd.TaskID == "" {
		return h.writeTaskModelPreference(ctx, server, s.TaskModelPreference, s.RememberModel, s.RememberEffort, s.RememberTier)
	}
	taskServer, _ := remoteid.ServerOf(cmd.TaskID)
	projectServer, _ := remoteid.ServerOf(cmd.ProjectID)
	owner, _ := remoteid.ServerOf(s.AgentID)
	if cmd.ProjectID == "" || server != taskServer || server != projectServer || (s.AgentID != "default" && s.AgentID != "auto" && owner != server) {
		return authz.ErrDenied
	}
	// The remote action checks Edit on the owning server. Local socket commands
	// do not pass through the HTTP project access middleware.
	if server == "" {
		if err := h.requireActionProject(ctx, cmd.ProjectID, authz.Edit); err != nil {
			return err
		}
	}
	req := conversationModelRequest{AgentID: s.AgentID, Effort: s.Effort, Tier: s.Tier, RememberModel: s.RememberModel, RememberEffort: s.RememberEffort, RememberTier: s.RememberTier}
	args := conversationModelArgs{ProjectID: cmd.ProjectID, TaskID: cmd.TaskID, Write: true, Request: req}
	// The picker captures configID:model when the user edits the controls.
	// The project or global default may change before the debounced write.
	if s.AgentID == models.TaskModelDefault && s.ModelKey != "" {
		id, _, ok := strings.Cut(s.ModelKey, ":")
		if owner, _ := remoteid.ServerOf(id); !ok || id == "" || owner != server {
			return authz.ErrDenied
		}
		args.OverrideAgentID = id
	}
	_, err := h.conversationModel(ctx, args)
	return err
}
