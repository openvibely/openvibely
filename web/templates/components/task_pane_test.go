package components

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"golang.org/x/net/html"
)

func TestTaskPaneThreadDOMIdentity(t *testing.T) {
	ctx := WithTaskPane(context.Background())
	var rendered bytes.Buffer
	for _, id := range []string{"left", "r-0123456789abcdef-right"} {
		task := &models.Task{ID: id, ProjectID: "project-" + id, Status: models.StatusCompleted, Category: models.CategoryCompleted}
		if err := TaskThreadView(task, []models.Execution{{ID: "exec-" + id, TaskID: id, Status: models.ExecCompleted, PromptSent: "hello", Output: "done"}}, nil, nil, nil, nil, false, 30).Render(ctx, &rendered); err != nil {
			t.Fatal(err)
		}
	}
	doc, err := html.Parse(strings.NewReader(rendered.String()))
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		for _, a := range n.Attr {
			if a.Key == "id" {
				if ids[a.Val] {
					t.Errorf("duplicate mounted DOM id %q", a.Val)
				}
				ids[a.Val] = true
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(doc)
	for _, taskID := range []string{"left", "r-0123456789abcdef-right"} {
		for _, role := range []string{"task-thread-view", "task-thread-messages", "task-thread-form", "task-message-input", "task-thread-form-primary-action", "task-thread-form-session-id"} {
			if !ids[TaskPaneDOMID(ctx, taskID, role)] {
				t.Errorf("missing %s for %s", role, taskID)
			}
		}
	}
	if TaskPaneDOMID(context.Background(), "left", "task-thread-form") != "task-thread-form" {
		t.Fatal("legacy single-page IDs changed")
	}
}

func TestTaskPaneBootstrapThread(t *testing.T) {
	ctx := WithTaskPane(context.Background())
	task := &models.Task{ID: "test", ProjectID: "default", Category: models.CategoryBacklog}
	for _, rows := range [][]models.Execution{nil, {{ID: "row", TaskID: task.ID, Status: models.ExecCompleted, Output: "done"}}} {
		var out strings.Builder
		if err := TaskThreadView(task, rows, nil, nil, nil, nil, false, 5).Render(ctx, &out); err != nil {
			t.Fatal(err)
		}
		markup := out.String()
		messages, err := PaneMessages(ctx, task, rows, false, nil, nil)
		if err != nil || len(messages) != len(rows) || (len(rows) > 0 && messages[0].Output != "done") {
			t.Fatal("invalid pane messages", err)
		}
		if !strings.Contains(markup, `id="`+TaskPaneDOMID(ctx, task.ID, "task-thread-form")+`"`) {
			t.Fatal("missing task composer")
		}
	}
}
