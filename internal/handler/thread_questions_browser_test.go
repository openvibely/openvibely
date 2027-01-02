package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

// SQLite issues one SELECT per nonempty ListByExecutions call.
type questionReadCounter struct {
	persistence.ChatInputRequestStore
	reads atomic.Int64
}

func (s *questionReadCounter) ListByExecutions(ctx context.Context, project string, ids []string) ([]persistence.ChatInputRequestRecord, error) {
	if len(ids) > 0 {
		s.reads.Add(1)
	}
	return s.ChatInputRequestStore.ListByExecutions(ctx, project, ids)
}

func seedThreadQuestions(t *testing.T, h *Handler, project, agent string, n int, mixed bool) (*models.Task, []string) {
	t.Helper()
	task := createTask(t, h, project, fmt.Sprintf("Questions %d %t", n, mixed), func(task *models.Task) {
		task.Status = models.StatusCompleted
		task.Category = models.CategoryCompleted
	})
	var ids []string
	for i := 0; i < n; i++ {
		ex := createExec(t, h, task.ID, agent, func(ex *models.Execution) {
			ex.Status = models.ExecCompleted
			ex.PromptSent = "Hello"
			ex.StartedAt = time.Unix(int64(i+1), 0)
			ex.IsFollowup = i > 0
		})
		ids = append(ids, ex.ID)
		require.NoError(t, h.execRepo.Complete(targetOwnerContext(t), ex.ID, models.ExecCompleted, "small reply", "", 0, 0))
		if !mixed || i%5 > 2 {
			continue
		}
		raw := `[{"id":"q","question":"Choose","options":[{"label":"yes"},{"label":"no"}]}]`
		if i%5 == 1 {
			raw = `{"kind":"skill_installation","questions":` + raw + `,"installation":{"manifest":{"platform":"test","dependencies":[{"name":"sample"}]}}}`
		}
		id := persistence.NewID()
		require.NoError(t, h.chatInputRequestRepo.Create(targetOwnerContext(t), persistence.ChatInputRequestRecord{ID: id, ProjectID: project, ExecutionID: ex.ID, QuestionsJSON: raw, ExpiresAt: time.Now().Add(time.Hour)}))
		if i%5 == 2 {
			_, err := h.chatInputRequestRepo.Resolve(targetOwnerContext(t), id, project, "[]")
			require.NoError(t, err)
		}
	}
	return task, ids
}

// Set OV_QUESTION_RUNS to repeat measurements after a warm-up. Set OV_QUESTION_BASELINE=1
// for comparison against a checkout with the old per-execution loader. The fixture uses
// the real HTTP thread response and card loader, without output hydration.
func TestBrowserPerformance_ThreadQuestionLoadingInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	h, e, configs := setupTestHandler(t)
	agent := createAgent(t, configs)
	project := createProject(t, h, "Thread questions")
	type scenario struct {
		URL   string
		N     int
		Mixed bool
	}
	var cases []scenario
	for _, n := range []int{5, 100} {
		for _, mixed := range []bool{false, true} {
			task, _ := seedThreadQuestions(t, h, project.ID, agent.ID, n, mixed)
			cases = append(cases, scenario{fmt.Sprintf("/tasks/%s/thread?project_id=%s&limit=%d", task.ID, project.ID, n), n, mixed})
		}
	}
	reads := &questionReadCounter{ChatInputRequestStore: h.chatInputRequestRepo}
	h.chatInputRequestRepo = reads
	baseline := os.Getenv("OV_QUESTION_BASELINE") != ""
	runs, _ := strconv.Atoi(os.Getenv("OV_QUESTION_RUNS"))
	if baseline && runs < 2 {
		t.Fatal("set OV_QUESTION_RUNS above one for baseline measurements")
	}
	if runs < 1 {
		runs = 1
	}
	data, err := json.Marshal(cases)
	require.NoError(t, err)
	type sample struct {
		N, HTTP, WS, Cards, Run int
		Mixed, Live             bool
		MS                      float64
		SQL                     int64
		Error                   string
	}
	results := make(chan sample, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/fixture":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, `<!doctype html><div id="page"></div><script>const scenarios=%s,runs=%d;</script>`, data, runs)
			fmt.Fprint(w, questionFixture)
		case "/resolve":
			_, err := h.chatInputRequestRepo.Resolve(models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}), r.URL.Query().Get("id"), project.ID, "[]")
			if err != nil {
				http.Error(w, err.Error(), 500)
			}
		case "/report":
			var s sample
			if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
				s.Error = err.Error()
			}
			s.SQL = reads.reads.Swap(0)
			results <- s
		default:
			e.ServeHTTP(w, r)
		}
	}))
	defer server.Close()
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--disable-background-timer-throttling", "--no-first-run", server.URL+"/fixture")
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	defer stopHandlerBrowserProcess(t, cmd)
	total := runs
	if runs > 1 {
		total++
	}
	for range total * len(cases) * 2 {
		select {
		case s := <-results:
			require.Empty(t, s.Error)
			t.Logf("sample n=%d mixed=%t live=%t run=%d http=%d ws=%d sql=%d cards=%d ms=%.3f", s.N, s.Mixed, s.Live, s.Run, s.HTTP, s.WS, s.SQL, s.Cards, s.MS)
			if s.Mixed {
				require.Equal(t, 2*s.N/5, s.Cards)
			} else {
				require.Zero(t, s.Cards)
			}
			if baseline {
				require.EqualValues(t, s.N, s.SQL)
				if s.Live {
					require.Equal(t, s.N, s.WS)
					require.Zero(t, s.HTTP)
				} else {
					require.Equal(t, s.N, s.HTTP)
					require.Zero(t, s.WS)
				}
			} else {
				require.Zero(t, s.HTTP+s.WS)
				require.EqualValues(t, 1, s.SQL)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("question fixture timed out")
		}
	}
	if runs == 1 {
		select {
		case s := <-results:
			require.Empty(t, s.Error)
			require.Zero(t, s.HTTP)
			require.Equal(t, 2, s.WS)
			require.EqualValues(t, 2, s.SQL)
		case <-time.After(10 * time.Second):
			t.Fatal("live card refresh timed out")
		}
	}
}

