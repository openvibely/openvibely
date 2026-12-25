package service

import (
	"context"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
)

// ProjectAccessService owns policy mutations and permission checks. A change
// wakes only the watchers it can affect so they reauthorize against stored membership.
type ProjectAccessService struct {
	store      persistence.ProjectAccessStore
	authorizer authz.Authorizer
	changes    accessHub
}

func NewProjectAccessService(store persistence.ProjectAccessStore) *ProjectAccessService {
	return &ProjectAccessService{store: store, authorizer: authz.Authorizer{Store: store}}
}
func (s *ProjectAccessService) Require(ctx context.Context, id string, p authz.Permission) error {
	return s.authorizer.Require(ctx, id, p)
}

// WebhookRunAs checks the saved user in the endpoint project's organization.
// Signed webhook requests have no browser session to supply that scope.
func (s *ProjectAccessService) WebhookRunAs(ctx context.Context, projectID, userID string) (context.Context, error) {
	if userID == "" {
		return nil, authz.ErrDenied
	}
	project, err := s.store.Get(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if project == nil || project.OrgID == "" {
		return nil, authz.ErrDenied
	}
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: userID, OrgID: project.OrgID})
	if err := s.Require(ctx, projectID, authz.Manage); err != nil {
		return nil, err
	}
	return ctx, nil
}

func (s *ProjectAccessService) Watch(userID string) *AccessWatch {
	return s.changes.watch(userID)
}
func (s *ProjectAccessService) Policy(ctx context.Context, id string) (*models.ProjectAccess, error) {
	if err := s.Require(ctx, id, authz.Manage); err != nil {
		return nil, err
	}
	return s.store.Get(ctx, id)
}
func (s *ProjectAccessService) Members(ctx context.Context, id string) ([]models.ProjectMember, error) {
	if err := s.Require(ctx, id, authz.Manage); err != nil {
		return nil, err
	}
	return s.store.Members(ctx, id)
}
func (s *ProjectAccessService) Update(ctx context.Context, p models.ProjectAccess) error {
	if err := s.Require(ctx, p.ProjectID, authz.Own); err != nil {
		return err
	}
	// There is deliberately no environment override. A private-project promise
	// requires kernel isolation as well as application authorization.
	if p.Visibility == "private" {
		return authz.ErrSandboxRequired
	}
	actor, _ := models.PrincipalFromContext(ctx)
	if err := s.store.Update(ctx, actor.UserID, p); err != nil {
		return err
	}
	s.changes.notify(AccessChange{ProjectID: p.ProjectID})
	return nil
}
func (s *ProjectAccessService) SetMember(ctx context.Context, projectID, userID, role string) error {
	if err := s.Require(ctx, projectID, authz.Own); err != nil {
		return err
	}
	actor, _ := models.PrincipalFromContext(ctx)
	if err := s.store.SetMember(ctx, actor.UserID, projectID, userID, role); err != nil {
		return err
	}
	s.changes.notify(AccessChange{UserID: userID, ProjectID: projectID})
	return nil
}
func (s *ProjectAccessService) SetMembers(ctx context.Context, projectID string, roles map[string]string) error {
	if err := s.Require(ctx, projectID, authz.Own); err != nil {
		return err
	}
	actor, _ := models.PrincipalFromContext(ctx)
	if err := s.store.SetMembers(ctx, actor.UserID, projectID, roles); err != nil {
		return err
	}
	for userID := range roles {
		s.changes.notify(AccessChange{UserID: userID, ProjectID: projectID})
	}
	return nil
}

func (s *ProjectAccessService) Audit(ctx context.Context, id string) ([]models.ProjectAuditEvent, error) {
	if err := s.Require(ctx, id, authz.Manage); err != nil {
		return nil, err
	}
	return s.store.Audit(ctx, id)
}

// RecordAction records an external action against the project from which it was
// requested. Callers record intent before side effects and outcomes afterward;
// an external provider operation cannot participate in the database transaction.
func (s *ProjectAccessService) RecordAction(ctx context.Context, projectID, action, target, details string) error {
	if err := s.Require(ctx, projectID, authz.Manage); err != nil {
		return err
	}
	actor, _ := models.PrincipalFromContext(ctx)
	return s.store.Record(ctx, projectID, actor.UserID, action, target, details)
}

// InvalidateProjectSelection updates live visibility when a project is created
// or deleted, including all-project subscriptions that did not know its ID yet.
func (s *ProjectAccessService) InvalidateProjectSelection(projectID string) {
	s.changes.notify(AccessChange{ProjectID: projectID})
}

func (s *ProjectAccessService) ChatResourceAllowed(ctx context.Context, kind, id string) error {
	return s.store.ChatResourceAllowed(ctx, kind, id)
}

func (s *ProjectAccessService) ChatResourceOwner(ctx context.Context, kind, id string) (string, error) {
	return s.store.ChatResourceOwner(ctx, kind, id)
}

// RecordInstanceAction records an instance-wide operation without attaching it
// to a selected project. The caller must authorize the instance administrator
// before calling this method; project roles cannot authorize instance actions.
func (s *ProjectAccessService) RecordInstanceAction(ctx context.Context, action, details string) error {
	actor, _ := models.PrincipalFromContext(ctx)
	return s.store.Record(ctx, "", actor.UserID, action, "instance", details)
}

// Recovery uses saved resource ownership, never the organization's display
// name, a request parameter or a role cached on the original session.
func (s *ProjectAccessService) ResourceActor(ctx context.Context, kind, id, project, user string) (context.Context, error) {
	return resourceActor(ctx, s.store, kind, id, project, user)
}

type runScopeStore interface {
	RunScope(context.Context, string, string) (string, string, error)
}

func resourceActor(ctx context.Context, store any, kind, id, project, user string) (context.Context, error) {
	if user == "" {
		return ctx, persistence.ErrProjectDenied
	}
	p, _ := models.PrincipalFromContext(ctx)
	org := p.OrgID
	if resolver, ok := store.(runScopeStore); ok {
		saved, owner, err := resolver.RunScope(ctx, kind, id)
		if err != nil {
			return ctx, err
		}
		if saved == "" || owner == "" || project != "" && saved != project || org != "" && org != owner {
			return ctx, persistence.ErrProjectDenied
		}
		org = owner
	}
	return models.WithPrincipal(ctx, models.Principal{UserID: user, OrgID: org}), nil
}
