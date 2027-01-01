package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
)

func TestChannelsWebhookDesktopURL(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	h.SetDesktopMode(true)
	h.SetDesktopInvitationBaseURL("http://127.0.0.1:43210/")
	for _, tt := range []struct {
		project, public, want string
		native                bool
	}{
		{"default", "", "http://127.0.0.1:43210", true},
		{models.AllProjectsID, "", "http://127.0.0.1:43210", true},
		{"default", "https://app.example.org/", "https://app.example.org", true},
		{"default", "", "", false},
	} {
		h.SetAppBaseURL(tt.public)
		req := httptest.NewRequest(http.MethodGet, "/channels?project_id="+tt.project, nil)
		if tt.native {
			req.Header.Set("X-OpenVibely-Native-Window", "1")
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `data-webhook-base-url="`+tt.want+`"`) {
			t.Errorf("project %s native=%v expected webhook base %q, status %d", tt.project, tt.native, tt.want, rec.Code)
		}
	}
}

func TestChannelsPageIgnoresRetiredXCredentials(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	for _, route := range e.Routes() {
		if route.Path == "/channels/x/configure" || route.Path == "/channels/x/test" {
			t.Fatalf("retired X endpoint registered: %s", route.Path)
		}
	}
	ctx := targetOwnerContext(t)
	secrets := map[string]string{
		"x_consumer_key":        "browser-x-consumer-key",
		"x_consumer_secret":     "browser-x-consumer-secret",
		"x_access_token":        "browser-x-access-token",
		"x_access_token_secret": "browser-x-access-token-secret",
	}
	for key, value := range secrets {
		if err := h.settingsRepo.Set(ctx, key, value); err != nil {
			t.Fatalf("save X setting %s: %v", key, err)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/channels?project_id=default", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, expected := range []string{
		`data-channel-type="x"`,
		`hx-post="/channels/x/configure?project_id=`,
		`name="x_consumer_key"`,
		`name="x_consumer_secret"`,
		`name="x_access_token"`,
		`name="x_access_token_secret"`,
	} {
		if strings.Contains(body, expected) {
			t.Fatalf("unexpected legacy X control %q", expected)
		}
	}
	for _, secret := range secrets {
		if strings.Contains(body, secret) {
			t.Fatalf("configured X page exposed OAuth secret %q", secret)
		}
	}
}

func cardSectionByType(body, channelType string) string {
	start := strings.Index(body, `data-channel-type="`+channelType+`"`)
	if start == -1 {
		return ""
	}
	next := strings.Index(body[start+1:], `data-channel-type="`)
	if next == -1 {
		return body[start:]
	}
	return body[start : start+1+next]
}

func titleSection(cardBody string) string {
	titleStart := strings.Index(cardBody, `<h3 class="font-bold flex items-center gap-2">`)
	if titleStart == -1 {
		return ""
	}
	titleEnd := strings.Index(cardBody[titleStart:], `</h3>`)
	if titleEnd == -1 {
		return ""
	}
	return cardBody[titleStart : titleStart+titleEnd+len(`</h3>`)]
}

func inputTagByID(body, id string) string {
	return inputTagByAttribute(body, "id", id)
}

func inputTagByName(body, name string) string {
	return inputTagByAttribute(body, "name", name)
}

func inputTagByAttribute(body, attr, value string) string {
	marker := attr + `="` + value + `"`
	attrIdx := strings.Index(body, marker)
	if attrIdx == -1 {
		return ""
	}
	return inputTagEndingAt(body, attrIdx)
}

func inputTagBeforeText(body, text string) string {
	textIdx := strings.Index(body, text)
	if textIdx == -1 {
		return ""
	}
	return inputTagEndingAt(body, textIdx)
}

func inputTagEndingAt(body string, endBefore int) string {
	start := strings.LastIndex(body[:endBefore], "<input")
	if start == -1 {
		return ""
	}
	endRel := strings.Index(body[start:], ">")
	if endRel == -1 {
		return ""
	}
	return body[start : start+endRel+1]
}

func optionTagByValue(body, value string) string {
	marker := `value="` + value + `"`
	valueIdx := strings.Index(body, marker)
	if valueIdx == -1 {
		return ""
	}
	start := strings.LastIndex(body[:valueIdx], "<option")
	if start == -1 {
		return ""
	}
	endRel := strings.Index(body[start:], "</option>")
	if endRel == -1 {
		return ""
	}
	return body[start : start+endRel+len("</option>")]
}

func assertIndexOrder(t *testing.T, body, first, second, message string) {
	t.Helper()
	firstIdx := strings.Index(body, first)
	if firstIdx == -1 {
		t.Fatalf("missing marker %q", first)
	}
	secondIdx := strings.Index(body, second)
	if secondIdx == -1 {
		t.Fatalf("missing marker %q", second)
	}
	if firstIdx > secondIdx {
		t.Fatal(message)
	}
}

func TestChannelsPageRendersCardLayout(t *testing.T) {
	_, e, _ := setupTestHandler(t)

	req := httptest.NewRequest(http.MethodGet, "/channels?project_id=default", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	body := rec.Body.String()

	// Verify empty-state card-based layout is present
	if !strings.Contains(body, "No channels added yet") {
		t.Error("expected empty state when no channels are configured")
	}

	// Verify no active telegram card by default
	if strings.Contains(body, `data-channel-type="telegram"`) {
		t.Error("did not expect telegram card before channel is added")
	}

	// Verify dropdown handler still present for channel cards
	if !strings.Contains(body, "handleDropdownToggle") {
		t.Error("expected dropdown menu handler")
	}

	// Verify modal for telegram editing
	if !strings.Contains(body, "channel_modal") {
		t.Error("expected channel configuration modal")
	}
	if !strings.Contains(body, `id="channel_form"`) {
		t.Error("expected telegram channel form")
	}
	if !strings.Contains(body, `hx-post="/channels/telegram?project_id=`) {
		t.Error("expected telegram channel form to submit via HTMX")
	}
	if !strings.Contains(body, `hx-swap="none"`) {
		t.Error("expected telegram channel form to submit in-place without swapping")
	}

	// Verify add-channel dropdown menu exists
	if !strings.Contains(body, "All channels added") && !strings.Contains(body, "GitHub") {
		t.Error("expected add-channel dropdown options")
	}

	// Verify "Add Channel" button
	if !strings.Contains(body, `<button type="button" tabindex="0" class="sidebar-toggle-btn header-action-btn btn btn-ghost btn-sm btn-square" aria-label="Add Channel" data-tooltip-disabled onclick="handleDropdownToggle(event)">`) {
		t.Error("expected Add Channel button")
	}

	// Verify all first-class channel integrations are available instead of placeholder cards.
	if strings.Contains(body, "Coming Soon") {
		t.Error("did not expect Coming Soon section for first-class channels")
	}

	// Verify add modal includes available channel options
	if !strings.Contains(body, "GitHub") || !strings.Contains(body, "Telegram Bot") || !strings.Contains(body, "Slack") || !strings.Contains(body, "Discord") {
		t.Error("expected add-channel options for GitHub, Slack, Discord, and Telegram")
	}
	if strings.Contains(body, "Discord Bot") || strings.Contains(body, "Discord Bot Coming Soon") {
		t.Error("did not expect Discord to render as coming soon")
	}
	if !strings.Contains(body, `id="discord_config_modal"`) || !strings.Contains(body, `hx-post="/channels/discord/configure?project_id=`) {
		t.Error("expected Discord configuration modal")
	}
	if !strings.Contains(body, `id="discord_config_modal" class="modal" onclose="resetDiscordConfigForm()"`) ||
		!strings.Contains(body, `function resetDiscordConfigForm()`) ||
		!strings.Contains(body, `form.reset();`) ||
		!strings.Contains(body, `resetSecretInputVisibility('discord_bot_token')`) {
		t.Error("expected Discord configuration modal to reset unsaved edits and masked token state on close/reopen")
	}
	discordFormIdx := strings.Index(body, `id="discord_config_form"`)
	if discordFormIdx == -1 {
		t.Fatal("expected Discord config form")
	}
	discordFormTagEnd := strings.Index(body[discordFormIdx:], `>`)
	if discordFormTagEnd == -1 {
		t.Fatal("expected Discord config form opening tag to close")
	}
	discordFormTag := body[discordFormIdx : discordFormIdx+discordFormTagEnd]
	if strings.Contains(discordFormTag, `hx-on::after-request`) {
		t.Error("did not expect Discord config form to have a parent after-request close hook that can catch authorized-user HTMX requests")
	}
	if !strings.Contains(body, `var requestConfig = detail.requestConfig || {}`) ||
		!strings.Contains(body, `var rawPath = requestConfig.path || (detail.pathInfo && detail.pathInfo.requestPath) || detail.path || ''`) ||
		!strings.Contains(body, `var rp = String(rawPath).split('?')[0]`) ||
		!strings.Contains(body, `'/channels/discord/configure': 'discord_config_modal'`) ||
		!strings.Contains(body, `document.getElementById('discord_config_modal')`) {
		t.Error("expected Discord configuration modal to close after successful configure save using robust HTMX request path detection")
	}
	if !strings.Contains(body, `hx-post="/channels/discord/authorized-users"`) ||
		!strings.Contains(body, `hx-target="#discord-authorized-users"`) ||
		!strings.Contains(body, `hx-include="#discord-authorized-users-add-controls"`) {
		t.Error("expected Discord authorized-user Add to update the allowlist fragment without closing the config modal")
	}
	for _, removed := range []string{`name="discord_default_channel_id"`, `name="discord_free_response_channels"`, `name="discord_require_mention"`, "Default Channel ID", "Free-Response Channel IDs", "Require bot mention"} {
		if strings.Contains(body, removed) {
			t.Fatalf("did not expect removed Discord free-response/default-channel setting %q in Channels page", removed)
		}
	}
	if !strings.Contains(body, "DMs are supported. In guild channels, users must mention the bot.") {
		t.Fatal("expected Discord modal copy to state guild messages require bot mention")
	}
}

func TestChannelsPageTelegramRichMessagesToggleDefaultsCheckedAndHonorsSavedFalse(t *testing.T) {
	h, e, _ := setupTestHandler(t)

	req := httptest.NewRequest(http.MethodGet, "/channels?project_id=default", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="channel_telegram_rich_messages_v2"`) {
		t.Fatal("expected Telegram rich messages toggle in channel modal")
	}
	if !strings.Contains(body, "Telegram Rich Messages V2") {
		t.Fatal("expected rich messages toggle label")
	}
	if !strings.Contains(body, "Use Telegram Bot API 10.1 rich formatting for assistant responses when supported.") {
		t.Fatal("expected rich messages help copy")
	}
	if !strings.Contains(body, `name="telegram_rich_messages_v2"`) || !strings.Contains(body, `value="true"`) {
		t.Fatal("expected rich messages setting to be posted with the Telegram form")
	}
	section := inputTagByID(body, "channel_telegram_rich_messages_v2")
	if !strings.Contains(section, "checked") {
		t.Fatal("expected rich messages toggle checked by default when setting is missing")
	}

	if err := h.settingsRepo.Set(targetOwnerContext(t), service.TelegramSettingRichMessagesV2, "false"); err != nil {
		t.Fatalf("failed to seed rich messages setting: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/channels?project_id=default", nil)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	body = rec.Body.String()
	section = inputTagByID(body, "channel_telegram_rich_messages_v2")
	if strings.Contains(section, "checked") {
		t.Fatal("expected rich messages toggle unchecked when setting is explicitly false")
	}
	if !strings.Contains(body, "if (richToggle) richToggle.checked = true;") {
		t.Fatal("expected add Telegram flow to default rich messages toggle on")
	}
	if !strings.Contains(body, "if (richToggle) richToggle.checked = richToggle.defaultChecked;") {
		t.Fatal("expected edit Telegram flow to restore saved rich messages preference")
	}
}

func TestChannelsPageOmitsSavedTargetEditor(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	targetRepo := db.ChannelTargets
	h.SetChannelTargetRepo(targetRepo)
	seedTarget := models.ChannelTarget{
		ID:             persistence.NewID(),
		ProjectID:      "default",
		Platform:       "email",
		Name:           "client",
		TargetID:       "client@example.com",
		Home:           true,
		DefaultSubject: "Original subject",
	}
	if err := db.Fixtures.SeedChannelTarget(context.Background(), seedTarget); err != nil {
		t.Fatalf("failed to seed outbound target: %v", err)
	}
	h.SetSlackService(&fakeSlackService{
		statusFn: func(ctx context.Context) (service.SlackConnectionStatus, error) {
			return service.SlackConnectionStatus{Configured: true, Connected: true}, nil
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/channels?project_id=default", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	body := rec.Body.String()
	for _, want := range []string{
		`id="channels-container"`,
		`hx-get="/channels?project_id=default"`,
		`hx-trigger="channels-refresh from:body"`,
		`hx-target="this"`,
		`hx-swap="outerHTML"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected Channels container refresh contract to contain %q", want)
		}
	}
	for _, removed := range []string{"Outbound Message Targets", "outbound_targets_modal", "outbound-targets", seedTarget.TargetID} {
		if strings.Contains(body, removed) {
			t.Errorf("removed target editor still renders %q", removed)
		}
	}
	for _, route := range e.Routes() {
		if strings.HasPrefix(route.Path, "/channels/outbound-targets") || route.Path == "/channels/send-message-explicit-targets" {
			t.Errorf("removed route still registered %s", route.Path)
		}
	}
}

func TestChannelsPageUsesCompactAgentPickerProjection(t *testing.T) {
	db := teststores.New(t, teststores.WithIOCounting())
	counter := db.IO
	env := wireTestHandler(t, db.Stores, testHandlerOptions{})
	h, e := env.Handler, env.Echo
	agentRepo := db.Agents
	h.SetAgentRepo(agentRepo)

	alpha := &models.Agent{Name: "Alpha Picker", Enabled: true, SelectableAsPrimary: true, SystemPrompt: strings.Repeat("large hidden prompt ", 1024), ToolConfig: models.AgentToolConfig{ScopedFiles: []models.ScopedFilesConfig{{Directory: "src", Permissions: []string{"read"}}}}}
	if err := agentRepo.Create(targetOwnerContext(t), alpha); err != nil {
		t.Fatalf("create alpha agent: %v", err)
	}
	zulu := &models.Agent{Name: "Zulu Picker", Enabled: true, SelectableAsPrimary: true, SystemPrompt: strings.Repeat("large hidden prompt ", 1024)}
	if err := agentRepo.Create(targetOwnerContext(t), zulu); err != nil {
		t.Fatalf("create zulu agent: %v", err)
	}
	archived := &models.Agent{Name: "Archived Picker", GeneratedStatus: models.AgentStatusArchived}
	if err := agentRepo.Create(targetOwnerContext(t), archived); err != nil {
		t.Fatalf("create archived agent: %v", err)
	}

	counter.Reset()
	counter.SetEnabled(true)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/channels?project_id=default", nil)
	req.Header.Set("HX-Request", "true")
	e.ServeHTTP(rec, req)
	counter.SetEnabled(false)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d; body=%s", rec.Code, rec.Body.String())
	}

	if got := counter.Snapshot().AgentReads; got != 0 || strings.Contains(rec.Body.String(), alpha.ID) {
		t.Fatal("Channels should defer agent options until the editor opens")
	}
	counter.SetEnabled(true)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tasks/new?agent_options=1&project_id=default", nil))
	counter.SetEnabled(false)
	if rec.Code != http.StatusOK {
		t.Fatalf("agent options: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	alphaIdx := strings.Index(body, alpha.ID)
	zuluIdx := strings.Index(body, zulu.ID)
	if alphaIdx == -1 || zuluIdx == -1 {
		t.Fatalf("expected compact picker IDs in webhook picker response; alpha=%d zulu=%d body=%s", alphaIdx, zuluIdx, body)
	}
	if alphaIdx > zuluIdx {
		t.Fatalf("expected picker JSON to keep name ASC order, alpha index %d after zulu index %d", alphaIdx, zuluIdx)
	}
	forbiddenBody := []string{archived.ID, "large hidden prompt", "scoped_files", "tool_config"}
	for _, forbidden := range forbiddenBody {
		if strings.Contains(body, forbidden) {
			t.Fatalf("Channels response contained hidden picker payload %q", forbidden)
		}
	}

	if got := counter.Snapshot().AgentReads; got != 1 {
		t.Fatalf("physical picker reads=%d,want 1", got)
	}

}

func TestChannelsPageBatchesSettingsReadsAndPreservesRenderedValues(t *testing.T) {
	stores := teststores.New(t, teststores.WithIOCounting())
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{taskGoals: true})
	tc := testContextFromHandler(t, env, stores)
	selectedProject := tc.CreateProject().WithName("Channels Batch Settings Project").Build()
	otherProject := tc.CreateProject().WithName("Other Channels Project").Build()
	seedRepresentativeChannelsSettings(t, tc.settingsRepo, selectedProject.ID, otherProject.ID)

	stores.IO.Reset()
	stores.IO.SetEnabled(true)
	rec := tc.HTMX().Get("/channels?project_id=" + url.QueryEscape(selectedProject.ID)).Execute()
	stores.IO.SetEnabled(false)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected Channels status 200, got %d; body=%s", rec.Code, rec.Body.String())
	}

	stats := stores.IO.Snapshot()
	if stats.SettingsSnapshotReads != 1 || stats.SettingsSingleReads != 0 {
		t.Fatalf("expected one physical settings snapshot read and no single-setting reads, got %+v", stats)
	}

	body := rec.Body.String()
	for _, secret := range []string{"batch-private-key", "batch-pat", "email-secret"} {
		if strings.Contains(body, secret) {
			t.Fatal("Channels returned saved credentials")
		}
	}
	for _, snippet := range []string{
		`name="github_app_id" class="input input-bordered" value="98765"`,
		`name="github_app_slug" class="input input-bordered" value="batch-app"`,

		`name="github_api_endpoint"`,
		`value="https://ghe.example/api/v3"`,
		`name="slack_client_id" class="input input-bordered" value="slack-client-id"`,
		`value="slack-client-secret"`,
		`value="slack-app-token"`,
		`value="slack-bot-override"`,
		`value="discord-bot-token"`,
	} {
		if !strings.Contains(body, snippet) {
			t.Fatalf("Channels response missing seeded setting snippet %q", snippet)
		}
	}
	if tag := inputTagByID(body, "channel_telegram_rich_messages_v2"); !strings.Contains(tag, "checked") {
		t.Fatalf("expected channel_telegram_rich_messages_v2 to render checked, got %s", tag)
	}
	for _, label := range []string{
		"Send task responses to Telegram",
		"Send task completion/failure notifications for Slack-created tasks",
		"Send task completion/failure notifications for Discord-created tasks",
	} {
		if tag := inputTagBeforeText(body, label); strings.Contains(tag, "checked") {
			t.Fatalf("expected checkbox before %q to render unchecked from saved false setting, got %s", label, tag)
		}
	}
	for _, option := range []struct {
		value string
		label string
	}{
		{service.GitHubAuthModeApp, "GitHub App"},
		{service.SlackBotTokenSourceManual, "Manual Override Token"},
	} {
		tag := optionTagByValue(body, option.value)
		if !strings.Contains(tag, "selected") || !strings.Contains(tag, option.label) {
			t.Fatalf("expected option %q to render selected with label %q, got %s", option.value, option.label, tag)
		}
	}
}

