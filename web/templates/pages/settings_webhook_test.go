package pages

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	templateui "github.com/openvibely/openvibely/web/templates"
)

func TestSettingsContent_WebhookCardsOmitEditOnlyPayloads(t *testing.T) {
	largeSystem := "system-secret-payload-" + strings.Repeat("s", 32*1024)
	largeTitle := "title-template-payload-" + strings.Repeat("t", 32*1024)
	largePrompt := "prompt-template-payload-" + strings.Repeat("p", 32*1024)
	secret := "webhook-secret-value-that-must-not-render"
	webhooks := []models.WebhookEndpoint{{
		ID:                 "wh-1",
		ProjectID:          "project-1",
		Name:               "PagerDuty Alerts",
		Enabled:            true,
		PathToken:          "token-1",
		Secret:             secret,
		SystemInstructions: largeSystem,
		TitleTemplate:      largeTitle,
		PromptTemplate:     largePrompt,
		DefaultPriority:    2,
	}}

	out := renderSettingsContentForWebhookTest(t, webhooks)
	for _, forbidden := range []string{secret, largeSystem, largeTitle, largePrompt, `data-webhook-token=`, `data-webhook-secret=`, `data-webhook-system=`, `data-webhook-agent-ids=`} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("initial Settings HTML contained edit-only webhook payload/attribute %q", forbidden[:min(len(forbidden), 64)])
		}
	}
	for _, expected := range []string{`data-webhook-id="wh-1"`, "PagerDuty Alerts", "openWebhookEditModal('wh-1')"} {
		if !strings.Contains(out, expected) {
			t.Fatalf("initial Settings HTML missing expected compact webhook content %q", expected)
		}
	}
}

func TestSettingsContent_WebhookEditBlocksSaveUntilDetailsHydrate(t *testing.T) {
	out := renderSettingsContentForWebhookTest(t, []models.WebhookEndpoint{{
		ID:              "wh-1",
		ProjectID:       "project-1",
		Name:            "PagerDuty Alerts",
		Enabled:         true,
		PathToken:       "token-1",
		DefaultPriority: 2,
	}})

	for _, expected := range []string{
		`data-webhook-detail-ready="true"`,
		`id="webhook_submit_button"`,
		`id="webhook_git_auto_action" name="git_auto_action"`,
		`id="webhook_merge_target_branch" name="merge_target_branch"`,
		`form.dataset.webhookDetailReady=String(enabled)`,
		`setWebhookEditorState(!id,id?'Loading Webhook…':'Save Webhook')`,
		`if(form.dataset.webhookDetailReady!=='true') return false`,
		`if(signal.aborted || detail.id!==id) return`,
		`section.inert=!enabled`,
		`field('enabled').disabled=!enabled`,
		`setWebhookEditorState(true,'Save Webhook')`,
		`setWebhookEditorState(false,'Load failed')`,
	} {
		if !strings.Contains(out, expected) {
			t.Fatalf("rendered Settings HTML missing webhook edit hydration guard %q", expected)
		}
	}
	for _, forbidden := range []string{
		`selectedWebhookAgentIDsCSV`,
		`webhook_agent_ids')`,
	} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("rendered Settings HTML contains stale webhook agent helper reference %q", forbidden)
		}
	}
}

func TestSettingsContent_WebhookCards200InitialHTMLUnder1MB(t *testing.T) {
	large := strings.Repeat("x", 32*1024)
	secret := strings.Repeat("s", 128)
	webhooks := make([]models.WebhookEndpoint, 200)
	for i := range webhooks {
		webhooks[i] = models.WebhookEndpoint{
			ID:                 fmt.Sprintf("wh-%03d", i),
			ProjectID:          "project-1",
			Name:               fmt.Sprintf("Webhook %03d", i),
			Enabled:            i%2 == 0,
			PathToken:          fmt.Sprintf("token-%03d", i),
			Secret:             secret,
			SystemInstructions: large,
			TitleTemplate:      large,
			PromptTemplate:     large,
			DefaultPriority:    (i % 4) + 1,
		}
	}

	out := renderSettingsContentForWebhookTest(t, webhooks)
	if len(out) >= 1_000_000 {
		t.Fatalf("rendered Settings HTML = %d bytes, want under 1 MB", len(out))
	}
	if strings.Contains(out, large) || strings.Contains(out, secret) {
		t.Fatalf("rendered Settings HTML contains large edit-only webhook payload")
	}
}

