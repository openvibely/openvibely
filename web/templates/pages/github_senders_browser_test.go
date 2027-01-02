package pages

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/persistence/sqlite"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/stretchr/testify/require"
)

func TestBrowserFunctional_GitHubSenderPermissions(t *testing.T) {
	t.Run("organization admin", func(t *testing.T) { testGitHubSenderPermissions(t, false, false) })
	t.Run("personal token of project owner", func(t *testing.T) { testGitHubSenderPermissions(t, true, false) })
	t.Run("refresh legacy senders", func(t *testing.T) { testGitHubSenderPermissions(t, false, true) })
}

func testGitHubSenderPermissions(t *testing.T, member, legacy bool) {
	db := testutil.NewTestDB(t)
	store := sqlite.NewChannelStore(db)
	actor := models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Username: "james", DisplayName: "James", IsServerAdmin: true}
	if member {
		org := sqlite.NewOrganizationRepo(db)
		now := time.Now().Unix()
		require.NoError(t, org.CreateInvitation(t.Context(), models.BootstrapUserID, "invite", "invite-hash", "member", now+600))
		user, err := org.AcceptInvitation(t.Context(), "invite-hash", now, models.Account{UserID: "james", Username: "james", PasswordHash: "fixture"}, "", "")
		require.NoError(t, err)
		admin := models.WithPrincipal(t.Context(), actor)
		access := sqlite.NewProjectAccessRepo(db)
		project, err := access.Get(admin, "default")
		require.NoError(t, err)
		require.NotNil(t, project)
		actor = user.Principal
		project.OwnerUserID = actor.UserID
		require.NoError(t, access.Update(admin, models.BootstrapUserID, *project))
	}
	owner := models.WithPrincipal(t.Context(), actor)
	var lookups atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		if r.URL.Path != "/users/jim" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"login":"Jim","id":234}`)
	}))
	defer api.Close()
	settings := sqlite.NewSettingsRepo(db)
	router := service.NewChannelMessageRouter(sqlite.NewChannelTargetRepo(db), settings)
	router.ConfigureConnections(store, nil, store.Authorize)
	router.SetProjectAuthorization(service.NewProjectAccessService(sqlite.NewProjectAccessRepo(db)), false)
	github := service.NewGitHubService(settings, "", "", "", "")
	github.SetChannelMessageRouter(router)
	router.OpenNative(nil, github, "")
	account := channel.Connection{ID: "named", OwnerKind: "user", OwnerID: actor.UserID, Provider: "github", DisplayName: "Engineering", Account: "pat:1", Scope: "github.com", Config: fmt.Sprintf(`{"API":%q,"Named":1}`, api.URL), Enabled: true}
	require.NoError(t, store.SaveGitHubCredential(owner, persistence.GitHubCredential{Connection: account, Default: true, Secret: "synthetic"}))
	require.NoError(t, store.Assign(owner, "default", account.ID, true, true, 0))
	auth := sqlite.NewGitHubAuthRepo(db)
	initial, staged := "SendersOff", "SendersAccess list (1)"
	if member {
		// The project owner inherits another user's verified mapping from the admin.
		admin := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
		_, err := db.Exec(`UPDATE users SET display_name='Alex', username='alex' WHERE id=?`, models.BootstrapUserID)
		require.NoError(t, err)
		reviewer := &models.GitHubAuthorizedActor{GitHubLogin: "lee"}
		require.NoError(t, auth.UpsertAuthorizedActor(admin, reviewer))
		require.NoError(t, auth.BindReviewerIdentity(admin, models.GitHubReviewerIdentity{ProjectID: "default", ActorID: reviewer.ID, Host: "github.com", ExternalUserID: 123, ApplicationUserID: models.BootstrapUserID}))
		initial, staged = "SendersAccess list (1)", "SendersAccess list (2)"
	}
	if legacy {
		for _, login := range []string{"jim", "missing"} {
			require.NoError(t, auth.UpsertAuthorizedActor(owner, &models.GitHubAuthorizedActor{GitHubLogin: login}))
		}
	}
	projects := []models.Project{{ID: "default", Name: "Studio"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/channels/permissions" {
			w.WriteHeader(204)
			return
		}
		ctx := models.WithPrincipal(r.Context(), actor)
		if r.Method == "POST" || r.URL.Query().Has("provider") {
			var payload struct {
				VerifyUser *channel.BotUserLookup `json:"verify_user"`
				Changes    []channel.Changes
				Preview    bool
			}
			if r.Method == "POST" {
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
					return
				}
			} else {
				payload.Changes = []channel.Changes{{Provider: "github"}}
			}
			var result any
			var err error
			if payload.VerifyUser != nil {
				result, err = router.VerifyGitHubSender(ctx, "default", *payload.VerifyUser)
			} else {
				result, err = router.Permissions(ctx, "default", payload.Changes, r.Method == "POST" && !payload.Preview)
			}
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				w.WriteHeader(400)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": err.Error()})
				return
			}
			_ = json.NewEncoder(w).Encode(result)
			return
		}
		ctx = models.WithChannelSenderOptions(ctx, models.ChannelSenderOptions{Users: []models.OrgUser{{Principal: actor}}, Authenticated: true})
		ctx = templ.WithChildren(ctx, ChannelPermissionsContent(projects, "default"))
		if err := layout.Base("Channels", projects, "default").Render(ctx, w); err != nil && r.Context().Err() == nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chatNavigationChromePath(t), server.URL+"/channels/permissions?project_id=default", "github-senders", func(b *composerFocusCDP) {
		b.waitFor("permissions", `String(!!document.querySelector('.cp-field'))`, "true")
		b.evaluate(`
  window.senderButton = (group, text) => Array.from(document.querySelectorAll(group+' button')).find(b => b.textContent === text).click();
  senderButton('.cp-tabs', 'Inbound');
  window.senderField = () => Array.from(document.querySelectorAll('.cp-field')).find(b => JSON.parse(b.dataset.fieldId)[2] === 'inbound.sender');
  window.senderMenu = () => senderField().click();
  window.senderClick = text => senderButton('.cp-popup', text);
  window.senderAdd = id => { document.querySelector('.cp-popup input[aria-label="External ID"]').value=id; senderClick('Add') };
  'ok'`)
		if legacy {
			checkID := func(login string, want int64) {
				t.Helper()
				id, _, allowed, err := auth.ResolveInboxAssignee(owner, "default", login)
				require.NoError(t, err)
				require.True(t, allowed)
				require.Equal(t, want, id)
			}
			checkID("jim", 0)
			b.evaluate(`senderMenu(); document.querySelector('[aria-label="Remove @jim"]').click(); senderAdd('Jim'); 'ok'`)
			b.waitFor("refresh finished", `String(!document.querySelector('.cp-popup input').disabled)`, "true")
			require.Equal(t, "true", b.evaluate(`String(!!document.querySelector('[aria-label="Remove @jim"]'))`))
			b.evaluate(`document.querySelector('[aria-label="Remove @missing"]').click(); senderAdd('@missing'); 'ok'`)
			b.waitFor("failed refresh", `String(!!document.querySelector('.cp-popup [role=alert]'))`, "true")
			require.Equal(t, "true", b.evaluate(`String(!!document.querySelector('[aria-label="Remove @missing"]'))`))
			b.evaluate(`senderClick('Done'); 'ok'`)
			b.waitFor("refresh staged", `String(!document.querySelector('[data-permissions] [data-save]').hidden)`, "true")
			checkID("jim", 0)
			b.evaluate(`document.querySelector('[data-permissions] [data-save]').click(); 'ok'`)
			b.waitFor("refresh saved", `String(document.querySelector('[data-permissions] [data-save]').hidden)`, "true")
			checkID("jim", 234)
			checkID("missing", 0)
			require.EqualValues(t, 2, lookups.Load(), "one lookup per refresh, including the missing login")
			return
		}
		require.Equal(t, initial, b.evaluate(`senderField().textContent`))
		setPermissionsViewport(b, 375)
		b.evaluate(`senderMenu();senderAdd('missing');'ok'`)
		checkInherited := func() {
			t.Helper()
			require.Equal(t, "Alex (alex)", b.evaluate(`document.querySelector('.cp-popup output[aria-label="Run as for @lee"]')?.textContent || 'missing'`))
			require.Equal(t, "false", b.evaluate(`String(!!document.querySelector('.cp-popup select[aria-label="Run as for @lee"]'))`))
		}
		b.waitFor("lookup error", `String(!!document.querySelector('.cp-popup [role=alert]'))`, "true")
		if member {
			checkInherited()
		}
		b.evaluate(`senderAdd('@Jim');'ok'`)
		b.waitFor("verified lookup", `String(!!document.querySelector('[aria-label="Run as for @jim"]'))`, "true")
		require.Equal(t, "true", b.evaluate(`(()=>{ const rect = document.querySelector('.cp-popup').getBoundingClientRect();return String(rect.width>0 && rect.left>=0 && rect.right<=innerWidth) })()`))
		b.evaluate(`senderClick('Done');'ok'`)
		b.waitFor("pending", `String(!document.querySelector('[data-permissions] [data-save]').hidden)`, "true")
		b.evaluate(`document.querySelector('[data-permissions] [data-cancel]').click(); senderMenu();senderAdd('Jim');'ok'`)
		b.waitFor("new lookup", `String(!!document.querySelector('[aria-label="Run as for @jim"]'))`, "true")
		if member {
			require.Equal(t, ",james", b.evaluate(`Array.from(document.querySelector('select[aria-label="Run as for @jim"]').options,o=>o.value).join(',')`))
		}
		b.evaluate(`(()=>{const picker=document.querySelector('[aria-label="Run as for @jim"]');picker.selectedIndex=1;picker.dispatchEvent(new Event('change'));senderClick('Access list');return 'ok'})()`)
		b.waitFor("staged", `senderField().textContent`, staged)
		allowed, err := auth.IsProjectActorAuthorized(owner, "default", "jim")
		require.NoError(t, err)
		require.False(t, allowed)
		b.evaluate(`document.querySelector('[data-permissions] [data-save]').click();'ok'`)
		b.waitFor("saved", `String(document.querySelector('[data-permissions] [data-save]').hidden)`, "true")
		user, err := auth.ResolveReviewerIdentity(owner, "default", "github.com", 234, "jim")
		require.NoError(t, err)
		require.Equal(t, actor.UserID, user)
		require.EqualValues(t, 3, lookups.Load(), "one lookup per Add, including after Cancel")
		if member {
			b.evaluate(`senderMenu();'ok'`)
			checkInherited()
			b.evaluate(`senderClick('Done');'ok'`)
		}
		b.evaluate(`senderButton('[data-permissions] .join', 'Defaults');'ok'`)
		require.Equal(t, initial, b.evaluate(`senderField().textContent`))
		require.Equal(t, member, b.evaluate(`String(senderField().disabled)`) == "true")
	})
}
