package handler

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestGlobalSenderMappingHandlersLimitAssignments(t *testing.T) {
	tc := NewStoreTestContext(t)
	h := tc.handler
	ctx := t.Context()
	h.authMode = auth.AuthModeLocal
	h.SetOrganizationService(service.NewOrganizationService(tc.stores.Organizations, "secret"))
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	h.SetTelegramAuthRepo(tc.stores.TelegramAuth)
	invite := func(name string) models.Principal {
		token, err := h.organizationSvc.Invite(ctx, models.BootstrapUserID, "member")
		require.NoError(t, err)
		u, err := h.organizationSvc.Accept(ctx, token, name, "long-password-value", "")
		require.NoError(t, err)
		return u.Principal
	}
	alice, bob := invite("alice"), invite("bob")
	e := echo.New()
	e.Use(h.projectAccessBoundary)
	e.GET("/channels/telegram/authorized-users", h.ListTelegramAuthorizedUsers)
	e.POST("/channels/telegram/authorized-users", h.AddTelegramAuthorizedUser)
	e.DELETE("/channels/telegram/authorized-users/:id", h.RemoveTelegramAuthorizedUser)
	e.POST("/channels/:channel/senders/:id", h.BindChannelSender)
	call := func(p models.Principal, method, path string, form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req = req.WithContext(models.WithPrincipal(ctx, p))
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	res := call(alice, http.MethodGet, "/channels/telegram/authorized-users", nil)
	require.Equal(t, 200, res.Code)
	require.Contains(t, res.Body.String(), alice.UserID)
	require.NotContains(t, res.Body.String(), bob.UserID)
	require.NotContains(t, res.Body.String(), `name="project_id"`)
	form := url.Values{"user_id_or_username": {"123"}, "application_user_id": {bob.UserID}}
	require.NotEqual(t, 200, call(alice, http.MethodPost, "/channels/telegram/authorized-users", form).Code)
	form.Set("application_user_id", alice.UserID)
	require.Equal(t, 200, call(alice, http.MethodPost, "/channels/telegram/authorized-users", form).Code)
	rows, err := tc.stores.TelegramAuth.ListByProject(ctx, "")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NotEqual(t, 200, call(bob, http.MethodPost, "/channels/telegram/senders/"+rows[0].ID, url.Values{"application_user_id": {bob.UserID}}).Code)
	require.NotEqual(t, 200, call(bob, http.MethodDelete, "/channels/telegram/authorized-users/"+rows[0].ID, nil).Code)
	owner := models.Principal{UserID: models.BootstrapUserID}
	require.Equal(t, 200, call(owner, http.MethodPost, "/channels/telegram/senders/"+rows[0].ID, url.Values{"application_user_id": {bob.UserID}}).Code)
	require.NotEqual(t, 200, call(alice, http.MethodDelete, "/channels/telegram/authorized-users/"+rows[0].ID, nil).Code)
	require.Equal(t, 200, call(bob, http.MethodDelete, "/channels/telegram/authorized-users/"+rows[0].ID, nil).Code)
	// Credentials remain a separate org-admin operation.
	e.POST("/channels/telegram", func(c echo.Context) error { return c.NoContent(204) })
	require.NotEqual(t, 204, call(alice, http.MethodPost, "/channels/telegram", url.Values{"bot_token": {"fake"}}).Code)
}

func TestLegacySenderListsStayInDefaultOrganization(t *testing.T) {
	tc := NewStoreTestContext(t)
	h := tc.handler
	h.SetAuthMode(auth.AuthModeLocal)
	h.SetOrganizationService(service.NewOrganizationService(tc.stores.Organizations, "secret"))
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	ctx := t.Context()
	owner := models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}
	otherOwner := models.Principal{UserID: owner.UserID, OrgID: "other"}
	defaultCtx := models.WithPrincipal(ctx, owner)
	otherCtx := models.WithPrincipal(ctx, otherOwner)
	require.NoError(t, tc.stores.Fixtures.SeedOrganizationOwner(ctx, otherOwner.OrgID, otherOwner.UserID))
	project := &models.Project{Name: "Other organization"}
	require.NoError(t, tc.stores.Projects.Create(otherCtx, project))

	h.SetTelegramAuthRepo(tc.stores.TelegramAuth)
	h.SetSlackAuthRepo(tc.stores.SlackAuth)
	h.SetDiscordAuthRepo(tc.stores.DiscordAuth)
	h.SetEmailAuthRepo(tc.stores.EmailAuth)
	telegram := &models.TelegramAuthorizedUser{TelegramUserID: 12345, DisplayName: "Legacy Telegram Sender"}
	require.NoError(t, tc.stores.TelegramAuth.Create(defaultCtx, telegram))
	require.NoError(t, tc.stores.SlackAuth.Create(defaultCtx, &models.SlackAuthorizedUser{SlackUserID: "U12345", DisplayName: "Legacy Slack Sender"}))
	require.NoError(t, tc.stores.DiscordAuth.Create(defaultCtx, &models.DiscordAuthorizedUser{DiscordUserID: "12345", DisplayName: "Legacy Discord Sender"}))
	require.NoError(t, tc.stores.EmailAuth.Create(defaultCtx, &models.EmailAuthorizedSender{EmailAddress: "legacy@example.com", DisplayName: "Legacy Email Sender"}))

	e := echo.New()
	e.Use(h.projectAccessBoundary)
	e.GET("/channels", h.handleChannels)
	e.GET("/channels/telegram/authorized-users", h.ListTelegramAuthorizedUsers)
	e.GET("/channels/slack/authorized-users", h.ListSlackAuthorizedUsers)
	e.GET("/channels/discord/authorized-users", h.ListDiscordAuthorizedUsers)
	e.GET("/channels/email/authorized-senders", h.ListEmailAuthorizedSenders)
	e.DELETE("/channels/telegram/authorized-users/:id", h.RemoveTelegramAuthorizedUser)
	e.POST("/channels/telegram/authorized-users", h.AddTelegramAuthorizedUser)
	e.POST("/channels/:channel/senders/:id", h.BindChannelSender)
	call := func(p models.Principal, method, path string, form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req.WithContext(models.WithPrincipal(ctx, p)))
		return rec
	}
	for _, provider := range []struct{ path, name string }{
		{"/channels/telegram/authorized-users", "Legacy Telegram Sender"},
		{"/channels/slack/authorized-users", "Legacy Slack Sender"},
		{"/channels/discord/authorized-users", "Legacy Discord Sender"},
		{"/channels/email/authorized-senders", "Legacy Email Sender"},
	} {
		t.Run(provider.path, func(t *testing.T) {
			for _, path := range []string{provider.path, "/channels"} {
				allowed := call(owner, http.MethodGet, path+"?project_id=default", nil)
				require.Equal(t, http.StatusOK, allowed.Code)
				// Email permissions moved to individual mailboxes. Only the
				// legacy endpoint should still render the global sender list.
				if path == "/channels" && provider.path == "/channels/email/authorized-senders" {
					require.NotContains(t, allowed.Body.String(), provider.name)
					require.NotContains(t, allowed.Body.String(), "legacy@example.com")
				} else {
					require.Contains(t, allowed.Body.String(), provider.name)
				}
				denied := call(otherOwner, http.MethodGet, path+"?project_id="+project.ID, nil)
				require.Equal(t, http.StatusOK, denied.Code)
				require.NotContains(t, denied.Body.String(), provider.name)
			}
		})
	}

	allowed, action := runAction[channelSenderResult](t, h, defaultCtx, "channel.sender", channelSenderArgs{ProjectID: "default", Provider: "telegram", Operation: "list"})
	require.Empty(t, action.Error)
	require.Empty(t, action.Code)
	require.Len(t, allowed.Telegram, 1)
	denied, action := runAction[channelSenderResult](t, h, otherCtx, "channel.sender", channelSenderArgs{ProjectID: project.ID, Provider: "telegram", Operation: "list"})
	require.Empty(t, action.Error)
	require.Empty(t, action.Code)
	require.Empty(t, denied.Telegram)
	counts := h.buildChannelStatusSummary(otherCtx, project.ID)
	require.Zero(t, counts.Telegram.AuthorizedUserCount)
	require.Zero(t, counts.Slack.AuthorizedUserCount)
	require.Zero(t, counts.Discord.AuthorizedUserCount)
	require.Empty(t, counts.Email.Accounts)

	form := url.Values{"user_id_or_username": {"12345"}, "display_name": {"Changed"}}
	require.Equal(t, http.StatusNotFound, call(otherOwner, http.MethodPost, "/channels/telegram/authorized-users", form).Code)
	require.Equal(t, http.StatusNotFound, call(otherOwner, http.MethodPost, "/channels/telegram/senders/"+telegram.ID, url.Values{"application_user_id": {owner.UserID}}).Code)
	require.Equal(t, http.StatusNotFound, call(otherOwner, http.MethodDelete, "/channels/telegram/authorized-users/"+telegram.ID, nil).Code)
	stored, err := tc.stores.TelegramAuth.GetByID(defaultCtx, telegram.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, telegram.DisplayName, stored.DisplayName)
	require.Empty(t, stored.ApplicationUserID)
}
