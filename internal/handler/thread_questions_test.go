package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

type pageQuestionReader struct {
	persistence.ChatInputRequestStore
	project string
	pages   [][]string
	fail    bool
}

func (s *pageQuestionReader) ListByExecutions(ctx context.Context, project string, ids []string) ([]persistence.ChatInputRequestRecord, error) {
	s.project = project
	s.pages = append(s.pages, ids)
	if s.fail {
		return nil, errors.New("question store unavailable")
	}
	return s.ChatInputRequestStore.ListByExecutions(ctx, project, ids)
}

func TestThreadQuestionsScopedToDisplayedPage(t *testing.T) {
	h, e, configs := setupTestHandler(t)
	agent := createAgent(t, configs)
	project := createProject(t, h, "Questions project")
	task, ids := seedThreadQuestions(t, h, project.ID, agent.ID, 10, true)
	_, foreign := seedThreadQuestions(t, h, project.ID, agent.ID, 1, true)
	other := createProject(t, h, "Other project")
	_, outside := seedThreadQuestions(t, h, other.ID, agent.ID, 1, true)
	empty := createTask(t, h, project.ID, "No executions")
	reader := &pageQuestionReader{ChatInputRequestStore: h.chatInputRequestRepo}
	h.chatInputRequestRepo = reader
	base := "/tasks/" + task.ID + "/thread?limit=5"
	marker := `data-skill-approvals-loaded="` + project.ID + `"`
	for _, tc := range []struct {
		query string
		start int
	}{
		{"", 5}, {"&before=" + ids[5], 0}, {"&poll=1", 5}, {"&approval_execution_id=" + foreign[0], 5}, {"&approval_execution_id=" + outside[0], 5},
	} {
		reader.pages = nil
		rec := htmxGet(e, base+tc.query)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, project.ID, reader.project)
		require.Equal(t, [][]string{ids[tc.start : tc.start+5]}, reader.pages)
		body := rec.Body.String()
		require.Equal(t, 5, strings.Count(body, marker))
		require.Equal(t, 2, strings.Count(body, `data-chat-input-request-id="`))
		require.Contains(t, body, `data-chat-input-exec-id="`+ids[tc.start]+`"`)
		require.Contains(t, body, `data-chat-input-exec-id="`+ids[tc.start+1]+`"`)
		require.Contains(t, body, `data-skill-dependency-details`)
	}
	reader.pages = nil
	rec := htmxGet(e, "/tasks/"+empty.ID+"/thread")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Empty(t, reader.pages)
	reader.fail = true
	rec = htmxGet(e, base)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), marker)
	require.Contains(t, rec.Body.String(), ids[5])
}

func TestThreadQuestionsExcludeExpiredExceptInstallation(t *testing.T) {
	h, e, configs := setupTestHandler(t)
	project := createProject(t, h, "Expired questions")
	task, ids := seedThreadQuestions(t, h, project.ID, createAgent(t, configs).ID, 1, false)
	questions := `[{"id":"q","question":"Choose","options":[{"label":"yes"},{"label":"no"}]}]`
	expired, approval := persistence.NewID(), persistence.NewID()
	for id, raw := range map[string]string{
		expired:  questions,
		approval: `{"kind":"skill_installation","questions":` + questions + `,"installation":{"manifest":{"platform":"test"}}}`,
	} {
		require.NoError(t, h.chatInputRequestRepo.Create(targetOwnerContext(t), persistence.ChatInputRequestRecord{
			ID: id, ProjectID: project.ID, ExecutionID: ids[0], QuestionsJSON: raw, ExpiresAt: time.Now().Add(-time.Hour),
		}))
	}
	page := htmxGet(e, "/tasks/"+task.ID+"/thread?limit=5")
	require.Equal(t, http.StatusOK, page.Code)
	body := page.Body.String()
	require.Equal(t, 1, strings.Count(body, `data-chat-input-request-id="`))
	require.Contains(t, body, `data-chat-input-request-id="`+approval+`"`)
	require.Contains(t, body, `data-skill-approvals-loaded="`+project.ID+`"`)
	refresh, err := h.executionInputRequestEvents(targetOwnerContext(t), project.ID, ids[0])
	require.NoError(t, err)
	require.Len(t, refresh, 1)
	require.Equal(t, approval, refresh[0].ID)
	reads := executionInputReads{ctx: targetOwnerContext(t), store: h.chatInputRequestRepo}
	live := <-reads.read(project.ID, ids[0])
	require.NoError(t, live.err)
	require.Equal(t, refresh, live.items)
}
