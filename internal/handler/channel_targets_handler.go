package handler

import (
	"fmt"
	"html"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/templates/pages"
)

func (h *Handler) outboundTargetsData(c echo.Context) (string, []models.ChannelTarget, bool) {
	projectID := c.QueryParam("project_id")
	if projectID == "" {
		projectID, _ = h.getCurrentProjectID(c)
	}
	targets, explicitAllowed := h.outboundTargetsDataForProject(c, projectID)
	return projectID, targets, explicitAllowed
}

func (h *Handler) outboundTargetsDataForProject(c echo.Context, projectID string) ([]models.ChannelTarget, bool) {
	var targets []models.ChannelTarget
	if projectID != "" && h.channelTargetRepo != nil {
		targets, _ = h.channelTargetRepo.ListByProject(c.Request().Context(), projectID)
	}
	explicitAllowed := h.sendMessageExplicitTargetsAllowed(c, projectID)
	return targets, explicitAllowed
}

func (h *Handler) outboundTargetsCardData(c echo.Context) (string, persistence.ChannelTargetProjectSummary, bool) {
	projectID := c.QueryParam("project_id")
	if projectID == "" {
		projectID, _ = h.getCurrentProjectID(c)
	}
	summary, explicitAllowed := h.outboundTargetsCardDataForProject(c, projectID)
	return projectID, summary, explicitAllowed
}

func (h *Handler) outboundTargetsCardDataForProject(c echo.Context, projectID string) (persistence.ChannelTargetProjectSummary, bool) {
	summary := persistence.ChannelTargetProjectSummary{ByPlatform: map[string]persistence.ChannelTargetPlatformSummary{}}
	if projectID != "" && h.channelTargetRepo != nil {
		loaded, err := h.channelTargetRepo.SummarizeByProject(c.Request().Context(), projectID)
		if err == nil {
			summary = loaded
		}
	}
	return summary, h.sendMessageExplicitTargetsAllowed(c, projectID)
}

func (h *Handler) sendMessageExplicitTargetsAllowed(c echo.Context, projectID string) bool {
	if h.settingsRepo != nil && projectID != "" {
		val, _ := h.settingsRepo.Get(c.Request().Context(), service.SendMessageAllowExplicitTargetsSetting+":"+projectID)
		return strings.EqualFold(strings.TrimSpace(val), "true")
	}
	return false
}

func (h *Handler) handleOutboundTargetsFragment(c echo.Context) error {
	projectID, targets, explicitAllowed := h.outboundTargetsData(c)
	return render(c, http.StatusOK, pages.OutboundTargetsFragment(projectID, targets, h.xAccountCards(c.Request().Context(), projectID), explicitAllowed, "", h.channelMessageRouter.NativeAccounts(h.projectRuntimePrincipalContext(c.Request().Context()), projectID)...))
}

func (h *Handler) handleOutboundTargetsCardFragment(c echo.Context) error {
	projectID, summary, explicitAllowed := h.outboundTargetsCardData(c)
	return render(c, http.StatusOK, pages.OutboundTargetsCardFragment(projectID, summary, explicitAllowed))
}

func (h *Handler) handleOutboundTargetTest(c echo.Context) error {
	if h.channelTargetRepo == nil || h.channelMessageRouter == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "Outbound messaging is unavailable")
	}
	projectID, target, err := h.outboundTargetForRequestProject(c)
	if err != nil || target == nil {
		return echo.NewHTTPError(http.StatusNotFound, "Outbound target not found")
	}
	if target.Platform == "x" && target.ConnectionID == "" {
		return outboundTargetTestResultHTML(c, service.SendMessageResult{Error: "Edit this target and select an X account first."})
	}
	// Build the target reference for the router. For user-kind targets use the
	// platform:user:<id> syntax so the router dispatches as a direct message.
	var targetRef string
	if strings.EqualFold(strings.TrimSpace(target.TargetKind), "user") {
		targetRef = fmt.Sprintf("%s:user:%s", target.Platform, target.TargetID)
	} else {
		targetRef = fmt.Sprintf("%s:%s", target.Platform, target.TargetID)
		if strings.TrimSpace(target.ThreadID) != "" {
			targetRef += ":" + strings.TrimSpace(target.ThreadID)
		}
	}
	result := h.channelMessageRouter.WithAuditContext("web", "test_button").Send(c.Request().Context(), projectID, service.SendMessageRequest{ConnectionID: target.ConnectionID, Target: targetRef, Message: "Test message from OpenVibely", Subject: target.DefaultSubject})
	return outboundTargetTestResultHTML(c, result)
}

