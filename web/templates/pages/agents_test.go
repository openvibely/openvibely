package pages

import (
	"context"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	templateui "github.com/openvibely/openvibely/web/templates"
)

func TestAgentCardRoutingStatus(t *testing.T) {
	ctx := templateui.WithProjectNames(context.Background(), []models.Project{{ID: "demo", Name: "Demo project"}})
	for _, tc := range []struct {
		name    string
		agent   models.Agent
		enabled string
		primary string
		scope   string
	}{
		{"ready", models.Agent{Enabled: true, SelectableAsPrimary: true}, "Enabled", "Selectable as primary", "Global"},
		{"disabled overrides primary", models.Agent{SelectableAsPrimary: true}, "Disabled", "Unavailable as primary", "Global"},
		{"primary turned off", models.Agent{Enabled: true}, "Enabled", "Unavailable as primary", "Global"},
		{"project ready", models.Agent{Enabled: true, SelectableAsPrimary: true, Scope: models.AgentScopeProject, ProjectID: "demo"}, "Enabled", "Selectable as primary", "Demo project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var page strings.Builder
			if err := AgentsContent([]models.Agent{tc.agent}, nil).Render(ctx, &page); err != nil {
				t.Fatal(err)
			}
			_, list, found := strings.Cut(page.String(), `id="agents-card-list"`)
			if !found {
				t.Fatal("missing agent card list")
			}
			card, _, found := strings.Cut(list, `id="delete_agent_confirm_modal"`)
			if !found {
				t.Fatal("missing end of card list")
			}
			for _, label := range []string{"Enabled", "Disabled", "Selectable as primary", "Unavailable as primary", "Global", "Demo project"} {
				want := label == tc.enabled || label == tc.primary || label == tc.scope
				if got := strings.Contains(card, ">"+label+"</span>"); got != want {
					t.Errorf("badge %q present = %v, want %v", label, got, want)
				}
			}
		})
	}
}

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
