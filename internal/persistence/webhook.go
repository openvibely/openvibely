package persistence

import (
	"errors"
)

// ErrWebhookNotFound indicates that a webhook mutation matched no endpoint.
var ErrWebhookNotFound = errors.New("webhook not found")

type WebhookCardFilter struct {
	Search  string
	Enabled *bool
	Sort    string
}
