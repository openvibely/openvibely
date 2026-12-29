package handler

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/openvibely/openvibely/internal/remoteid"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/config"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/templates/pages"
)

var newTelegramService = func(
	token string,
	taskSvc *service.TaskService,
	projectRepo persistence.ProjectStore,
	llmConfigRepo persistence.LLMConfigStore,
	taskRepo persistence.TaskStore,
	execRepo persistence.ExecutionStore,
	scheduleRepo persistence.ScheduleStore,
	chatAttachmentRepo persistence.ChatAttachmentStore,
	llmSvc *service.LLMService,
	workerSvc *service.WorkerService,
) (*service.TelegramService, error) {
	return service.NewTelegramService(token, taskSvc, projectRepo, llmConfigRepo, taskRepo, execRepo, scheduleRepo, chatAttachmentRepo, llmSvc, workerSvc)
}

var updateTelegramServiceToken = func(svc *service.TelegramService, token string) error {
	return svc.UpdateToken(token)
}

const channelsRefreshTrigger = "channels-refresh"

type channelSettingReset struct {
	key   string
	value string
}

func applyChannelSettingResets(ctx context.Context, settingsRepo persistence.SettingsStore, resets []channelSettingReset) error {
	values := make(map[string]string, len(resets))
	for _, reset := range resets {
		values[reset.key] = reset.value
	}
	return settingsRepo.SetMany(ctx, values)
}

func channelBulkProviderResets(provider string) (map[string]string, bool) {
	resets := map[string]string{}
	add := func(key, value string) { resets[key] = value }
	switch provider {
	case "github":
		for _, key := range []string{
			service.GitHubSettingAppID, service.GitHubSettingAppSlug, service.GitHubSettingAppPrivateKey,
			service.GitHubSettingPAT, service.GitHubSettingPATUserLogin, service.GitHubSettingAuthMode,
			service.GitHubSettingAPIEndpoint, "github_app_installation_id", "github_app_account_login",
			"github_app_account_type", "github_app_connected_at",
		} {
			add(key, "")
		}
	case "slack":
		for _, key := range []string{
			service.SlackSettingClientID, service.SlackSettingClientSecret, service.SlackSettingAppToken,
			service.SlackSettingBotToken, service.SlackSettingBotTokenOverride, service.SlackSettingBotUserID,
			service.SlackSettingTeamID, service.SlackSettingTeamName, service.SlackSettingConnectedAt,
			service.SlackSettingOAuthState, service.SlackSettingSendResponses,
		} {
			add(key, "")
		}
		add(service.SlackSettingBotTokenSource, service.SlackBotTokenSourceOAuth)
	case "telegram":
		add(service.TelegramSettingBotToken, "")
		add(service.TelegramSettingSendResponses, "")
		add(service.TelegramSettingRichMessagesV2, "")
	case "discord":
		add(service.DiscordSettingBotToken, "")
		add(service.DiscordSettingBotUserID, "")
		add(service.DiscordSettingSendResponses, "")
	default:
		return nil, false
	}
	return resets, true
}

func mergeChannelSettingResets(target, source map[string]string) {
	for key, value := range source {
		target[key] = value
	}
}

func triggerChannelsRefresh(c echo.Context) error {
	c.Response().Header().Set("HX-Trigger", channelsRefreshTrigger)
	return c.NoContent(http.StatusOK)
}

func returnToChannels(c echo.Context) error {
	if isHTMX(c) {
		return triggerChannelsRefresh(c)
	}
	return c.Redirect(http.StatusSeeOther, "/channels")
}

func (h *Handler) handleChannelsBulkDelete(c echo.Context) error {
	ids, err := decodeBulkIDs(c.Request().Body)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	if err := h.deleteChannels(c.Request().Context(), projectID, ids); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]int{"deleted": len(ids)})
}

func (h *Handler) deleteChannels(ctx context.Context, projectID string, ids []string) error {
	if h.settingsRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "settings repository not configured")
	}

	personalPAT := false
	if h.personalGitHub != nil {
		var modeErr error
		personalPAT, modeErr = h.personalGitHub.UsesPersonalPAT(ctx)
		if modeErr != nil {
			return modeErr
		}
	}
	providers := make(map[string]bool)
	settingResets := make(map[string]string)
	webhookIDs := make([]string, 0, len(ids))
	var xSelections []string
	var native []channel.Connection
	for _, id := range ids {
		if key, ok := strings.CutPrefix(id, "channel:account:"); ok {
			version, account, found := strings.Cut(key, ":")
			rev, err := strconv.ParseInt(version, 10, 64)
			if err != nil || rev < 1 || !found || account == "" {
				return echo.NewHTTPError(400, "Invalid account selection")
			}
			native = append(native, channel.Connection{ID: account, Revision: rev})
			continue
		}
		if strings.HasPrefix(id, "channel:x:") {
			xSelections = append(xSelections, id)
			continue
		}
		if strings.HasPrefix(id, "channel:") {
			provider := strings.TrimPrefix(id, "channel:")
			if h.channelMessageRouter.ManagedBots() && channel.IsBot(provider) {
				return echo.NewHTTPError(http.StatusBadRequest, "Select an individual connection")
			}
			resets, ok := channelBulkProviderResets(provider)
			if !ok {
				return echo.NewHTTPError(http.StatusBadRequest, "unsupported channel selection")
			}
			providers[provider] = true
			if provider != "github" || !personalPAT {
				mergeChannelSettingResets(settingResets, resets)
			}
			continue
		}
		webhookIDs = append(webhookIDs, id)
	}

	xOps, err := h.selectedXAccounts(ctx, projectID, xSelections)
	if err != nil {
		return err
	}
	if len(native) == 0 && len(providers) == 0 && len(webhookIDs) == 0 {
		return h.disconnectXAccounts(ctx, projectID, xOps)
	}
	if len(native) == 0 && len(providers) == 0 {
		if err := h.runCardBulk(ctx, "webhooks", "delete", projectID, webhookIDs); err != nil {
			return err
		}
		return h.disconnectXAccounts(ctx, projectID, xOps)
	}
	var localWebhooks, remoteWebhooks []string
	for _, id := range webhookIDs {
		if _, ok := remoteid.ServerOf(id); ok {
			remoteWebhooks = append(remoteWebhooks, id)
		} else {
			localWebhooks = append(localWebhooks, id)
		}
	}
	if len(remoteWebhooks) > 0 {
		if err := h.cardBulk(ctx, "webhooks", "delete", projectID, remoteWebhooks, true); err != nil {
			return err
		}
	}
	webhookIDs = localWebhooks

	if len(native) > 0 {
		if err := h.channelMessageRouter.DeleteNativeChannels(h.projectRuntimePrincipalContext(ctx), projectID, native, settingResets, webhookIDs, providers["discord"]); err != nil {
			return echo.NewHTTPError(http.StatusConflict, "Could not delete the selection. Refresh Channels and check account ownership and project access.").SetInternal(err)
		}
	} else if err := h.settingsRepo.RemoveChannelsBulk(ctx, projectID, settingResets, webhookIDs, providers["discord"]); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "all selected channels must be removable from the current project").SetInternal(err)
	}

	if providers["github"] && h.githubSvc != nil && (h.personalGitHub == nil || personalPAT) {
		if err := h.githubSvc.Disconnect(ctx); err != nil {
			return err
		}
	}
	if providers["slack"] && h.slackSvc != nil {
		_ = h.slackSvc.Disconnect(ctx)
	}
	if providers["telegram"] && h.telegramService != nil && h.telegramService.IsRunning() {
		h.telegramService.Stop()
	}
	if providers["discord"] && h.discordSvc != nil {
		_ = h.discordSvc.Disconnect(ctx)
	}

	if len(remoteWebhooks) > 0 {
		if err := h.runCardBulk(ctx, "webhooks", "delete", projectID, remoteWebhooks); err != nil {
			return echo.NewHTTPError(http.StatusBadGateway, "Local channel changes succeeded, but some remote webhook deletions failed: "+err.Error())
		}
	}

	return h.disconnectXAccounts(ctx, projectID, xOps)
}