func (h *Handler) handleOutboundTargetDraftTest(c echo.Context) error {
	if h.channelMessageRouter == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "Outbound messaging is unavailable")
	}
	projectID := strings.TrimSpace(c.FormValue("project_id"))
	if projectID == "" {
		projectID, _ = h.getCurrentProjectID(c)
	}
	if projectID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "Project is required")
	}
	target := service.ChannelTarget{
		ConnectionID:   strings.TrimSpace(c.FormValue("target_connection_id")),
		ProjectID:      projectID,
		Platform:       strings.TrimSpace(c.FormValue("target_platform")),
		TargetKind:     strings.TrimSpace(c.FormValue("target_kind")),
		TargetID:       strings.TrimSpace(c.FormValue("target_target_id")),
		ThreadID:       strings.TrimSpace(c.FormValue("target_thread_id")),
		DefaultSubject: strings.TrimSpace(c.FormValue("target_default_subject")),
	}
	result := h.channelMessageRouter.WithAuditContext("web", "test_button").SendDirectTarget(c.Request().Context(), projectID, target, service.SendMessageRequest{Message: "Test message from OpenVibely", Subject: target.DefaultSubject})
	return outboundTargetTestResultHTML(c, result)
}

func outboundTargetTestResultHTML(c echo.Context, result service.SendMessageResult) error {
	if result.OK {
		return c.HTML(http.StatusOK, `<span class="inline-flex items-center gap-1 text-success font-semibold" title="Test sent."><span aria-hidden="true">✓</span><span>Sent</span></span>`)
	}
	message := strings.TrimSpace(result.Error)
	if message == "" {
		message = "Provider did not accept the test message"
	}
	return c.HTML(http.StatusOK, `<span class="inline-flex items-center gap-1 text-error font-semibold" title="Test failed: `+html.EscapeString(message)+`"><span aria-hidden="true">✕</span><span>Failed</span></span>`)
}

func (h *Handler) outboundTargetForRequestProject(c echo.Context) (string, *models.ChannelTarget, error) {
	projectID := strings.TrimSpace(c.QueryParam("project_id"))
	if projectID == "" {
		projectID, _ = h.getCurrentProjectID(c)
	}
	if projectID == "" {
		return "", nil, fmt.Errorf("project is required")
	}
	target, err := h.channelTargetRepo.GetByID(c.Request().Context(), c.Param("id"))
	if err != nil || target == nil {
		return projectID, nil, err
	}
	if target.ProjectID != projectID {
		return projectID, nil, fmt.Errorf("outbound target not found")
	}
	return projectID, target, nil
}

