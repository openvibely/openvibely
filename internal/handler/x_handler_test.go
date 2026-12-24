package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

type failingXSettingsAPI struct{ err error }

func (f failingXSettingsAPI) Me(context.Context) (service.XUser, error) {
	return service.XUser{}, f.err
}

func (f failingXSettingsAPI) Post(context.Context, string, string) (string, error) {
	return "", f.err
}

type readyXSettingsAPI struct {
	accountID string
	newest    string
	posted    []string
}

func (f *readyXSettingsAPI) Me(context.Context) (service.XUser, error) {
	accountID := f.accountID
	if accountID == "" {
		accountID = "bot"
	}
	return service.XUser{ID: accountID, Username: "openvibely"}, nil
}

func (f *readyXSettingsAPI) Post(_ context.Context, text, reply string) (string, error) {
	f.posted = append(f.posted, reply+"|"+text)
	return "tweet", nil
}

func xFormContext(e *echo.Echo, method, path string, values url.Values) echo.Context {
	req := httptest.NewRequest(method, path, strings.NewReader(values.Encode()))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	return e.NewContext(req, httptest.NewRecorder())
}

func TestXConnectionTestChecksOnlyLegacyIdentity(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	svc := service.NewXService(service.XCredentials{ConsumerKey: "a", ConsumerSecret: "b", AccessToken: "c", AccessTokenSecret: "d"}, h.settingsRepo, h.projectRepo, h.llmConfigRepo, h.taskRepo, h.execRepo, h.scheduleRepo, h.taskSvc)
	svc.SetAPI(xMentionFailureAPI{})
	h.SetXService(svc)
	recorder := httptest.NewRecorder()
	ctx := e.NewContext(httptest.NewRequest(http.MethodPost, "/channels/x/test", nil), recorder)

	require.NoError(t, h.handleXTest(ctx))
	require.Contains(t, recorder.Body.String(), "Connection successful")
	require.NotContains(t, recorder.Body.String(), "service not configured")
}

type xMentionFailureAPI struct{}

func (xMentionFailureAPI) Me(context.Context) (service.XUser, error) {
	return service.XUser{ID: "bot", Username: "openvibely"}, nil
}

func (xMentionFailureAPI) Post(context.Context, string, string) (string, error) { return "", nil }

func TestXCredentialsBlankFieldsPreserveSavedSecrets(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := context.Background()
	saved := map[string]string{
		service.XSettingConsumerKey:       "saved-consumer-key",
		service.XSettingConsumerSecret:    "saved-consumer-secret",
		service.XSettingAccessToken:       "saved-access-token",
		service.XSettingAccessTokenSecret: "saved-access-secret",
	}
	for key, value := range saved {
		require.NoError(t, h.settingsRepo.Set(ctx, key, value))
	}
	c := xFormContext(e, http.MethodPost, "/channels/x/configure", url.Values{
		"x_consumer_key":        {"new-consumer-key"},
		"x_consumer_secret":     {""},
		"x_access_token":        {"  "},
		"x_access_token_secret": {""},
	})
	credentials, err := h.xCredentials(ctx, c)
	require.NoError(t, err)
	require.Equal(t, "new-consumer-key", credentials.ConsumerKey)
	require.Equal(t, saved[service.XSettingConsumerSecret], credentials.ConsumerSecret)
	require.Equal(t, saved[service.XSettingAccessToken], credentials.AccessToken)
	require.Equal(t, saved[service.XSettingAccessTokenSecret], credentials.AccessTokenSecret)
}