// handleChannels renders the channels (integrations) page
func (h *Handler) handleChannels(c echo.Context) error {
	if err := h.prepareChannelSenderOptions(c, "", false); err != nil {
		return projectAccessHTTPError(err)
	}

	// Get projects for sidebar
	projects, err := h.projectSvc.ListSelectorOptions(c.Request().Context())
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "Failed to load projects")
	}

	ctx := c.Request().Context()
	page := h.parseCardPageRequest(c)
	ctx = c.Request().Context()
	channelTypeFilter := allowlistedQuery(c, "type", "", "github", "slack", "telegram", "discord", "x", "email", "webhook", "outbound_targets")
	connectionStateFilter := allowlistedQuery(c, "connection_state", "", "connected", "configured", "disconnected")
	webhookEnabledFilter := allowlistedQuery(c, "webhook_enabled", "", "true", "false")
	channelSort := allowlistedQuery(c, "sort", "name_asc", "name_asc", "name_desc")
	resolvedProjectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return projectAccessHTTPError(err)
	}

	settingsValues := map[string]string{}
	if h.settingsRepo != nil {
		keys := []string{
			service.TelegramSettingBotToken,
			service.TelegramSettingSendResponses,
			service.TelegramSettingRichMessagesV2,
			service.GitHubSettingAuthMode,
			service.GitHubSettingAppID,
			service.GitHubSettingAppSlug,
			service.GitHubSettingAppPrivateKey,
			service.GitHubSettingPAT,
			service.GitHubSettingAPIEndpoint,
			service.SlackSettingClientID,
			service.SlackSettingClientSecret,
			service.SlackSettingAppToken,
			service.SlackSettingBotTokenOverride,
			service.SlackSettingBotTokenSource,
			service.SlackSettingBotToken,
			service.SlackSettingSendResponses,
			service.DiscordSettingBotToken,
			service.DiscordSettingSendResponses,
		}
		if resolvedProjectID != "" {
			keys = append(keys, service.SendMessageAllowExplicitTargetsSetting+":"+resolvedProjectID)
		}
		settingsValues, _ = h.settingsRepo.GetMany(ctx, keys)
	}
	setting := func(key string) string {
		return settingsValues[key]
	}

	// Get current Telegram bot token and status
	token := setting(service.TelegramSettingBotToken)
	isBotRunning := h.telegramService != nil && h.telegramService.IsRunning()
	hasTelegramChannel := strings.TrimSpace(token) != "" || isBotRunning

	// Load system-level inbound channel authorization allowlists.
	var authorizedUsers []models.TelegramAuthorizedUser
	if h.telegramAuthRepo != nil {
		authorizedUsers, _ = h.telegramAuthRepo.ListByProject(ctx, resolvedProjectID)
	}

	var slackAuthorizedUsers []models.SlackAuthorizedUser
	if h.slackAuthRepo != nil {
		slackAuthorizedUsers, _ = h.slackAuthRepo.ListByProject(ctx, resolvedProjectID)
	}

	var discordAuthorizedUsers []models.DiscordAuthorizedUser
	if h.discordAuthRepo != nil {
		discordAuthorizedUsers, _ = h.discordAuthRepo.ListByProject(ctx, resolvedProjectID)
	}

	var xAuthorizedUsers []models.XAuthorizedUser
	if h.xAuthRepo != nil && resolvedProjectID != "" {
		xAuthorizedUsers, _ = h.xAuthRepo.ListByProject(ctx, resolvedProjectID)
	}

	// Load Telegram settings (default: enabled)
	sendResponses := true
	richMessagesV2 := true
	if strings.EqualFold(strings.TrimSpace(setting(service.TelegramSettingSendResponses)), "false") {
		sendResponses = false
	}
	if strings.EqualFold(strings.TrimSpace(setting(service.TelegramSettingRichMessagesV2)), "false") {
		richMessagesV2 = false
	}

	var githubStatus service.GitHubConnectionStatus
	githubAuthMode := service.GitHubAuthModePAT
	githubAppID := ""
	githubAppSlug := ""
	githubPrivateKeyValue := ""
	githubPATValue := ""
	githubAPIEndpoint := ""
	githubHasPrivateKey := false
	githubHasPAT := false
	githubModeSetting := ""
	slackStatus := service.SlackConnectionStatus{}
	slackClientID := ""
	slackClientSecret := ""
	slackAppToken := ""
	slackBotToken := ""
	slackBotTokenMode := service.SlackBotTokenSourceOAuth
	slackHasClientID := false
	slackHasClientSecret := false
	slackHasAppToken := false
	slackHasBotToken := false
	slackHasOAuthBotToken := false
	slackSendResponses := true
	discordStatus := service.DiscordConnectionStatus{SendResponses: true}
	discordBotToken := ""
	discordSendResponses := true
	xCards := h.xAccountCards(ctx, resolvedProjectID)
	var xAuthorOptions []models.Principal
	if len(xCards) > 0 {
		xAuthorOptions, err = h.xAuthorOptions(ctx, resolvedProjectID)
		if err != nil {
			return projectAccessHTTPError(err)
		}
	}
	if h.githubSvc != nil {
		githubStatus, _ = h.githubSvc.GetConnectionStatus(ctx)
		if githubStatus.AuthMode != "" {
			githubAuthMode = service.NormalizeGitHubAuthMode(githubStatus.AuthMode)
		}
		githubHasPAT = githubStatus.HasPAT
	}
	githubModeSetting = setting(service.GitHubSettingAuthMode)
	githubAppID = setting(service.GitHubSettingAppID)
	githubAppSlug = setting(service.GitHubSettingAppSlug)
	githubPrivateKeyValue = setting(service.GitHubSettingAppPrivateKey)
	githubHasPrivateKey = strings.TrimSpace(githubPrivateKeyValue) != ""
	if h.personalGitHub == nil {
		githubPATValue = setting(service.GitHubSettingPAT)
	}
	if strings.TrimSpace(githubPATValue) != "" {
		githubHasPAT = true
	}
	githubAPIEndpoint = setting(service.GitHubSettingAPIEndpoint)
	if strings.TrimSpace(githubModeSetting) != "" {
		githubAuthMode = service.NormalizeGitHubAuthMode(githubModeSetting)
	}
	if h.slackSvc != nil {
		slackStatus, _ = h.slackSvc.GetConnectionStatus(ctx)
	}
	if h.discordSvc != nil {
		discordStatus, _ = h.discordSvc.GetConnectionStatus(ctx)
	}
	slackClientID = setting(service.SlackSettingClientID)
	slackClientSecret = setting(service.SlackSettingClientSecret)
	slackAppToken = setting(service.SlackSettingAppToken)
	slackBotToken = setting(service.SlackSettingBotTokenOverride)
	slackBotTokenMode = setting(service.SlackSettingBotTokenSource)
	slackBotTokenMode = strings.TrimSpace(strings.ToLower(slackBotTokenMode))
	if slackBotTokenMode != service.SlackBotTokenSourceManual {
		slackBotTokenMode = service.SlackBotTokenSourceOAuth
	}
	oauthBotToken := setting(service.SlackSettingBotToken)
	slackHasOAuthBotToken = strings.TrimSpace(oauthBotToken) != ""
	if strings.TrimSpace(strings.ToLower(setting(service.SlackSettingSendResponses))) == "false" {
		slackSendResponses = false
	}
	slackHasClientID = strings.TrimSpace(slackClientID) != ""
	slackHasClientSecret = strings.TrimSpace(slackClientSecret) != ""
	slackHasAppToken = strings.TrimSpace(slackAppToken) != ""
	slackHasBotToken = strings.TrimSpace(slackBotToken) != ""

	discordBotToken = setting(service.DiscordSettingBotToken)
	if strings.TrimSpace(strings.ToLower(setting(service.DiscordSettingSendResponses))) == "false" {
		discordSendResponses = false
	}

	// A removed App can retain its auth mode to prevent fallback to a PAT.
	hasGitHubChannel := githubStatus.Configured || githubStatus.Connected ||
		(strings.TrimSpace(githubModeSetting) != "" && githubAuthMode != service.GitHubAuthModeApp) ||
		githubHasPAT ||
		strings.TrimSpace(githubAppID) != "" ||
		strings.TrimSpace(githubAppSlug) != "" ||
		githubHasPrivateKey
	hasSlackChannel := slackStatus.Configured || slackStatus.Connected ||
		slackHasClientID || slackHasClientSecret || slackHasAppToken || slackHasBotToken || slackHasOAuthBotToken
	hasDiscordChannel := discordStatus.Configured || discordStatus.Connected || strings.TrimSpace(discordBotToken) != ""
	hasXChannel := len(xCards) > 0

	var channelTargets []models.ChannelTarget
	sendMessageExplicitTargets := false
	if resolvedProjectID != "" && h.channelTargetRepo != nil {
		channelTargets, _ = h.channelTargetRepo.ListByProject(ctx, resolvedProjectID)
	}
	if resolvedProjectID != "" {
		if val := setting(service.SendMessageAllowExplicitTargetsSetting + ":" + resolvedProjectID); strings.TrimSpace(val) != "" {
			sendMessageExplicitTargets = strings.EqualFold(strings.TrimSpace(val), "true")
		}
	}

	// Load webhooks for current project using the bounded card projection.
	var webhooks []models.WebhookEndpoint
	var webhooksHasMore bool
	if resolvedProjectID != "" && h.webhookRepo != nil {
		channelType := channelTypeFilter
		connectionState := connectionStateFilter
		enabled := optionalBoolQuery(c, "webhook_enabled")
		var connectionEnabled *bool
		switch connectionState {
		case "connected":
			value := true
			connectionEnabled = &value
		case "disconnected":
			value := false
			connectionEnabled = &value
		}
		conflictingEnabledFilters := enabled != nil && connectionEnabled != nil && *enabled != *connectionEnabled
		if enabled == nil {
			enabled = connectionEnabled
		}
		if !conflictingEnabledFilters && (channelType == "" || channelType == "webhook") {
			pageItems, err := h.webhookRepo.ListCardsByProjectPageFiltered(ctx, resolvedProjectID, page.PageSize+1, page.Offset, persistence.WebhookCardFilter{Search: page.Search, Enabled: enabled, Sort: channelSort})
			if err != nil {
				return err
			}
			webhooks, webhooksHasMore = finishCardPage(c, pageItems, page.PageSize)
		}
	}
	setCardPageResponse(c, webhooksHasMore)

	webhookBase := h.nativeLinkBaseURL(c)
	_, remoteProject := remoteid.ServerOf(resolvedProjectID)
	if remoteProject {
		webhookBase = h.remoteServerURL(ctx, resolvedProjectID)
	}
	channelView := pages.ChannelsSettingsView{
		ManagedBots:            h.channelMessageRouter.ManagedBots() && !remoteProject,
		NativeAvailable:        h.channelMessageRouter.NativeAvailable() && resolvedProjectID != "" && !models.IsAggregateProject(resolvedProjectID) && !remoteProject,
		NativeAccounts:         h.channelMessageRouter.NativeAccounts(h.projectRuntimePrincipalContext(ctx), resolvedProjectID),
		Projects:               projects,
		TelegramToken:          token,
		IsBotRunning:           isBotRunning,
		AuthorizedUsers:        authorizedUsers,
		SlackAuthorizedUsers:   slackAuthorizedUsers,
		DiscordAuthorizedUsers: discordAuthorizedUsers,
		XAuthorizedUsers:       xAuthorizedUsers,
		XAuthorOptions:         xAuthorOptions,
		XAccounts:              xCards,

		CurrentProjectID: resolvedProjectID,
		WebhookBaseURL:   webhookBase,
		SendResponses:    sendResponses,
		RichMessagesV2:   richMessagesV2,
		GitHubStatus:     githubStatus,
		GitHubAuthMode:   githubAuthMode,
		GitHubAppID:      githubAppID,
		GitHubAppSlug:    githubAppSlug,

		GitHubAPIEndpoint:    githubAPIEndpoint,
		GitHubHasPrivateKey:  githubHasPrivateKey,
		GitHubHasPAT:         githubHasPAT,
		SlackStatus:          slackStatus,
		SlackClientID:        slackClientID,
		SlackClientSecret:    slackClientSecret,
		SlackAppToken:        slackAppToken,
		SlackBotToken:        slackBotToken,
		SlackBotTokenMode:    slackBotTokenMode,
		SlackHasClientID:     slackHasClientID,
		SlackHasClientSecret: slackHasClientSecret,
		SlackHasAppToken:     slackHasAppToken,
		SlackHasBotToken:     slackHasBotToken,
		SlackSendResponses:   slackSendResponses,
		DiscordStatus:        discordStatus,
		DiscordBotToken:      discordBotToken,
		DiscordSendResponses: discordSendResponses,

		HasTelegramChannel:         hasTelegramChannel,
		HasGitHubChannel:           hasGitHubChannel,
		HasSlackChannel:            hasSlackChannel,
		HasDiscordChannel:          hasDiscordChannel,
		HasXChannel:                hasXChannel,
		Webhooks:                   webhooks,
		WebhooksPageOffset:         page.Offset,
		WebhooksSearch:             page.Search,
		ChannelTypeFilter:          channelTypeFilter,
		ConnectionStateFilter:      connectionStateFilter,
		WebhookEnabledFilter:       webhookEnabledFilter,
		Sort:                       channelSort,
		WebhooksHasMore:            webhooksHasMore,
		ChannelTargets:             channelTargets,
		SendMessageExplicitTargets: sendMessageExplicitTargets,
	}
	if channelView.ManagedBots {
		if !models.IsAggregateProject(resolvedProjectID) {
			rows, err := h.channelMessageRouter.InboundMessages(h.projectRuntimePrincipalContext(ctx), resolvedProjectID)
			if err == nil {
				channelView.ManageInbound = true
				channelView.Inbound = inboundFailures(rows)
				c.Response().Header().Set("Cache-Control", "no-store")
			}
		}
		channelView.HasTelegramChannel = false
		channelView.HasDiscordChannel = false
		channelView.HasSlackChannel = false
		channelView.TelegramToken = ""
	}
	if models.IsAggregateProject(resolvedProjectID) {
		servers, _ := h.loadSavedServers(ctx)
		// The renderer adds connected projects to the selector after this handler runs.
		channelView.WebhookServerURLs = make(map[string]string, len(servers))
		for _, server := range servers {
			channelView.WebhookServerURLs[server.ID] = server.URL
		}
	}
	for _, project := range projects {
		if project.ID == resolvedProjectID {
			channelView.CurrentProjectName = project.Name
			break
		}
	}
	// Members may manage their sender mappings, but never receive shared secrets.
	if options := models.SenderOptions(ctx); (options.Authenticated || h.authEnabled()) && !options.Actor.IsOrgAdmin() {
		channelView.TelegramToken = ""
		channelView.SlackClientSecret = ""
		channelView.SlackAppToken = ""
		channelView.SlackBotToken = ""
		channelView.DiscordBotToken = ""
	}
	if h.personalGitHub != nil {
		own, err := h.personalGitHub.PersonalConnection(h.projectRuntimePrincipalContext(ctx))
		if err != nil {
			return projectAccessResponse(c, err)
		}
		channelView.GitHubPersonal = true
		channelView.GitHubRevision = strconv.FormatInt(own.Revision, 10)
		channelView.GitHubAuthorName = own.AuthorName
		channelView.GitHubAuthorEmail = own.AuthorEmail

		channelView.GitHubHasPAT = own.PAT != ""
		if githubAuthMode == service.GitHubAuthModePAT {
			channelView.GitHubAPIEndpoint = own.APIEndpoint
			channelView.HasGitHubChannel = own.PAT != ""
		}
		for _, a := range channelView.NativeAccounts {
			if a.GitHub != nil && a.GitHub.Migrated && a.GitHub.Mode == githubAuthMode {
				channelView.HasGitHubChannel = false
			}
		}
	}
	if isHTMX(c) || page.IsFragment {
		return render(c, http.StatusOK, pages.SettingsContent(channelView))
	}
	return render(c, http.StatusOK, pages.SettingsPage(projects, channelView))
}

