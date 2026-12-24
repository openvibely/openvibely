package persistence

import (
	"context"
	"time"

	"github.com/openvibely/openvibely/internal/models"
)

// PublicationStore extends AlertStore for local publication review and delivery. These operations
// intentionally aren't exposed as general-purpose remote store RPCs or tools.
type PublicationStore interface {
	ReviewPublication(context.Context, string, string, string, string, string, string, string, *ActiveLaneTaskAdmission) error
	ReconcileExpiredPublications(context.Context, time.Time) ([]*models.Alert, error)
	ReadyPublications(context.Context, string, models.AutomationBinding) ([]string, error)
	BeginPublication(context.Context, string, string, models.AutomationBinding) (*models.Alert, error)
	PublicationReviewAvailability(context.Context, *models.Alert) (sourceActive, editable, current bool)
	PublicationStillCurrent(context.Context, *models.Alert) bool
	FinishPublication(context.Context, string, string, string, string, string, bool) error
}
