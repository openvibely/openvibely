package persistence

import (
	"context"
	"errors"
	"github.com/openvibely/openvibely/internal/models"
)

var ErrOrgConflict = errors.New("organization settings changed since you opened this page. Reload before saving")

type OrgRoleEdit struct {
	Before string
	After  string
}

var ErrOrgDenied = errors.New("organization action is not allowed")
var ErrInvitationAccepted = errors.New("invitation already accepted")
var ErrInvitationInvalid = errors.New("invitation is invalid, expired, or already used")
var ErrAccountExists = errors.New("username is unavailable; sign in to join with an existing account")
var ErrLastServerAdmin = errors.New("promote another active server administrator first")
var ErrLastOwner = errors.New("the last owner cannot be removed or demoted")

const ProfilePhotoKey = "account.photo"

// OrganizationStore keeps membership changes and invitation consumption atomic.
// Actor IDs are verified against persisted membership inside each mutation.
type OrganizationStore interface {
	InitializeServerAdmin(ctx context.Context, authOff bool) error
	ServerAccounts(ctx context.Context, actorID string) ([]models.ServerAccount, error)
	SetServerAdmin(ctx context.Context, actorID, userID string, enabled bool) error
	Bootstrap(context.Context, string, string) error
	CanDisableAuthentication(ctx context.Context) (bool, error)
	Memberships(context.Context) ([]models.OrganizationMembership, error)
	SelectOrganization(ctx context.Context, sessionHash, orgID, createName string) error
	InvitationOrganization(ctx context.Context, hash string, now int64) (*models.Organization, error)
	Organization(context.Context) (*models.Organization, error)
	RenameOrganization(context.Context, string, string) error
	SaveOrganizationSettings(ctx context.Context, actor, orgID, originalName, name string, roles map[string]OrgRoleEdit) error
	UpdateProfile(ctx context.Context, userID, displayName string, photo *string) error
	ChangePassword(ctx context.Context, userID, oldHash, newHash, sessionHash string) error
	// UserByID resolves membership in the trusted active organization.
	UserByID(context.Context, string) (*models.OrgUser, error)
	// UserByUsername resolves credentials only and never confers a role.
	UserByUsername(context.Context, string) (*models.Account, error)
	Members(context.Context) ([]models.OrgUser, error)
	MemberPhotos(context.Context) (map[string]string, error)
	ChangeMember(ctx context.Context, actorID, userID, role string, remove bool) error
	CreateInvitation(ctx context.Context, actorID, id, tokenHash, role string, expiresAt int64) error
	Invitations(context.Context) ([]models.OrgInvitation, error)
	RevokeInvitation(ctx context.Context, actorID, id string) error
	AcceptInvitation(ctx context.Context, tokenHash string, now int64, newUser models.Account, existingUserID, sessionHash string) (*models.OrgUser, error)
	CreateSession(ctx context.Context, tokenHash, userID string, expiresAt int64, verifiedHash *string) error
	SessionUser(ctx context.Context, tokenHash string, now int64) (*models.OrgUser, error)
	RevokeSession(context.Context, string) error
	// ExtendSession moves a live session's expiry later; it never shortens one.
	ExtendSession(ctx context.Context, tokenHash string, now, expiresAt int64) error
	BindHostedOwner(ctx context.Context, subject, email string) (*models.OrgUser, error)
	Preferences(ctx context.Context, userID string, keys []string) (map[string]string, error)
	SetPreferences(ctx context.Context, userID string, values map[string]string) error
	ComparePreferences(ctx context.Context, userID string, expected, values, guards map[string]string) (bool, error)
}

// TabOrganization pins session rechecks to a browser workspace whose membership
// the request middleware has already resolved. Unscoped clients keep the session default.
type tabOrganizationKey struct{}

func WithTabOrganization(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, tabOrganizationKey{}, id)
}

func TabOrganization(ctx context.Context) string {
	id, _ := ctx.Value(tabOrganizationKey{}).(string)
	return id
}

// MaintenanceOrg is for installation jobs iterating persisted organizations.
// It never creates a user or overrides a session.
type maintenanceOrgKey struct{}

func WithMaintenanceOrg(ctx context.Context, org string) context.Context {
	if _, ok := models.PrincipalFromContext(ctx); ok {
		return ctx
	}
	return context.WithValue(ctx, maintenanceOrgKey{}, org)
}
func MaintenanceOrg(ctx context.Context) (string, bool) {
	org, ok := ctx.Value(maintenanceOrgKey{}).(string)
	return org, ok
}

type serverMaintenance struct{}

// WithServerMaintenance permits installation-wide inventory reads. A user or
// organization scope always takes precedence, regardless of nesting order.
func WithServerMaintenance(ctx context.Context) context.Context {
	if _, ok := models.PrincipalFromContext(ctx); ok || ctx.Value(maintenanceOrgKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, maintenanceOrgKey{}, serverMaintenance{})
}
func ServerMaintenance(ctx context.Context) bool {
	_, identified := models.PrincipalFromContext(ctx)
	_, server := ctx.Value(maintenanceOrgKey{}).(serverMaintenance)
	return server && !identified
}

type ModelWorkerLimitsReader interface {
	ModelWorkerLimits(context.Context, string) (maxWorkers, timeoutSeconds int, err error)
}
type ProjectWorkerLimitReader interface {
	ProjectWorkerLimit(context.Context, string) (int, error)
}

// SystemAgentCleaner is local maintenance only. Never expose it over RPC.
type SystemAgentCleaner interface {
	DeleteLegacySystemAgent(ctx context.Context, currentID, legacyID string) error
}

// WorktreeInventory is local-only. Each project contributes one path, including
// duplicates so cleanup can recognize repositories shared between projects.
type WorktreeInventory interface {
	WorktreeRepositories(context.Context) (map[string][]string, error)
}