// handleTelegramSave saves the Telegram bot token and starts the bot
func (h *Handler) handleTelegramSave(c echo.Context) error {
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	values, err := c.FormParams()
	if err != nil {
		return err
	}
	if _, err := actChannelConfigure(h, c.Request().Context(), channelConfigureArgs{ProjectID: projectID, Provider: "telegram", Values: values}); err != nil {
		return err
	}
	return returnToChannels(c)
}

func (h *Handler) configureTelegramOnOwner(ctx context.Context, form url.Values) error {
	h.telegramConfigMu.Lock()
	defer h.telegramConfigMu.Unlock()
	token := form.Get("token")

	if h.settingsRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "settings repository not configured")
	}
	richValue := "false"
	if form.Get("telegram_rich_messages_v2") == "true" {
		richValue = "true"
	}
	err := h.settingsRepo.SetMany(ctx, map[string]string{
		service.TelegramSettingBotToken:       token,
		service.TelegramSettingRichMessagesV2: richValue,
	})
	if errors.Is(err, persistence.ErrOrgDenied) {
		return echo.NewHTTPError(http.StatusForbidden, "organization access required")
	}
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "Failed to save Telegram configuration").SetInternal(err)
	}

	// Create or update telegram service
	if h.telegramService != nil {
		if err := updateTelegramServiceToken(h.telegramService, token); err != nil {
			return echo.NewHTTPError(http.StatusInternalServerError, "Failed to start Telegram bot: "+err.Error())
		}
	} else {
		// Create a new TelegramService on the fly
		svc, err := newTelegramService(token, h.taskSvc, h.projectRepo, h.llmConfigRepo, h.taskRepo, h.execRepo, h.scheduleRepo, h.chatAttachmentRepo, h.llmSvc, h.workerSvc)
		if err != nil {
			return echo.NewHTTPError(http.StatusInternalServerError, "Failed to start Telegram bot: "+err.Error())
		}
		svc.SetStartGate(h.localServicesAllowed)
		svc.SetTelegramAuthRepo(h.telegramAuthRepo)
		svc.SetTelegramUserProjectRepo(h.telegramUserProjectRepo)
		if h.usageAnalyticsSvc != nil {
			svc.SetUsageAnalyticsService(h.usageAnalyticsSvc)
		}
		if h.agentRepo != nil {
			svc.SetAgentRepo(h.agentRepo)
		}
		if h.settingsRepo != nil {
			svc.SetSettingsRepo(h.settingsRepo)
		}
		if h.automationGraphSvc != nil {
			svc.SetAutomationGraphService(h.automationGraphSvc)
		}
		svc.SetProjectCreationServices(h.projectSvc, h.githubSvc, h.memorySvc, h.agentLibraryMaintenanceSvc)
		if h.chatBroadcaster != nil {
			svc.SetChatBroadcaster(h.chatBroadcaster)
		}
		if h.threadInputRepo != nil {
			svc.SetThreadInputRepo(h.threadInputRepo)
		}
		h.wireChannelIntegrationSummaryDeps(svc)
		svc.SetQueuedTurnPromoter(h.PromoteQueuedChatInput)
		svc.SetQueuedTaskThreadPromoter(h.PromoteQueuedTaskThreadInput)
		svc.SetChannelChatRunner(h.StartChannelChatRun)
		svc.SetChannelTaskRunner(h.StartChannelTaskRun)
		if h.channelMessageRouter != nil {
			svc.SetChannelMessageRouter(h.channelMessageRouter)
			h.channelMessageRouter.SetTelegramService(svc)
		}
		svc.Start()
		h.telegramService = svc
	}

	return nil
}