func TestChannelsPageDefaultsStillRenderWhenSettingsAreMissing(t *testing.T) {
	tc := NewStoreTestContext(t)
	rec := tc.HTMX().Get("/channels?project_id=default").Execute()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected Channels status 200, got %d; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if tag := inputTagByID(body, "channel_telegram_rich_messages_v2"); !strings.Contains(tag, "checked") {
		t.Fatalf("expected Telegram rich messages default checked, got %s", tag)
	}
	for _, option := range []struct {
		value string
		label string
	}{
		{service.SlackBotTokenSourceOAuth, "OAuth Callback Token"},
	} {
		tag := optionTagByValue(body, option.value)
		if !strings.Contains(tag, "selected") || !strings.Contains(tag, option.label) {
			t.Fatalf("expected default option %q to render selected with label %q, got %s", option.value, option.label, tag)
		}
	}
	if strings.Contains(body, "Explicit targets allowed") {
		t.Fatal("explicit send targets should default disabled when project setting is missing")
	}
}

func BenchmarkHandlerChannelsSettingsBatchedContention(b *testing.B) {
	db := teststores.New(b)
	wired := wireTestHandler(b, db.Stores, testHandlerOptions{})
	h, e := wired.Handler, wired.Echo
	project := createProjectTB(b, h, "Channels Settings Benchmark Project")
	settingsRepo := db.Settings
	seedRepresentativeChannelsSettings(b, settingsRepo, project.ID, "other-project")
	h.settingsRepo = settingsRepo
	h.SetChannelTargetRepo(db.ChannelTargets)

	var totalLightweightLatency int64
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		queryAcquired := make(chan struct{})
		var once sync.Once
		db.ObserveSettingsReads(nil, func() { once.Do(func() { close(queryAcquired) }) })

		errCh := make(chan error, 1)
		go func() {
			rec := htmxGet(e, "/channels?project_id="+url.QueryEscape(project.ID))
			if rec.Code != http.StatusOK {
				errCh <- fmt.Errorf("Channels request status=%d", rec.Code)
				return
			}
			errCh <- nil
		}()
		select {
		case <-queryAcquired:
		case err := <-errCh:
			b.Fatalf("Channels request ended before app_settings query started: %v", err)
		case <-time.After(2 * time.Second):
			b.Fatal("Channels app_settings query did not start")
		}
		lightweightStart := time.Now()
		if _, err := h.projectSvc.List(context.Background()); err != nil {
			b.Fatalf("lightweight project list: %v", err)
		}
		totalLightweightLatency += time.Since(lightweightStart).Nanoseconds()
		if err := <-errCh; err != nil {
			b.Fatal(err)
		}
		db.ObserveSettingsReads(nil, nil)
	}
	b.ReportMetric(float64(totalLightweightLatency)/float64(b.N), "lightweight_db_block_ns/op")
}

