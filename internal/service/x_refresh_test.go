package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/internal/testutil/xfixture"
	"github.com/stretchr/testify/require"
)

func setupXRefresh(t *testing.T, ttl time.Duration) (context.Context, *XAccounts, *xfixture.API, persistence.XGrant, xToken) {
	t.Helper()
	env := teststores.New(t)
	_, base, _, _, project, _ := setupXServiceTestWithStores(t, env)
	return setupXGrant(t, env, base, project.ID, ttl)
}

func setupXGrant(t *testing.T, env *teststores.Env, base *XService, project string, ttl time.Duration) (context.Context, *XAccounts, *xfixture.API, persistence.XGrant, xToken) {
	t.Helper()
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	db := env.ChannelConnections.(persistence.XStore)
	manager := channel.NewManager(8, db)
	t.Cleanup(func() { manager.Shutdown(ctx) })
	router := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	router.ConfigureConnections(db, manager, db.Authorize)
	base.channelMessageRouter = router
	api := &xfixture.API{}
	x := OpenXAccounts(t.Context(), db, base, xfixture.Redirect, xfixture.LoadKey, api)
	x.SetAlertService(NewAlertService(env.Alerts, nil))
	c := channel.Connection{ID: "idle", Provider: "x", Scope: "app", OwnerID: models.DefaultOrgID, Account: "11", Config: `{"Scopes":["tweet.read"]}`}
	token := xToken{Access: "old", Refresh: "refresh-11", Until: time.Now().Add(ttl).Unix(), Scope: "tweet.read"}
	g := persistence.XGrant{C: c, App: x.seal(appLabel(c), xApp{}), Token: x.seal(grantLabel(c), token), AppCap: 500, Cap: 50, Estimate: 1}
	require.NoError(t, db.XCommit(ctx, project, g, false, false))
	g, err := db.XLoad(ctx, c.ID)
	require.NoError(t, err)
	return ctx, x, api, g, token
}

func TestXRefreshFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		body string
	}{
		{"outage", 503, `{"error":"invalid_grant"}`},
		{"throttled", 429, `{}`},
		{"client", 401, `{"error":"invalid_client"}`},
		{"revoked", 400, `{"error":"invalid_grant"}`},
		{"malformed", 200, `{`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, x, api, g, _ := setupXRefresh(t, -time.Minute)
			api.Hook = func(req *http.Request) (int, string) {
				require.Equal(t, "/2/oauth2/token", req.URL.Path)
				return tc.code, tc.body
			}
			_, err := x.open(ctx, g.C)
			require.Error(t, err)
			saved, e := x.db.XLoad(ctx, g.C.ID)
			require.NoError(t, e)
			require.Equal(t, g.Token, saved.Token)
			projects, e := x.db.AssignedProjects(ctx, g.C.ID, false)
			require.NoError(t, e)
			require.Len(t, projects, 1)
			alerts, e := x.alerts.alertRepo.ListByProject(ctx, projects[0], 10)
			require.NoError(t, e)
			if tc.name == "revoked" {
				require.Len(t, alerts, 1)
				require.Equal(t, xReconnect, alerts[0].Source)
				require.Equal(t, models.AlertScopeOrganization, alerts[0].Scope)
			} else {
				require.Empty(t, alerts)
			}
			api.Hook = nil
			restart := OpenXAccounts(t.Context(), x.db, x.base, xfixture.Redirect, xfixture.LoadKey, api)
			switch tc.name {
			case "revoked":
				require.ErrorIs(t, err, channel.ErrTerminal)
				require.Equal(t, "reauthorize", saved.Problem)
				_, _, err = restart.token(ctx, g.C)
				require.ErrorIs(t, err, channel.ErrTerminal)
				require.Zero(t, api.Refresh)
			case "throttled":
				var retry channel.RetryAfter
				require.ErrorAs(t, err, &retry)
				require.Positive(t, retry.Delay)
				_, _, err = restart.token(ctx, g.C)
				require.ErrorAs(t, err, &retry)
				require.Zero(t, api.Refresh)
			default:
				require.NotErrorIs(t, err, channel.ErrTerminal)
				if tc.code >= 500 {
					require.ErrorIs(t, err, channel.ErrRefreshPending)
				}
				require.Empty(t, saved.Problem)
				_, token, err := restart.token(ctx, g.C)
				require.NoError(t, err)
				require.Equal(t, "access-11", token.Access)
			}
		})
	}
}