// handleTelegramTest tests the Telegram bot connection
func (h *Handler) handleTelegramTest(c echo.Context) error {
	options := channelConnectionTestFeedbackOptions{
		ElementID:          "telegram-test-feedback",
		MissingServiceText: "Connection failed: Bot is not running",
		AutoDismissSuccess: true,
	}
	if h.telegramService == nil || !h.telegramService.IsRunning() {
		return renderStandardChannelConnectionTestFeedback(c, "Telegram", false, nil, options)
	}
	return renderStandardChannelConnectionTestFeedback(c, "Telegram", true, nil, options)
}

// handleTelegramSendResponses toggles the "send task responses to Telegram" setting
func (h *Handler) handleTelegramSendResponses(c echo.Context) error {
	// Checkbox sends "true" when checked, nothing when unchecked
	enabled := c.FormValue("enabled")
	value := "false"
	if enabled == "true" {
		value = "true"
	}

	if h.settingsRepo != nil {
		if err := h.settingsRepo.Set(c.Request().Context(), service.TelegramSettingSendResponses, value); err != nil {
			return echo.NewHTTPError(http.StatusInternalServerError, "Failed to save setting")
		}
	}

	return c.String(http.StatusOK, "Setting saved")
}

func (h *Handler) handleTelegramRemove(c echo.Context) error {
	if handled, err := h.removeRemoteChannel(c, "telegram"); handled {
		return err
	}

	if h.settingsRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "settings repository not configured")
	}
	if err := applyChannelSettingResets(c.Request().Context(), h.settingsRepo, []channelSettingReset{
		{key: service.TelegramSettingBotToken, value: ""},
		{key: service.TelegramSettingSendResponses, value: ""},
		{key: service.TelegramSettingRichMessagesV2, value: ""},
	}); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to remove channel settings").SetInternal(err)
	}

	if h.telegramService != nil && h.telegramService.IsRunning() {
		h.telegramService.Stop()
	}
	return returnToChannels(c)
}