func TestXConfigureProviderFailureDoesNotOverwriteSettingsOrStopExistingService(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	ctx := context.Background()
	auth := db.XAuth
	selections := db.XUserProjects
	contexts := db.XTaskContexts
	receipts := db.XInboundReceipts
	h.SetXRepositories(auth, selections, contexts, receipts)
	old := service.NewXService(service.XCredentials{ConsumerKey: "old-key", ConsumerSecret: "old-secret", AccessToken: "old-token", AccessTokenSecret: "old-token-secret"}, h.settingsRepo, h.projectRepo, h.llmConfigRepo, h.taskRepo, h.execRepo, h.scheduleRepo, h.taskSvc)
	old.SetAPI(&readyXSettingsAPI{})
	old.SetRepositories(auth, selections, contexts, receipts, h.threadInputRepo)
	require.NoError(t, old.StartVerified(service.XUser{ID: "old", Username: "old"}))
	h.SetXService(old)
	t.Cleanup(old.Stop)
	require.NoError(t, h.settingsRepo.Set(ctx, service.XSettingConsumerKey, "old-key"))
	originalFactory := newXAPIClientForSettings
	newXAPIClientForSettings = func(service.XCredentials) service.XAPI {
		return failingXSettingsAPI{err: errors.New("access tier unavailable")}
	}
	t.Cleanup(func() { newXAPIClientForSettings = originalFactory })
	c := xFormContext(e, http.MethodPost, "/channels/x/configure", url.Values{
		"x_consumer_key":        {"new-key"},
		"x_consumer_secret":     {"new-secret"},
		"x_access_token":        {"new-token"},
		"x_access_token_secret": {"new-token-secret"},
	})

	err := h.handleXConfigure(c)
	var httpErr *echo.HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusBadRequest, httpErr.Code)
	stored, getErr := h.settingsRepo.Get(ctx, service.XSettingConsumerKey)
	require.NoError(t, getErr)
	require.Equal(t, "old-key", stored)
	stored, getErr = h.settingsRepo.Get(ctx, service.XSettingConsumerSecret)
	require.NoError(t, getErr)
	require.Empty(t, stored)
	require.Same(t, old, h.xService)
	require.True(t, old.Status().Running)
}

func TestXConfigureInitializesCursorAndCancelsReplacedService(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	ctx := t.Context()
	require.NoError(t, h.settingsRepo.Set(ctx, service.XSettingAccessToken, "old-token"))
	require.NoError(t, db.Fixtures.SeedMigratedChannelConnection(ctx, "x", "x", "old"))
	require.NoError(t, db.Fixtures.SeedChannelTarget(ctx, models.ChannelTarget{ID: "announcements", ProjectID: "default", Platform: "x", TargetKind: "account", TargetID: "me", Name: "announcements", ConnectionID: "legacy:x"}))
	router := service.NewChannelMessageRouter(db.ChannelTargets, db.Settings)
	router.ConfigureConnections(db.ChannelConnections, nil, nil)
	h.SetChannelMessageRouter(router)
	authRepo := db.XAuth
	selectionRepo := db.XUserProjects
	contextRepo := db.XTaskContexts
	receiptRepo := db.XInboundReceipts
	h.SetXRepositories(authRepo, selectionRepo, contextRepo, receiptRepo)
	require.NoError(t, h.settingsRepo.Set(context.Background(), service.XSettingAccountID, "old"))
	require.NoError(t, h.settingsRepo.Set(context.Background(), service.XSettingPaginationState, `{"next_token":"stale-token"}`))
	oldAPI := &readyXSettingsAPI{}
	old := service.NewXService(service.XCredentials{ConsumerKey: "old-key", ConsumerSecret: "old-secret", AccessToken: "old-token", AccessTokenSecret: "old-token-secret"}, h.settingsRepo, h.projectRepo, h.llmConfigRepo, h.taskRepo, h.execRepo, h.scheduleRepo, h.taskSvc)
	old.SetAPI(oldAPI)
	old.SetRepositories(authRepo, selectionRepo, contextRepo, receiptRepo, h.threadInputRepo)
	require.NoError(t, old.StartVerified(service.XUser{ID: "old", Username: "old"}))

	h.SetXService(old)

	originalFactory := newXAPIClientForSettings
	api := &readyXSettingsAPI{newest: "99"}
	newXAPIClientForSettings = func(service.XCredentials) service.XAPI { return api }
	t.Cleanup(func() {
		newXAPIClientForSettings = originalFactory
		if h.xService != nil {
			h.xService.Stop()
		}
	})
	c := xFormContext(e, http.MethodPost, "/channels/x/configure", url.Values{
		"x_consumer_key": {"new-key"}, "x_consumer_secret": {"new-secret"},
		"x_access_token": {"new-token"}, "x_access_token_secret": {"new-token-secret"},
		"x_send_responses": {"true"},
	})
	require.NoError(t, h.handleXConfigure(c))
	require.False(t, old.Status().Running)
	cursor, err := h.settingsRepo.Get(context.Background(), service.XSettingSinceID)
	require.NoError(t, err)
	require.Equal(t, "", cursor)
	paginationState, err := h.settingsRepo.Get(context.Background(), service.XSettingPaginationState)
	require.NoError(t, err)
	require.Empty(t, paginationState)
	require.True(t, h.xService.Status().Running)
	checkpoint, page, err := db.ChannelConnections.Checkpoint(ctx, "legacy:x")
	require.NoError(t, err)
	require.Equal(t, "", checkpoint)
	require.Empty(t, page)
	require.False(t, h.xService.SendReplyForAccount(ctx, "old", "post", "previous", ""))
	result := router.Send(ctx, "default", service.SendMessageRequest{Target: "x:#announcements", Message: "fixture"})
	require.True(t, result.OK, result.Error)
	require.Equal(t, []string{"|fixture"}, api.posted)
}