func seedRepresentativeChannelsSettings(t testing.TB, settingsRepo persistence.SettingsStore, projectID, otherProjectID string) {
	t.Helper()
	ctx := targetOwnerContext(t)
	settings := map[string]string{
		service.TelegramSettingBotToken:             "telegram-batch-token",
		service.TelegramSettingSendResponses:        "false",
		service.TelegramSettingRichMessagesV2:       "true",
		service.GitHubSettingAuthMode:               service.GitHubAuthModeApp,
		service.GitHubSettingAppID:                  "98765",
		service.GitHubSettingAppSlug:                "batch-app",
		service.GitHubSettingAppPrivateKey:          "batch-private-key",
		service.GitHubSettingPAT:                    "batch-pat",
		service.GitHubSettingAPIEndpoint:            "https://ghe.example/api/v3",
		service.SlackSettingClientID:                "slack-client-id",
		service.SlackSettingClientSecret:            "slack-client-secret",
		service.SlackSettingAppToken:                "slack-app-token",
		service.SlackSettingBotTokenOverride:        "slack-bot-override",
		service.SlackSettingBotTokenSource:          service.SlackBotTokenSourceManual,
		service.SlackSettingBotToken:                "slack-oauth-bot-token",
		service.SlackSettingSendResponses:           "false",
		service.DiscordSettingBotToken:              "discord-bot-token",
		service.DiscordSettingSendResponses:         "false",
		service.EmailSettingProvider:                service.EmailProviderFastmail,
		service.EmailSettingAddress:                 "bot@example.com",
		service.EmailSettingPassword:                "email-secret",
		service.EmailSettingIMAPHost:                "imap.example.com",
		service.EmailSettingIMAPPort:                "1993",
		service.EmailSettingSMTPHost:                "smtp.example.com",
		service.EmailSettingSMTPPort:                "2587",
		service.EmailSettingPollIntervalSeconds:     "45",
		service.EmailSettingSendResponses:           "false",
		service.EmailSettingSkipAttachments:         "true",
		service.EmailSettingMarkExistingSeenOnStart: "false",
	}
	for key, value := range settings {
		if err := settingsRepo.Set(ctx, key, value); err != nil {
			t.Fatalf("seed setting %s: %v", key, err)
		}
	}
}