func (h *Handler) handleGitHubConnect(c echo.Context) error {
	if h.githubSvc == nil {
		return echo.NewHTTPError(http.StatusBadRequest, "GitHub integration is not configured")
	}
	connectURL, err := h.githubSvc.ConnectURL(c.Request().Context())
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	connectURL, err = h.bindChannelOAuth(c, "github", connectURL)
	if err != nil {
		return projectAccessHTTPError(err)
	}
	return c.Redirect(http.StatusTemporaryRedirect, connectURL)
}

func (h *Handler) handleGitHubConfigure(c echo.Context) error {
	values, err := c.FormParams()
	if err != nil {
		return err
	}
	if err := h.configureGitHubOnOwner(c.Request().Context(), values); err != nil {
		return err
	}
	return returnToChannels(c)
}

func (h *Handler) configureGitHubOnOwner(ctx context.Context, form url.Values) error {
	if form.Get("github_named") == "1" {
		get := func(key string) string { return strings.TrimSpace(form.Get("github_" + key)) }
		rev, err := strconv.ParseInt(get("revision"), 10, 64)
		if err != nil || h.personalGitHub == nil {
			return echo.NewHTTPError(400, "Reload GitHub settings and try again")
		}
		f := service.GitHubChannel{ID: get("connection_id"), Name: get("name"), Mode: get("auth_mode"), Revision: rev, Default: get("default") == "on", OriginalDefault: get("original_default") == "on", API: get("api_endpoint")}
		secret := get("pat")
		if f.Mode == service.GitHubAuthModeApp {
			f.AppID = get("app_id")
			f.AppSlug = get("app_slug")
			f.Installation = get("installation")
			secret = get("app_private_key")
		} else {
			f.AuthorName = get("author_name")
			f.AuthorEmail = get("author_email")
		}
		if err := h.personalGitHub.SaveGitHubChannel(h.projectRuntimePrincipalContext(ctx), f, secret, get("disconnect") == "1"); err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
		return nil
	}
	if h.personalGitHub != nil && service.NormalizeGitHubAuthMode(form.Get("github_auth_mode")) == service.GitHubAuthModePAT {
		return h.savePersonalGitHubOnOwner(ctx, ownerFormValues(form))
	}
	if h.settingsRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "settings repository not configured")
	}

	authMode := service.NormalizeGitHubAuthMode(form.Get("github_auth_mode"))
	appID := strings.TrimSpace(form.Get("github_app_id"))
	appSlug := strings.TrimSpace(form.Get("github_app_slug"))
	privateKey := strings.TrimSpace(form.Get("github_app_private_key"))
	pat := strings.TrimSpace(form.Get("github_pat"))
	apiEndpoint := strings.TrimSpace(form.Get("github_api_endpoint"))
	keys := []string{service.GitHubSettingAuthMode, service.GitHubSettingPAT, service.GitHubSettingPATUserLogin, service.GitHubSettingAppID, service.GitHubSettingAppSlug, service.GitHubSettingAppPrivateKey, service.GitHubSettingAPIEndpoint, "github_app_installation_id", "github_app_account_login", "github_app_account_type", "github_app_connected_at"}
	snapshot, err := h.settingsRepo.GetMany(ctx, keys)
	if err != nil {
		return echo.NewHTTPError(500, "failed to read GitHub configuration").SetInternal(err)
	}
	expected := make(map[string]string, len(keys))
	for _, key := range keys {
		expected[key] = snapshot[key]
	}

	if strings.TrimSpace(form.Get("github_auth_mode")) == "" && (appID != "" || appSlug != "" || privateKey != "") {
		authMode = service.GitHubAuthModeApp
	}

	serverChanged := strings.TrimRight(apiEndpoint, "/") != strings.TrimRight(snapshot[service.GitHubSettingAPIEndpoint], "/")
	if authMode == service.GitHubAuthModePAT {
		if pat == "" {
			existingPAT := snapshot[service.GitHubSettingPAT]
			if serverChanged || strings.TrimSpace(existingPAT) == "" {
				return echo.NewHTTPError(http.StatusBadRequest, "GitHub personal access token is required")
			}
			pat = strings.TrimSpace(existingPAT)
		}
	} else {
		if appID == "" || appSlug == "" {
			return echo.NewHTTPError(http.StatusBadRequest, "GitHub App ID and slug are required")
		}
		if privateKey == "" {
			existingPrivateKey := snapshot[service.GitHubSettingAppPrivateKey]
			if serverChanged || strings.TrimSpace(existingPrivateKey) == "" {
				return echo.NewHTTPError(http.StatusBadRequest, "GitHub App private key is required")
			}
			privateKey = existingPrivateKey
		}
	}

	values := map[string]string{service.GitHubSettingAPIEndpoint: apiEndpoint, service.GitHubSettingAuthMode: authMode}
	if authMode == service.GitHubAuthModePAT {
		values[service.GitHubSettingPAT] = pat
		values[service.GitHubSettingPATUserLogin] = ""
	} else {
		values[service.GitHubSettingAppID] = appID
		values[service.GitHubSettingAppSlug] = appSlug
		values[service.GitHubSettingAppPrivateKey] = privateKey
		// Clear the previous App connection in the same commit as its replacement credentials.
		for _, key := range []string{"github_app_installation_id", "github_app_account_login", "github_app_account_type", "github_app_connected_at"} {
			values[key] = ""
		}
	}
	updated, err := h.settingsRepo.CompareAndSetMany(ctx, expected, values, nil)
	if errors.Is(err, persistence.ErrOrgDenied) {
		return echo.NewHTTPError(403, "organization access required")
	}
	if err != nil {
		return echo.NewHTTPError(500, "failed to save GitHub configuration").SetInternal(err)
	}
	if !updated {
		return echo.NewHTTPError(409, "GitHub configuration changed; refresh before saving")
	}

	return nil
}

