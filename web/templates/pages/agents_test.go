package pages

import (
	"context"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestAgentCardModelBadge(t *testing.T) {
	const id = "5683ebb2e7bd4f13d85da8d50655df2a"
	agents := []models.Agent{
		{Name: "Reviewer", Model: id},
		{Name: "Legacy", Model: "sonnet"},
		{Name: "Missing", Model: "0123456789abcdef0123456789abcdef"},
		{Name: "Default", Model: "inherit"},
		{Name: "Unset"},
	}
	options := []models.AgentModelOption{{Value: id, Label: "Review model (example)", BadgeLabel: "Example Pro"}}
	var page strings.Builder
	if err := AgentsContent(agents, options).Render(context.Background(), &page); err != nil {
		t.Fatal(err)
	}
	html := page.String()
	for _, want := range []string{`data-agent-model="` + id + `"`, ">model: Example Pro</span>", ">Review model (example)</option>", ">model: sonnet</span>", ">model: Unavailable</span>"} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %q", want)
		}
	}
	if got := strings.Count(html, ">model: "); got != 3 {
		t.Errorf("got %d model badges, want 3", got)
	}
}
