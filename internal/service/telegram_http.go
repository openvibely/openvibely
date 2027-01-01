package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/openvibely/openvibely/internal/httpclient"
	"github.com/openvibely/openvibely/internal/httpretry"
)

// telegramPollClient binds library-created polling requests to the poller's
// lifetime without changing the shared client used to send messages.
type telegramPollClient struct {
	client tgbotapi.HTTPClient
	ctx    context.Context
}

func (c telegramPollClient) Do(req *http.Request) (*http.Response, error) {
	return c.client.Do(req.WithContext(c.ctx))
}

// Wrap the HTTP client, not its transport: http.Client adds the credential-bearing
// URL to transport errors. Sanitize before the Telegram library or callers see it.
type telegramHTTPClient struct {
	client  tgbotapi.HTTPClient
	token   string
	managed bool
}

func newSafeTelegramBot(token string) (*tgbotapi.BotAPI, error) {
	return newSafeTelegramBotWithClient(token, httpclient.New(httpclient.MessagingPollTimeout))
}

func newSafeTelegramBotWithClient(token string, client tgbotapi.HTTPClient) (*tgbotapi.BotAPI, error) {
	bot, err := tgbotapi.NewBotAPIWithClient(token, tgbotapi.APIEndpoint,
		telegramHTTPClient{client: client, token: token})
	if err != nil {
		return nil, safeTelegramHTTPError("getMe", token, err)
	}
	return bot, nil
}

func (c telegramHTTPClient) Do(req *http.Request) (*http.Response, error) {
	// The channel manager owns retry and throttling decisions. In particular, a
	// lost response to a send cannot be replayed at the transport layer.
	var resp *http.Response
	var err error
	if c.managed {
		resp, err = c.client.Do(req)
		if err == nil || manualConnectionTest(req.Context()) {
			return botHTTPResponse(req.Context(), resp, err)
		}
	} else {
		resp, err = httpretry.DoRequest(c.client, req)
	}
	if err == nil {
		return resp, nil
	}
	operation := "request"
	if strings.HasPrefix(req.URL.Path, "/file/bot") {
		operation = "downloadFile"
	} else if _, method, ok := strings.Cut(strings.TrimPrefix(req.URL.Path, "/"), "/"); ok && method != "" && !strings.Contains(method, "/") {
		operation = method
	}
	return resp, safeTelegramHTTPError(operation, c.token, err)
}

type telegramRequestError struct {
	message string
	cause   error
}

func (e *telegramRequestError) Error() string { return e.message }

// Preserve errors.Is checks without exposing the unsafe error through Unwrap.
func (e *telegramRequestError) Is(target error) bool { return errors.Is(e.cause, target) }

func safeTelegramHTTPError(operation, token string, err error) error {
	if _, ok := err.(*telegramRequestError); ok {
		return err
	}
	cause := err
	for {
		var urlErr *url.Error
		if !errors.As(cause, &urlErr) {
			break
		}
		cause = urlErr.Err
	}
	message := fmt.Sprintf("telegram %s: %s", operation, cause.Error())
	// Custom transports may repeat credentials in the underlying error text.
	if token != "" {
		for _, secret := range []string{token, url.PathEscape(token), url.QueryEscape(token)} {
			message = strings.ReplaceAll(message, secret, "[REDACTED]")
		}
	}
	return &telegramRequestError{message: message, cause: err}
}