func (h *Handler) handleGitHubCallback(c echo.Context) error {
	if err := h.consumeChannelOAuth(c, "github"); err != nil {
		return projectAccessHTTPError(err)
	}
	if h.githubSvc == nil {
		return echo.NewHTTPError(http.StatusBadRequest, "GitHub integration is not configured")
	}
	installationID := c.QueryParam("installation_id")
	if err := h.githubSvc.HandleInstallCallback(c.Request().Context(), installationID); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	return c.Redirect(http.StatusSeeOther, "/channels")
}

func (h *Handler) handleGitHubDisconnect(c echo.Context) error {
	if h.personalGitHub != nil {
		personal, err := h.personalGitHub.UsesPersonalPAT(c.Request().Context())
		if err != nil {
			return err
		}
		if personal {
			return h.removePersonalGitHub(c)
		}
	}
	if h.githubSvc == nil {
		return echo.NewHTTPError(http.StatusBadRequest, "GitHub integration is not configured")
	}
	if err := h.githubSvc.Disconnect(c.Request().Context()); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to disconnect GitHub")
	}
	return returnToChannels(c)
}

func (h *Handler) handleGitHubRemove(c echo.Context) error {
	if handled, err := h.removeRemoteChannel(c, "github"); handled {
		return err
	}

	if h.personalGitHub != nil {
		personal, err := h.personalGitHub.UsesPersonalPAT(c.Request().Context())
		if err != nil {
			return err
		}
		if personal {
			return h.removePersonalGitHub(c)
		}
	}
	if h.settingsRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "settings repository not configured")
	}
	if err := applyChannelSettingResets(c.Request().Context(), h.settingsRepo, []channelSettingReset{
		{key: "github_app_installation_id", value: ""},
		{key: "github_app_account_login", value: ""},
		{key: "github_app_account_type", value: ""},
		{key: "github_app_connected_at", value: ""},
		{key: service.GitHubSettingAppID, value: ""},
		{key: service.GitHubSettingAppSlug, value: ""},
		{key: service.GitHubSettingAppPrivateKey, value: ""},
		{key: service.GitHubSettingPAT, value: ""},
		{key: service.GitHubSettingPATUserLogin, value: ""},
		{key: service.GitHubSettingAuthMode, value: ""},
		{key: service.GitHubSettingAPIEndpoint, value: ""},
	}); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to remove channel settings").SetInternal(err)
	}

	return returnToChannels(c)
}

func (h *Handler) handleSlackConfigure(c echo.Context) error {
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	values, err := c.FormParams()
	if err != nil {
		return err
	}
	if _, err := actChannelConfigure(h, c.Request().Context(), channelConfigureArgs{ProjectID: projectID, Provider: "slack", Values: values}); err != nil {
		return channelSaveError(c, err)
	}
	return returnToChannels(c)
}

