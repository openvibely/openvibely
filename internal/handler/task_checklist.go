package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service/authz"
)

type checklistArgs struct {
	TaskRef
	State models.TaskChecklist `remote:"raw"`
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
	content := map[string]bool{}
	for _, item := range s.Items {
		if item.ID == "" || len(item.ID) > 80 || ids[item.ID] || len(item.Attachments) > 32 ||
			strings.TrimSpace(item.Content) == "" || content[item.Content] ||
			strings.TrimSpace(item.Title) == "" || len(item.Title) > 1024 {
			return false
		}
		ids[item.ID] = true
		content[item.Content] = true
	}
	return s.Selected == "" || ids[s.Selected]
}

var actChecklist = defineAction("task.checklist", ownTaskRef[checklistArgs], func(h *Handler, ctx context.Context, a checklistArgs) (models.TaskChecklist, error) {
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
	state, changed, err := h.taskRepo.SaveTaskChecklist(ctx, a.TaskID, a.State)
	if changed && h.broadcaster != nil {
		h.broadcaster.Publish(events.TaskEvent{Type: events.ChecklistChanged, ProjectID: task.ProjectID, TaskID: a.TaskID})
	}
	return state, err
})

func (h *Handler) SaveTaskChecklist(c echo.Context) error {
	var state models.TaskChecklist
	body := http.MaxBytesReader(c.Response(), c.Request().Body, checklistLimit)
	if err := json.NewDecoder(body).Decode(&state); err != nil {
		return echo.NewHTTPError(400, "Invalid checklist")
	}
	result, err := actChecklist(h, c.Request().Context(), checklistArgs{TaskRef: TaskRef{TaskID: c.Param("taskId"), ProjectID: c.QueryParam("project_id")}, State: state})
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
				if ev.RemoteUserID == "" || ev.RemoteUserID == principalUserID(ctx) {
					break wait
				}
			}
		}
	}
}
