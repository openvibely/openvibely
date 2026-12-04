package persistence

import (
	"context"
	"github.com/openvibely/openvibely/internal/models"
)

// ProviderConnectionStore owns catalog snapshots and stable model identities.
// Catalog writes are atomic; a failed refresh must not replace the snapshot.
type ProviderConnectionStore interface {
	DeleteProviderConnection(context.Context, string) error
	ListProviderConnections(context.Context) ([]models.ProviderConnection, error)
	GetProviderConnection(context.Context, string) (*models.ProviderConnection, error)
	AttachProviderConnection(context.Context, string, string) (*models.ProviderConnection, error)
	SaveProviderCatalog(context.Context, string, []models.DiscoveredModel, string) error
	SetProviderDiscoveryError(context.Context, string, string) error
	RenameProviderConnection(context.Context, string, string) error
}
