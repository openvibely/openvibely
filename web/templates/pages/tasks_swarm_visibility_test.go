package pages

import (
	"bytes"
	"context"

	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func renderNewTaskOptionsForSwarmTest(t *testing.T) string {
	t.Helper()

	var buf bytes.Buffer
	if err := NewTaskOptions(nil, nil).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render tasks content: %v", err)
	}
	return buf.String()
}

func TestNewTaskOptions_DynamicDelegation(t *testing.T) {
	body := renderNewTaskOptionsForSwarmTest(t)
	if !strings.Contains(body, `name="swarm_mode" value="dynamic"`) {
		t.Fatal("missing delegation toggle")
	}
	for _, name := range []string{"swarm_max_workers", "swarm_worker_isolation", "swarm_reviewer_enabled", "swarm_merger_enabled"} {
		if strings.Contains(body, name) {
			t.Fatalf("unexpected planner field %s", name)
		}
	}
}

func TestTasksContentLinksToDedicatedCreationPage(t *testing.T) {
	var buf bytes.Buffer
	if err := TasksContent(&models.Project{ID: "project-1"}, nil, nil, nil, "", "").Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "/tasks/new?project_id=project-1") {
		t.Fatal("missing dedicated task creation link")
	}
}

func TestTaskDetailEditForm_DoesNotRenderSwarmCreateControls(t *testing.T) {
	task := &models.Task{
		ID:        "task-1",
		Title:     "Task",
		ProjectID: "project-1",
		Status:    models.StatusPending,
		Category:  models.CategoryBacklog,
	}

	var buf bytes.Buffer
	if err := TaskDetailContent(task, nil, nil, nil, nil, nil, nil, "details", nil).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render task detail content: %v", err)
	}
	body := buf.String()

	for _, unexpected := range []string{
		`name="swarm_mode"`,
		`name="swarm_autonomous_planner"`,
		`name="swarm_max_workers"`,
		`name="swarm_worker_isolation"`,
		`name="swarm_reviewer_enabled"`,
		`name="swarm_merger_enabled"`,
		`id="create-task-swarm-options"`,
	} {
		if strings.Contains(body, unexpected) {
			t.Fatalf("task edit form should not render create-task swarm control %q", unexpected)
		}
	}
}

func TestSwarmParentGitControlsRequireMerger(t *testing.T) {
	task := &models.Task{ID: "parent", SwarmRole: models.SwarmRoleParent, SwarmConfig: `{"generation":1,"merger_enabled":false}`}
	var buf bytes.Buffer
	if err := TaskAutoMergePanel(task).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `disabled title="`+models.ErrGitRequiresMerger.Error()+`"`) || strings.Contains(buf.String(), `data-detail-property="git_auto_action"`) {
		t.Fatalf("expected disabled Auto row without picker: %s", buf.String())
	}
	buf.Reset()
	task.SwarmConfig = `{"generation":1,"merger_enabled":true}`
	if err := TaskAutoMergePanel(task).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `data-detail-property="git_auto_action"`) {
		t.Fatalf("expected editable Auto row: %s", buf.String())
	}
}
