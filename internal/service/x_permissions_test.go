package service

import (
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestSendMessageListXDMRecipients(t *testing.T) {
	env := teststores.New(t)
	_, base, _, _, p, _ := setupXServiceTestWithStores(t, env)
	ctx, x, _, g, _ := setupXGrant(t, env, base, p.ID, time.Hour)
	x.router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	db := env.ChannelConnections
	o, err := db.Resolve(ctx, p.ID, "x", g.C.ID)
	require.NoError(t, err)
	for _, id := range []string{"77", "78"} {
		require.NoError(t, db.RecordMember(ctx, o, "outbound.user", channel.Member{ID: id}, false))
	}
	nativePolicy(t, ctx, db, p.ID, "x", nativeMode("actions.send", "allow"), nativeMode("actions.dm", "ask"),
		nativeList("", "outbound.user", "77"), nativeList("", "outbound.user", "78"))

	// The grant can send DMs without public posting access. Only 77 opted in.
	for _, tc := range []struct {
		name, config string
		visible      bool
	}{
		{"DM only", `{"AutomationConsent":true,"Scopes":["dm.read","dm.write"],"DMOptIn":["77"]}`, true},
		{"opt-in withdrawn", `{"AutomationConsent":true,"Scopes":["dm.read","dm.write"]}`, false},
		{"missing read", `{"AutomationConsent":true,"Scopes":["dm.write"],"DMOptIn":["77"]}`, false},
		{"missing write", `{"AutomationConsent":true,"Scopes":["dm.read"],"DMOptIn":["77"]}`, false},
		{"no consent", `{"AutomationConsent":false,"Scopes":["dm.read","dm.write"],"DMOptIn":["77"]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grant, err := x.db.XLoad(ctx, g.C.ID)
			require.NoError(t, err)
			grant.C.Config = tc.config
			grant.C.DisplayName = "@mycompany"
			require.NoError(t, x.db.XCommit(ctx, p.ID, grant, false, false))
			out, err := ExecuteSendMessageTool(ctx, x.router, p.ID, []byte(`{"action":"list","limit":1}`))
			require.NoError(t, err)
			page := decodeChannelTargetListPage(t, out)
			require.True(t, page.OK)
			require.False(t, page.HasMore)
			if tc.visible {
				require.Equal(t, []ChannelTarget{{ProjectID: p.ID, ConnectionID: g.C.ID, ConnectionName: "@mycompany", Platform: "x", TargetKind: "user", TargetID: "77"}}, page.Targets)
			} else {
				require.Empty(t, page.Targets)
			}
		})
	}
}

func TestListChannelsXAllowAllRequiresConsentScopesAndDMOptIn(t *testing.T) {
	env := teststores.New(t)
	_, base, _, _, p, _ := setupXServiceTestWithStores(t, env)
	ctx, x, _, g, _ := setupXGrant(t, env, base, p.ID, time.Hour)
	nativePolicy(t, ctx, env.ChannelConnections, p.ID, "x", nativeMode("actions.send", "allow"), nativeMode("actions.dm", "ask"),
		nativeMode("outbound.account", "all"), nativeMode("outbound.user", "all"))
	for _, tc := range []struct {
		config string
		kinds  []string
	}{
		{`{"AutomationConsent":true,"Scopes":["tweet.write"]}`, []string{"account"}},
		{`{"AutomationConsent":true,"Scopes":["dm.read","dm.write"],"DMOptIn":["77"]}`, []string{"user"}},
		{`{"AutomationConsent":true,"Scopes":["dm.read","dm.write"]}`, nil},
		{`{"AutomationConsent":true,"Scopes":["dm.read"],"DMOptIn":["77"]}`, nil},
		{`{"AutomationConsent":false,"Scopes":["tweet.write"]}`, nil},
	} {
		grant, err := x.db.XLoad(ctx, g.C.ID)
		require.NoError(t, err)
		grant.C.Config = tc.config
		require.NoError(t, x.db.XCommit(ctx, p.ID, grant, false, false))
		summary, err := env.ChannelTargets.SummarizeByProject(ctx, p.ID)
		require.NoError(t, err)
		require.Zero(t, summary.Total)
		require.Equal(t, tc.kinds, summary.ByPlatform["x"].AllowAllKinds, tc.config)
		page, err := x.router.ListTargets(ctx, p.ID, 10, 0)
		require.NoError(t, err)
		if len(tc.kinds) == 0 {
			require.Empty(t, page.Accounts)
		} else {
			require.Len(t, page.Accounts, 1)
			require.Equal(t, g.C.ID, page.Accounts[0].ConnectionID)
			require.Equal(t, tc.kinds, page.Accounts[0].AllowAllKinds)
		}
	}
}

func TestXPermissionNumericAddReusesIdentity(t *testing.T) {
	testXPermissionAddReusesIdentity(t, "77")
}

func TestXPermissionHandleAddReusesIdentity(t *testing.T) {
	testXPermissionAddReusesIdentity(t, "@jimbob")
}

func testXPermissionAddReusesIdentity(t *testing.T, input string) {
	env := teststores.New(t)
	_, base, _, auth, p, _ := setupXServiceTestWithStores(t, env)
	ctx, x, api, g, _ := setupXGrant(t, env, base, p.ID, time.Hour)
	x.router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	changes := []channel.Changes{{Provider: "x"}}
	initial, err := x.router.Permissions(ctx, p.ID, changes, false)
	require.NoError(t, err)
	changes[0].Version = initial[0].Version
	lookup := XManage{Operation: "lookup_member", Connection: g.C.ID, Revision: g.C.Revision, Field: "inbound.sender", Handle: input}
	var calls atomic.Int32
	api.Hook = func(req *http.Request) (int, string) {
		if req.URL.Path == "/2/users/77" || req.URL.Path == "/2/users/by/username/jimbob" {
			calls.Add(1)
		}
		return 0, ""
	}
	// Leave enough budget for exactly one metered lookup.
	require.NoError(t, x.db.XReserve(ctx, g, g.Cap-g.Estimate))
	member, err := x.Manage(ctx, p.ID, lookup)
	require.NoError(t, err)
	require.Equal(t, channel.Member{ID: "77"}, member)
	require.EqualValues(t, 1, calls.Load())

	// Cancel the draft, then add the same ID again.
	current, err := x.router.Permissions(ctx, p.ID, changes, false)
	require.NoError(t, err)
	require.Equal(t, initial[0].Version, current[0].Version)
	require.Empty(t, current[0].Accounts[0].Values[lookup.Field].Members)
	lookup.Handle = "77"
	again, err := x.Manage(ctx, p.ID, lookup)
	require.NoError(t, err)
	require.Equal(t, member, again)
	require.EqualValues(t, 1, calls.Load())

	changes[0].Edits = []channel.Edit{{IDs: []string{g.C.ID}, Field: lookup.Field, Op: "add", Members: []channel.Member{{ID: "77", RunAs: models.BootstrapUserID}}}}
	_, err = x.router.Permissions(ctx, p.ID, changes, false)
	require.NoError(t, err)
	_, err = auth.ResolveApplicationUser(ctx, p.ID, "77")
	require.ErrorIs(t, err, persistence.ErrProjectDenied, "Add and Done must not grant access")
	_, err = x.router.Permissions(ctx, p.ID, changes, true)
	require.NoError(t, err)
	require.EqualValues(t, 1, calls.Load(), "Save must reuse the ID verified on Add")
	user, err := auth.ResolveApplicationUser(ctx, p.ID, "77")
	require.NoError(t, err)
	require.Equal(t, models.BootstrapUserID, user)
}

func TestXPermissionNumericAddRejectsStaleLookup(t *testing.T) {
	testXPermissionAddRejectsStaleLookup(t, "77", "/2/users/77")
}

func TestXPermissionHandleAddRejectsStaleLookup(t *testing.T) {
	testXPermissionAddRejectsStaleLookup(t, "@jimbob", "/2/users/by/username/jimbob")
}

func testXPermissionAddRejectsStaleLookup(t *testing.T, input, path string) {
	env := teststores.New(t)
	_, base, _, _, p, _ := setupXServiceTestWithStores(t, env)
	ctx, x, api, g, _ := setupXGrant(t, env, base, p.ID, time.Hour)
	lookup := XManage{Operation: "lookup_member", Connection: g.C.ID, Revision: g.C.Revision, Field: "outbound.user", Handle: input}
	api.Hook = func(req *http.Request) (int, string) {
		if req.URL.Path == path {
			a, err := x.db.Assignment(ctx, p.ID, g.C.ID)
			require.NoError(t, err)
			require.NoError(t, x.db.Assign(ctx, p.ID, g.C.ID, false, false, a.Revision))
			require.NoError(t, x.db.Assign(ctx, p.ID, g.C.ID, true, false, a.Revision+1))
		}
		return 0, ""
	}
	_, err := x.Manage(ctx, p.ID, lookup)
	require.ErrorIs(t, err, channel.ErrConflict)
	known, err := x.db.KnownChannelIdentities(ctx, p.ID, "x", []string{"77"})
	require.NoError(t, err)
	require.Empty(t, known)
}

func TestXPermissionSenderLifecycle(t *testing.T) {
	env := teststores.New(t)
	_, base, _, auth, p, _ := setupXServiceTestWithStores(t, env)
	ctx, x, api, g, token := setupXGrant(t, env, base, p.ID, time.Hour)
	r := x.router
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	second := g
	second.C.ID, second.C.Account, second.C.Revision = "second", "22", 0
	second.Token = x.seal(grantLabel(second.C), token)
	require.NoError(t, x.db.XCommit(ctx, p.ID, second, false, false))
	const field = "inbound.sender"
	read := func() channel.Snapshot {
		t.Helper()
		rows, err := r.Permissions(ctx, p.ID, []channel.Changes{{Provider: "x"}}, false)
		require.NoError(t, err)
		return rows[0]
	}
	apply := func(s channel.Snapshot, save bool, es ...channel.Edit) error {
		t.Helper()
		_, err := r.Permissions(ctx, p.ID, []channel.Changes{{Provider: "x", Version: s.Version, Edits: es}}, save)
		return err
	}
	check := func(user string, firstOn, secondOn bool) {
		t.Helper()
		v, err := auth.ResolveApplicationUser(ctx, p.ID, "77")
		if user == "" {
			require.ErrorIs(t, err, persistence.ErrProjectDenied)
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, user, v)
		for id, expected := range map[string]bool{g.C.ID: firstOn, second.C.ID: secondOn} {
			active, err := x.db.XListening(ctx, id)
			require.NoError(t, err)
			require.Equal(t, expected, active, id)
		}
	}
	lookup := XManage{Operation: "lookup_member", Connection: g.C.ID, Revision: g.C.Revision, Field: field, Handle: "@jimbob"}
	out, err := x.Manage(ctx, p.ID, lookup)
	require.NoError(t, err)
	require.Equal(t, channel.Member{ID: "77"}, out)
	initial := read()
	require.True(t, initial.RequireRunAs)
	ids := []string{""}
	add := channel.Edit{IDs: ids, Field: field, Op: "add", Members: []channel.Member{{ID: "77", RunAs: models.BootstrapUserID}}}
	receive := channel.Edit{IDs: ids, Field: "inbound.account", Op: "mode", Mode: "all"}
	allow := channel.Edit{IDs: ids, Field: field, Op: "mode", Mode: "all"}
	require.ErrorIs(t, apply(initial, true, channel.Edit{IDs: ids, Field: field, Op: "add", Members: []channel.Member{{ID: "77"}}}), channel.ErrInvalidPolicy)
	require.ErrorIs(t, apply(initial, true, channel.Edit{IDs: []string{g.C.ID}, Field: "inbound.account", Op: "add", Members: []channel.Member{{ID: "22"}}}), channel.ErrInvalidPolicy)
	require.NoError(t, apply(initial, false, receive, allow, add))
	check("", false, false)
	require.Equal(t, initial.Version, read().Version)
	api.Hook = func(req *http.Request) (int, string) { return 200, `{"data":{"id":"99","username":"unexpected"}}` }
	// A direct edit with an unknown ID still needs a matching provider response.
	unknown := add
	unknown.Members = []channel.Member{{ID: "88", RunAs: models.BootstrapUserID}}
	require.Error(t, apply(initial, true, receive, allow, unknown))
	check("", false, false)
	require.Equal(t, initial.Version, read().Version)
	require.NoError(t, apply(initial, true, receive, allow, add))
	api.Hook = nil
	check(models.BootstrapUserID, true, true)
	require.ErrorIs(t, apply(initial, true, allow), channel.ErrConflict)
	out, err = x.Manage(ctx, p.ID, lookup)
	require.NoError(t, err)
	require.Equal(t, add.Members[0], out)
	// Reusing an ID must never turn its last known handle into an alias.
	var requests atomic.Int32
	api.Hook = func(req *http.Request) (int, string) {
		requests.Add(1)
		return 200, `{"data":{"id":"99","username":"jimbob"}}`
	}
	byID := lookup
	byID.Handle = "77"
	out, err = x.Manage(ctx, p.ID, byID)
	require.NoError(t, err)
	require.Equal(t, add.Members[0], out)
	require.Zero(t, requests.Load())
	out, err = x.Manage(ctx, p.ID, lookup)
	require.NoError(t, err)
	require.Equal(t, channel.Member{ID: "99"}, out)
	require.EqualValues(t, 1, requests.Load())
	api.Hook = nil
	check(models.BootstrapUserID, true, true)
	now := time.Now().Unix()
	require.NoError(t, env.Organizations.CreateInvitation(ctx, models.BootstrapUserID, "invite", "invite-token", "admin", now+600))
	_, err = env.Organizations.AcceptInvitation(ctx, "invite-token", now, models.Account{UserID: "sarah", Username: "sarah", PasswordHash: "fixture"}, "", "")
	require.NoError(t, err)
	rebind := channel.Edit{IDs: []string{g.C.ID}, Field: field, Op: "replace", Members: []channel.Member{{ID: "77", RunAs: "sarah"}}}
	require.ErrorIs(t, apply(read(), true, rebind), channel.ErrInvalidPolicy)
	check(models.BootstrapUserID, true, true)
	rebind.IDs = append(rebind.IDs, second.C.ID)
	rebind.Confirm = true
	require.NoError(t, apply(read(), true, rebind))
	check("sarah", true, true)
	remove := channel.Edit{IDs: []string{g.C.ID}, Field: field, Op: "remove", Members: []channel.Member{{ID: "77"}}}
	require.NoError(t, apply(read(), true, remove))
	check("sarah", false, true)
	remove.IDs = []string{second.C.ID}
	require.NoError(t, apply(read(), true, remove))
	check("", false, false)
}

func TestXPermissionSenderLoginDisabled(t *testing.T) {
	env := teststores.New(t)
	_, base, _, auth, p, _ := setupXServiceTestWithStores(t, env)
	ctx, x, _, g, _ := setupXGrant(t, env, base, p.ID, time.Hour)
	x.router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), true)
	x.router.OpenNative(nil, nil, "")
	changes := []channel.Changes{{Provider: "x"}}
	rows, err := x.router.Permissions(ctx, p.ID, changes, false)
	require.NoError(t, err)
	require.False(t, rows[0].RequireRunAs)
	changes[0].Version = rows[0].Version
	changes[0].Edits = []channel.Edit{{IDs: []string{g.C.ID}, Field: "inbound.sender", Op: "add", Members: []channel.Member{{ID: "77"}}}}
	_, err = x.router.Permissions(ctx, p.ID, changes, true)
	require.NoError(t, err)
	user, err := auth.ResolveApplicationUser(ctx, p.ID, "77")
	require.NoError(t, err)
	require.Equal(t, models.BootstrapUserID, user)
}

func TestXPermissionsExistingAllowAllSender(t *testing.T) {
	env := teststores.New(t)
	_, base, _, auth, p, _ := setupXServiceTestWithStores(t, env)
	ctx, x, _, g, _ := setupXGrant(t, env, base, p.ID, time.Hour)
	x.router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: p.ID, XUserID: "77", Username: "jimbob", ApplicationUserID: models.BootstrapUserID}))
	_, err := x.Manage(ctx, p.ID, XManage{Operation: "verify", Connection: g.C.ID, Revision: g.C.Revision, Field: "inbound.sender", Handle: "@jimbob"})
	require.NoError(t, err)
	changes := []channel.Changes{{Provider: "x"}}
	rows, err := x.router.Permissions(ctx, p.ID, changes, false)
	require.NoError(t, err)
	changes[0].Version = rows[0].Version
	for _, key := range []string{"inbound.account", "inbound.sender"} {
		changes[0].Edits = append(changes[0].Edits, channel.Edit{IDs: []string{g.C.ID}, Field: key, Op: "mode", Mode: "all"})
	}
	rows, err = x.router.Permissions(ctx, p.ID, changes, true)
	require.NoError(t, err)
	require.Equal(t, []channel.Member{{ID: "77", RunAs: models.BootstrapUserID}}, rows[0].Accounts[0].Values["inbound.sender"].Members)
	require.Empty(t, rows[0].Defaults["inbound.sender"].Members)
	changes[0].Version = rows[0].Version
	changes[0].Edits = []channel.Edit{{IDs: []string{g.C.ID}, Field: "inbound.sender", Op: "remove", Members: []channel.Member{{ID: "77"}}}}
	rows, err = x.router.Permissions(ctx, p.ID, changes, false)
	require.NoError(t, err)
	require.Equal(t, 1, rows[0].ChangedAccounts)
	listening, err := x.db.XListening(ctx, g.C.ID)
	require.NoError(t, err)
	require.True(t, listening)
	_, err = x.router.Permissions(ctx, p.ID, changes, true)
	require.NoError(t, err)
	listening, err = x.db.XListening(ctx, g.C.ID)
	require.NoError(t, err)
	require.False(t, listening)
}

func TestXPermissionsDefaultsWithAllListsOverridden(t *testing.T) {
	env := teststores.New(t)
	_, base, _, auth, p, _ := setupXServiceTestWithStores(t, env)
	ctx, x, api, first, token := setupXGrant(t, env, base, p.ID, time.Hour)
	x.router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	second := first
	second.C.ID, second.C.Account, second.C.Revision = "second", "22", 0
	second.Token = x.seal(grantLabel(second.C), token)
	require.NoError(t, x.db.XCommit(ctx, p.ID, second, false, false))

	version := ""
	apply := func(save bool, edits ...channel.Edit) (channel.Snapshot, error) {
		rows, err := x.router.Permissions(ctx, p.ID, []channel.Changes{{Provider: "x", Version: version, Edits: edits}}, save)
		if err != nil {
			return channel.Snapshot{}, err
		}
		version = rows[0].Version
		return rows[0], nil
	}
	_, err := apply(false)
	require.NoError(t, err)
	api.Hook = func(req *http.Request) (int, string) {
		if req.URL.Path == "/2/users/88" {
			return 200, `{"data":{"id":"88","username":"alice"}}`
		}
		return 0, ""
	}
	var overrides, defaults []channel.Edit
	for _, key := range []string{"inbound.sender", "outbound.user", "outbound.public"} {
		m := channel.Member{ID: "77"}
		if key == "inbound.sender" {
			m.RunAs = models.BootstrapUserID
		}
		defaults = append(defaults, channel.Edit{Field: key, IDs: []string{""}, Op: "add", Members: []channel.Member{m}})
		m.ID = "88"
		overrides = append(overrides, channel.Edit{Field: key, IDs: []string{first.C.ID, second.C.ID}, Op: "replace", Members: []channel.Member{m}})
	}
	before, err := apply(true, overrides...)
	require.NoError(t, err)
	require.Len(t, before.Accounts, 2)
	checkDefaults := func(s channel.Snapshot) {
		t.Helper()
		for i, edit := range defaults {
			require.Equal(t, edit.Members, s.Defaults[edit.Field].Members)
			require.Empty(t, s.Defaults[edit.Field].UnverifiedIDs)
			for _, a := range s.Accounts {
				require.False(t, a.Values[edit.Field].InheritsList)
				require.Equal(t, overrides[i].Members, a.Values[edit.Field].Members)
			}
		}
	}
	lookups := 0
	fail := true
	api.Hook = func(req *http.Request) (int, string) {
		if req.URL.Path == "/2/users/77" {
			lookups++
			if fail {
				return 404, `{}`
			}
		}
		return 0, ""
	}
	// Bypassing the service lookup must not permit an unverified default.
	_, err = env.ChannelConnections.Permissions(ctx, p.ID, []channel.Changes{{Provider: "x", Version: version, Edits: defaults}}, true)
	require.ErrorIs(t, err, channel.ErrInvalidPolicy)
	preview, err := apply(false, defaults...)
	require.NoError(t, err)
	checkDefaults(preview)
	require.Zero(t, lookups)
	_, err = apply(true, defaults...)
	require.ErrorIs(t, err, channel.ErrInvalidPolicy)
	unchanged, err := apply(false)
	require.NoError(t, err)
	require.Equal(t, before.Version, unchanged.Version)
	require.Empty(t, unchanged.Defaults["inbound.sender"].Members)
	fail = false
	lookups = 0
	_, err = apply(true, defaults...)
	require.NoError(t, err)
	require.Equal(t, 1, lookups, "one permanent ID across three fields")
	saved, err := apply(false)
	require.NoError(t, err)
	checkDefaults(saved)
	_, err = auth.ResolveApplicationUser(ctx, p.ID, "77")
	require.ErrorIs(t, err, persistence.ErrProjectDenied)

	// Only an account that opts back in should bind the saved sender.
	reset := channel.Edit{IDs: []string{second.C.ID}, Field: "inbound.sender", Op: "reset_list"}
	fail = true
	lookups = 0
	joined, err := apply(true, reset)
	require.NoError(t, err)
	require.Zero(t, lookups)
	refresh := defaults[0]
	refresh.IDs = []string{second.C.ID}
	refresh.RefreshIDs = []string{"77"}
	_, err = apply(true, refresh)
	require.ErrorIs(t, err, channel.ErrInvalidPolicy)
	require.Equal(t, 1, lookups)
	for _, a := range joined.Accounts {
		require.Equal(t, a.ID == second.C.ID, a.Values[reset.Field].InheritsList)
	}
	user, err := auth.ResolveApplicationUser(ctx, p.ID, "77")
	require.NoError(t, err)
	require.Equal(t, models.BootstrapUserID, user)
}

func TestXPermissionsActivateInheritedSenders(t *testing.T) {
	for _, tc := range []struct{ name, receiver, sender string }{
		{"enable receiver", "off", "list"},
		{"enable senders", "all", "off"},
		{"inherit both on connect", "all", "list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := teststores.New(t)
			_, base, _, _, p, _ := setupXServiceTestWithStores(t, env)
			ctx, x, api, first, _ := setupXGrant(t, env, base, p.ID, time.Hour)
			x.router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
			apply := func(version string, save bool, edits ...channel.Edit) (channel.Snapshot, error) {
				rows, err := x.router.Permissions(ctx, p.ID, []channel.Changes{{Provider: "x", Version: version, Edits: edits}}, save)
				if err != nil {
					return channel.Snapshot{}, err
				}
				return rows[0], nil
			}
			read := func() channel.Snapshot {
				t.Helper()
				s, err := apply("", false)
				require.NoError(t, err)
				return s
			}
			const senders = "inbound.sender"
			const receiver = "inbound.account"
			members := []channel.Member{{ID: "77", RunAs: models.BootstrapUserID}}
			_, err := apply(read().Version, true, nativeMode(receiver, tc.receiver), nativeMode(senders, tc.sender),
				channel.Edit{IDs: []string{""}, Field: senders, Op: "add", Members: members},
				channel.Edit{IDs: []string{first.C.ID}, Field: receiver, Op: "mode", Mode: "all"},
				channel.Edit{IDs: []string{first.C.ID}, Field: senders, Op: "mode", Mode: "list"})
			require.NoError(t, err)
			var lookups atomic.Int32
			api.Hook = func(req *http.Request) (int, string) {
				if req.URL.Path == "/2/users/77" {
					lookups.Add(1)
					return 404, `{}`
				}
				return 0, ""
			}
			link, err := x.Begin(ctx, p.ID, "browser", XConnect{Client: "app", AppCap: 500, Cap: 100, Estimate: 1, XOptions: XOptions{Intake: true, AutomationConsent: true}})
			require.NoError(t, err)
			u, err := url.Parse(link)
			require.NoError(t, err)
			api.Bind("22", u.Query().Get("code_challenge"))
			second, err := x.Callback(ctx, "browser", "127.0.0.1:9111", u.Query().Get("state"), "22")
			require.NoError(t, err)
			check := func(active bool) {
				t.Helper()
				for id, want := range map[string]bool{first.C.ID: true, second: active} {
					on, err := x.db.XListening(ctx, id)
					require.NoError(t, err)
					require.Equal(t, want, on, id)
				}
			}
			if tc.receiver == "off" || tc.sender == "off" {
				before := read()
				check(false)
				edits := []channel.Edit{{IDs: []string{second}, Field: senders, Op: "mode", Mode: "all"}}
				if tc.receiver == "off" {
					edits = []channel.Edit{nativeList(second, receiver, "22"), {IDs: []string{second}, Field: receiver, Op: "mode", Mode: "list"}}
				}
				preview, err := apply(before.Version, false, edits...)
				require.NoError(t, err)
				require.Empty(t, preview.Defaults[senders].UnverifiedIDs)
				require.Zero(t, lookups.Load())
				check(false)

				_, err = apply(before.Version, true, edits...)
				require.NoError(t, err)
			}
			check(true)
			require.Zero(t, lookups.Load())
			saved := read()
			require.Equal(t, members, saved.Defaults[senders].Members)
			require.Equal(t, tc.sender, saved.Defaults[senders].Mode)
			for _, a := range saved.Accounts {
				require.True(t, a.Values[senders].InheritsList)
				require.Empty(t, a.Values[senders].UnverifiedIDs)
			}
		})
	}
}

func TestChannelAccessGlobalX(t *testing.T) {
	env := teststores.New(t)
	_, base, _, _, p, _ := setupXServiceTestWithStores(t, env)
	ctx, x, api, _, _ := setupXGrant(t, env, base, p.ID, time.Hour)
	r := x.router
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	snap := func() channel.Snapshot {
		rows, e := r.Permissions(ctx, p.ID, []channel.Changes{{Provider: "x"}}, false)
		require.NoError(t, e)
		return rows[0]
	}
	edits := []channel.Edit{nativeMode("inbound.account", "all"), nativeMode("outbound.account", "list"), {IDs: []string{""}, Field: "outbound.account", Op: "add", Members: []channel.Member{{ID: "me"}}}}
	for _, key := range []string{"inbound.sender", "outbound.user", "outbound.public"} {
		m := channel.Member{ID: "77"}
		if key == "inbound.sender" {
			m.RunAs = models.BootstrapUserID
		}
		edits = append(edits, nativeMode(key, "list"), channel.Edit{IDs: []string{""}, Field: key, Op: "add", Members: []channel.Member{m}})
	}
	_, err := r.Permissions(ctx, p.ID, []channel.Changes{{Provider: "x", Version: snap().Version, Edits: edits}}, true)
	require.NoError(t, err)
	link, err := x.Begin(ctx, models.AllProjectsID, "browser", XConnect{Client: "app", AppCap: 500, Cap: 100, Estimate: 1, XOptions: XOptions{Intake: true, AutomationConsent: true}})
	require.NoError(t, err)
	u, err := url.Parse(link)
	require.NoError(t, err)
	api.Bind("22", u.Query().Get("code_challenge"))
	id, err := x.Callback(ctx, "browser", "127.0.0.1:9111", u.Query().Get("state"), "22")
	require.NoError(t, err)
	require.Len(t, snap().Accounts, 1)
	rows, _, err := r.ProjectChannels(ctx, p.ID, nil, false)
	require.NoError(t, err)
	var access models.ChannelAccess
	for _, a := range rows {
		if a.ID == id {
			access = a
		}
	}
	require.Equal(t, id, access.ID)
	require.False(t, access.Active)
	access.Active = true
	_, warning, err := r.ProjectChannels(ctx, p.ID, []models.ChannelAccess{access}, false)
	require.NoError(t, err)
	require.Empty(t, warning)
	s := snap()
	require.Len(t, s.Accounts, 2)
	for _, a := range s.Accounts {
		require.Empty(t, a.Values["outbound.account"].UnverifiedIDs)
		for _, key := range []string{"inbound.sender", "outbound.user", "outbound.public"} {
			v := a.Values[key]
			require.True(t, v.InheritsList)
			require.Len(t, v.Members, 1)
			require.Empty(t, v.UnverifiedIDs, key)
		}
	}
	on, err := x.db.XListening(ctx, id)
	require.NoError(t, err)
	require.True(t, on)
}

func TestChannelAccessReenableCustomXLists(t *testing.T) {
	env := teststores.New(t)
	_, base, _, _, p, _ := setupXServiceTestWithStores(t, env)
	ctx, x, api, g, _ := setupXGrant(t, env, base, p.ID, time.Hour)
	r := x.router
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	id := g.C.ID
	read := func() channel.Snapshot { return nativePolicy(t, ctx, env.ChannelConnections, p.ID, "x") }
	keys := []string{"inbound.sender", "outbound.user", "outbound.public"}
	edits := []channel.Edit{nativeMode("inbound.account", "all")}
	for _, key := range keys {
		edit := nativeList(id, key, "77")
		if key == "inbound.sender" {
			edit.Members[0].RunAs = models.BootstrapUserID
		}
		edit.Members = append(edit.Members, channel.Member{ID: "78", RunAs: edit.Members[0].RunAs})
		edits = append(edits, nativeMode(key, "list"), edit)
	}
	// Model an existing assignment with verified bindings but no shared identities.
	proofs := map[channel.BotProof]bool{}
	for _, field := range keys {
		for _, user := range []string{"77", "78"} {
			proofs[channel.BotProof{Connection: id, Field: field, ID: user, Revision: g.C.Revision}] = true
		}
	}
	_, err := env.ChannelConnections.Permissions(channel.WithBotProofs(ctx, proofs), p.ID, []channel.Changes{{Provider: "x", Version: read().Version, Edits: edits}}, true)
	require.NoError(t, err)
	before := read()
	var failures, successes atomic.Int32
	api.Hook = func(req *http.Request) (int, string) {
		switch req.URL.Path {
		case "/2/users/77":
			failures.Add(1)
			return 404, `{}`
		case "/2/users/78":
			successes.Add(1)
			return 200, `{"data":{"id":"78","username":"other"}}`
		}
		return 0, ""
	}
	require.Empty(t, toggleProjectAccess(t, ctx, r, p.ID, id, false))
	require.Contains(t, toggleProjectAccess(t, ctx, r, p.ID, id, true), "could not be verified")
	failed := read()
	for _, key := range keys {
		require.Equal(t, before.Accounts[0].Values[key].Rule, failed.Accounts[0].Values[key].Rule)
		require.Equal(t, []string{"77"}, failed.Accounts[0].Values[key].UnverifiedIDs)
	}
	require.EqualValues(t, 1, successes.Load())
	require.EqualValues(t, 1, failures.Load())
	api.Hook = nil
	require.Empty(t, toggleProjectAccess(t, ctx, r, p.ID, id, false))
	require.Empty(t, toggleProjectAccess(t, ctx, r, p.ID, id, true))
	after := read()
	require.Equal(t, before.Defaults, after.Defaults)
	for _, key := range keys {
		v := after.Accounts[0].Values[key]
		require.False(t, v.InheritsList)
		require.Empty(t, v.UnverifiedIDs, key)
		require.Equal(t, before.Accounts[0].Values[key], v, key)
	}
	on, err := x.db.XListening(ctx, id)
	require.NoError(t, err)
	require.True(t, on)
}

func TestChannelAccessGlobalXResume(t *testing.T) {
	for _, operation := range []string{"enable", "save_settings"} {
		t.Run(operation, func(t *testing.T) {
			env := teststores.New(t)
			_, base, _, _, p, _ := setupXServiceTestWithStores(t, env)
			ctx, x, api, g, token := setupXGrant(t, env, base, p.ID, time.Hour)
			r := x.router
			r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
			second := g
			second.C.ID, second.C.Account, second.C.Revision = "second", "22", 0
			second.Token = x.seal(grantLabel(second.C), token)
			require.NoError(t, x.db.XCommit(ctx, p.ID, second, false, false))
			id := second.C.ID
			read := func() channel.Snapshot { return nativePolicy(t, ctx, env.ChannelConnections, p.ID, "x") }
			const sender = "inbound.sender"
			add := nativeList("", sender, "77")
			add.Members[0].RunAs = models.BootstrapUserID
			_, err := r.Permissions(ctx, p.ID, []channel.Changes{{Provider: "x", Version: read().Version, Edits: []channel.Edit{nativeMode("inbound.account", "all"), nativeMode(sender, "all"), add}}}, true)
			require.NoError(t, err)
			_, err = x.Manage(ctx, models.AllProjectsID, XManage{Operation: "disable", Connection: id, Revision: 1})
			require.NoError(t, err)
			remove := nativeList("", sender, "77")
			remove.Op = "remove"
			paused := read()
			require.Len(t, paused.Accounts, 1)
			const field = "outbound.user"
			_, err = r.Permissions(ctx, p.ID, []channel.Changes{{Provider: "x", Version: paused.Version, Edits: []channel.Edit{remove, nativeMode(field, "list"), nativeList("", field, "77")}}}, true)
			require.NoError(t, err)
			var lookups atomic.Int32
			api.Hook = func(req *http.Request) (int, string) {
				if req.URL.Path == "/2/users/77" {
					lookups.Add(1)
					return 404, `{}`
				}
				return 0, ""
			}
			enabled := true
			result, err := x.Manage(ctx, models.AllProjectsID, XManage{Connection: id, Revision: 2, Operation: operation, Settings: &persistence.XSettings{Enabled: &enabled}})
			require.NoError(t, err)
			require.Zero(t, lookups.Load())
			resumed := read()
			require.Len(t, resumed.Accounts, 2)
			for _, a := range resumed.Accounts {
				require.Empty(t, a.Values[sender].Members, "a sender removed from defaults while paused must stay revoked")
				v := a.Values[field]
				require.True(t, v.InheritsList)
				require.Equal(t, []channel.Member{{ID: "77"}}, v.Members)
				if operation == "save_settings" {
					require.False(t, result.(map[string]bool)["VerificationFailed"])
				}
				require.Empty(t, v.UnverifiedIDs)
			}

			// Seed two more saved recipients without directory entries while paused.
			_, err = x.Manage(ctx, models.AllProjectsID, XManage{Operation: "disable", Connection: id, Revision: 3})
			require.NoError(t, err)
			paused = read()
			proofs := map[channel.BotProof]bool{}
			for _, user := range []string{"78", "79"} {
				proofs[channel.BotProof{Connection: g.C.ID, Field: field, ID: user, Revision: paused.Accounts[0].Revision}] = true
			}
			nativePolicy(t, channel.WithBotProofs(ctx, proofs), env.ChannelConnections, p.ID, "x", nativeList("", field, "78"), nativeList("", field, "79"))
			api.Hook = func(req *http.Request) (int, string) {
				switch req.URL.Path {
				case "/2/users/78":
					return 404, `{}`
				case "/2/users/79":
					return 200, `{"data":{"id":"79","username":"active"}}`
				}
				return 0, ""
			}
			result, err = x.Manage(ctx, models.AllProjectsID, XManage{Connection: id, Revision: 4, Operation: operation, Settings: &persistence.XSettings{Enabled: &enabled}})
			require.NoError(t, err)
			require.True(t, result.(map[string]bool)["VerificationFailed"])
			resumed = read()
			require.Len(t, resumed.Accounts, 2)
			for _, a := range resumed.Accounts {
				v := a.Values[field]
				require.True(t, v.InheritsList)
				require.Len(t, v.Members, 3)
				if a.ID == id {
					require.Equal(t, []string{"78"}, v.UnverifiedIDs)
				} else {
					require.Empty(t, v.UnverifiedIDs)
				}
			}
		})
	}
}

func TestSendMessageListXAllowAllRateWarnings(t *testing.T) {
	for _, tc := range []struct {
		name       string
		posts, dms bool
		want       string
	}{
		{"mentions only", false, false, ""},
		{"posts", true, false, "Posts rate limited"},
		{"DMs", false, true, "DMs rate limited"},
		{"both", true, true, "Posts and DMs rate limited"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := teststores.New(t)
			_, base, _, _, p, _ := setupXServiceTestWithStores(t, env)
			ctx, x, _, g, _ := setupXGrant(t, env, base, p.ID, time.Hour)
			g.C.Config = `{"AutomationConsent":true,"Scopes":["tweet.write","dm.read","dm.write"],"DMOptIn":["77"]}`
			require.NoError(t, x.db.XCommit(ctx, p.ID, g, false, false))
			nativePolicy(t, ctx, x.db, p.ID, "x", nativeMode("actions.send", "allow"), nativeMode("actions.dm", "ask"),
				nativeMode("outbound.account", "all"), nativeMode("outbound.user", "all"))
			until := time.Now().Add(time.Hour).Unix()
			require.NoError(t, x.db.XLimit(ctx, g.C.Scope, g.C.Account, "GET /users/:id/mentions", until))
			if tc.posts {
				require.NoError(t, x.db.XLimit(ctx, g.C.Scope, "", "POST /tweets", until))
			}
			if tc.dms {
				require.NoError(t, x.db.XLimit(ctx, g.C.Scope, g.C.Account, "POST /dm_conversations/with/:id/messages", until))
			}
			out, err := ExecuteSendMessageTool(ctx, x.router, p.ID, []byte(`{"action":"list"}`))
			require.NoError(t, err)
			page := decodeChannelTargetListPage(t, out)
			require.Len(t, page.Accounts, 1)
			require.ElementsMatch(t, []string{"account", "user"}, page.Accounts[0].AllowAllKinds)
			require.Equal(t, models.ConnectionWarning{Status: tc.want}, page.Accounts[0].ConnectionWarning)
			warnings := x.router.ConnectionWarnings(ctx, map[string]string{g.C.ID: "x"})
			require.Equal(t, "Rate limited", warnings[g.C.ID].Status)
		})
	}
}

func TestXConnectionWarningsForChatAndPublishing(t *testing.T) {
	env := teststores.New(t)
	_, base, _, _, p, _ := setupXServiceTestWithStores(t, env)
	ctx, x, _, g, _ := setupXGrant(t, env, base, p.ID, time.Hour)
	x.router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	g.C.Config = `{"AutomationConsent":true,"Scopes":["tweet.write","dm.read","dm.write"],"DMOptIn":["77"]}`
	require.NoError(t, x.db.XCommit(ctx, p.ID, g, false, false))
	g, err := x.db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	o, err := x.db.Resolve(ctx, p.ID, "x", g.C.ID)
	require.NoError(t, err)
	for field, id := range map[string]string{"outbound.account": "me", "outbound.user": "77"} {
		require.NoError(t, x.db.RecordMember(ctx, o, field, channel.Member{ID: id}, false))
	}
	nativePolicy(t, ctx, x.db, p.ID, "x", nativeMode("actions.send", "allow"), nativeMode("actions.dm", "ask"), nativeList("", "outbound.user", "77"), nativeList("", "outbound.account", "me"))
	nativePolicy(t, ctx, x.db, p.ID, "x", nativeMode("outbound.account", "all"))
	picker, err := env.ChannelTargets.ListByProject(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, picker, 1)
	check := func(account, dm models.ConnectionWarning) {
		t.Helper()
		out, err := ExecuteSendMessageTool(ctx, x.router, p.ID, []byte(`{"action":"list"}`))
		require.NoError(t, err)
		page := decodeChannelTargetListPage(t, out)
		require.Len(t, page.Accounts, 1)
		require.Equal(t, account, page.Accounts[0].ConnectionWarning)
		require.Len(t, page.Targets, 2)
		require.Equal(t, account, page.Targets[0].ConnectionWarning)
		require.Equal(t, dm, page.Targets[1].ConnectionWarning)
		x.router.AnnotateDestinations(ctx, picker)
		require.Equal(t, account, picker[0].Warning)
	}
	ok := models.ConnectionWarning{}
	failed := models.ConnectionWarning{Status: "Reconnect required", Unavailable: true}
	limited := models.ConnectionWarning{Status: "Rate limited"}
	check(ok, ok)
	require.NoError(t, x.db.XProblem(ctx, g, "reauthorize"))
	check(failed, failed)
	require.NoError(t, x.db.XCommit(ctx, p.ID, g, false, false))
	check(ok, ok)
	until := time.Now().Add(time.Hour).Unix()
	require.NoError(t, x.db.XLimit(ctx, g.C.Scope, g.C.Account, "POST /dm_conversations/with/:id/messages", until))
	check(ok, limited)
	require.NoError(t, x.db.XLimit(ctx, g.C.Scope, "", "POST /tweets", until))
	check(limited, limited)
}