func BenchmarkSettingsContentWebhookCards200(b *testing.B) {
	large := strings.Repeat("x", 32*1024)
	webhooks := make([]models.WebhookEndpoint, 200)
	for i := range webhooks {
		webhooks[i] = models.WebhookEndpoint{
			ID:                 fmt.Sprintf("wh-%03d", i),
			ProjectID:          "project-1",
			Name:               fmt.Sprintf("Webhook %03d", i),
			Enabled:            true,
			PathToken:          fmt.Sprintf("token-%03d", i),
			Secret:             strings.Repeat("s", 128),
			SystemInstructions: large,
			TitleTemplate:      large,
			PromptTemplate:     large,
			DefaultPriority:    2,
		}
	}

	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		var buf bytes.Buffer
		if err := settingsContentForWebhookTest(webhooks).Render(context.Background(), &buf); err != nil {
			b.Fatalf("render failed: %v", err)
		}
		if i == 0 {
			b.ReportMetric(float64(buf.Len()), "html_bytes")
		}
	}
}

func renderSettingsContentForWebhookTest(t *testing.T, webhooks []models.WebhookEndpoint) string {
	t.Helper()
	var buf bytes.Buffer
	if err := settingsContentForWebhookTest(webhooks).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render failed: %v", err)
	}
	return buf.String()
}

func settingsContentForWebhookTest(webhooks []models.WebhookEndpoint) interface {
	Render(context.Context, io.Writer) error
} {
	view := defaultChannelsSettingsView("project-1")
	view.Webhooks = webhooks
	return SettingsContent(view)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func TestWebhookRemoteURLAvailability(t *testing.T) {
	remote := remoteid.ID("0123456789abcdef", "project")
	view := ChannelsSettingsView{CurrentProjectID: models.AllProjectsID}
	if view.webhookURLUnavailable("local") || !view.webhookURLUnavailable(remote) {
		t.Fatal("only local projects can use the browser origin")
	}
	view.WebhookServerURLs = map[string]string{"0123456789abcdef": "https://remote.example"}
	if view.webhookURLUnavailable(remote) {
		t.Fatal("remote project address unavailable in All Projects")
	}
	for _, scope := range []string{models.AllProjectsID, models.SharedProjectID("github.com/team/ov")} {
		view.CurrentProjectID = scope
		ctx := templateui.WithProjectNames(t.Context(), []models.Project{{ID: "local", Name: "ov · Local"}, {ID: remote, Name: "ov · Cloud"}})
		var html bytes.Buffer
		if err := webhookEditor(view).Render(ctx, &html); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(html.String(), `value="`+remote+`" data-webhook-base="https://remote.example">ov · Cloud</option>`) {
			t.Fatalf("scope %s: connected project added at render time did not receive its server URL", scope)
		}
	}
	view = ChannelsSettingsView{CurrentProjectID: remote}
	if !view.webhookURLUnavailable(remote) {
		t.Fatal("missing single-project address allowed local fallback")
	}
	view.WebhookBaseURL = "https://remote.example"
	if view.webhookURLUnavailable(remote) {
		t.Fatal("single-project address unavailable")
	}
}

func TestWebhookEditorRotateSecret(t *testing.T) {
	out := renderSettingsContentForWebhookTest(t, []models.WebhookEndpoint{{ID: "wh-1", ProjectID: "project-1"}})
	for _, expected := range []string{
		`type="button" id="webhook_rotate_secret" class="btn btn-ghost btn-xs" hidden>Rotate Secret`,
		`rotate.hidden=true; rotate.onclick=null`,
		`rotate.onclick=()=>rotateSecret(id,pid,signal)`,
		`'/rotate-secret?project_id='+encodeURIComponent(pid)`,
		`form.querySelector('#webhook_secret_display').value=secret`,
	} {
		if !strings.Contains(out, expected) {
			t.Errorf("webhook editor missing rotation control or behavior %q", expected)
		}
	}
}
