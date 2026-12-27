package persistence

import (
	"context"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
)

type TaskMail = models.TaskMail

// Mailboxes belong to the server executing the task. They are not remote task actions.
type TaskMailbox interface {
	PostTaskMail(context.Context, string, string, string, string) (int64, error)
	TaskMail(context.Context, string, int64, bool) ([]TaskMail, error)
	AcknowledgeTaskMail(context.Context, string, int64) error
	TaskEvents() *events.Broadcaster
}

func MailboxFor(repo TaskStore) TaskMailbox {
	if owner, ok := repo.(interface{ TaskMailbox() TaskMailbox }); ok {
		return owner.TaskMailbox()
	}
	return nil
}
