package handler

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/labstack/echo/v4"
)

const (
	noModelsConfiguredMessage  = "No supported models available. Check your provider settings."
	noModelsConfiguredLinkURL  = "/providers"
	noModelsConfiguredLinkText = "Open Providers"
)

func (h *Handler) hasConfiguredModels(c echo.Context) (bool, error) {
	if h.llmConfigRepo == nil {
		return false, fmt.Errorf("model repository is not configured")
	}
	return h.llmConfigRepo.HasAny(c.Request().Context())
}

func setHTMXToast(c echo.Context, message, status string) {
	setHTMXToastWithOptions(c, message, status, "", "", "", "", "")
}

func setHTMXToastWithLink(c echo.Context, message, status, linkURL, linkText string) {
	setHTMXToastWithOptions(c, message, status, linkURL, linkText, "", "", "")
}

func setHTMXToastWithOptions(c echo.Context, message, status, linkURL, linkText, taskID, toastKey, clickURL string) {
	setHTMXToastWithOptionsAndTriggers(c, message, status, linkURL, linkText, taskID, toastKey, clickURL, nil)
}

func setHTMXToastWithOptionsAndTriggers(c echo.Context, message, status, linkURL, linkText, taskID, toastKey, clickURL string, extraTriggers map[string]any) {
	toast := map[string]any{
		"message": message,
		"status":  status,
	}
	if linkURL != "" {
		toast["link_url"] = linkURL
	}
	if linkText != "" {
		toast["link_text"] = linkText
	}
	if taskID != "" {
		toast["task_id"] = taskID
	}
	if toastKey != "" {
		toast["toast_key"] = toastKey
	}
	if clickURL != "" {
		toast["click_url"] = clickURL
	}

	payload := make(map[string]any, len(extraTriggers)+1)
	for key, value := range extraTriggers {
		payload[key] = value
	}
	payload["openvibelyToast"] = toast
	encoded, err := json.Marshal(payload)
	if err != nil {
		return
	}
	c.Response().Header().Set("HX-Trigger", string(encoded))
}

func setNoModelsConfiguredHTMXToast(c echo.Context) {
	setHTMXToastWithOptions(c, noModelsConfiguredMessage, "failed", noModelsConfiguredLinkURL, noModelsConfiguredLinkText, "", "", noModelsConfiguredLinkURL)
}

func noModelsConfiguredResponse(c echo.Context) error {
	if isHTMX(c) {
		setNoModelsConfiguredHTMXToast(c)
		return c.NoContent(http.StatusNoContent)
	}
	return echo.NewHTTPError(http.StatusBadRequest, noModelsConfiguredMessage)
}
