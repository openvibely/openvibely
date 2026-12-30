package service

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
)

// RuntimeToolPermission is the minimum project role for a runtime tool on any
// surface. Unclassified tools are org-scoped or resolve their own targets.
func RuntimeToolPermission(name string) (authz.Permission, bool) {
	def := chatcontrol.Get(name)
	if def == nil {
		return "", false
	}
	switch def.Domain {
	case chatcontrol.DomainTasks, chatcontrol.DomainSchedules, chatcontrol.DomainAlerts:
		if def.Access == chatcontrol.AccessRead {
			return authz.View, true
		}
		return authz.Edit, true
	case chatcontrol.DomainProjects:
		switch name {
		case "project_info", "get_current_project", "list_projects":
			return authz.View, true
		case "update_project_settings":
			return authz.Manage, true
		}
		// Creation is org-scoped; switching authorizes the target via the guarded project store.
		return "", false
	case chatcontrol.DomainMessaging:
		return authz.Edit, true
	case chatcontrol.DomainChat:
		if name == "request_user_input" {
			return authz.Edit, true
		}
		return "", false
	case chatcontrol.DomainGitHub:
		if githubContributorTool(name) {
			return authz.Edit, true
		}
		if def.Access == chatcontrol.AccessRead {
			return authz.View, true
		}
		return authz.Manage, true
	case chatcontrol.DomainAnalytics, chatcontrol.DomainPulse, chatcontrol.DomainMemory, chatcontrol.DomainSettings, chatcontrol.DomainModels, chatcontrol.DomainAgents:
		return authz.View, true
	case chatcontrol.DomainAutomations:
		// Description preview invokes a model even though the registry labels its
		// draft output read-only. Treat it as builder access, not a passive read.
		if def.Access == chatcontrol.AccessRead && name != "preview_automation_description" {
			return authz.View, true
		}
		return authz.Manage, true
	default:
		return "", false
	}
}

func githubContributorTool(name string) bool {
	switch name {
	case "github_create_issue", "github_comment_on_issue", "github_add_issue_labels", "github_close_issue",
		"github_open_pull_request", "github_replace_pull_request_branch":
		return true
	}
	return false
}

// Channel ingress admits editors; tools needing a stronger role, or org-admin
// configuration domains, are rechecked against the current role on each call.
func requireRuntimeToolRole(ctx context.Context, access persistence.ProjectAccessStore, organizations persistence.OrganizationStore, projectID, name string, input json.RawMessage) error {
	permission, protected := RuntimeToolPermission(name)
	if !protected {
		return nil
	}
	if name == "merge_task" {
		var args struct {
			Action string `json:"action"`
		}
		if err := chatcontrol.DecodeRuntimeToolInput(input, &args); err != nil {
			return err
		}
		if strings.EqualFold(strings.TrimSpace(args.Action), "rebase") {
			permission = authz.Manage
		}
	}
	if def := chatcontrol.Get(name); def != nil {
		switch def.Domain {
		case chatcontrol.DomainSettings, chatcontrol.DomainModels, chatcontrol.DomainAgents:
			principal, ok := models.PrincipalFromContext(ctx)
			if !ok || principal.UserID == "" {
				return authz.ErrDenied
			}
			user, err := organizations.UserByID(ctx, principal.UserID)
			if err != nil {
				return err
			}
			if user == nil || user.Disabled || !user.IsOrgAdmin() {
				return authz.ErrDenied
			}
		}
	}
	return (&authz.Authorizer{Store: access}).Require(ctx, projectID, permission)
}
