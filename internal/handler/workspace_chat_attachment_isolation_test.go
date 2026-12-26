package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmcompatible "github.com/openvibely/openvibely/internal/llm/openai_compatible"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestWorkspaceChatAttachmentReferencesArePrivate(t *testing.T) {
	stores := teststores.New(t)
	h := &Handler{chatAttachmentRepo: stores.ChatAttachments, taskRepo: stores.Tasks, attachmentRepo: stores.Attachments}
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	require.NoError(t, stores.Fixtures.SeedOrganizationOwner(owner, "second", models.BootstrapUserID))
	now := time.Now()
	require.NoError(t, stores.Organizations.CreateInvitation(owner, models.BootstrapUserID, "invite", "invite-hash", "member", now.Add(time.Hour).Unix()))
	_, err := stores.Organizations.AcceptInvitation(t.Context(), "invite-hash", now.Unix(), models.Account{UserID: "bob", Username: "bob"}, "", "")
	require.NoError(t, err)
	createChat := func(ctx context.Context, title string) (string, string) {
		task := models.Task{ProjectID: models.AllProjectsID, Title: title, Category: models.CategoryChat, Status: models.StatusCompleted}
		require.NoError(t, stores.Tasks.Create(ctx, &task))
		execution := models.Execution{TaskID: task.ID, Status: models.ExecCompleted}
		require.NoError(t, stores.Executions.Create(ctx, &execution))
		return task.ID, execution.ID
	}
	mine, myTurn := createChat(owner, "First workspace chat")
	bob, _ := createChat(models.WithPrincipal(t.Context(), models.Principal{UserID: "bob", OrgID: models.DefaultOrgID}), "Second user chat")
	other, _ := createChat(models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second"}), "Second workspace chat")
	t.Setenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS", "true")
	att := &models.ChatAttachment{ExecutionID: myTurn, FileName: "audit-sample.docx", FilePath: "/fictional/audit-sample.docx", MediaType: "application/octet-stream"}
	require.NoError(t, stores.ChatAttachments.Create(owner, att))
	output := &models.GeneratedFile{ProjectID: models.AllProjectsID, ExecutionID: myTurn, FileName: "output.pdf", FilePath: "/fictional/output.pdf", MediaType: "application/pdf"}
	require.NoError(t, stores.Attachments.CreateGeneratedFile(owner, output))
	for _, x := range []struct{ name, task, user, org string }{
		{"owner", mine, models.BootstrapUserID, models.DefaultOrgID},
		{"other user", bob, "bob", models.DefaultOrgID},
		{"other organization", other, models.BootstrapUserID, "second"},
	} {
		t.Run(x.name, func(t *testing.T) {
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: x.user, OrgID: x.org})
			own, err := stores.Tasks.GetByID(ctx, x.task)
			require.NoError(t, err)
			require.NotNil(t, own)
			visible, err := stores.ChatAttachments.GetByIDForProject(ctx, att.ID, models.AllProjectsID)
			require.NoError(t, err)
			require.Equal(t, x.task == mine, visible != nil)
			generated, err := stores.Attachments.GeneratedFile(ctx, output.ID, models.AllProjectsID)
			require.NoError(t, err)
			require.Equal(t, x.task == mine, generated != nil)
			files, err := stores.Attachments.ListUploadedFiles(ctx, models.AllProjectsID, "")
			require.NoError(t, err)
			require.Equal(t, x.task == mine, len(files) == 1)
			outputs, err := stores.Attachments.ListGeneratedFiles(ctx, models.AllProjectsID, "")
			require.NoError(t, err)
			require.Equal(t, x.task == mine, len(outputs) == 1)
			history, err := stores.Executions.ListChatModelHistoryBefore(ctx, models.AllProjectsID, "", "", "", 10)
			require.NoError(t, err)
			for _, e := range history {
				require.Equal(t, x.task, e.TaskID)
			}
			p := streamingResponseParams{ProjectID: models.AllProjectsID, TaskID: x.task, Message: "hello", ChatHistory: history}
			_, err = h.prepareChatAttachmentContext(ctx, &p)
			require.NoError(t, err)
			if x.task == mine {
				require.Contains(t, p.historicalAttachmentContext, att.FilePath)
			} else {
				require.NotContains(t, p.historicalAttachmentContext, att.FilePath)
			}
			wire := make(chan string, 3)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				wire <- string(b)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer s.Close()
			a := models.LLMConfig{Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey, APIKey: "test", BaseURL: s.URL + "/v1/", Model: "custom-model", Transport: "chat_completions", PresetSlug: "vllm"}
			_, err = llmcompatible.New(nil, nil).Call(p.withAttachmentContext(ctx), llmcontracts.AgentRequest{Operation: llmcontracts.OperationStreaming, Message: p.Message, ChatHistory: p.ChatHistory, Followup: true, Agent: a, DisableTools: true}, t.TempDir())
			require.NoError(t, err)
			require.NotEmpty(t, wire)
			req := <-wire
			require.Equal(t, x.task == mine, strings.Contains(req, att.FilePath))
		})
	}
}
