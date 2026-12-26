package service

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestXIngressDoesNotInheritInstallerIdentity(t *testing.T) {
	env := teststores.New(t)
	ctx, svc, _, _, project, _ := setupXServiceTestWithStores(t, env)
	member := discordTestMember(t, env, "sender")
	require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, member, "editor"))
	require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "X", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	owner, r, _, _ := setupXReceiver(t, env, svc, project.ID, member)
	var runs int
	svc.channelChatRunner = func(_ context.Context, req ChannelChatRunRequest) {
		runs++
		e, err := env.Executions.GetByID(owner, req.ExecID)
		require.NoError(t, err)
		require.Equal(t, member, e.AuthorUserID)
	}
	send := func(id, author string) {
		t.Helper()
		require.NoError(t, r.acceptMention(owner, "poll", XTweet{ID: id, AuthorID: author, Text: "hello"}, persistence.XMention{}))
	}
	send("100", "88")
	require.Zero(t, runs)
	send("101", "77")
	require.Equal(t, 1, runs)
	require.NoError(t, env.Organizations.ChangeMember(ctx, models.BootstrapUserID, member, "member", true))
	send("102", "77")
	cursor, _, err := r.db.Checkpoint(owner, r.c.ID)
	require.NoError(t, err)
	require.Equal(t, "101", cursor)
}
