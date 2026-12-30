package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/events"
)

func TestDeleteTaskPaneDoesNotRedirectNeighbor(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	project := createProject(t, h, "Pane owner")
	task := createTask(t, h, project.ID, "Deleted task")
	neighbor := createTask(t, h, project.ID, "Surviving task")
	req := httptest.NewRequest(http.MethodDelete, "/tasks/"+task.ID+"?redirect=list", nil)
	req.Header.Set("HX-Request", "true")
	req.Header.Set("X-Task-Pane", "1")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	assertCode(t, rec, http.StatusOK)
	if rec.Header().Get("HX-Redirect") != "" || rec.Body.Len() != 0 {
		t.Fatalf("pane deletion navigated or replaced content: %v %s", rec.Header(), rec.Body.String())
	}
	var triggers map[string]events.TaskEvent
	if err := json.Unmarshal([]byte(rec.Header().Get("HX-Trigger")), &triggers); err != nil {
		t.Fatal(err)
	}
	if event := triggers["taskDeleted"]; event.TaskID != task.ID || event.ProjectID != project.ID || event.Type != events.TaskDeleted {
		t.Fatalf("wrong deletion event: %+v", event)
	}
	if remaining, _ := h.taskSvc.GetByID(targetOwnerContext(t), neighbor.ID); remaining == nil {
		t.Fatal("neighbor removed")
	}
	if deleted, _ := h.taskSvc.GetByID(targetOwnerContext(t), task.ID); deleted == nil || deleted.TrashedAt == nil {
		t.Fatal("expected deleted task in trash")
	}
}
