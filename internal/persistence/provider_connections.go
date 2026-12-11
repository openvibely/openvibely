package persistence

import (
	"context"
	"errors"
	"github.com/openvibely/openvibely/internal/models"
)

var ErrProviderNameConflict = errors.New("Choose a distinct connection name")

type ProviderAccountConflict struct {
	CardName    string
	NeedsReauth bool
}

func (e *ProviderAccountConflict) Error() string {
	if e.NeedsReauth {
		return e.CardName + " is signed out. Reconnect " + e.CardName + " to use this account."
	}
	return "This account is already connected as " + e.CardName + "."
}

var ErrProviderDiscoveryStale = errors.New("provider changed during discovery")

// ProviderConnectionStore owns catalog snapshots and stable model identities.
// Catalog writes are atomic; a failed refresh must not replace the snapshot.
type ProviderConnectionStore interface {
	SaveProviderSettings(context.Context, string, string, *models.LLMConfig, []models.ProviderModelSettings, string, string) error
	DeleteProviderConnection(context.Context, string) error
	ListProviderConnections(context.Context) ([]models.ProviderConnection, error)
	GetProviderConnection(context.Context, string) (*models.ProviderConnection, error)
	CreateProviderConnection(context.Context, *models.LLMConfig, string) (*models.ProviderConnection, error)
	AttachProviderConnection(context.Context, string, string) (*models.ProviderConnection, error)
	SaveProviderCatalog(context.Context, string, []models.DiscoveredModel, string) error
	SaveProviderCatalogIfCurrent(context.Context, string, []models.DiscoveredModel, string, string) error
	SetProviderDiscoveryError(context.Context, string, string) error
	SetProviderDiscoveryErrorIfCurrent(context.Context, string, string, string) error
	RenameProviderConnection(context.Context, string, string) error
}
