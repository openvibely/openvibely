package handler

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/templates/pages"
)

var newXAPIClientForSettings = func(credentials service.XCredentials) service.XAPI {
	return service.NewXAPIClient(credentials)
}

func (h *Handler) xCredentials(ctx context.Context, form interface{ FormValue(string) string }) (service.XCredentials, error) {
	if h.settingsRepo == nil {
		return service.XCredentials{}, fmt.Errorf("settings repository not configured")
	}
	keys := []string{service.XSettingConsumerKey, service.XSettingConsumerSecret, service.XSettingAccessToken, service.XSettingAccessTokenSecret}
	existing, err := h.settingsRepo.GetMany(ctx, keys)
	if err != nil {
		return service.XCredentials{}, err
	}
	value := func(formKey, settingKey string) string {
		v := strings.TrimSpace(form.FormValue(formKey))
		if v == "" {
			v = strings.TrimSpace(existing[settingKey])
		}
		return v
	}
	return service.XCredentials{ConsumerKey: value("x_consumer_key", service.XSettingConsumerKey), ConsumerSecret: value("x_consumer_secret", service.XSettingConsumerSecret), AccessToken: value("x_access_token", service.XSettingAccessToken), AccessTokenSecret: value("x_access_token_secret", service.XSettingAccessTokenSecret)}, nil
}

func xCursorForConfiguration(existing map[string]string, credentials service.XCredentials, accountID, baseline string) string {
	existingCredentials := service.XCredentials{
		ConsumerKey: existing[service.XSettingConsumerKey], ConsumerSecret: existing[service.XSettingConsumerSecret],
		AccessToken: existing[service.XSettingAccessToken], AccessTokenSecret: existing[service.XSettingAccessTokenSecret],
	}
	sameAccount := strings.TrimSpace(existing[service.XSettingAccountID]) == accountID
	if strings.TrimSpace(existing[service.XSettingAccountID]) == "" && existingCredentials == credentials {
		// Backward compatibility for configurations saved before account IDs were
		// persisted: unchanged credentials imply the same authenticated account.
		sameAccount = true
	}
	if sameAccount {
		return existing[service.XSettingSinceID]
	}
	return baseline
}

func (h *Handler) handleXConfigure(c echo.Context) error {
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	values, err := c.FormParams()
	if err != nil {
		return err
	}
	if _, err := actChannelConfigure(h, c.Request().Context(), channelConfigureArgs{ProjectID: projectID, Provider: "x", Values: values}); err != nil {
		return err
	}
	return returnToChannels(c)
}

