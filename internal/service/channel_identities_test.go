package service

import (
	"context"
	"encoding/base64"
	"strconv"
	"sync/atomic"
	"testing"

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

func (b *identityBot) ValidateMember(ctx context.Context, field, id string) error {
	b.calls.Add(1)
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
			var calls atomic.Int32
			r.native.bots[provider] = func(_ context.Context, b persistence.SettingsStore) (botInstallation, error) {
				return &identityBot{&simulatedBot{provider, b, nil}, &calls}, nil
			}
			install := func(token string) string {
				t.Helper()
				require.NoError(t, r.ManageNative(ctx, models.AllProjectsID, NativeChange{Global: true, Provider: provider, Operation: "save", Installation: "Bot " + token, BotValues: map[string]string{provider + "_bot_token": token}}))
				all, err := db.Desired(ctx)
				require.NoError(t, err)
				for _, a := range all {
					if a.Provider == provider && a.Account == token {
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
			first := install("111")
			require.Empty(t, toggleProjectAccess(t, ctx, r, project, first, true))
			list := channel.Edit{IDs: []string{""}, Field: field, Op: "add"}
			for i := range 100 {
				id := strconv.Itoa(1000 + i)
				if provider == "slack" {
					id = "U" + id
				}
				list.Members = append(list.Members, channel.Member{ID: id, RunAs: models.BootstrapUserID})
			}
			save(project, list, nativeMode(field, "off"))
			require.EqualValues(t, 100, calls.Swap(0))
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
		})
	}
}
