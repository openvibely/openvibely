package pages

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestNewTaskConcreteProjectLabels(t *testing.T) {
	projects := []models.Project{
		{ID: "main", Name: "openvibely-main"},
		{ID: "testing", Name: "openvibely-testing"},
		{ID: "clone-one", Name: "Copy"},
		{ID: "clone-two", Name: "Copy"},
		{ID: remoteid.ID("0123456789abcdef", "copy"), Name: "Copy"},
	}
	members := []layout.SharedMember{
		{ID: "main", Name: "openvibely-main", Path: "/work/main"},
		{ID: "testing", Name: "openvibely-testing", Path: "/work/testing"},
		{ID: "clone-one", Name: "Copy", Path: "/work/one"},
		{ID: "clone-two", Name: "Copy", Path: "/work/two"},
		{ID: projects[4].ID, Name: "Copy", Path: "/remote/copy"},
	}
	ctx := templateui.WithProjectNames(context.Background(), projects)
	ctx = layout.WithSharedProjects(ctx, []layout.SharedProject{{ID: "__repo_1234567890abcdef", Name: "Repository group", Members: members}})
	all := models.AllProjectsOption()
	var html bytes.Buffer
	if err := NewTaskContent(&all, nil, nil, projects...).Render(ctx, &html); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"openvibely-main", "openvibely-testing", "Copy (/work/one)", "Copy (/work/two)"} {
		if !strings.Contains(html.String(), label) {
			t.Errorf("missing destination label %q", label)
		}
	}
	if strings.Contains(html.String(), "Copy (/remote/copy)") {
		t.Error("unique name on remote should not need a path")
	}
	if strings.Contains(html.String(), ">Repository group</li>") {
		t.Error("group name replaced a concrete project label")
	}
}