func (h *Handler) configureSlackOnOwner(ctx context.Context, form url.Values) error {
	if h.settingsRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "settings repository not configured")
	}
	keys := []string{service.SlackSettingClientID, service.SlackSettingClientSecret, service.SlackSettingAppToken, service.SlackSettingBotToken, service.SlackSettingBotTokenOverride, service.SlackSettingBotTokenSource, service.SlackSettingSendResponses, service.SlackSettingBotUserID, service.SlackSettingTeamID}
	snapshot, err := h.settingsRepo.GetMany(ctx, keys)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to read Slack configuration").SetInternal(err)
	}
	expected := make(map[string]string, len(keys))
	for _, key := range keys {
		expected[key] = snapshot[key]
	}
	value := func(key string) string {
		v := strings.TrimSpace(form.Get(key))
		if v == "" {
			v = strings.TrimSpace(snapshot[key])
		}
		return v
	}
	clientID := value(service.SlackSettingClientID)
	clientSecret := value(service.SlackSettingClientSecret)
	appToken := value(service.SlackSettingAppToken)
	mode := strings.ToLower(strings.TrimSpace(form.Get("slack_bot_token_mode")))
	if mode == "" {
		mode = snapshot[service.SlackSettingBotTokenSource]
	}
	if mode != service.SlackBotTokenSourceManual {
		mode = service.SlackBotTokenSourceOAuth
	}
	token := strings.TrimSpace(form.Get("slack_bot_token"))
	if token == "" {
		token = strings.TrimSpace(snapshot[service.SlackSettingBotTokenOverride])
	}
	if clientID == "" || clientSecret == "" || appToken == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "Slack client ID, client secret, and app token are required")
	}
	if mode == service.SlackBotTokenSourceManual && token == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "Slack bot token is required when manual override mode is selected")
	}
	if appToken != snapshot[service.SlackSettingAppToken] {
		if _, err := h.verifyChannelToken(ctx, slackAppProbe, appToken); err != nil {
			return err
		}
	}
	// A new OAuth installation gets its bot token during Connect.
	botToken := snapshot[service.SlackSettingBotToken]
	if mode == service.SlackBotTokenSourceManual {
		botToken = token
	}
	values := map[string]string{service.SlackSettingClientID: clientID, service.SlackSettingClientSecret: clientSecret, service.SlackSettingAppToken: appToken, service.SlackSettingBotTokenSource: mode}
	modeChanged := (mode == service.SlackBotTokenSourceManual) != (snapshot[service.SlackSettingBotTokenSource] == service.SlackBotTokenSourceManual)
	if botToken != "" && (modeChanged || mode == service.SlackBotTokenSourceManual && token != snapshot[service.SlackSettingBotTokenOverride]) {
		identity, err := h.verifyChannelToken(ctx, slackBotProbe, botToken)
		if err != nil {
			return err
		}
		values[service.SlackSettingBotUserID] = identity.userID
		values[service.SlackSettingTeamID] = identity.teamID
		values[service.SlackSettingTeamName] = identity.teamName
	}
	if mode == service.SlackBotTokenSourceManual {
		values[service.SlackSettingBotTokenOverride] = token
	}
	send := strings.ToLower(strings.TrimSpace(form.Get("slack_send_responses")))
	if send == "true" || send == "false" {
		values[service.SlackSettingSendResponses] = send
	} else if send == "" && strings.TrimSpace(snapshot[service.SlackSettingSendResponses]) == "" {
		values[service.SlackSettingSendResponses] = "true"
	}
	updated, err := h.settingsRepo.CompareAndSetMany(ctx, expected, values, nil)
	if errors.Is(err, persistence.ErrOrgDenied) {
		return echo.NewHTTPError(http.StatusForbidden, "organization access required")
	}
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to save Slack configuration").SetInternal(err)
	}
	if !updated {
		return echo.NewHTTPError(http.StatusConflict, "Slack configuration changed; refresh before saving")
	}
	if h.slackSvc != nil {
		_ = h.slackSvc.ReloadFromSettings(ctx)
	}
	return nil
}

func (h *Handler) handleSlackConnect(c echo.Context) error {
	if h.slackSvc == nil {
		return echo.NewHTTPError(http.StatusBadRequest, "Slack integration is not configured")
	}
	redirectURI := h.buildAbsoluteURL(c, "/channels/slack/callback")
	connectURL, err := h.slackSvc.ConnectURL(c.Request().Context(), redirectURI)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	connectURL, err = h.bindChannelOAuth(c, "slack", connectURL)
	if err != nil {
		return projectAccessHTTPError(err)
	}
	return c.Redirect(http.StatusTemporaryRedirect, connectURL)
}

func (h *Handler) handleSlackCallback(c echo.Context) error {
	if err := h.consumeChannelOAuth(c, "slack"); err != nil {
		return projectAccessHTTPError(err)
	}
	if h.slackSvc == nil {
		return echo.NewHTTPError(http.StatusBadRequest, "Slack integration is not configured")
	}
	redirectURI := h.buildAbsoluteURL(c, "/channels/slack/callback")
	code := c.QueryParam("code")
	state := c.QueryParam("state")
	if h.channelMessageRouter.ManagedBots() {
		flow, ok := c.Get("channelFlow").(channelOAuthFlow)
		if !ok {
			return echo.NewHTTPError(400, "Slack connection could not be verified")
		}
		if err := flow.slack.Finish(c.Request().Context(), code, state); err != nil {
			if errors.Is(err, service.ErrSlackReadScopes) {
				return echo.NewHTTPError(400, err.Error())
			}
			return echo.NewHTTPError(400, "Slack connection could not be verified")
		}
		return c.Redirect(http.StatusSeeOther, "/channels?project_id="+url.QueryEscape(flow.project))
	}
	if err := h.slackSvc.HandleOAuthCallback(c.Request().Context(), code, state, redirectURI); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	return c.Redirect(http.StatusSeeOther, "/channels")
}

func (h *Handler) handleSlackDisconnect(c echo.Context) error {
	if h.slackSvc == nil {
		return echo.NewHTTPError(http.StatusBadRequest, "Slack integration is not configured")
	}
	if err := h.slackSvc.Disconnect(c.Request().Context()); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to disconnect Slack")
	}
	return returnToChannels(c)
}

func (h *Handler) handleSlackRemove(c echo.Context) error {
	if handled, err := h.removeRemoteChannel(c, "slack"); handled {
		return err
	}

	if h.settingsRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "settings repository not configured")
	}
	if err := applyChannelSettingResets(c.Request().Context(), h.settingsRepo, []channelSettingReset{
		{key: service.SlackSettingClientID, value: ""},
		{key: service.SlackSettingClientSecret, value: ""},
		{key: service.SlackSettingAppToken, value: ""},
		{key: service.SlackSettingBotToken, value: ""},
		{key: service.SlackSettingBotTokenOverride, value: ""},
		{key: service.SlackSettingBotTokenSource, value: service.SlackBotTokenSourceOAuth},
		{key: service.SlackSettingBotUserID, value: ""},
		{key: service.SlackSettingTeamID, value: ""},
		{key: service.SlackSettingTeamName, value: ""},
		{key: service.SlackSettingConnectedAt, value: ""},
		{key: service.SlackSettingOAuthState, value: ""},
		{key: service.SlackSettingSendResponses, value: ""},
	}); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to remove channel settings").SetInternal(err)
	}

	if h.slackSvc != nil {
		_ = h.slackSvc.Disconnect(c.Request().Context())
	}
	return returnToChannels(c)
}

func (h *Handler) handleSlackTest(c echo.Context) error {
	if h.slackSvc == nil {
		return renderStandardChannelConnectionTestFeedback(c, "Slack", false, nil)
	}
	return renderStandardChannelConnectionTestFeedback(c, "Slack", true, h.slackSvc.TestConnection(c.Request().Context()))
}

func (h *Handler) handleDiscordConfigure(c echo.Context) error {
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	values, err := c.FormParams()
	if err != nil {
		return err
	}
	if _, err := actChannelConfigure(h, c.Request().Context(), channelConfigureArgs{ProjectID: projectID, Provider: "discord", Values: values}); err != nil {
		return channelSaveError(c, err)
	}
	return returnToChannels(c)
}

