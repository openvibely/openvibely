package service

import (
	"context"
	"encoding/base64"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

type identityBot struct {
	*simulatedBot
	calls *atomic.Int32
}

func (b *identityBot) VerifyInstallation(ctx context.Context) (string, string, error) {
	scope, id, err := b.simulatedBot.VerifyInstallation(ctx)
	channel.CaptureProfile(ctx, "helper_"+id, "")
	return scope, id, err
}

func (b *identityBot) ValidateMember(ctx context.Context, field, id string) error {
	b.calls.Add(1)
	if field == "outbound.channel" || field == "outbound.chat" {
		channel.CaptureProfile(ctx, "", "Engineering")
	}
	return b.simulatedBot.ValidateMember(ctx, field, id)
}

func TestChannelIdentityReuse(t *testing.T) {
	for _, provider := range []string{"telegram", "slack", "discord"} {
		t.Run(provider, func(t *testing.T) {
			env := teststores.New(t)
			db := env.ChannelConnections
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
			const project = "default"
			const field = "inbound.sender"
			r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
			manager := channel.NewManager(3, db)
			defer manager.Shutdown(ctx)
			r.ConfigureConnections(db, manager, db.Authorize)
			r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
			r.OpenNative(&EmailService{}, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
			r.OpenBots(nil, nil, nil)
			var calls, opened atomic.Int32
			r.native.bots[provider] = func(_ context.Context, b persistence.SettingsStore) (botInstallation, error) {
				opened.Add(1)
				return &identityBot{&simulatedBot{provider, b, nil}, &calls}, nil
			}
			install := func(token string) string {
				t.Helper()
				require.NoError(t, r.ManageNative(ctx, models.AllProjectsID, NativeChange{Global: true, Provider: provider, Operation: "save", Installation: "Bot " + token, BotValues: map[string]string{provider + "_bot_token": token}}))
				all, err := db.Desired(ctx)
				require.NoError(t, err)
				for _, a := range all {
					if a.Provider == provider && a.Account == token {
						require.Equal(t, "helper_"+token, a.BotUsername)
						return a.ID
					}
				}
				t.Fatal("connection missing")
				return ""
			}
			read := func(p string) channel.Snapshot { return nativePolicy(t, ctx, db, p, provider) }
			save := func(p string, edits ...channel.Edit) {
				t.Helper()
				_, err := r.Permissions(ctx, p, []channel.Changes{{Provider: provider, Version: read(p).Version, Edits: edits}}, true)
				require.NoError(t, err)
			}
			verify := func(lookup channel.BotUserLookup) error {
				_, err := r.VerifyBotMember(ctx, project, lookup)
				return err
			}
			first := install("111")
			// A connection created before the migration has no cached username.
			existing, err := db.Desired(ctx)
			require.NoError(t, err)
			for _, c := range existing {
				if c.ID == first {
					c.BotUsername = ""
					require.ErrorIs(t, r.native.db.RefreshBotUsername(ctx, c), persistence.ErrProjectDenied)
					require.NoError(t, r.native.db.RefreshBotUsername(persistence.WithServerMaintenance(t.Context()), c))
				}
			}
			require.Empty(t, toggleProjectAccess(t, ctx, r, project, first, true))
			list := channel.Edit{IDs: []string{""}, Field: field, Op: "add"}
			for i := range 100 {
				id := strconv.Itoa(1000 + i)
				if provider == "slack" {
					id = "U" + id
				}
				list.Members = append(list.Members, channel.Member{ID: id, RunAs: models.BootstrapUserID})
			}
			require.NoError(t, r.ReloadConnections(ctx))
			require.Eventually(t, func() bool { return manager.Status(first, 0).State == "ready" }, 3*time.Second, 10*time.Millisecond)
			// A normal Save can also learn a new provider username.
			current := r.NativeAccounts(ctx, project)[0].Connection
			require.Equal(t, "helper_111", current.BotUsername)
			current.BotUsername = "old_username"
			require.NoError(t, r.native.db.RefreshBotUsername(persistence.WithServerMaintenance(t.Context()), current))
			generation := manager.Status(first, 0).Generation
			require.NoError(t, r.ManageNative(ctx, models.AllProjectsID, NativeChange{Global: true, Provider: provider, ID: first, Revision: current.Revision, Installation: current.DisplayName, Operation: "save"}))
			require.Equal(t, current.Revision, r.NativeAccounts(ctx, project)[0].Connection.Revision)
			require.Equal(t, generation, manager.Status(first, 0).Generation)
			opened.Store(0)
			accounts := r.ProjectBotStatus(ctx, project)[provider].Accounts
			require.Len(t, accounts, 1)
			require.Equal(t, "helper_111", accounts[0].BotUsername)
			for _, routing := range []bool{false, true} {
				rows, _, err := r.ProjectChannels(ctx, project, nil, routing)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, "Bot 111 (@helper_111)", rows[0].Name)
			}
			initial := read(project)
			lookup := channel.BotUserLookup{Provider: provider, Version: initial.Version, Connections: []string{first}, Field: field}
			for _, member := range list.Members {
				lookup.ID = member.ID
				require.NoError(t, verify(lookup))
				require.EqualValues(t, 1, calls.Swap(0), "one new identity at Add")
			}
			require.Zero(t, opened.Load(), "Add reuses the running connection")
			require.Equal(t, initial, read(project), "Cancel leaves all permissions untouched")
			require.NoError(t, verify(lookup))
			require.Zero(t, calls.Load(), "re-adding after Cancel reuses the identity")
			bad := lookup
			bad.ID = "invalid"
			require.ErrorIs(t, verify(bad), channel.ErrInvalidPolicy)
			require.EqualValues(t, 1, calls.Swap(0))
			bad = lookup
			bad.Connections = []string{"unknown"}
			require.ErrorIs(t, verify(bad), channel.ErrInvalidPolicy)
			bad = lookup
			bad.Version = "stale"
			require.ErrorIs(t, verify(bad), channel.ErrConflict)
			for range 2 {
				_, err := r.Permissions(ctx, project, []channel.Changes{{Provider: provider, Version: initial.Version, Edits: []channel.Edit{list}}}, false)
				require.NoError(t, err)
			}
			save(project, list, nativeMode(field, "off"))
			require.Zero(t, calls.Load(), "Done and Save reuse identities verified at Add")
			second := install("222")
			require.Empty(t, toggleProjectAccess(t, ctx, r, project, second, true))
			check := func(mode string) {
				snapshot := read(project)
				require.Len(t, snapshot.Accounts, 2)
				for _, a := range snapshot.Accounts {
					v := a.Values[field]
					require.True(t, v.InheritsList)
					require.Equal(t, mode, v.Mode)
					require.Equal(t, list.Members, v.Members)
					require.Empty(t, v.UnverifiedIDs)
				}
				require.Zero(t, calls.Load())
			}
			check("off")
			lookup.Version = read(project).Version
			lookup.Connections = []string{first, second}
			lookup.Refresh = true
			require.NoError(t, verify(lookup))
			require.EqualValues(t, 1, calls.Swap(0), "one explicit recheck across compatible connections")
			rebind := channel.Edit{IDs: []string{""}, Field: field, Op: "add", Members: []channel.Member{list.Members[99]}, Rebind: true}
			preview, err := r.Permissions(ctx, project, []channel.Changes{{Provider: provider, Version: lookup.Version, Edits: []channel.Edit{rebind}}}, false)
			require.NoError(t, err)
			require.True(t, preview[0].ChangedProvider)
			save(project, rebind)
			check("off")
			save(project, nativeMode(field, "list"))
			check("list")
			other := &models.Project{Name: "Project 2"}
			require.NoError(t, env.Projects.Create(ctx, other))
			require.Empty(t, toggleProjectAccess(t, ctx, r, other.ID, second, true))
			require.Empty(t, read(other.ID).Accounts[0].Values[field].Members)
			user := list.Members[0].ID
			custom := nativeList(second, field, user)
			actor := discordTestMember(t, env, "other-project-runner")
			require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, other.ID, actor, "editor"))
			custom.Members[0].RunAs = actor
			save(other.ID, custom)
			require.Equal(t, custom.Members, read(other.ID).Accounts[0].Values[field].Members)
			remove := nativeList(second, field, user)
			remove.Op = "remove"
			save(other.ID, remove)
			require.Empty(t, read(other.ID).Accounts[0].Values[field].Members)
			save(other.ID, custom)
			check("list")
			custom.RefreshIDs = []string{user}
			save(other.ID, custom)
			require.EqualValues(t, 1, calls.Swap(0), "explicit refresh checks only the requested ID")

			// A disconnect and reconnect restores credentials and checks the
			// new installation without looking up all inherited users again.
			op := NativeChange{Global: true, Provider: provider, ID: second, Operation: "disconnect"}
			for _, a := range read(project).Accounts {
				if a.ID == second {
					op.Revision = a.Revision
				}
			}
			require.NoError(t, r.ManageNative(ctx, models.AllProjectsID, op))
			op.Revision++
			op.Operation = "save"
			op.BotValues = map[string]string{provider + "_bot_token": "222"}
			require.NoError(t, r.ManageNative(ctx, models.AllProjectsID, op))
			check("list")

			// Only the first bot can access the blocked destination. The second
			// must still bind all 100 senders and the other destinations.
			dest, good, blocked := "outbound.channel", "20", "404"
			switch provider {
			case "slack":
				good, blocked = "C20", "C404"
			case "telegram":
				dest, good, blocked = "outbound.chat", "-20", "-404"
			}
			// Stage a destination in Defaults. Previewing the draft must not
			// activate membership or repeat either bot's check.
			baseline := read(project)
			destination := channel.BotUserLookup{Provider: provider, Version: baseline.Version, Draft: "editor", Connections: []string{first, second}, Field: dest, ID: good}
			name, err := r.VerifyBotMember(ctx, project, destination)
			require.NoError(t, err)
			require.Equal(t, "Engineering", name)
			require.EqualValues(t, 2, calls.Swap(0), "one destination check per bot on Add")
			draft := channel.Changes{Provider: provider, Version: baseline.Version, Draft: destination.Draft, Edits: []channel.Edit{nativeList("", dest, good), nativeMode("actions.send", "allow"), nativeMode(dest, "list")}}
			for range 2 {
				_, err := r.Permissions(ctx, project, []channel.Changes{draft}, false)
				require.NoError(t, err)
			}
			require.Equal(t, baseline, read(project))
			require.Zero(t, calls.Load(), "previews reuse the per-bot checks")
			otherDraft := draft
			otherDraft.Draft = "another editor"
			_, err = r.Permissions(ctx, project, []channel.Changes{otherDraft}, false)
			require.NoError(t, err)
			require.EqualValues(t, 2, calls.Swap(0), "no verification shared across drafts")
			_, err = r.Permissions(ctx, project, []channel.Changes{draft}, true)
			require.NoError(t, err)
			require.Zero(t, calls.Load(), "Save reuses the per-bot checks")
			for _, a := range read(project).Accounts {
				require.Equal(t, []channel.Member{{ID: good}}, a.Values[dest].Members)
				require.Equal(t, "Engineering", a.Values[dest].DestinationNames[good])
				require.Contains(t, a.Name, "@helper_")
				require.Empty(t, a.Values[dest].UnverifiedIDs)
			}
			out, err := ExecuteSendMessageTool(ctx, r, project, []byte(`{"action":"list"}`))
			require.NoError(t, err)
			page := decodeChannelTargetListPage(t, out)
			require.Len(t, page.Targets, 2)
			for _, target := range page.Targets {
				require.Equal(t, good, target.TargetID)
				require.Equal(t, "Engineering", target.DestinationName)
				require.Equal(t, map[string]string{first: "helper_111", second: "helper_222"}[target.ConnectionID], target.BotUsername)
			}
			// Reset can be the first edit in a new draft, without an Add lookup.
			save(project, channel.Edit{IDs: []string{first, second}, Field: dest, Op: "replace", Members: []channel.Member{}, Confirm: true})
			beforeReset := read(project)
			reset := channel.Changes{Provider: provider, Version: beforeReset.Version, Draft: "reset", Edits: []channel.Edit{
				{IDs: []string{first}, Field: dest, Op: "reset_list"},
			}}
			_, err = r.Permissions(ctx, project, []channel.Changes{reset}, false)
			require.NoError(t, err)
			require.EqualValues(t, 1, calls.Swap(0))
			reset.Edits = append(reset.Edits, channel.Edit{IDs: []string{second}, Field: dest, Op: "defaults"})
			_, err = r.Permissions(ctx, project, []channel.Changes{reset}, false)
			require.NoError(t, err)
			require.EqualValues(t, 1, calls.Swap(0), "only the second bot needs a check")
			_, err = r.Permissions(ctx, project, []channel.Changes{reset}, false)
			require.NoError(t, err)
			require.Zero(t, calls.Load(), "subsequent previews reuse both reset checks")
			require.Equal(t, beforeReset, read(project), "previews leave both overrides in place")
			_, err = r.Permissions(ctx, project, []channel.Changes{reset}, true)
			require.NoError(t, err)
			require.Zero(t, calls.Load(), "Save reuses both reset checks")
			for _, a := range read(project).Accounts {
				require.True(t, a.Values[dest].InheritsList)
				require.Empty(t, a.Values[dest].UnverifiedIDs)
			}
			checkDestinations := func(count int) {
				t.Helper()
				check("list")
				for _, a := range read(project).Accounts {
					v := a.Values[dest]
					require.True(t, v.InheritsList)
					require.Len(t, v.Members, count)
					require.Equal(t, "Engineering", v.DestinationNames[good])
					if a.ID == second {
						require.Equal(t, []string{blocked}, v.UnverifiedIDs)
						op.Revision = a.Revision
					} else {
						require.Empty(t, v.UnverifiedIDs)
					}
				}
			}
			require.Empty(t, toggleProjectAccess(t, ctx, r, project, second, false))
			save(project, nativeList("", dest, blocked))
			calls.Store(0)
			require.Contains(t, toggleProjectAccess(t, ctx, r, project, second, true), "could not be verified")
			require.EqualValues(t, 2, calls.Swap(0))
			checkDestinations(2)

			op.Operation, op.BotValues = "disable", nil
			require.NoError(t, r.ManageNative(ctx, models.AllProjectsID, op))
			save(project, nativeList("", dest, good+"1"))
			calls.Store(0)
			op.Operation = "enable"
			op.Revision++
			require.ErrorIs(t, r.ManageNative(ctx, models.AllProjectsID, op), ErrBotListVerification)
			require.EqualValues(t, 2, calls.Swap(0))
			checkDestinations(3)

			// Bot 1 can reach the destination that Bot 2 failed to verify.
			destination.Version = read(project).Version
			destination.Connections = []string{first}
			destination.ID = blocked
			require.NoError(t, verify(destination))
			require.EqualValues(t, 1, calls.Swap(0))
			draft.Version = destination.Version
			draft.Edits = []channel.Edit{nativeList(second, dest, blocked)}
			_, err = r.Permissions(ctx, project, []channel.Changes{draft}, true)
			require.ErrorIs(t, err, channel.ErrInvalidPolicy)
			require.EqualValues(t, 1, calls.Swap(0), "a check for another bot cannot authorize this destination")
			checkDestinations(3)

			// A manual edit still fails as a unit, even with a valid addition first.
			_, err = r.Permissions(ctx, project, []channel.Changes{{Provider: provider, Version: read(project).Version,
				Edits: []channel.Edit{nativeList(second, dest, good+"2"), nativeList(second, dest, blocked)}}}, true)
			require.ErrorIs(t, err, channel.ErrInvalidPolicy)
			calls.Store(0)
			checkDestinations(3)
		})
	}
}

func TestBotPermissionDestinationExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var checks destinationChecks
		keys := []destinationCheck{{draft: "editor", proof: channel.BotProof{Connection: "bot", Revision: 1, Field: "outbound.chat", ID: "-20"}}}
		checks.record(t.Context(), keys, true)
		require.True(t, checks.valid(t.Context(), keys[0]))
		changed := keys[0]
		changed.proof.Revision++
		require.False(t, checks.valid(t.Context(), changed))
		checks.record(t.Context(), keys, false)
		require.False(t, checks.valid(t.Context(), keys[0]), "a failed recheck must not reuse the previous success")
		checks.record(t.Context(), keys, true)
		time.Sleep(15 * time.Minute)
		require.False(t, checks.valid(t.Context(), keys[0]))
	})
}
