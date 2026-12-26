package service

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// testOrgContext scopes internal fixture work to the seeded organization.
func testOrgContext(t testing.TB) context.Context {
	return persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
}