func TestXConfigurePreservesCursorForSameAccountAndBaselinesAccountChange(t *testing.T) {
	credentials := service.XCredentials{ConsumerKey: "key", ConsumerSecret: "secret", AccessToken: "token", AccessTokenSecret: "token-secret"}
	existing := map[string]string{
		service.XSettingConsumerKey: credentials.ConsumerKey, service.XSettingConsumerSecret: credentials.ConsumerSecret,
		service.XSettingAccessToken: credentials.AccessToken, service.XSettingAccessTokenSecret: credentials.AccessTokenSecret,
		service.XSettingAccountID: "bot", service.XSettingSinceID: "42",
	}
	require.Equal(t, "42", xCursorForConfiguration(existing, credentials, "bot", "99"))
	existing[service.XSettingSinceID] = ""
	require.Empty(t, xCursorForConfiguration(existing, credentials, "bot", "110"), "same-account edits must preserve an intentionally empty cursor")
	require.Equal(t, "120", xCursorForConfiguration(existing, credentials, "different-account", "120"), "account changes must establish a safe current baseline")
	delete(existing, service.XSettingAccountID)
	require.Empty(t, xCursorForConfiguration(existing, credentials, "bot", "130"), "legacy unchanged credentials must preserve an empty cursor")
}

func TestXCompletionUsesOnlyOriginatingAccount(t *testing.T) {
	h, _, _, db := setupTestHandlerWithStores(t)
	api := &readyXSettingsAPI{accountID: "new-account"}
	svc := service.NewXService(service.XCredentials{ConsumerKey: "a", ConsumerSecret: "b", AccessToken: "c", AccessTokenSecret: "d"}, h.settingsRepo, h.projectRepo, h.llmConfigRepo, h.taskRepo, h.execRepo, h.scheduleRepo, h.taskSvc)
	svc.SetAPI(api)
	svc.SetRepositories(db.XAuth, db.XUserProjects, db.XTaskContexts, db.XInboundReceipts, h.threadInputRepo)
	require.NoError(t, svc.StartVerified(service.XUser{ID: "new-account", Username: "new"}))
	t.Cleanup(svc.Stop)
	h.SetXService(svc)
	task := &models.Task{ID: "task", Category: models.CategoryActive, CreatedVia: models.TaskOriginX}

	h.sendChannelResponse(context.Background(), task, service.ChannelReplyContext{Source: models.TaskOriginX, XAccountID: "old-account", XReplyToTweetID: "old-tweet"}, "done", "", 0)
	require.Empty(t, api.posted)
	h.sendChannelResponse(context.Background(), task, service.ChannelReplyContext{Source: models.TaskOriginX, XAccountID: "new-account", XReplyToTweetID: "new-tweet"}, "done", "", 0)
	require.Equal(t, []string{"new-tweet|done"}, api.posted)
}

func TestXQueuedInputRuntimePreservesAuthorizedProjectSwitchPersistence(t *testing.T) {
	h, _, _, db := setupTestHandlerWithStores(t)
	p1 := createProject(t, h, "Queued X One")
	p2 := createProject(t, h, "Queued X Two")
	auth := db.XAuth
	selections := db.XUserProjects
	contexts := db.XTaskContexts
	receipts := db.XInboundReceipts
	require.NoError(t, auth.Create(context.Background(), &models.XAuthorizedUser{ProjectID: p1.ID, XUserID: "123"}))
	require.NoError(t, auth.Create(context.Background(), &models.XAuthorizedUser{ProjectID: p2.ID, XUserID: "123"}))
	h.SetXRepositories(auth, selections, contexts, receipts)
	input := models.ThreadInput{Source: models.TaskOriginX, ProjectID: p1.ID, XAccountID: "bot-account", XUserID: "123", XUsername: "alice", XConversationID: "conversation", XReplyToTweetID: "tweet"}
	require.Equal(t, "bot-account", channelReplyFromThreadInput(input).XAccountID)

	runtime := h.xRuntimeToolsForThreadInput("promoted-task", input)
	require.NotNil(t, runtime)
	output, handled, isError, err := runtime.Executor(context.Background(), "switch_project", []byte(`{"project":"Queued X Two"}`))
	require.True(t, handled)
	require.False(t, isError)
	require.NoError(t, err)
	require.Contains(t, output, "Queued X Two")
	selected, err := selections.GetUserProject(context.Background(), "123")
	require.NoError(t, err)
	require.Equal(t, p2.ID, selected)
}