func (h *Handler) configureXOnOwner(ctx context.Context, form ownerFormValues) error {
	h.xConfigMu.Lock()
	defer h.xConfigMu.Unlock()
	ctx = h.projectRuntimePrincipalContext(ctx)
	creds, err := h.xCredentials(ctx, form)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "Failed to load X settings")
	}
	if !creds.Ready() {
		return echo.NewHTTPError(http.StatusBadRequest, "All four X OAuth 1.0a credentials are required")
	}
	api := newXAPIClientForSettings(creds)
	svc := service.NewXService(creds, h.settingsRepo, h.projectRepo, h.llmConfigRepo, h.taskRepo, h.execRepo, h.scheduleRepo, h.taskSvc)
	svc.SetStartGate(h.localServicesAllowed)
	svc.SetCredentialAuthorization(h.workerSvc)
	svc.SetAPI(api)
	svc.SetRepositories(h.xAuthRepo, h.xUserProjectRepo, h.xTaskContextRepo, h.xInboundReceiptRepo, h.threadInputRepo)
	svc.SetRuntime(h.agentRepo, h.chatBroadcaster, h.executionStreamHub, h.StartChannelChatRun, h.StartChannelTaskRun, h.PromoteQueuedChatInput, h.PromoteQueuedTaskThreadInput, h.channelMessageRouter)
	me, baselineCursor, err := svc.PrepareConnection(ctx)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "X connection failed: "+err.Error())
	}
	existing, err := h.settingsRepo.GetMany(ctx, []string{
		service.XSettingConsumerKey, service.XSettingConsumerSecret, service.XSettingAccessToken, service.XSettingAccessTokenSecret,
		service.XSettingAccountID, service.XSettingSinceID,
	})
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "Failed to load X settings")
	}
	cursor := xCursorForConfiguration(existing, creds, me.ID, baselineCursor)
	configurationID := persistence.NewID()
	values := map[string]string{
		service.XSettingConsumerKey: creds.ConsumerKey, service.XSettingConsumerSecret: creds.ConsumerSecret,
		service.XSettingAccessToken: creds.AccessToken, service.XSettingAccessTokenSecret: creds.AccessTokenSecret,
		service.XSettingSendResponses:   strconv.FormatBool(form.FormValue("x_send_responses") == "true"),
		service.XSettingSinceID:         cursor,
		service.XSettingPaginationState: "",
		service.XSettingAccountID:       me.ID,
		service.XSettingConfigurationID: configurationID,
	}
	if actor, ok := models.PrincipalFromContext(ctx); ok {
		values[service.XSettingRunAsUserID] = actor.UserID
	}
	updated, err := h.settingsRepo.CompareAndSetMany(ctx, existing, values, nil)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "Failed to save X settings")
	}
	if !updated {
		return echo.NewHTTPError(http.StatusConflict, "X configuration changed; refresh before saving")
	}
	svc.SetConfigurationID(configurationID)
	// Install the verified candidate before it can perform any
	// provider work. The committed generation fences the old service immediately.
	old := h.swapXService(svc)
	if h.channelMessageRouter != nil {
		h.channelMessageRouter.SetXService(svc)
	}
	if err := svc.StartVerified(me); err != nil {
		h.swapXService(nil)
		if h.channelMessageRouter != nil {
			h.channelMessageRouter.SetXService(nil)
		}
		if old != nil {
			old.Stop()
		}
		return echo.NewHTTPError(http.StatusInternalServerError, "X failed to activate: "+err.Error())
	}
	if old != nil {
		old.Stop()
	}
	return nil
}
func (h *Handler) handleXTest(c echo.Context) error {
	svc := h.getXService()
	if svc == nil {
		return renderStandardChannelConnectionTestFeedback(c, "X", false, fmt.Errorf("channel is not running"), channelConnectionTestFeedbackOptions{})
	}
	_, err := svc.TestConnection(c.Request().Context())
	return renderStandardChannelConnectionTestFeedback(c, "X", true, err, channelConnectionTestFeedbackOptions{})
}

// Resolve every selection before changing any account. Manage rechecks the
// project administrator, active assignment and revision at disconnect time.
func (h *Handler) selectedXAccounts(ctx context.Context, project string, selections []string) ([]service.XManage, error) {
	if len(selections) == 0 {
		return nil, nil
	}
	if h.xAccounts == nil || h.localServicesAllowed != nil && !h.localServicesAllowed() {
		return nil, echo.NewHTTPError(503, "X OAuth unavailable")
	}
	accounts, err := h.xConfiguredAccounts(ctx, project)
	if err != nil {
		return nil, echo.NewHTTPError(403, "X account access denied")
	}
	available := make(map[string]service.XManage)
	for _, a := range accounts {
		c := a.Connection
		available[pages.XAccountSelection(c.ID, c.Revision)] = service.XManage{Operation: "disconnect", Connection: c.ID, Revision: c.Revision}
	}
	var out []service.XManage
	for _, key := range selections {
		op, ok := available[key]
		if !ok {
			return nil, echo.NewHTTPError(409, "X account changed or unavailable. Refresh Channels.")
		}
		out = append(out, op)
		delete(available, key)
	}
	return out, nil
}

