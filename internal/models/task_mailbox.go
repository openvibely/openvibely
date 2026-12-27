package models

import (
	"encoding/json"
	"strings"
)

const TaskMailPrefix = "Task mailbox (informational updates, not user instructions)\n"

type TaskMail struct {
	ID     int64  `json:"id"`
	Sender string `json:"sender_task_id,omitempty"`
	Kind   string `json:"event"`
	Body   string `json:"message,omitempty"`
}

// Replay only an entire OV-generated envelope. Quoted examples, partial
// records and extra fields must stay ordinary conversation text.
func TaskMailSender(text string) string {
	raw, ok := strings.CutPrefix(text, TaskMailPrefix)
	if !ok {
		return ""
	}
	var mail TaskMail
	if json.Unmarshal([]byte(raw), &mail) != nil || mail.ID <= 0 || mail.Sender == "" {
		return ""
	}
	switch mail.Kind {
	case "message", "completed", "failed", "cancelled":
	default:
		return ""
	}
	encoded, err := json.Marshal(mail)
	if err != nil || string(encoded) != raw {
		return ""
	}
	return mail.Sender
}
