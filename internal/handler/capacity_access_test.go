package handler

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/stretchr/testify/require"
)

func TestCapacityHTTPAccessAndRevocation(t *testing.T) {
	tc := NewStoreTestContext(t)
	h, ctx := tc.handler, t.Context()
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	h.SetOrganizationService(org)
	require.NoError(t, org.Bootstrap(ctx, "alice", "alice-password-long", true))
	token, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, token, "capacity-user", "long-password-value", "")
	require.NoError(t, err)
	project := createProject(t, h, "Capacity")
	policy, err := tc.stores.ProjectAccess.Get(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), project.ID)
	require.NoError(t, err)
	policy.Visibility = "private"
	require.NoError(t, tc.stores.ProjectAccess.Update(ctx, models.BootstrapUserID, *policy))
	e := echo.New()
	e.Use(h.projectAccessBoundary)
	calls := 0
	next := func(c echo.Context) error { calls++; return c.NoContent(204) }
	e.POST("/workers/projects/:projectId/limit", next)
	e.GET("/api/capacity/projects/:projectId", next)
	e.POST("/workers", next)
	e.POST("/settings/worktree", next)
	e.GET("/api/capacity/global", next)
	e.GET("/api/capacity/models/:modelId", next)
	request := func(method, path string, p models.Principal) int {
		req := httptest.NewRequest(method, path, nil).WithContext(models.WithPrincipal(ctx, p))
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec.Code
	}
	principal := user.Principal
	principal.Role = "owner"
	for _, role := range []string{"viewer", "editor", "maintainer"} {
		require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, user.UserID, role))
		require.Equal(t, 204, request("GET", "/api/capacity/projects/"+project.ID, principal))
		require.Equal(t, 404, request("POST", "/workers/projects/"+project.ID+"/limit", principal))
		require.Equal(t, 404, request("POST", "/workers", principal))
		require.Equal(t, 404, request("POST", "/settings/worktree", principal))
		require.Equal(t, 404, request("GET", "/api/capacity/global", principal))
		require.Equal(t, 404, request("GET", "/api/capacity/models/model", principal))
	}
	before := calls
	require.Equal(t, 404, request("POST", "/workers/projects/foreign/limit", principal))
	require.Equal(t, before, calls)
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, user.UserID, ""))
	require.Equal(t, 404, request("GET", "/api/capacity/projects/"+project.ID, principal))
	e.POST("/workers/projects/:projectId/limit", h.UpdateProjectWorkerLimit)
	require.Equal(t, 404, request("POST", "/workers/projects/"+project.ID+"/limit", principal), "denied before form parsing or mutation")
	h.authMode = auth.AuthModeDisabled
	require.Equal(t, 204, request("GET", "/api/capacity/global", models.Principal{UserID: models.BootstrapUserID}))
	require.NoError(t, tc.stores.Organizations.ChangeMember(ctx, models.BootstrapUserID, user.UserID, "admin", false))
	require.Equal(t, 404, request("GET", "/api/capacity/global", principal))
	require.NoError(t, org.Store.SetServerAdmin(ctx, models.BootstrapUserID, user.UserID, true))
	require.NoError(t, tc.stores.Organizations.ChangeMember(ctx, models.BootstrapUserID, user.UserID, "member", false))
	require.Equal(t, 204, request("GET", "/api/capacity/global", principal))
	require.Equal(t, 404, request("POST", "/workers/projects/"+project.ID+"/limit", principal))
	require.NoError(t, org.Store.SetServerAdmin(ctx, models.BootstrapUserID, user.UserID, false))
	require.Equal(t, 404, request("GET", "/api/capacity/global", principal))
}

func TestRemoteCapacityReadRevocation(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx, h := t.Context(), tc.handler
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	h.SetOrganizationService(org)
	require.NoError(t, org.Bootstrap(ctx, "alice", "alice-long-password", true))
	const owner = models.BootstrapUserID
	token, err := org.Invite(ctx, owner, "admin")
	require.NoError(t, err)
	bob, err := org.Accept(ctx, token, "bob", "bob-long-password", "")
	require.NoError(t, err)
	require.NoError(t, org.Store.SetServerAdmin(ctx, owner, bob.UserID, true))
	createProject(t, h, "Visible project")
	model := createAgent(t, tc.stores.LLMConfigs, func(cfg *models.LLMConfig) { cfg.MaxWorkers = 2 })
	access := &authz.Authorizer{Store: tc.stores.ProjectAccess}
	h.SetRemote(nil, &remote.Executor{Stores: tc.stores.Stores, Projects: authz.NewProjectStore(tc.stores.Projects, access), Authorizer: access})
	e := echo.New()
	e.GET("/events/ws", func(c echo.Context) error {
		r := c.Request()
		c.SetRequest(r.WithContext(models.WithPrincipal(r.Context(), models.Principal{UserID: bob.UserID, OrgID: models.DefaultOrgID, Role: "admin", IsServerAdmin: true})))
		return h.LiveWebSocket(c)
	})
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	client := dialLive(t, srv.URL)
	read := func(store, method string) remote.Result {
		t.Helper()
		client.send(t, liveCommand{Op: "read", ID: method, Read: &remote.Read{Store: store, Method: method}})
		data, err := json.Marshal(client.next(t, method, "result").Data)
		require.NoError(t, err)
		var result remote.Result
		require.NoError(t, json.Unmarshal(data, &result))
		return result
	}
	for _, admin := range []bool{true, false, true} {
		require.NoError(t, org.Store.SetServerAdmin(ctx, owner, bob.UserID, admin))
		for _, op := range [][2]string{{"Workers", "GetMaxWorkers"}, {"Workers", "CountQueuedWork"}, {"LLMConfigs", "ListWorkerCapacities"}} {
			result := read(op[0], op[1])
			if admin {
				require.Empty(t, result.Error, op[1])
				require.NotEmpty(t, result.Values, op[1])
			} else {
				require.Equal(t, "denied", result.Code, op[1])
				require.Empty(t, result.Values, op[1])
			}
		}
		result := read("Projects", "ListWorkerCapacityProjects")
		require.Empty(t, result.Error)
		var projects []models.ProjectWorkerCapacity
		require.NoError(t, remote.Decode(result.Values, &projects))
		require.NotEmpty(t, projects)
		result = read("LLMConfigs", "GetDefault")
		require.Empty(t, result.Error)
		var cfg *models.LLMConfig
		require.NoError(t, remote.Decode(result.Values, &cfg))
		require.NotNil(t, cfg)
		require.Equal(t, model.ID, cfg.ID)
		if admin {
			require.Equal(t, 2, cfg.MaxWorkers)
		} else {
			require.Zero(t, cfg.MaxWorkers)
		}
	}
}