func TestXRefreshUnauthorized(t *testing.T) {
	for _, method := range []string{"GET", "POST"} {
		t.Run(method, func(t *testing.T) {
			ctx, x, api, g, token := setupXRefresh(t, 2*time.Hour)
			attempts := 0
			api.Hook = func(req *http.Request) (int, string) {
				if req.URL.Path == "/2/oauth2/token" {
					return 200, `{"access_token":"replacement","expires_in":7200}`
				}
				attempts++
				if req.Header.Get("Authorization") == "Bearer old" {
					return 401, `{}`
				}
				return 200, `{}`
			}
			err := x.request(ctx, g, token, method, "/tweets", nil, nil, nil)
			if method == "POST" {
				require.ErrorIs(t, err, errXUnauthorized)
				require.Equal(t, 1, attempts)
			} else {
				require.NoError(t, err)
				require.Equal(t, 2, attempts)
			}
			fresh, next, err := x.token(ctx, g.C)
			require.NoError(t, err)
			require.Empty(t, fresh.Problem)
			require.Equal(t, "replacement", next.Access)
			require.Equal(t, token.Refresh, next.Refresh)
		})
	}
}

func TestXRefreshIdleSharedLease(t *testing.T) {
	ctx, x, api, g, _ := setupXRefresh(t, 30*time.Minute)
	other := OpenXAccounts(t.Context(), x.db, x.base, xfixture.Redirect, xfixture.LoadKey, api)
	worker := NewOAuthRefreshService(nil, nil)
	checked := make(chan error, 2)
	for _, accounts := range []*XAccounts{x, other} {
		worker.RegisterChannel(func(ctx context.Context, ttl time.Duration) error {
			err := accounts.RefreshGrants(ctx, ttl)
			checked <- err
			return err
		})
	}
	run, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	worker.Start(run)
	for range 2 {
		select {
		case err := <-checked:
			require.NoError(t, err)
		case <-run.Done():
			t.Fatal(run.Err())
		}
	}
	cancel()
	worker.Stop()
	require.Equal(t, 1, api.Refresh)
	saved, err := x.db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.Equal(t, g.Version+1, saved.Version)
	require.ErrorIs(t, x.db.XProblem(ctx, g, "reauthorize"), channel.ErrConflict)
}
func TestXRefreshIdleOrganizationScope(t *testing.T) {
	env := teststores.New(t)
	_, base, _, _, project, _ := setupXServiceTestWithStores(t, env)
	_, x, api, g, token := setupXGrant(t, env, base, project.ID, 30*time.Minute)
	require.NoError(t, env.Fixtures.SeedOrganizationOwner(t.Context(), "second", models.BootstrapUserID))
	second := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second", Role: "owner"})
	require.NoError(t, x.RefreshGrants(second, time.Hour))
	require.Zero(t, api.Refresh)

	p := &models.Project{Name: "Second"}
	require.NoError(t, env.Projects.Create(second, p))
	c := channel.Connection{ID: "second-idle", Provider: "x", Scope: "second-app", OwnerID: "second", Account: "22", Config: g.C.Config}
	token.Refresh = "refresh-22"
	grant := persistence.XGrant{C: c, App: x.seal(appLabel(c), xApp{}), Token: x.seal(grantLabel(c), token), AppCap: 500, Cap: 50, Estimate: 1}
	require.NoError(t, x.db.XCommit(second, p.ID, grant, false, false))
	seen := map[string]string{}
	api.Hook = func(req *http.Request) (int, string) {
		org, _ := persistence.MaintenanceOrg(req.Context())
		seen[req.FormValue("client_id")] = org
		return 0, ""
	}
	require.NoError(t, x.RefreshGrants(t.Context(), time.Hour))
	require.Equal(t, map[string]string{g.C.Scope: models.DefaultOrgID, c.Scope: "second"}, seen)
	require.Equal(t, 2, api.Refresh)
}
