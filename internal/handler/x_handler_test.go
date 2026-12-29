package handler

import (
	"net/url"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestXQueuedInputRuntimeKeepsOriginProject(t *testing.T) {
	h, _, _, db := setupTestHandlerWithStores(t)
	p1 := createProject(t, h, "Queued X One")
	auth := db.XAuth
	contexts := db.XTaskContexts
	require.NoError(t, auth.Create(targetOwnerContext(t), &models.XAuthorizedUser{ProjectID: p1.ID, XUserID: "123"}))
	h.SetXRepositories(auth, contexts)
	input := models.ThreadInput{Source: models.TaskOriginX, ProjectID: p1.ID, XAccountID: "bot-account", XUserID: "123", XUsername: "alice", XConversationID: "conversation", XReplyToTweetID: "tweet"}
	require.Equal(t, "bot-account", channelReplyFromThreadInput(input).XAccountID)

	runtime := h.xRuntimeToolsForThreadInput("promoted-task", input)
	require.NotNil(t, runtime)
	require.True(t, runtime.HasDefinition("create_task"))
	require.False(t, runtime.HasDefinition("switch_project"))
}

func TestStandaloneXAuthorRoutesRemoved(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.SetXRepositories(db.XAuth, db.XTaskContexts)
	ctx := targetOwnerContext(t)
	entry := &models.XAuthorizedUser{ProjectID: "default", XUserID: "123", Username: "alice"}
	require.NoError(t, db.XAuth.Create(ctx, entry))
	require.Equal(t, 404, postForm(e, "/channels/x/authorized-users", url.Values{"project_id": {"default"}, "x_user_id": {"456"}}).Code)
	require.Equal(t, 404, htmxDelete(e, "/channels/x/authorized-users/"+entry.ID+"?project_id=default").Code)
	users, err := db.XAuth.ListByProject(ctx, "default")
	require.NoError(t, err)
	require.Len(t, users, 1)
	require.Equal(t, entry.ID, users[0].ID)
}