func (h *Handler) configureDiscordOnOwner(ctx context.Context, form url.Values) error {
	if h.settingsRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "settings repository not configured")
	}
	snapshot, err := h.settingsRepo.GetMany(ctx, []string{service.DiscordSettingBotToken, service.DiscordSettingBotUserID, service.DiscordSettingSendResponses})
	if err != nil {
		return echo.NewHTTPError(500, "failed to read Discord settings").SetInternal(err)
	}
	botToken := strings.TrimSpace(form.Get("discord_bot_token"))
	sendResponses := strings.TrimSpace(strings.ToLower(form.Get("discord_send_responses")))
	if botToken == "" {
		botToken = strings.TrimSpace(snapshot[service.DiscordSettingBotToken])
	}
	if botToken == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "Discord bot token is required")
	}
	values := map[string]string{service.DiscordSettingBotToken: botToken}
	if botToken != snapshot[service.DiscordSettingBotToken] {
		identity, err := h.verifyChannelToken(ctx, discordBotProbe, botToken)
		if err != nil {
			return err
		}
		values[service.DiscordSettingBotUserID] = identity.userID
	}
	if sendResponses == "true" || sendResponses == "false" {
		values[service.DiscordSettingSendResponses] = sendResponses
	} else if strings.TrimSpace(snapshot[service.DiscordSettingSendResponses]) == "" {
		values[service.DiscordSettingSendResponses] = "true"
	}
	expected := map[string]string{
		service.DiscordSettingBotToken:      snapshot[service.DiscordSettingBotToken],
		service.DiscordSettingBotUserID:     snapshot[service.DiscordSettingBotUserID],
		service.DiscordSettingSendResponses: snapshot[service.DiscordSettingSendResponses],
	}
	updated, err := h.settingsRepo.CompareAndSetMany(ctx, expected, values, nil)
	if errors.Is(err, persistence.ErrOrgDenied) {
		return echo.NewHTTPError(403, "organization access required")
	}
	if err != nil {
		return echo.NewHTTPError(500, "failed to save Discord settings").SetInternal(err)
	}
	if !updated {
		return echo.NewHTTPError(409, "Discord configuration changed; refresh before saving")
	}

	if h.discordSvc != nil {
		if err := h.discordSvc.ReloadFromSettings(ctx); err != nil {
			applog.Infof("warning: failed to reload discord gateway after settings save: %v", err)
		}
	}
	return nil
}

func (h *Handler) handleDiscordRemove(c echo.Context) error {
	if handled, err := h.removeRemoteChannel(c, "discord"); handled {
		return err
	}

	if h.settingsRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "settings repository not configured")
	}
	projectID, _ := h.getCurrentProjectID(c)
	resets, _ := channelBulkProviderResets("discord")
	if err := h.settingsRepo.RemoveDiscordChannel(c.Request().Context(), projectID, resets); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to remove channel settings").SetInternal(err)
	}
	if h.discordSvc != nil {
		if err := h.discordSvc.Disconnect(c.Request().Context()); err != nil {
			return echo.NewHTTPError(http.StatusInternalServerError, "settings removed but Discord disconnect failed").SetInternal(err)
		}
	}
	return returnToChannels(c)
}

func (h *Handler) handleDiscordTest(c echo.Context) error {
	if h.discordSvc == nil {
		return renderStandardChannelConnectionTestFeedback(c, "Discord", false, nil)
	}
	return renderStandardChannelConnectionTestFeedback(c, "Discord", true, h.discordSvc.TestConnection(c.Request().Context()))
}

type channelConnectionTestFeedbackOptions struct {
	ElementID          string
	MissingServiceText string
	AutoDismissSuccess bool
}

func renderStandardChannelConnectionTestFeedback(c echo.Context, channelName string, serviceConfigured bool, testErr error, opts ...channelConnectionTestFeedbackOptions) error {
	options := channelConnectionTestFeedbackOptions{}
	if len(opts) > 0 {
		options = opts[0]
	}
	elementID := ""
	if options.ElementID != "" {
		elementID = ` id="` + templateEscape(options.ElementID) + `"`
	}
	if !serviceConfigured {
		message := channelName + " service not configured"
		if options.MissingServiceText != "" {
			message = options.MissingServiceText
		}
		return c.HTML(http.StatusOK, `<div class="flex items-center gap-2 text-error"`+elementID+`><span>`+templateEscape(message)+`</span></div>`)
	}
	if testErr != nil {
		return c.HTML(http.StatusOK, `<div class="flex items-center gap-2 text-error"`+elementID+`><span>Connection failed: `+templateEscape(testErr.Error())+`</span></div>`)
	}
	feedbackHTML := `<div class="flex items-center gap-2 text-success"` + elementID + `><span>Connection successful!</span></div>`
	if options.AutoDismissSuccess && options.ElementID != "" {
		feedbackHTML += `<script>
			setTimeout(function() {
				var el = document.getElementById(` + strconv.Quote(options.ElementID) + `);
				if (el) {
					el.style.transition = 'opacity 0.5s';
					el.style.opacity = '0';
					setTimeout(function() { el.remove(); }, 500);
				}
			}, 3000);
		</script>`
	}
	return c.HTML(http.StatusOK, feedbackHTML)
}

func (h *Handler) buildAbsoluteURL(c echo.Context, path string) string {
	if base := h.configuredAppBaseURL(); base != "" {
		return strings.TrimRight(base, "/") + path
	}

	req := c.Request()
	scheme := req.Header.Get("X-Forwarded-Proto")
	if scheme == "" {
		if req.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	host := req.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = req.Host
	}
	base := (&url.URL{Scheme: scheme, Host: host, Path: path}).String()
	return base
}

func (h *Handler) configuredAppBaseURL() string {
	if h.appBaseURL != "" {
		return h.appBaseURL
	}
	if h.authMode == auth.AuthModeHostedSSO {
		return ""
	}
	return config.ResolveAppBaseURL(os.Getenv("APP_BASE_URL"))
}

func templateEscape(s string) string {
	replacer := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;")
	return replacer.Replace(s)
}

func (h *Handler) xAccountCards(ctx context.Context, projectID string) []pages.XAccountCard {
	var xCards []pages.XAccountCard
	if h.xAccounts != nil {
		accounts, _ := h.xConfiguredAccounts(ctx, projectID)
		for _, a := range accounts {
			var targetID string
			if a.Connection.Enabled && !a.RequiresReconnect() {
				targetID = a.Connection.ID
			}
			xCards = append(xCards, pages.XAccountCard{
				TargetConnectionID: targetID,
				Selection:          pages.XAccountSelection(a.Connection.ID, a.Connection.Revision),
				RequiresReconnect:  a.RequiresReconnect(),
				Status: service.XConnectionStatus{
					Configured: true, Connected: a.Connected(), Username: a.Connection.DisplayName,
					Streaming: a.Streaming, Polling: a.PollHealthy, LastError: a.Problem,
				},
			})
		}
	}
	return xCards
}