func TestGenericChannelStatusRetainsXReadinessAndAuthorization(t *testing.T) {
	h, _, _, db := setupTestHandlerWithStores(t)
	project := createProject(t, h, "X Status")
	auth := db.XAuth
	selections := db.XUserProjects
	contexts := db.XTaskContexts
	receipts := db.XInboundReceipts
	h.SetXRepositories(auth, selections, contexts, receipts)
	require.NoError(t, auth.Create(context.Background(), &models.XAuthorizedUser{ProjectID: project.ID, XUserID: "123"}))
	require.NoError(t, h.settingsRepo.Set(context.Background(), service.XSettingAccountID, "bot"))
	svc := service.NewXService(service.XCredentials{ConsumerKey: "a", ConsumerSecret: "b", AccessToken: "c", AccessTokenSecret: "d"}, h.settingsRepo, h.projectRepo, h.llmConfigRepo, h.taskRepo, h.execRepo, h.scheduleRepo, h.taskSvc)
	svc.SetAPI(&readyXSettingsAPI{})
	svc.SetRepositories(auth, selections, contexts, receipts, h.threadInputRepo)
	require.NoError(t, svc.StartVerified(service.XUser{ID: "bot", Username: "openvibely"}))
	t.Cleanup(svc.Stop)
	h.SetXService(svc)

	summary := h.buildChannelStatusSummary(context.Background(), project.ID)
	require.True(t, summary.X.Configured)
	require.True(t, summary.X.Connected)
	require.True(t, summary.X.Running)
	require.Equal(t, "openvibely", summary.X.Username)
	require.Equal(t, 1, summary.X.AuthorizedUserCount)
}

func TestXAuthorizationCreateUsesExplicitFormProject(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	p1 := createProject(t, h, "X Explicit One")
	p2 := createProject(t, h, "X Explicit Two")
	auth := db.XAuth
	h.SetXRepositories(auth, db.XUserProjects, db.XTaskContexts, db.XInboundReceipts)
	ctx := xFormContext(e, http.MethodPost, "/channels/x/authorized-users", url.Values{
		"project_id": {p2.ID}, "x_user_id": {"123"}, "x_username": {"alice"},
	})

	require.NoError(t, h.AddXAuthorizedUser(ctx))
	authorizedOne, err := auth.IsAuthorized(context.Background(), p1.ID, "123")
	require.NoError(t, err)
	require.False(t, authorizedOne)
	authorizedTwo, err := auth.IsAuthorized(context.Background(), p2.ID, "123")
	require.NoError(t, err)
	require.True(t, authorizedTwo)
}

func TestXAuthorizationDeleteIsProjectScoped(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	p1 := createProject(t, h, "X One")
	p2 := createProject(t, h, "X Two")
	auth := db.XAuth
	h.SetXRepositories(auth, db.XUserProjects, db.XTaskContexts, db.XInboundReceipts)
	entry := &models.XAuthorizedUser{ProjectID: p1.ID, XUserID: "123", Username: "alice"}
	require.NoError(t, auth.Create(context.Background(), entry))

	c := xFormContext(e, http.MethodDelete, "/channels/x/authorized-users/"+entry.ID, url.Values{})
	c.SetPath("/channels/x/authorized-users/:id")
	c.SetParamNames("id")
	c.SetParamValues(entry.ID)
	c.QueryParams().Set("project_id", p2.ID)
	err := h.RemoveXAuthorizedUser(c)
	var httpErr *echo.HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusNotFound, httpErr.Code)
	authorized, checkErr := auth.IsAuthorized(context.Background(), p1.ID, "123")
	require.NoError(t, checkErr)
	require.True(t, authorized)
}
