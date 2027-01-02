package models

import (
	"errors"
	"strconv"
	"strings"
	"time"
)

// DefaultChannelTargetKind returns the canonical outbound target kind for a platform.
func DefaultChannelTargetKind(platform string) string {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "telegram":
		return "chat"
	case "email":
		return "email"
	case "x":
		return "account"
	default:
		return "channel"
	}
}

// ValidateChannelThreadID rejects threads the selected delivery method cannot address.
func ValidateChannelThreadID(platform, kind, threadID string) error {
	if threadID == "" {
		return nil
	}
	switch platform {
	case "telegram":
		_, err := ParseTelegramThreadID(threadID)
		return err
	case "slack", "discord":
		if kind == "user" {
			return errors.New(platform + " direct messages do not support thread IDs")
		}
	case "email":
		return errors.New("email outbound targets do not support thread IDs")
	case "x":
		return errors.New("X outbound targets do not support thread IDs")
	}
	return nil
}

// ValidateAddress checks a destination before delivery.
func (t ChannelTarget) ValidateAddress() error {
	if t.Platform == "telegram" {
		if _, err := ParseTelegramChatID(t.TargetID); err != nil {
			return err
		}
	}
	return ValidateChannelThreadID(t.Platform, t.TargetKind, t.ThreadID)
}

// ParseTelegramChatID accepts signed IDs because groups can have negative IDs.
func ParseTelegramChatID(value string) (int64, error) {
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id == 0 {
		return 0, errors.New("telegram chat id must be a nonzero integer")
	}
	return id, nil
}

// ParseTelegramThreadID reserves zero for an omitted topic. An explicit
// zero would silently turn a topic message into a chat-wide send.
func ParseTelegramThreadID(threadID string) (int, error) {
	if threadID == "" {
		return 0, nil
	}
	id, err := strconv.Atoi(threadID)
	if err != nil {
		return 0, errors.New("telegram thread id must be an integer")
	}
	if id <= 0 {
		return 0, errors.New("telegram thread id must be positive")
	}
	return id, nil
}

// ChannelSendingAccount identifies a sender even when no addresses are listed.
type ChannelSendingAccount struct {
	ConnectionWarning
	BotUsername   string   `json:"bot_username,omitempty"`
	ConnectionID  string   `json:"connection_id"`
	Platform      string   `json:"platform"`
	Name          string   `json:"name"`
	AllowAllKinds []string `json:"allow_all_kinds"`
}

// ChannelTarget is an outbound destination on a project connection.
type ChannelTarget struct {
	// Presentation only. Runtime health must never change a publication or approval snapshot.
	Warning ConnectionWarning `json:"-"`

	ConnectionID    string    `json:"connection_id,omitempty"`
	ConnectionName  string    `json:"connection_name,omitempty"`
	BotUsername     string    `json:"bot_username,omitempty"`
	DestinationName string    `json:"destination_name,omitempty"`
	ID              string    `json:"id"`
	ProjectID       string    `json:"project_id"`
	Platform        string    `json:"platform"`
	TargetKind      string    `json:"target_kind"`
	Name            string    `json:"name,omitempty"`
	TargetID        string    `json:"target_id"`
	ThreadID        string    `json:"thread_id,omitempty"`
	Home            bool      `json:"home"`
	DefaultSubject  string    `json:"default_subject,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// ConnectionWarning is empty for healthy accounts. Only credential failures block selection.
type ConnectionWarning struct {
	Status      string `json:"connection_status,omitempty"`
	Unavailable bool   `json:"unavailable,omitempty"`
}

// ChannelMessageSend records one send_message attempt for auditability.
type ChannelMessageSend struct {
	DeliveryState      string    `json:"delivery_state,omitempty"`
	ConnectionID       string    `json:"connection_id,omitempty"`
	ID                 string    `json:"id"`
	ProjectID          string    `json:"project_id"`
	Platform           string    `json:"platform"`
	TargetKind         string    `json:"target_kind,omitempty"`
	TargetID           string    `json:"target_id"`
	ThreadID           string    `json:"thread_id,omitempty"`
	RequestedBySurface string    `json:"requested_by_surface,omitempty"`
	RequestedByUser    string    `json:"requested_by_user,omitempty"`
	MessagePreview     string    `json:"message_preview"`
	Success            bool      `json:"success"`
	Error              string    `json:"error,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
}
