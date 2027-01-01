package pages

import (
	"context"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestAutomationLiveModelDisplay(t *testing.T) {
	for _, tt := range []struct{ name, id, label, want string }{
		{"configured", "8e769f265f261dd8768b3cb39b9a22d9", "Coding · gpt-5", "Coding · gpt-5"},
		{"default", "default", "", "Project default"},
		{"empty", "", "", "Project default"},
		{"deleted", "missing-model-hash", "", "Unavailable model"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			node := models.AutomationLiveNode{AutomationNode: models.AutomationNode{NodeType: models.AutomationNodeAgentTask, ConfigJSON: `{"model_config_id":"` + tt.id + `"}`}, ModelLabel: tt.label}
			var shape, details strings.Builder
			if err := automationLiveNodeShape(models.AutomationLiveGraph{}, node).Render(context.Background(), &shape); err != nil {
				t.Fatal(err)
			}
			if err := automationLiveDetailsPanel(models.AutomationLiveGraph{Nodes: []models.AutomationLiveNode{node}}, "project").Render(context.Background(), &details); err != nil {
				t.Fatal(err)
			}
			for name, output := range map[string]string{"graph": shape.String(), "details": details.String()} {
				if !strings.Contains(output, tt.want) {
					t.Fatalf("%s missing label %q: %s", name, tt.want, output)
				}
				if tt.id != "" && tt.id != "default" && strings.Contains(output, tt.id) {
					t.Fatalf("%s exposed model ID", name)
				}
			}
		})
	}
}

func TestAutomationLiveInboxModelDisplay(t *testing.T) {
	for _, role := range []string{"native_implementation", "publish_to_channel"} {
		t.Run(role, func(t *testing.T) {
			node := models.AutomationLiveNode{AutomationNode: models.AutomationNode{ID: "inbox", Role: "native_inbox", NodeType: models.AutomationNodeTrigger, ConfigJSON: `{"model_config_id":"default"}`}}
			graph := models.AutomationLiveGraph{Nodes: []models.AutomationLiveNode{node, {AutomationNode: models.AutomationNode{ID: "next", Role: role}}}, Edges: []models.AutomationLiveEdge{{AutomationEdge: models.AutomationEdge{SourceNodeID: "inbox", TargetNodeID: "next"}}}}
			var shape, details strings.Builder
			if err := automationLiveNodeShape(graph, node).Render(context.Background(), &shape); err != nil {
				t.Fatal(err)
			}
			if err := automationLiveDetailsPanel(graph, "project").Render(context.Background(), &details); err != nil {
				t.Fatal(err)
			}
			for name, output := range map[string]string{"graph": shape.String(), "details": details.String()} {
				if strings.Contains(output, "Project default") != (role == "native_implementation") {
					t.Errorf("unexpected model visibility in %s: %s", name, output)
				}
			}
		})
	}
}

func TestPublicationDestinationLabel(t *testing.T) {
	for _, tc := range []struct {
		target models.ChannelTarget
		want   string
	}{
		{models.ChannelTarget{Platform: "slack", ConnectionID: "bot1", ConnectionName: "Engineering Bot", TargetKind: "channel", TargetID: "C123"}, "Slack · Engineering Bot · Channel C123"},
		{models.ChannelTarget{Platform: "discord", ConnectionID: "bot2", ConnectionName: "Community Bot", TargetKind: "channel", TargetID: "789"}, "Discord · Community Bot · Channel 789"},
		{models.ChannelTarget{Platform: "telegram", ConnectionID: "bot3", ConnectionName: "Support Bot", TargetKind: "chat", TargetID: "-123", ThreadID: "42"}, "Telegram · Support Bot · Chat -123 · Thread 42"},
		{models.ChannelTarget{Platform: "email", ConnectionID: "box1", ConnectionName: "Sales Mailbox", TargetKind: "email", TargetID: "team@example.org"}, "Email · Sales Mailbox · team@example.org"},
		{models.ChannelTarget{Platform: "x", ConnectionID: "x1", ConnectionName: "mycompany", TargetKind: "account", TargetID: "me"}, "X · @mycompany"},
		{models.ChannelTarget{Platform: "x", ConnectionID: "x2", ConnectionName: " @support ", TargetKind: "account", TargetID: "me"}, "X · @support"},
		{models.ChannelTarget{Platform: "x", ConnectionID: "x3", ConnectionName: "  ", TargetKind: "account", TargetID: "me"}, "X · x3 · Account me"},
		{models.ChannelTarget{Platform: "telegram", TargetKind: "chat", Name: "  ", TargetID: "123"}, "Telegram · Chat 123"},
		{models.ChannelTarget{Platform: "email", TargetKind: "email", TargetID: "team@example.org"}, "Email · team@example.org"},
		{models.ChannelTarget{Platform: "slack", ConnectionID: "bot1", TargetKind: "user", TargetID: "D123"}, "Slack · bot1 · DM conversation D123"},
		{models.ChannelTarget{Platform: "slack", ConnectionID: "bot1", TargetKind: "user", TargetID: "U123"}, "Slack · bot1 · User U123"},
		{models.ChannelTarget{Platform: "slack", ConnectionID: "bot1", Name: "Announcements", TargetKind: "channel", TargetID: "C123", ThreadID: "123.45"}, "Slack · bot1 · Channel C123 · Thread 123.45"},
	} {
		if got := publicationDestinationLabel(tc.target); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
	node := models.AutomationLiveNode{AutomationNode: models.AutomationNode{Role: "publish_to_channel", ConfigJSON: `{"destination":"missing-id"}`}}
	fields := automationLiveCardFields(models.AutomationLiveGraph{}, node)
	if len(fields) != 1 || fields[0].Value != "Unavailable destination" {
		t.Fatalf("missing target: %+v", fields)
	}
}
