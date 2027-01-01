package handler

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestManagedTaskWebFollowupIdentity(t *testing.T) {
	h, _, configs, env := setupTestHandlerWithStores(t)
	owner := targetOwnerContext(t)
	org := service.NewOrganizationService(env.Organizations, "fixture")
	h.SetOrganizationService(org)
	h.SetAuthMode(auth.AuthModeLocal)
	h.SetProjectAccessService(service.NewProjectAccessService(env.ProjectAccess))
	h.SetRunIdentityStore(env.RunIdentities)
	h.executionStreamHub = events.NewExecutionStreamHub()
	agent := createAgent(t, configs)
	member := func(name string) models.Principal {
		t.Helper()
		token, err := org.Invite(owner, models.BootstrapUserID, "member")
		require.NoError(t, err)
		u, err := org.Accept(owner, token, name, "fixture-password-only", "")
		require.NoError(t, err)
		return u.Principal
	}
	alice, bob := member("alice"), member("bob")
	actor := models.WithPrincipal(t.Context(), bob)
	db := env.ChannelConnections
	for _, tc := range []struct{ provider, ref, account, scope, sender, kind, target string }{
		{"slack", "channel_bots", "U42", "T99", "U17", "channel", "C99"},
		{"discord", "channel_bots", "42", "discord", "17", "channel", "99"},
		{"telegram", "channel_bots", "42", "telegram", "17", "chat", "-99"},
		{"email", "channel_mailboxes", "team@example.org", "imap.example.org", "sender@example.org", "email", "sender@example.org"},
		{"x", "x_grants", "42", "fixture", "17", "account", "42"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			role := func(user, role string) {
				t.Helper()
				require.NoError(t, env.ProjectAccess.SetMember(owner, models.BootstrapUserID, "default", user, role))
			}
			role(alice.UserID, "editor")
			role(bob.UserID, "viewer")
			c := channel.Connection{ID: "fixture-" + tc.provider, Provider: tc.provider, Account: tc.account, Scope: tc.scope, CredentialRef: tc.ref, OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true}
			require.NoError(t, db.Save(owner, c, 0))
			require.NoError(t, db.Assign(owner, "default", c.ID, true, false, 0))
			o, err := db.Resolve(owner, "default", tc.provider, c.ID)
			require.NoError(t, err)
			o.Principal, o.Sender, o.TargetKind, o.Conversation, o.AdmissionTarget = alice.UserID, tc.sender, tc.kind, tc.target, tc.target
			o.EmailVerified = tc.provider == "email"
			task := models.Task{Title: t.Name(), ProjectID: "default", AgentID: &agent.ID, CreatedVia: tc.provider, Category: models.CategoryActive, Status: models.StatusCompleted}
			creator := models.WithPrincipal(t.Context(), alice)
			require.NoError(t, env.Tasks.CreateWithGoalAndCallback(creator, &task, nil, func(tx persistence.Tx) error {
				return db.Remember(creator, tx, "task", task.ID, o)
			}))
			role(alice.UserID, "")
			c.Enabled = false
			require.NoError(t, db.Save(owner, c, o.Revision))
			params := streamingResponseParams{TaskID: task.ID, ProjectID: task.ProjectID, IsTaskFollowup: true, InputOrigin: models.TaskOriginWeb}
			require.ErrorIs(t, h.requireFollowupAccess(actor, params), authz.ErrDenied)
			role(bob.UserID, "editor")
			require.NoError(t, h.requireFollowupAccess(actor, params))
			blocked := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(blocked) })
			defer unblock()
			calls := make(chan string, 3)
			caller := testutil.NewMockLLMCaller()
			caller.Response, caller.TextOnly = "done", "done"
			caller.OnCall = func(ctx context.Context, _ testutil.MockLLMCall) {
				p, _ := models.PrincipalFromContext(ctx)
				calls <- p.UserID
				<-blocked
			}
			h.llmSvc.SetLLMCaller(caller)
			send := func(text string) threadSendResult {
				t.Helper()
				result, err := actThreadSend(h, actor, threadSendArgs{TaskRef: TaskRef{TaskID: task.ID}, Message: text, AgentID: agent.ID})
				require.NoError(t, err)
				return result
			}
			first := send("direct web instruction")
			require.NotNil(t, first.Execution)
			select {
			case user := <-calls:
				require.Equal(t, bob.UserID, user)
			case <-time.After(4 * time.Second):
				run, err := env.Executions.GetByID(owner, first.Execution.ID)
				require.NoError(t, err)
				t.Fatalf("direct web follow-up never reached the mock, status %v, error %s", run.Status, run.ErrorMessage)
			}
			second := send("queued web instruction")
			require.NotNil(t, second.Queued)
			require.Equal(t, bob.UserID, second.Queued.AuthorUserID)
			require.Empty(t, second.Queued.ConnectionID)
			source := models.Task{Title: t.Name() + " source", ProjectID: task.ProjectID, AgentID: &agent.ID, Category: models.CategoryActive, Status: models.StatusRunning}
			require.NoError(t, env.Tasks.Create(actor, &source))
			from := streamingResponseParams{TaskID: source.ID, Task: &source, ProjectID: task.ProjectID, IsTaskFollowup: true, InputOrigin: models.TaskOriginWeb}
			data, err := json.Marshal(service.SendToTaskRequest{TaskID: task.ID, Mode: service.DeliveryQueue, Message: "forwarded web instruction"})
			require.NoError(t, err)
			result, err := h.executeSendToTaskTool(actor, from, data)
			require.NoError(t, err)
			var receipt struct {
				ID string `json:"queued_message_id"`
			}
			require.NoError(t, json.Unmarshal([]byte(result), &receipt))
			require.NotEmpty(t, receipt.ID)
			forwarded, err := env.ThreadInputs.GetByID(owner, receipt.ID)
			require.NoError(t, err)
			require.Equal(t, "task:"+source.ID, forwarded.OriginAgent)
			require.Equal(t, bob.UserID, forwarded.AuthorUserID)
			require.Empty(t, forwarded.ConnectionID)
			unblock()
			require.Eventually(t, func() bool {
				runs, err := env.Executions.ListByTaskChronological(owner, task.ID)
				return err == nil && len(runs) == 3 && runs[2].Status == models.ExecCompleted
			}, 30*time.Second, 50*time.Millisecond)
			require.Len(t, calls, 2)
			require.Equal(t, bob.UserID, <-calls)
			require.Equal(t, bob.UserID, <-calls)
			runs, err := env.Executions.ListByTaskChronological(owner, task.ID)
			require.NoError(t, err)
			for _, run := range runs {
				require.Equal(t, models.ExecCompleted, run.Status)
				require.Equal(t, bob.UserID, run.AuthorUserID)
				id, found, err := env.RunIdentities.ExecutionUser(owner, run.ID)
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, bob.UserID, id)
				origin, err := db.Origin(owner, "execution", run.ID)
				require.NoError(t, err)
				require.Empty(t, origin.ConnectionID)
				params.ExecID = run.ID
				require.NoError(t, h.requireFollowupAccess(actor, params))
				require.ErrorIs(t, h.requireFollowupAccess(owner, params), authz.ErrDenied)
			}
			original, err := db.Origin(owner, "task", task.ID)
			require.NoError(t, err)
			require.Equal(t, o, original)
			id, err := env.RunIdentities.TaskUser(owner, task.ID)
			require.NoError(t, err)
			require.Equal(t, alice.UserID, id)
			role(bob.UserID, "viewer")
			require.ErrorIs(t, h.requireFollowupAccess(actor, params), authz.ErrDenied)
		})
	}
}