func TestChannelsPageOmitsLegacyExplicitTargetsSetting(t *testing.T) {
	tc := NewStoreTestContext(t)
	if err := tc.settingsRepo.Set(targetOwnerContext(t), service.SendMessageAllowExplicitTargetsSetting+":default", "true"); err != nil {
		t.Fatalf("failed to seed explicit target policy: %v", err)
	}

	full := tc.HTTP().Get("/channels?project_id=default").Execute()
	if full.Code != http.StatusOK {
		t.Fatalf("expected full-page status 200, got %d", full.Code)
	}
	htmx := tc.HTMX().Get("/channels?project_id=default").Execute()
	if htmx.Code != http.StatusOK {
		t.Fatalf("expected HTMX status 200, got %d", htmx.Code)
	}

	fullBody := full.Body.String()
	htmxBody := htmx.Body.String()
	for _, body := range []string{fullBody, htmxBody} {
		if strings.Contains(body, "Explicit targets allowed") || strings.Contains(body, "send-message-explicit-targets") {
			t.Fatal("obsolete target controls rendered")
		}
	}
}

func TestChannelsPageConnectedCardsHideTokenSpecificTextAndActions(t *testing.T) {
	h, e, _ := setupTestHandler(t)

	h.SetGitHubService(&fakeGitHubService{
		statusFn: func(ctx context.Context) (service.GitHubConnectionStatus, error) {
			return service.GitHubConnectionStatus{
				Configured: true,
				Connected:  true,
				AuthMode:   service.GitHubAuthModePAT,
			}, nil
		},
	})

	if err := h.settingsRepo.Set(targetOwnerContext(t), "telegram_bot_token", "test-token"); err != nil {
		t.Fatalf("failed to seed telegram token: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/channels?project_id=default", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	body := rec.Body.String()
	if !strings.Contains(body, `data-channel-type="github"`) {
		t.Fatal("expected connected GitHub card")
	}
	if !strings.Contains(body, `data-channel-type="telegram"`) {
		t.Fatal("expected connected Telegram card")
	}
	if strings.Contains(body, `data-channel-type="slack"`) {
		t.Fatal("did not expect Slack card when not configured")
	}
	if strings.Contains(body, `data-channel-type="discord"`) {
		t.Fatal("did not expect Discord card when not configured")
	}
	if strings.Contains(body, "Clear Token") {
		t.Fatal("did not expect Clear Token action on connected GitHub card")
	}
	if strings.Contains(body, "Token configured") {
		t.Fatal("did not expect token configured text on connected Telegram card")
	}
	if !strings.Contains(body, `data-icon="telegram-brand"`) {
		t.Fatal("expected Telegram brand icon marker on connected Telegram card")
	}
	// Check icon uses currentColor (theme-adaptive) not hardcoded colors
	if !strings.Contains(body, `fill="currentColor"`) {
		t.Fatal("expected Telegram icon to use fill=\"currentColor\" for theme adaptation")
	}
	// Verify it's the official Simple Icons Telegram path (not custom/broken)
	if !strings.Contains(body, `M11.944 0A12 12 0 0 0 0 12a12 12 0 0 0 12 12`) {
		t.Fatal("expected official Telegram icon path from Simple Icons")
	}
	if strings.Contains(body, `fill="#229ED9"`) || strings.Contains(body, `fill="#fff"`) {
		t.Fatal("Telegram icon should not use hardcoded brand colors")
	}
	if strings.Contains(body, `M8 10h.01M12 10h.01M16 10h.01`) {
		t.Fatal("did not expect legacy chat bubble icon path for Telegram card")
	}
}

func TestChannelsPageStatusBadgesRenderAtBottomOfDetailsSection(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)

	h.SetGitHubService(&fakeGitHubService{
		statusFn: func(ctx context.Context) (service.GitHubConnectionStatus, error) {
			return service.GitHubConnectionStatus{
				Configured:   true,
				Connected:    true,
				AuthMode:     service.GitHubAuthModePAT,
				AccountLogin: "ov-user",
			}, nil
		},
	})
	h.SetSlackService(&fakeSlackService{
		statusFn: func(ctx context.Context) (service.SlackConnectionStatus, error) {
			return service.SlackConnectionStatus{Configured: true, Connected: true, TeamName: "OpenVibely"}, nil
		},
	})
	h.SetDiscordService(&fakeDiscordService{
		statusFn: func(ctx context.Context) (service.DiscordConnectionStatus, error) {
			return service.DiscordConnectionStatus{Configured: true, Connected: true, Running: true, BotUserID: "bot-1"}, nil
		},
	})

	if err := h.settingsRepo.Set(targetOwnerContext(t), "telegram_bot_token", "test-token"); err != nil {
		t.Fatalf("failed to seed telegram token: %v", err)
	}

	if h.slackAuthRepo != nil {
		if err := h.slackAuthRepo.Create(targetOwnerContext(t), &models.SlackAuthorizedUser{
			ProjectID:   "default",
			SlackUserID: "U123",
			DisplayName: "Slack User",
			AddedBy:     "test",
		}); err != nil {
			t.Fatalf("failed to seed slack authorized user: %v", err)
		}
	}
	if h.telegramAuthRepo == nil {
		h.SetTelegramAuthRepo(db.TelegramAuth)
	}
	if err := h.telegramAuthRepo.Create(targetOwnerContext(t), &models.TelegramAuthorizedUser{
		ProjectID:        "default",
		TelegramUserID:   1001,
		TelegramUsername: "tguser",
		DisplayName:      "Telegram User",
		AddedBy:          "test",
	}); err != nil {
		t.Fatalf("failed to seed telegram authorized user: %v", err)
	}
	if h.discordAuthRepo == nil {
		h.SetDiscordAuthRepo(db.DiscordAuth)
	}
	if err := h.discordAuthRepo.Create(targetOwnerContext(t), &models.DiscordAuthorizedUser{
		ProjectID:     "default",
		DiscordUserID: "1002",
		DisplayName:   "Discord User",
		AddedBy:       "test",
	}); err != nil {
		t.Fatalf("failed to seed discord authorized user: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/channels?project_id=default", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	body := rec.Body.String()
	for _, channelType := range []string{"github", "slack", "discord", "telegram"} {
		card := cardSectionByType(body, channelType)
		if card == "" {
			t.Fatalf("expected %s card to render", channelType)
		}
		title := titleSection(card)
		if strings.Contains(title, "badge") {
			t.Fatalf("expected %s title row to not include status badge", channelType)
		}
	}

	githubCard := cardSectionByType(body, "github")
	if !strings.Contains(githubCard, `<span class="badge badge-sm badge-success">Connected</span>`) {
		t.Fatal("expected github connected badge in details section")
	}
	assertIndexOrder(
		t,
		githubCard,
		`Account: ov-user`,
		`<span class="badge badge-sm badge-success">Connected</span>`,
		"expected github status badge below account metadata",
	)

	slackCard := cardSectionByType(body, "slack")
	if !strings.Contains(slackCard, `<span class="badge badge-sm badge-success">Connected</span>`) {
		t.Fatal("expected slack connected badge in details section")
	}
	assertIndexOrder(
		t,
		slackCard,
		`Authorized users:</span>`,
		`<span class="badge badge-sm badge-success">Connected</span>`,
		"expected slack status badge below authorized users",
	)

	discordCard := cardSectionByType(body, "discord")
	if !strings.Contains(discordCard, `<span class="badge badge-sm badge-success">Connected</span>`) {
		t.Fatal("expected discord connected badge in details section")
	}
	assertIndexOrder(
		t,
		discordCard,
		`Authorized users:</span>`,
		`<span class="badge badge-sm badge-success">Connected</span>`,
		"expected discord status badge below authorized users",
	)

	telegramCard := cardSectionByType(body, "telegram")
	if !strings.Contains(telegramCard, `<span class="badge badge-sm badge-warning">Not Connected</span>`) && !strings.Contains(telegramCard, `<span class="badge badge-sm badge-success">Connected</span>`) {
		t.Fatal("expected telegram status badge in details section")
	}
	if strings.Contains(telegramCard, `<span class="badge badge-sm badge-warning">Not Connected</span>`) {
		assertIndexOrder(
			t,
			telegramCard,
			`Authorized users:</span>`,
			`<span class="badge badge-sm badge-warning">Not Connected</span>`,
			"expected telegram status badge below authorized users",
		)
	}
	if strings.Contains(telegramCard, `<span class="badge badge-sm badge-success">Connected</span>`) {
		assertIndexOrder(
			t,
			telegramCard,
			`Authorized users:</span>`,
			`<span class="badge badge-sm badge-success">Connected</span>`,
			"expected telegram status badge below authorized users",
		)
	}
}

func TestChannelsPageTelegramMenuShowsDeleteAndNoChannelMenuUsesRemove(t *testing.T) {
	h, e, _ := setupTestHandler(t)

	h.SetGitHubService(&fakeGitHubService{
		statusFn: func(ctx context.Context) (service.GitHubConnectionStatus, error) {
			return service.GitHubConnectionStatus{Configured: true, Connected: true, AuthMode: service.GitHubAuthModePAT}, nil
		},
	})
	h.SetSlackService(&fakeSlackService{
		statusFn: func(ctx context.Context) (service.SlackConnectionStatus, error) {
			return service.SlackConnectionStatus{Configured: true, Connected: true}, nil
		},
	})
	h.SetDiscordService(&fakeDiscordService{
		statusFn: func(ctx context.Context) (service.DiscordConnectionStatus, error) {
			return service.DiscordConnectionStatus{Configured: true, Connected: true, Running: true}, nil
		},
	})
	if err := h.settingsRepo.Set(targetOwnerContext(t), "telegram_bot_token", "test-token"); err != nil {
		t.Fatalf("failed to seed telegram token: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/channels?project_id=default", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	body := rec.Body.String()
	for _, channelType := range []string{"github", "slack", "discord", "telegram"} {
		card := cardSectionByType(body, channelType)
		if card == "" {
			t.Fatalf("expected %s card to render", channelType)
		}
		if channelType == "github" {
			if strings.Contains(card, "data-menu-content") || strings.Contains(card, "channel:github") {
				t.Fatal("global GitHub status must not offer unversioned edits or deletion")
			}
			continue
		}
		_, content, found := strings.Cut(card, "data-menu-content")
		menu, _, closed := strings.Cut(content, "</ul>")
		if !found || !closed {
			t.Fatalf("expected %s card menu to render", channelType)
		}
		if !strings.Contains(menu, ">Delete</button>") {
			t.Fatalf("expected %s card menu to contain Delete action", channelType)
		}
		if strings.Contains(menu, ">Remove</button>") {
			t.Fatalf("did not expect %s card menu to contain Remove action", channelType)
		}
	}
	if strings.Contains(body, ">Remove<") {
		t.Fatal("did not expect any channels card action to render Remove")
	}
}

func TestChannelsPageDeleteActionsUseConfirmationDialog(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	webhookRepo := db.Webhooks
	h.SetWebhookRepo(webhookRepo)

	h.SetGitHubService(&fakeGitHubService{
		statusFn: func(ctx context.Context) (service.GitHubConnectionStatus, error) {
			return service.GitHubConnectionStatus{Configured: true, Connected: true, AuthMode: service.GitHubAuthModePAT}, nil
		},
	})
	h.SetSlackService(&fakeSlackService{
		statusFn: func(ctx context.Context) (service.SlackConnectionStatus, error) {
			return service.SlackConnectionStatus{Configured: true, Connected: true}, nil
		},
	})
	h.SetDiscordService(&fakeDiscordService{
		statusFn: func(ctx context.Context) (service.DiscordConnectionStatus, error) {
			return service.DiscordConnectionStatus{Configured: true, Connected: true, Running: true}, nil
		},
	})
	if err := h.settingsRepo.Set(targetOwnerContext(t), "telegram_bot_token", "test-token"); err != nil {
		t.Fatalf("failed to seed telegram token: %v", err)
	}
	webhook := &models.WebhookEndpoint{ProjectID: "default", Name: "Deploy Alerts", Enabled: true, DefaultPriority: 2}
	if err := webhookRepo.Create(targetOwnerContext(t), webhook); err != nil {
		t.Fatalf("failed to seed webhook: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/channels?project_id=default", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	body := rec.Body.String()
	for _, marker := range []string{
		`id="delete_channel_confirm_modal"`,
		`id="delete_channel_name"`,
		`onclick="closeDeleteChannelConfirm()"`,
		`class="btn btn-error" onclick="confirmDeleteChannel()"`,
		`Are you sure you want to delete`,
		`This action cannot be undone.`,
		`htmx.ajax(pendingDeleteChannelMethod, pendingDeleteChannelURL, { swap: 'none' })`,
	} {
		if !strings.Contains(body, marker) {
			t.Fatalf("expected channels delete confirmation markup to contain %q", marker)
		}
	}

	for _, tc := range []struct {
		channelType string
		name        string
		url         string
		method      string
	}{
		{channelType: "slack", name: "Slack", url: "/channels/slack/remove", method: "POST"},
		{channelType: "discord", name: "Discord", url: "/channels/discord/remove", method: "POST"},
		{channelType: "telegram", name: "Telegram Bot", url: "/channels/telegram/remove", method: "POST"},
		{channelType: "webhook", name: "Deploy Alerts", url: "/channels/webhooks/" + webhook.ID, method: "DELETE"},
	} {
		card := cardSectionByType(body, tc.channelType)
		if !strings.Contains(card, `class="text-error"`) {
			t.Fatalf("expected %s delete action to use text-error class", tc.channelType)
		}
		if !strings.Contains(card, "openDeleteChannelConfirm") {
			t.Fatalf("expected %s delete action to open confirmation dialog", tc.channelType)
		}
		if !strings.Contains(card, tc.name) {
			t.Fatalf("expected %s delete action to identify %q", tc.channelType, tc.name)
		}
		if !strings.Contains(card, tc.url) {
			t.Fatalf("expected %s delete action to preserve route %q", tc.channelType, tc.url)
		}
		if !strings.Contains(card, tc.method) {
			t.Fatalf("expected %s delete action to preserve method %q", tc.channelType, tc.method)
		}
		if !strings.Contains(card, `data-card-select-eligible="true"`) {
			t.Fatalf("expected %s channel card to be selectable", tc.channelType)
		}
		if tc.channelType != "webhook" {
			marker := `data-card-select-id="channel:` + tc.channelType + `"`
			if !strings.Contains(card, marker) {
				t.Fatalf("expected %s selectable channel card to contain %q", tc.channelType, marker)
			}
			if strings.Contains(card, `data-card-delete-url=`) || strings.Contains(card, `data-card-delete-method=`) {
				t.Fatalf("did not expect %s card to carry sequential bulk-delete route metadata", tc.channelType)
			}
		}
		if strings.Contains(card, `hx-confirm="Delete this `) {
			t.Fatalf("did not expect %s delete action to use immediate delete hx-confirm", tc.channelType)
		}
	}

	if strings.Contains(body, `hx-confirm="Delete this GitHub channel configuration?"`) ||
		strings.Contains(body, `hx-confirm="Delete this Slack channel configuration?"`) ||
		strings.Contains(body, `hx-confirm="Delete this Discord channel configuration?"`) ||
		strings.Contains(body, `hx-confirm="Delete this Telegram channel configuration?"`) ||
		strings.Contains(body, `hx-confirm="Delete this webhook configuration?"`) {
		t.Fatal("did not expect channel delete actions to use immediate hx-confirm")
	}
}

func TestChannelsPagePasswordToggleButtonStaysFixedOnActive(t *testing.T) {
	_, e, _ := setupTestHandler(t)

	req := httptest.NewRequest(http.MethodGet, "/channels?project_id=default", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	body := rec.Body.String()

	if strings.Contains(body, "translate(0.25rem, -50%)") {
		t.Fatal("password toggle active state still shifts horizontally")
	}

	if !strings.Contains(body, "translate(0, -50%) !important") {
		t.Fatal("expected password toggle active/focus transform to keep fixed position")
	}
	if !strings.Contains(body, `.password-toggle-btn.top-2:focus-visible`) || !strings.Contains(body, "translate(0, 0) !important") {
		t.Fatal("expected textarea secret toggle focus transform to keep top-aligned position")
	}

	if !strings.Contains(body, `onclick="togglePasswordVisibility('channel_telegram_token', this)"`) {
		t.Fatal("expected password visibility toggle onclick handler")
	}

	for _, want := range []string{
		`id="webhook_secret_display"`,
		`type="password"`,
		`readonly`,
		`autocomplete="off"`,
		`onclick="togglePasswordVisibility('webhook_secret_display', this)"`,
		`aria-label="Toggle secret visibility"`,
		`aria-pressed="false"`,
		`window.openVibelySecretInputVisibility`,
		`button.setAttribute('aria-pressed', willReveal ? 'true' : 'false')`,
		`function resetSecretInputVisibility(inputId)`,
		`resetSecretInputVisibility('channel_telegram_token')`,
		`resetSecretInputVisibility('github_pat')`,
		`resetSecretTextareaVisibility('github_app_private_key')`,
		`resetSecretInputVisibility('slack_client_secret')`,
		`resetSecretInputVisibility('slack_app_token')`,
		`resetSecretInputVisibility('slack_bot_token')`,
		`resetSecretInputVisibility('discord_bot_token')`,
		`resetSecretInputVisibility('webhook_secret_display')`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected webhook secret input pattern to contain %q", want)
		}
	}

	if count := strings.Count(body, `function togglePasswordVisibility(inputId, button)`); count != 1 {
		t.Fatalf("expected one shared password visibility toggle helper, got %d", count)
	}
	if count := strings.Count(body, `function resetSecretInputVisibility(inputId)`); count != 1 {
		t.Fatalf("expected one shared secret input reset helper, got %d", count)
	}
	if count := strings.Count(body, `window.openVibelySecretInputVisibility = {`); count != 1 {
		t.Fatalf("expected shared SecretInput helper script once, got %d", count)
	}

	if strings.Contains(body, `onclick="togglePasswordVisibility('webhook_secret_display', this)" tabindex="-1"`) {
		t.Fatal("expected webhook secret reveal toggle to remain keyboard reachable")
	}

	if !strings.Contains(body, `class="eye-open`) || !strings.Contains(body, `class="eye-closed`) {
		t.Fatal("expected both eye icons for show/hide token toggle")
	}
}
