package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
)

func targetOwnerContext(t testing.TB) context.Context {
	return models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
}

type outboundTargetTestDiscord struct {
	channelID string
	threadID  string
	userID    string
	text      string
}

func (d *outboundTargetTestDiscord) SendOutboundMessage(_ context.Context, channelID, threadID, text string) service.SendMessageResult {
	d.channelID = channelID
	d.threadID = threadID
	d.text = text
	return service.SendMessageResult{OK: true, Platform: "discord", Target: "discord:" + channelID + ":" + threadID, MessageID: "discord-ch-1"}
}

func (d *outboundTargetTestDiscord) SendOutboundDirectMessage(_ context.Context, userID, text string) service.SendMessageResult {
	d.userID = userID
	d.text = text
	return service.SendMessageResult{OK: true, Platform: "discord", Target: "discord:user:" + userID, MessageID: "discord-dm-1"}
}

type outboundTargetTestSlack struct {
	channelID string
	threadTS  string
	userID    string
	text      string
}

func (s *outboundTargetTestSlack) SendOutboundMessage(ctx context.Context, channelID, threadTS, text string) service.SendMessageResult {
	_ = ctx
	s.channelID = channelID
	s.threadTS = threadTS
	s.text = text
	return service.SendMessageResult{OK: true, Platform: "slack", Target: "slack:" + channelID + ":" + threadTS, MessageID: "123.456"}
}

func (s *outboundTargetTestSlack) SendOutboundDirectMessage(_ context.Context, userID, text string) service.SendMessageResult {
	s.userID = userID
	s.text = text
	return service.SendMessageResult{OK: true, Platform: "slack", Target: "slack:" + userID, MessageID: "dm.1"}
}

func TestAuthorizedUsersMutationDoesNotAffectOutboundTargets(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	project := createProject(t, h, "Auth Isolation Project")
	targetRepo := db.ChannelTargets
	h.SetChannelTargetRepo(targetRepo)

	// Seed two outbound targets: a Slack channel and a Discord user DM.
	slackChannelTarget := models.ChannelTarget{
		ID: persistence.NewID(), ProjectID: project.ID,
		Platform: "slack", TargetKind: "channel", Name: "ops", TargetID: "COPS123",
	}
	discordUserTarget := models.ChannelTarget{
		ID: persistence.NewID(), ProjectID: project.ID,
		Platform: "discord", TargetKind: "user", Name: "", TargetID: "1518288288572641398",
	}
	if err := db.Fixtures.SeedChannelTarget(context.Background(), slackChannelTarget); err != nil {
		t.Fatalf("upsert slack channel target: %v", err)
	}
	if err := db.Fixtures.SeedChannelTarget(context.Background(), discordUserTarget); err != nil {
		t.Fatalf("upsert discord user target: %v", err)
	}

	assertTargetCount := func(label string, want int) {
		t.Helper()
		targets, err := targetRepo.ListByProject(targetOwnerContext(t), project.ID)
		if err != nil || len(targets) != want {
			t.Fatalf("%s: expected %d outbound targets, got %d err=%v", label, want, len(targets), err)
		}
	}
	assertTargetCount("before any auth changes", 2)

	// Add a Slack authorized user via the handler.
	addSlackForm := url.Values{}
	addSlackForm.Set("project_id", project.ID)
	addSlackForm.Set("slack_user_id", "U0AQYLJR14Y")
	addSlackForm.Set("display_name", "Alice")
	addSlackReq := httptest.NewRequest(http.MethodPost, "/channels/slack/authorized-users", strings.NewReader(addSlackForm.Encode()))
	addSlackReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	addSlackRec := httptest.NewRecorder()
	e.ServeHTTP(addSlackRec, addSlackReq)
	if addSlackRec.Code != http.StatusOK {
		t.Fatalf("add slack auth user: status=%d body=%s", addSlackRec.Code, addSlackRec.Body.String())
	}
	assertTargetCount("after adding Slack authorized user", 2)

	// Remove the Slack authorized user.
	slackUsers, err := h.slackAuthRepo.ListByProject(context.Background(), project.ID)
	if err != nil || len(slackUsers) != 1 {
		t.Fatalf("expected 1 slack auth user, got %d err=%v", len(slackUsers), err)
	}
	delSlackReq := httptest.NewRequest(http.MethodDelete, "/channels/slack/authorized-users/"+slackUsers[0].ID+"?project_id="+project.ID, nil)
	delSlackRec := httptest.NewRecorder()
	e.ServeHTTP(delSlackRec, delSlackReq)
	if delSlackRec.Code != http.StatusOK {
		t.Fatalf("remove slack auth user: status=%d body=%s", delSlackRec.Code, delSlackRec.Body.String())
	}
	assertTargetCount("after removing Slack authorized user", 2)

	// Add a Discord authorized user via the handler.
	addDiscordForm := url.Values{}
	addDiscordForm.Set("project_id", project.ID)
	addDiscordForm.Set("discord_user_id", "1518288288572641398")
	addDiscordForm.Set("display_name", "Bob")
	addDiscordReq := httptest.NewRequest(http.MethodPost, "/channels/discord/authorized-users", strings.NewReader(addDiscordForm.Encode()))
	addDiscordReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	addDiscordRec := httptest.NewRecorder()
	e.ServeHTTP(addDiscordRec, addDiscordReq)
	if addDiscordRec.Code != http.StatusOK {
		t.Fatalf("add discord auth user: status=%d body=%s", addDiscordRec.Code, addDiscordRec.Body.String())
	}
	assertTargetCount("after adding Discord authorized user", 2)

	// Remove the Discord authorized user.
	discordUsers, err := h.discordAuthRepo.ListByProject(context.Background(), project.ID)
	if err != nil || len(discordUsers) != 1 {
		t.Fatalf("expected 1 discord auth user, got %d err=%v", len(discordUsers), err)
	}
	delDiscordReq := httptest.NewRequest(http.MethodDelete, "/channels/discord/authorized-users/"+discordUsers[0].ID+"?project_id="+project.ID, nil)
	delDiscordRec := httptest.NewRecorder()
	e.ServeHTTP(delDiscordRec, delDiscordReq)
	if delDiscordRec.Code != http.StatusOK {
		t.Fatalf("remove discord auth user: status=%d body=%s", delDiscordRec.Code, delDiscordRec.Body.String())
	}
	assertTargetCount("after removing Discord authorized user", 2)
}