func (h *Handler) handleSendMessageExplicitTargets(c echo.Context) error {
	projectID := strings.TrimSpace(c.FormValue("project_id"))
	if projectID == "" {
		projectID, _ = h.getCurrentProjectID(c)
	}
	if projectID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "Project is required")
	}
	if h.channelTargetRepo != nil {
		if err := h.saveOutboundTargetsDraft(c, projectID); err != nil {
			if httpErr, ok := err.(*echo.HTTPError); ok && httpErr.Code == http.StatusNotFound {
				return err
			}
			targets, explicitAllowed := h.outboundTargetsDataForProject(c, projectID)
			c.Response().Header().Set("HX-Trigger", "outbound-targets-save-error")
			return render(c, http.StatusOK, pages.OutboundTargetsFragment(projectID, targets, h.xAccountCards(c.Request().Context(), projectID), explicitAllowed, outboundTargetSaveErrorMessage(err), h.channelMessageRouter.NativeAccounts(h.projectRuntimePrincipalContext(c.Request().Context()), projectID)...))
		}
	}
	if h.settingsRepo != nil {
		value := "false"
		if c.FormValue("enabled") == "true" {
			value = "true"
		}
		if err := h.settingsRepo.Set(c.Request().Context(), service.SendMessageAllowExplicitTargetsSetting+":"+projectID, value); err != nil {
			return echo.NewHTTPError(http.StatusInternalServerError, "Failed to save setting")
		}
	}
	targets, explicitAllowed := h.outboundTargetsDataForProject(c, projectID)
	c.Response().Header().Set("HX-Trigger", "outbound-targets-card-refresh")
	return render(c, http.StatusOK, pages.OutboundTargetsFragment(projectID, targets, h.xAccountCards(c.Request().Context(), projectID), explicitAllowed, "Saved outbound message targets.", h.channelMessageRouter.NativeAccounts(h.projectRuntimePrincipalContext(c.Request().Context()), projectID)...))
}

func outboundTargetSaveErrorMessage(err error) string {
	if err == nil {
		return "Failed to save outbound targets."
	}
	if httpErr, ok := err.(*echo.HTTPError); ok {
		if msg, ok := httpErr.Message.(string); ok && strings.TrimSpace(msg) != "" {
			return msg
		}
	}
	return "Failed to save outbound targets."
}