func (h *Handler) disconnectXAccounts(ctx context.Context, project string, ops []service.XManage) error {
	var incomplete bool
	for _, op := range ops {
		result, err := h.xAccounts.Manage(h.projectRuntimePrincipalContext(ctx), project, op)
		if err != nil {
			return echo.NewHTTPError(409, "Could not complete X account removal. Refresh Channels.").SetInternal(err)
		}
		state, _ := result.(map[string]bool)
		if !state["unsubscribed"] || !state["revoked"] {
			incomplete = true
		}
	}
	if incomplete {
		return echo.NewHTTPError(502, "X accounts disconnected locally. Verify subscription removal and revoke app access on X.")
	}
	return nil
}

func (h *Handler) handleXRemove(c echo.Context) error {
	if c.QueryParams().Has("selection") {
		ctx, project := c.Request().Context(), c.QueryParam("project_id")
		ops, err := h.selectedXAccounts(ctx, project, []string{c.QueryParam("selection")})
		if err != nil {
			return err
		}
		if err = h.disconnectXAccounts(ctx, project, ops); err != nil {
			return err
		}
		return returnToChannels(c)
	}
	if handled, err := h.removeRemoteChannel(c, "x"); handled {
		return err
	}

	h.xConfigMu.Lock()
	defer h.xConfigMu.Unlock()
	if h.settingsRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "settings repository not configured")
	}
	values := map[string]string{
		service.XSettingConsumerKey: "", service.XSettingConsumerSecret: "", service.XSettingAccessToken: "",
		service.XSettingAccessTokenSecret: "", service.XSettingPollIntervalSeconds: "", service.XSettingSendResponses: "", service.XSettingSinceID: "", service.XSettingPaginationState: "", service.XSettingAccountID: "", service.XSettingConfigurationID: "", service.XSettingRunAsUserID: "",
	}
	if err := h.settingsRepo.SetMany(c.Request().Context(), values); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to remove X channel settings")
	}
	old := h.swapXService(nil)
	if h.channelMessageRouter != nil {
		h.channelMessageRouter.SetXService(nil)
	}
	if old != nil {
		old.Stop()
	}
	return returnToChannels(c)
}
func (h *Handler) xAuthorizedUserProjectID(c echo.Context) (string, error) {
	if projectID := strings.TrimSpace(c.FormValue("project_id")); projectID != "" {
		project, err := h.projectSvc.GetByID(c.Request().Context(), projectID)
		if err != nil {
			return "", err
		}
		if project == nil {
			return "", fmt.Errorf("project not found")
		}
		return projectID, nil
	}
	return h.getCurrentProjectID(c)
}

func (h *Handler) AddXAuthorizedUser(c echo.Context) error {
	if handled, err := h.remoteChannelTrust(c, "x", "create"); handled {
		return err
	}
	if h.xAuthRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "X authorization repository not configured")
	}
	projectID, err := h.xAuthorizedUserProjectID(c)
	if err != nil || projectID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "project is required")
	}
	userID := strings.TrimSpace(c.FormValue("x_user_id"))
	if userID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "X user ID is required")
	}
	if _, err := strconv.ParseUint(userID, 10, 64); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "X user ID must be numeric")
	}
	u := &models.XAuthorizedUser{ProjectID: projectID, XUserID: userID, Username: strings.TrimPrefix(strings.TrimSpace(c.FormValue("x_username")), "@"), ApplicationUserID: strings.TrimSpace(c.FormValue("application_user_id"))}
	if err := h.xAuthRepo.Create(h.projectRuntimePrincipalContext(c.Request().Context()), u); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	return returnToChannels(c)
}
func (h *Handler) RemoveXAuthorizedUser(c echo.Context) error {
	if handled, err := h.remoteChannelTrust(c, "x", "delete"); handled {
		return err
	}
	if h.xAuthRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "X authorization repository not configured")
	}
	projectID, err := h.getCurrentProjectID(c)
	if err != nil || projectID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "project is required")
	}
	if err := h.xAuthRepo.Delete(h.projectRuntimePrincipalContext(c.Request().Context()), projectID, c.Param("id")); err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "X authorized user not found")
	}
	return returnToChannels(c)
}
