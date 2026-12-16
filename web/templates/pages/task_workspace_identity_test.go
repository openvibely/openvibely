package pages

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/templates/components"
	"golang.org/x/net/html"
)

func TestTaskWorkspacePaneDOMIdentity(t *testing.T) {
	ctx := components.WithTaskPane(context.Background())
	var buf bytes.Buffer
	for _, id := range []string{"left", "r-0123456789abcdef-right"} {
		task := &models.Task{ID: id, ProjectID: "project-" + id, Title: id, Status: models.StatusCompleted, Category: models.CategoryCompleted, WorktreePath: "/tmp/" + id, WorktreeBranch: "task/" + id}
		thread := components.TaskThreadView(task, nil, nil, nil, nil, nil, false, 30)
		if err := TaskDetailContent(task, nil, nil, []models.Schedule{{ID: "schedule-" + id, TaskID: id, RepeatType: models.RepeatDaily, RepeatInterval: 1}}, nil, nil, nil, "chat", nil, thread).Render(ctx, &buf); err != nil {
			t.Fatal(err)
		}
	}
	doc, err := html.Parse(strings.NewReader(buf.String()))
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		// Template content lives in its own document fragment until cloned.
		if n.Type == html.ElementNode && n.Data == "template" {
			return
		}
		for _, a := range n.Attr {
			if a.Key == "id" {
				if ids[a.Val] {
					t.Errorf("duplicate workspace ID %q", a.Val)
				}
				ids[a.Val] = true
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(doc)
}