func (h *Handler) saveOutboundTargetsDraft(c echo.Context, projectID string) error {
	if models.IsAggregateProject(projectID) {
		return echo.NewHTTPError(http.StatusBadRequest, "Choose a project for outbound targets")
	}
	if err := c.Request().ParseForm(); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "Invalid outbound target form")
	}
	form := c.Request().PostForm
	ids := form["target_row_id"]
	connections := form["target_connection_id"]
	var xAccounts map[string]string
	var mailboxes map[string]bool
	platforms := form["target_platform"]
	targetKinds := form["target_kind"]
	names := form["target_name"]
	targetIDs := form["target_target_id"]
	threadIDs := form["target_thread_id"]
	homes := form["target_is_home"]
	defaultSubjects := form["target_default_subject"]
	rowCount := len(platforms)
	if (len(connections) != 0 && len(connections) != rowCount) || len(ids) != rowCount || len(names) != rowCount || len(targetIDs) != rowCount || len(threadIDs) != rowCount || len(homes) != rowCount || len(defaultSubjects) != rowCount {
		return echo.NewHTTPError(http.StatusBadRequest, "Invalid outbound target form")
	}
	// target_kind is optional per row; if absent, default by platform.
	if len(targetKinds) != rowCount {
		targetKinds = make([]string, rowCount)
	}
	targets := make([]models.ChannelTarget, 0, rowCount)
	seenNames := make(map[string]struct{})
	seenDestinations := make(map[string]struct{})
	for i := 0; i < rowCount; i++ {
		platform := strings.TrimSpace(platforms[i])
		targetID := strings.TrimSpace(targetIDs[i])
		if platform == "" && targetID == "" {
			continue
		}
		target, err := service.NormalizeOutboundChannelTarget(models.ChannelTarget{
			ProjectID:      projectID,
			Platform:       platform,
			TargetKind:     targetKinds[i],
			Name:           names[i],
			TargetID:       targetID,
			ThreadID:       threadIDs[i],
			Home:           strings.EqualFold(strings.TrimSpace(homes[i]), "true"),
			DefaultSubject: defaultSubjects[i],
		})
		if err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
		if target.Name != "" {
			nameKey := target.Platform + "\x00" + target.Name
			if _, exists := seenNames[nameKey]; exists {
				return echo.NewHTTPError(http.StatusBadRequest, "Duplicate outbound target name for "+target.Platform)
			}
			seenNames[nameKey] = struct{}{}
		}
		id := strings.TrimSpace(ids[i])
		var existing *models.ChannelTarget
		if id == "" {
			id = persistence.NewID()
		} else {
			existing, err = h.channelTargetRepo.GetByID(c.Request().Context(), id)
			if err != nil {
				return echo.NewHTTPError(http.StatusInternalServerError, "Failed to load outbound target")
			}
			if existing != nil && existing.ProjectID != projectID {
				return echo.NewHTTPError(http.StatusNotFound, "Outbound target not found")
			}
		}
		if h.channelMessageRouter.ManagedBots() && channel.IsBot(target.Platform) {
			if len(connections) > 0 {
				target.ConnectionID = strings.TrimSpace(connections[i])
			}
			if existing == nil || existing.ConnectionID != target.ConnectionID || existing.Platform != target.Platform || existing.TargetID != target.TargetID || existing.ThreadID != target.ThreadID || existing.TargetKind != target.TargetKind {
				valid := false
				for _, account := range h.channelMessageRouter.NativeAccounts(h.projectRuntimePrincipalContext(c.Request().Context()), projectID) {
					if account.Connection.ID == target.ConnectionID && account.Connection.Provider == target.Platform && account.Connection.Enabled && account.Assignment.Active {
						valid = true
						break
					}
				}
				if !valid {
					return echo.NewHTTPError(400, "Select an assigned bot")
				}
			}
		}
		if target.Platform == "email" {
			if len(connections) > 0 {
				target.ConnectionID = strings.TrimSpace(connections[i])
			} else if existing != nil && existing.Platform == "email" {
				target.ConnectionID = existing.ConnectionID
			}
			unchanged := existing != nil && existing.Platform == "email" && existing.ConnectionID == target.ConnectionID && existing.TargetID == target.TargetID && existing.Name == target.Name && existing.Home == target.Home && existing.DefaultSubject == target.DefaultSubject && existing.ThreadID == target.ThreadID
			if !unchanged {
				if mailboxes == nil {
					mailboxes = make(map[string]bool)
					accounts := h.channelMessageRouter.NativeAccounts(h.projectRuntimePrincipalContext(c.Request().Context()), projectID)
					for _, mailbox := range service.SendingMailboxes(accounts) {
						mailboxes[mailbox.ID] = true
					}
				}
				if target.ConnectionID == "" || !mailboxes[target.ConnectionID] {
					return echo.NewHTTPError(400, "Select an assigned mailbox")
				}
			}
		}
		if target.Platform == "x" {
			if len(connections) != 0 {
				target.ConnectionID = strings.TrimSpace(connections[i])
			}
			// Saving unrelated rows must not reassign a disconnected or legacy target.
			unchanged := existing != nil && existing.Platform == "x" && existing.ConnectionID == target.ConnectionID && existing.Name == target.Name && existing.TargetID == target.TargetID && existing.Home == target.Home
			if !unchanged {
				if xAccounts == nil {
					xAccounts = pages.XTargetNames(h.xAccountCards(c.Request().Context(), projectID))
				}
				if _, ok := xAccounts[target.ConnectionID]; !ok {
					return echo.NewHTTPError(http.StatusBadRequest, "Select an available X account for this project.")
				}
			}
		}
		// Include target_kind in the destination uniqueness key so the same ID can
		// be saved as both a channel target and a user DM target.
		destinationKey := target.Platform + "\x00" + target.ConnectionID + "\x00" + target.TargetKind + "\x00" + target.TargetID + "\x00" + target.ThreadID
		if _, exists := seenDestinations[destinationKey]; exists {
			return echo.NewHTTPError(http.StatusBadRequest, "Duplicate outbound target destination")
		}
		seenDestinations[destinationKey] = struct{}{}
		target.ID = id
		target.ProjectID = projectID
		targets = append(targets, target)
	}
	if err := h.channelTargetRepo.ReplaceProjectTargets(c.Request().Context(), projectID, targets); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "Failed to save outbound targets")
	}
	return nil
}
