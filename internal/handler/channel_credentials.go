package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"
)

const (
	slackAppProbe   = "https://slack.com/api/apps.connections.open"
	slackBotProbe   = "https://slack.com/api/auth.test"
	discordBotProbe = "https://discord.com/api/v10/users/@me"
)

// Probe candidate tokens without changing the running client or stored credentials.
// Slack returns a temporary Socket Mode URL. Never dial, log or save it.
func (h *Handler) verifyChannelToken(ctx context.Context, endpoint, token string) (string, error) {
	method, auth, label := http.MethodPost, "Bearer ", "Slack app"
	switch endpoint {
	case discordBotProbe:
		method, auth, label = http.MethodGet, "Bot ", "Discord bot"
	case slackBotProbe:
		label = "Slack bot"
	case slackAppProbe:
	default:
		return "", statusErr(http.StatusBadRequest, "Unsupported credential check.")
	}
	invalid := statusErr(http.StatusBadRequest, "Invalid "+label+" token. Check it and try again.")
	unavailable := statusErr(http.StatusServiceUnavailable, "Could not verify the "+label+" token. Try again later.")
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return "", unavailable
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Authorization", auth+token)
	client := http.Client{Transport: h.channelCredentialTransport, Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return "", unavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return "", invalid
	}
	if resp.StatusCode != http.StatusOK {
		return "", unavailable
	}
	var result struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		URL   string `json:"url"`
		BotID string `json:"bot_id"`
		ID    string `json:"id"`
		Bot   bool   `json:"bot"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result) != nil {
		return "", unavailable
	}
	if endpoint == discordBotProbe {
		if result.ID == "" {
			return "", unavailable
		}
		if !result.Bot {
			return "", invalid
		}
		return result.ID, nil
	}
	if !result.OK {
		switch result.Error {
		case "invalid_auth", "not_authed", "token_revoked", "token_expired", "account_inactive", "not_allowed_token_type", "missing_scope":
			return "", invalid
		}
		return "", unavailable
	}
	if endpoint == slackBotProbe && result.BotID == "" {
		return "", invalid
	}
	if endpoint == slackAppProbe && result.URL == "" {
		return "", unavailable
	}
	return "", nil
}

func channelSaveError(c echo.Context, err error) error {
	var he *echo.HTTPError
	if isHTMX(c) && errors.As(err, &he) && (he.Code == http.StatusBadRequest || he.Code == http.StatusServiceUnavailable) {
		if message, ok := he.Message.(string); ok {
			setHTMXToast(c, message, "failed")
		}
	}
	return err
}
