package models

import "context"

const DefaultOrgID = "default"
const BootstrapUserID = "local-owner"

type ServerAccount struct {
	UserID, Username      string
	IsServerAdmin, Usable bool
}

type Principal struct {
	IsServerAdmin bool   `json:"-" remote:"-"`
	UserID        string `json:"user_id"`
	OrgID         string `json:"org_id"`
	Username      string `json:"username"`
	DisplayName   string `json:"display_name"`
	Role          string `json:"role"`
}

func (p Principal) IsOrgAdmin() bool { return p.Role == "owner" || p.Role == "admin" }

type principalContextKey struct{}

// A principal can authorize an automated run without being its human actor.
// Restoring a principal always clears attribution from an earlier request.
type principalContext struct {
	principal  Principal
	userAction bool
}

func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, principalContext{principal: p})
}

func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	v, ok := ctx.Value(principalContextKey{}).(principalContext)
	return v.principal, ok
}

// WithUserAction marks an authenticated request for live event attribution.
func WithUserAction(ctx context.Context) context.Context {
	v, ok := ctx.Value(principalContextKey{}).(principalContext)
	if !ok || v.userAction {
		return ctx
	}
	v.userAction = true
	return context.WithValue(ctx, principalContextKey{}, v)
}

func ActorUserID(ctx context.Context) string {
	v, _ := ctx.Value(principalContextKey{}).(principalContext)
	if !v.userAction {
		return ""
	}
	return v.principal.UserID
}

type OrganizationMembership struct {
	Organization
	Role string `json:"role"`
}

type Organization struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Account is an installation-wide identity. It carries no organization authority.
type Account struct {
	UserID        string `json:"user_id"`
	Username      string `json:"username"`
	DisplayName   string `json:"display_name"`
	PasswordHash  string `json:"-" remote:"-"`
	Disabled      bool   `json:"disabled"`
	IsServerAdmin bool   `json:"-" remote:"-"`
}

// OrgUser is the account projected onto one current membership.
// MentionPerson is the public portion of a project participant shown in the composer.
type MentionPerson struct {
	UserID      string `remote:"raw"`
	Username    string
	DisplayName string
}

type OrgUser struct {
	Principal
	PasswordHash string `json:"-" remote:"-"`
	Disabled     bool   `json:"disabled"`
	// SessionExpiresAt is set only by session lookups.
	SessionExpiresAt int64 `json:"-" remote:"-"`
}
type OrgInvitation struct {
	ID        string `json:"id"`
	Role      string `json:"role"`
	ExpiresAt int64  `json:"expires_at"`
	CreatedBy string `json:"created_by"`
	Used      bool   `json:"used"`
	Revoked   bool   `json:"revoked"`
}

// ServerAdminFromContext is for presentation only. Mutations recheck storage.
func ServerAdminFromContext(ctx context.Context) bool {
	p, _ := PrincipalFromContext(ctx)
	return p.IsServerAdmin
}