const questionFixture = `
<script src="/static/retry.js"></script><script src="/static/live-transport.js"></script>
<script src="/static/chat-input-requests.js"></script><script src="/static/skill-dependencies.js"></script>
<script>
const report = (s) => fetch('/report', { method: 'POST', body: JSON.stringify(s) });
window.onerror = (msg) => {
  report({ Error: String(msg) });
};
window.addEventListener(
  'live-transport-connected',
  async () => {
    try {
      const page = document.getElementById('page'),
        live = window.openVibelyLive;
      if (!live.taskQuestions) throw Error('task snapshots unavailable');
      const send = WebSocket.prototype.send,
        request = window.fetch,
        snapshot = live.taskSnapshot;
      let current,
        pending = [];
      WebSocket.prototype.send = function (body) {
        const cmd = JSON.parse(body);
        if (cmd.op === 'task_snapshot' && cmd.mode === 'questions') current.WS++;
        return send.call(this, body);
      };
      live.taskSnapshot = function (...args) {
        const p = snapshot.apply(this, args);
        pending.push(p);
        return p;
      };
      window.fetch = (...args) => {
        const p = request(...args);
        if (!String(args[0]).startsWith('/chat/input-requests')) return p;
        current.HTTP++;
        // Track the actual response body consumed by the loader, including empty responses.
        pending.push(
          p.then(
            (response) =>
              new Promise((resolve, reject) => {
                if (!response.ok) {
                  reject(Error('question fetch failed'));
                  return;
                }
                const read = response.text.bind(response);
                response.text = () => {
                  const body = read();
                  body.then(resolve, reject);
                  return body;
                };
              }),
          ),
        );
        return p;
      };
      const frame = () => new Promise((resolve) => requestAnimationFrame(resolve));
      for (const Live of [false, true])
        for (const { N, Mixed, URL } of scenarios)
          for (let Run = runs > 1 ? 0 : 1; Run <= runs; Run++) {
            live.taskQuestions = Live;
            page.replaceChildren();
            pending = [];
            current = { N, Mixed, Live, Run, HTTP: 0, WS: 0 };
            const start = performance.now();
            const response = await fetch(URL, { headers: { 'HX-Request': 'true' } });
            page.innerHTML = await response.text();
            document.dispatchEvent(new CustomEvent('htmx:afterSwap', { detail: { target: page } }));
            if (pending.length) await Promise.all(pending);
            const cards = [...page.querySelectorAll('[data-chat-input-request-id]')];
            const loaded = page.querySelectorAll('[data-execution-pair][data-skill-approvals-loaded]').length;
            if (
              cards.some(
                (c) =>
                  c.dataset.chatInputExecId !== c.parentElement.dataset.execId ||
                  (c.dataset.chatInputInstallation && !c.dataset.installationDetailsLoaded),
              )
            )
              throw Error('wrong card placement or missing approval details');
            if (!response.ok || loaded !== N || cards.some((c) => !c._chatInputInitialized))
              throw Error(
                'loaded ' + loaded + '/' + N + ' cards ' + cards.length + ' ' + page.innerText.slice(0, 120),
              );
            page.getBoundingClientRect();
            current.MS = performance.now() - start;
            current.Cards = cards.length;
            await frame();
            await frame();
            await report(current);
          }
      if (runs === 1) {
        // Restore serialized DOM like a cached preview. Refresh just the affected
        // execution when a live event arrives, including an already loaded empty one.
        current = { HTTP: 0, WS: 0 };
        pending = [];
        page.innerHTML = page.innerHTML;
        document.dispatchEvent(new CustomEvent('htmx:afterSwap', { detail: { target: page } }));
        await frame();
        await frame();
        const approval = page
          .querySelector('[data-skill-dependency-details]')
          .closest('[data-chat-input-request-id]');
        const question = page.querySelector('[data-chat-input-installation=""]');
        if (!approval._chatInputInitialized || !question._chatInputInitialized || pending.length)
          throw Error('cached cards not ready');
        const exec_id = approval.dataset.chatInputExecId;
        approval.remove();
        window.dispatchEvent(
          new CustomEvent('sse-task-event', { detail: { type: 'skill_dependency_approval', exec_id } }),
        );
        await Promise.all(pending);
        if (!document.getElementById(approval.id)) throw Error('approval missing after refresh');
        await fetch('/resolve?id=' + question.dataset.chatInputRequestId, { method: 'POST' });
        window.dispatchEvent(
          new CustomEvent('sse-chat-live-event', {
            detail: { type: 'chat_user_input_resolved', exec_id: question.dataset.chatInputExecId },
          }),
        );
        await Promise.all(pending);
        if (question.isConnected || !document.getElementById(approval.id))
          throw Error('incorrect resolved state');
        await report(current);
      }
    } catch (e) {
      await report({ Error: String(e) });
    }
  },
  { once: true },
);
</script>`
