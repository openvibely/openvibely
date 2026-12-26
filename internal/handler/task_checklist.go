package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/attachmentsession"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/service/authz"
)

type checklistArgs struct {
	TaskRef
	SessionID string
	Files     []uploadFile
	State     models.TaskChecklist `remote:"raw"`
}

const checklistLimit = 512 << 10

func validChecklist(s models.TaskChecklist) bool {
	if s.Items == nil || s.Mutation == "" || len(s.Mutation) > 80 || len(s.Items) > 500 || s.Revision < 0 {
		return false
	}
	data, err := json.Marshal(s)
	if err != nil || len(data) > checklistLimit {
		return false
	}
	ids := map[string]bool{}
	type itemKey struct{ content, note, group, legacyFiles string }
	seen := map[itemKey]bool{}
	groups := map[string][]string{}
	for _, item := range s.Items {
		if item.ID == "" || len(item.ID) > 80 || ids[item.ID] || len(item.Attachments) > 32 ||
			strings.TrimSpace(item.Content) == "" ||
			strings.TrimSpace(item.Title) == "" || len(item.Title) > 1024 {
			return false
		}
		if key := item.FileGroup; key != "" {
			if !isValidPendingAttachmentSessionID(key) || len(item.Attachments) == 0 || len(item.Attachments) > maxFilesPerUpload {
				return false
			}
			if names, ok := groups[key]; ok && !slices.Equal(names, item.Attachments) {
				return false
			}
			for _, name := range item.Attachments {
				if !validChecklistName(name) {
					return false
				}
			}
			groups[key] = item.Attachments
		}
		ids[item.ID] = true
		// Each file group has immutable names and contents. Older attachments
		// have no group, so compare their task attachment names instead.
		key := itemKey{content: item.Content, note: item.Note, group: item.FileGroup}
		if item.FileGroup == "" && len(item.Attachments) > 0 {
			names, _ := json.Marshal(item.Attachments)
			key.legacyFiles = string(names)
		}
		if seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

var actChecklist = defineAction("task.checklist", ownTaskRef[checklistArgs], func(h *Handler, ctx context.Context, a checklistArgs) (models.TaskChecklist, error) {
	defer removeStagedUploads(a.TaskID, a.Files)
	// Gob decodes a remote empty slice as nil.
	if a.State.Items == nil {
		a.State.Items = []models.ChecklistItem{}
	}
	if !validChecklist(a.State) {
		return models.TaskChecklist{}, statusErr(http.StatusBadRequest, "Invalid or oversized checklist")
	}
	task, err := h.taskRepo.GetThreadRenderMetadata(ctx, a.TaskID)
	if err != nil {
		return models.TaskChecklist{}, err
	}
	if task == nil {
		return models.TaskChecklist{}, statusErr(http.StatusNotFound, "Task not found")
	}
	if err := h.requireActionProject(ctx, task.ProjectID, authz.Edit); err != nil {
		return models.TaskChecklist{}, err
	}
	unlock := attachmentsession.Lock("checklist:" + a.TaskID)
	defer unlock()
	previous, err := h.taskRepo.GetTaskChecklist(ctx, a.TaskID)
	if err != nil || previous.Revision != a.State.Revision || previous.Mutation == a.State.Mutation {
		return previous, err
	}
	finish, err := h.prepareChecklistFiles(a, previous, task.ProjectID)
	if err != nil {
		return models.TaskChecklist{}, err
	}
	state, changed, err := h.taskRepo.SaveTaskChecklist(ctx, a.TaskID, a.State)
	finish(changed)
	if changed && a.SessionID != "" {
		h.discardChecklistSession(ctx, a.SessionID)
	}
	if changed && h.broadcaster != nil {
		h.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.ChecklistChanged, ProjectID: task.ProjectID, TaskID: a.TaskID})
	}
	return state, err
})

func (h *Handler) SaveTaskChecklist(c echo.Context) error {
	var state models.TaskChecklist
	args := checklistArgs{TaskRef: TaskRef{TaskID: c.Param("taskId"), ProjectID: c.QueryParam("project_id")}}
	body := http.MaxBytesReader(c.Response(), c.Request().Body, checklistLimit)
	if isMultipartContentType(c.Request().Header.Get("Content-Type")) {
		if _, err := actTaskExists(h, c.Request().Context(), args.TaskRef); err != nil {
			return err
		}
		form, err := parseTaskAttachmentForm(c, "SaveTaskChecklist")
		if err != nil {
			return err
		}
		if form == nil || len(form.File["files"]) == 0 || len(form.File["files"]) > maxFilesPerUpload {
			return echo.NewHTTPError(400, "Invalid checklist files")
		}
		raw := c.FormValue("state")
		if len(raw) > checklistLimit || json.Unmarshal([]byte(raw), &state) != nil || !validChecklist(state) {
			return echo.NewHTTPError(400, "Invalid checklist")
		}
		args.Files, err = h.stageUploads(c.Request().Context(), args.TaskID, "", requestUploads(form.File["files"]))
		if err != nil {
			return actionHTTPError(err)
		}
	} else {
		payload := struct {
			*models.TaskChecklist
			SessionID string `json:"attachment_session_id"`
		}{TaskChecklist: &state}
		if err := json.NewDecoder(body).Decode(&payload); err != nil {
			return echo.NewHTTPError(400, "Invalid checklist")
		}
		args.SessionID = payload.SessionID
	}
	args.State = state
	result, err := actChecklist(h, c.Request().Context(), args)
	if err != nil {
		return err
	}
	if result.Items == nil {
		result.Items = []models.ChecklistItem{}
	}
	return c.JSON(http.StatusOK, result)
}

// Subscribe before reading. Only IDs travel on the project relay. Content
// stays on the authorized thread subscription, off the file and thread paths.
func (h *Handler) streamChecklist(ctx context.Context, cmd liveCommand, reload <-chan struct{}, send func(liveFrame) bool) {
	var sub events.Subscriber
	var missed <-chan struct{}
	if h.broadcaster != nil {
		var err error
		sub, err = h.broadcaster.SubscribeChecklist(cmd.TaskProjectID, cmd.TaskID)
		if err != nil {
			send(liveFrame{Event: "retry"})
			return
		}
		defer h.broadcaster.Unsubscribe(sub)
		missed = h.broadcaster.Missed(sub)
	}
	for {
		if h.projectAccessSvc != nil && h.projectAccessSvc.Require(ctx, cmd.TaskProjectID, authz.View) != nil {
			return
		}
		state, err := h.taskRepo.GetTaskChecklist(ctx, cmd.TaskID)
		if err != nil {
			if ctx.Err() == nil {
				send(liveFrame{Event: "checklist_error"})
			}
		} else if !send(liveFrame{Event: "checklist", Data: state}) {
			return
		}
	wait:
		for {
			select {
			case <-ctx.Done():
				return
			case <-reload:
				break wait
			case <-missed:
				break wait
			case ev, ok := <-sub:
				if !ok {
					return
				}
				if ev.RemoteUserID == "" || ev.RemoteUserID == remote.SessionOwner(ctx) {
					break wait
				}
			}
		}
	}
}
