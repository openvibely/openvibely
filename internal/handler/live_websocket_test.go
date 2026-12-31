package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/buildinfo"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/livelimits"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/update"
	"github.com/stretchr/testify/require"
)

type liveTestClient struct {
	conn   *websocket.Conn
	frames chan liveFrame
	ctx    context.Context
}

func dialLive(t testing.TB, serverURL string) *liveTestClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, strings.Replace(serverURL, "http", "ws", 1)+"/events/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {serverURL}}})
	require.NoError(t, err)
	conn.SetReadLimit(8 << 20) // Task snapshots include full panel HTML.
	t.Cleanup(func() { conn.CloseNow() })
	client := &liveTestClient{conn: conn, ctx: ctx, frames: make(chan liveFrame, 1024)}
	go func() {
		defer close(client.frames)
		for {
			var f liveFrame
			if wsjson.Read(ctx, conn, &f) != nil {
				return
			}
			select {
			case client.frames <- f:
			case <-ctx.Done():
				return
			}
		}
	}()
	client.next(t, "", "ready")
	return client
}
func (c *liveTestClient) send(t testing.TB, cmd liveCommand) {
	t.Helper()
	require.NoError(t, wsjson.Write(c.ctx, c.conn, cmd))
}
func (c *liveTestClient) next(t testing.TB, id, event string) liveFrame {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	var observed []string
	for {
		select {
		case f, ok := <-c.frames:
			require.True(t, ok, "connection closed waiting for %s/%s; observed: %v", id, event, observed)
			if len(observed) == 16 {
				observed = observed[1:]
			}
			observed = append(observed, fmt.Sprintf("%s/%s [%d:%d]", f.ID, f.Event, f.Start, f.Offset))
			if f.ID == id && f.Event == event {
				return f
			}
			if f.Event == "error" {
				t.Fatalf("unexpected error: %+v", f)
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for %s/%s; observed: %v", id, event, observed)
		}
	}
}
func liveTestServer(t *testing.T) (*TestContext, *httptest.Server) {
	return liveTestServerWithLimits(t, livelimits.Limits{})
}
func liveTestServerWithLimits(t *testing.T, limits livelimits.Limits) (*TestContext, *httptest.Server) {
	limits = limits.WithDefaults()
	tc := NewStoreTestContext(t)
	tc.handler.SetOrganizationService(service.NewOrganizationService(tc.stores.Organizations, "live-test"))
	tc.handler.SetLiveLimits(limits)
	tc.handler.SetExecutionStreamHub(events.NewExecutionStreamHubWithLimit(limits.ExecutionSubscriptions))
	tc.handler.broadcaster = events.NewBroadcasterWithLimit(limits.LiveSubscriptions)
	tc.handler.chatBroadcaster = events.NewChatBroadcasterWithLimit(limits.LiveSubscriptions)
	tc.handler.fileChangeBroadcaster = events.NewFileChangeBroadcasterWithLimit(limits.LiveSubscriptions)
	e := echo.New()
	e.Use(tc.handler.AuthMiddleware())
	e.GET("/events/ws", tc.handler.LiveWebSocket)
	server := httptest.NewServer(e)
	t.Cleanup(server.Close)
	return tc, server
}
func executionCommand(id string, exec *models.Execution, offset int) liveCommand {
	return liveCommand{Op: "execution", ID: id, ProjectID: "default", ExecID: exec.ID, Offset: offset}
}

func TestLiveWebSocketConcurrentExecutionsCompletionCancellationAndFollowup(t *testing.T) {
	tc, server := liveTestServer(t)
	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "live", ID: "live", ProjectID: "default"})
	client.next(t, "live", "subscribed")
	chatExecution := createRunningChatStreamExecution(t, tc, "")
	task := createTask(t, tc.handler, "default", "Task output", func(task *models.Task) { task.Category = models.CategoryActive; task.Status = models.StatusRunning })
	taskExecution := createExec(t, tc.handler, task.ID, chatExecution.AgentConfigID, func(exec *models.Execution) { exec.Status = models.ExecRunning })
	executions := []*models.Execution{chatExecution, taskExecution}
	for i, exec := range executions {
		client.send(t, executionCommand(fmt.Sprint(i), exec, 0))
	}
	waitForExecutionStreamSubscribers(t, tc.handler.executionStreamHub, 2)
	for i, exec := range executions {
		text := fmt.Sprintf("execution %d 日本語\n", i)
		tc.handler.executionStreamHub.Publish(events.ExecutionStreamEvent{ExecID: exec.ID, Type: events.ExecutionStreamDelta, Delta: text, Offset: len(text)})
		frame := client.next(t, fmt.Sprint(i), "message")
		require.Equal(t, text, frame.Data)
		require.Equal(t, len(text), frame.Offset)
	}
	for i, exec := range executions {
		status := models.ExecCompleted
		if i == 1 {
			status = models.ExecCancelled
		}
		output := fmt.Sprintf("execution %d 日本語\nfinal", i)
		require.NoError(t, tc.execRepo.Complete(targetOwnerContext(t), exec.ID, status, output, "", 0, 0))
		tc.handler.executionStreamHub.CloseTerminal(exec.ID, status, "")
		require.Equal(t, "final", client.next(t, fmt.Sprint(i), "message").Data)
		require.Equal(t, string(status), client.next(t, fmt.Sprint(i), "done").Data)
	}
	waitForExecutionStreamSubscribers(t, tc.handler.executionStreamHub, 0)
	tc.handler.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: "default", TaskID: executions[0].TaskID, Status: "completed"})
	client.next(t, "live", "task_status_changed")
	followup := createExec(t, tc.handler, executions[0].TaskID, executions[0].AgentConfigID, func(exec *models.Execution) { exec.Status = models.ExecRunning })
	require.NoError(t, tc.execRepo.FinalizeOutput(targetOwnerContext(t), followup.ID, "follow-up"))
	client.send(t, executionCommand("followup", followup, 0))
	require.Equal(t, "follow-up", client.next(t, "followup", "message").Data)
	client.send(t, liveCommand{Op: "unsubscribe", ID: "followup"})
	waitForExecutionStreamSubscribers(t, tc.handler.executionStreamHub, 0)
	// The same physical socket accepts another run after completion and unsubscribe.
	client.send(t, executionCommand("new-view", followup, len("follow-")))
	require.Equal(t, "up", client.next(t, "new-view", "message").Data)
}

func TestLiveWebSocketReconnectReplayAndIndependentWindows(t *testing.T) {
	tc, server := liveTestServer(t)
	exec := createRunningChatStreamExecution(t, tc, "héllo")
	first := dialLive(t, server.URL)
	second := dialLive(t, server.URL)
	first.send(t, executionCommand("first", exec, 0))
	second.send(t, executionCommand("second", exec, 0))
	require.Equal(t, "héllo", first.next(t, "first", "message").Data)
	second.next(t, "second", "message")
	first.conn.CloseNow()
	require.NoError(t, tc.execRepo.FinalizeOutput(targetOwnerContext(t), exec.ID, "héllo world"))
	tc.handler.executionStreamHub.Publish(events.ExecutionStreamEvent{ExecID: exec.ID, Type: events.ExecutionStreamDelta, Delta: " world", Offset: len("héllo world")})
	require.Equal(t, " world", second.next(t, "second", "message").Data)
	recovered := dialLive(t, server.URL)
	recovered.send(t, executionCommand("recovered", exec, len("héllo")))
	frame := recovered.next(t, "recovered", "message")
	require.Equal(t, " world", frame.Data)
	require.Equal(t, len("héllo"), frame.Start)
	require.NoError(t, tc.execRepo.Complete(targetOwnerContext(t), exec.ID, models.ExecCancelled, "héllo world!", "", 0, 0))
	tc.handler.executionStreamHub.CloseTerminal(exec.ID, models.ExecCancelled, "")
	recovered.next(t, "recovered", "message")
	require.Equal(t, "cancelled", recovered.next(t, "recovered", "done").Data)
	// A fresh server-side hub has no replay log; persistence still recovers completion.
	tc.handler.SetExecutionStreamHub(events.NewExecutionStreamHub())
	restarted := dialLive(t, server.URL)
	restarted.send(t, executionCommand("restart", exec, len("héllo")))
	require.Equal(t, " world!", restarted.next(t, "restart", "message").Data)
	restarted.next(t, "restart", "done")
}

// The writer callback models an immediate retry upon receiving a terminal frame,
// before the old worker's completion marker is consumed. No scheduler luck or
// sleeps are needed to exercise the ordering at the actual dispatch boundary.
func TestLiveTerminalFrameRetiresBeforeDelivery(t *testing.T) {
	for _, event := range []string{"retry", "done", "error"} {
		t.Run(event, func(t *testing.T) {
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			owner := &liveSubscription{stop: stop}
			subscriptions := map[string]*liveSubscription{"run": owner}
			replacementCtx, replacementStop := context.WithCancel(context.Background())
			defer replacementStop()
			replacement := &liveSubscription{stop: replacementStop}
			var delivered []string
			write := func(f liveFrame) bool {
				delivered = append(delivered, f.Event)
				if f.Event == event {
					require.NotContains(t, subscriptions, "run", "retry must be accepted as soon as the frame is delivered")
					require.ErrorIs(t, ctx.Err(), context.Canceled)
					subscriptions["run"] = replacement
				}
				return true
			}
			require.True(t, dispatchLiveFrame(subscriptions, liveFrame{ID: "run", Event: event, subscription: owner}, write))
			// Old completion and queued frames must neither retire the replacement
			// nor leak through to its client-side subscription.
			for _, f := range []liveFrame{
				{ID: "run", subscription: owner, finished: true},
				{ID: "run", subscription: owner, Event: "message"},
				{ID: "run", subscription: owner, Event: event},
			} {
				require.True(t, dispatchLiveFrame(subscriptions, f, write))
			}
			require.Same(t, replacement, subscriptions["run"])
			require.NoError(t, replacementCtx.Err())
			require.True(t, dispatchLiveFrame(subscriptions, liveFrame{ID: "run", Event: "message", subscription: replacement}, write))
			require.Equal(t, []string{event, "message"}, delivered)
		})
	}
}

func TestLiveCancelledOwnerFramesAreDiscarded(t *testing.T) {
	for _, reuseID := range []bool{false, true} {
		t.Run(fmt.Sprintf("reuse=%v", reuseID), func(t *testing.T) {
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			owner := &liveSubscription{stop: stop}
			subscriptions := map[string]*liveSubscription{"run": owner}
			out := make(chan liveFrame, 6)
			for _, event := range []string{"message", "reset", "subscribed", "retry", "done", "error"} {
				out <- liveFrame{ID: "run", Event: event, subscription: owner}
			}
			close(out)
			// Process unsubscribe/re-subscribe before draining the queued frames.
			stop()
			delete(subscriptions, "run")
			replacementCtx, replacementStop := context.WithCancel(context.Background())
			defer replacementStop()
			replacement := &liveSubscription{stop: replacementStop}
			if reuseID {
				subscriptions["run"] = replacement
			}
			for f := range out {
				require.True(t, dispatchLiveFrame(subscriptions, f, func(f liveFrame) bool {
					t.Fatalf("cancelled owner frame reached socket: %s", f.Event)
					return false
				}))
			}
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			if reuseID {
				require.Same(t, replacement, subscriptions["run"])
				require.NoError(t, replacementCtx.Err())
			}
		})
	}
}

func TestLiveCompletedWorkerDrainsOutputBeforeRetirement(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	owner := &liveSubscription{stop: stop}
	subscriptions := map[string]*liveSubscription{"run": owner}
	out := make(chan liveFrame, 3)
	// A worker may finish before the socket loop drains any of its output.
	out <- liveFrame{ID: "run", Event: "message", Data: "first", subscription: owner}
	out <- liveFrame{ID: "run", Event: "message", Data: "last", subscription: owner}
	out <- liveFrame{ID: "run", subscription: owner, finished: true}
	close(out)
	var delivered []any
	for f := range out {
		require.True(t, dispatchLiveFrame(subscriptions, f, func(f liveFrame) bool {
			require.NoError(t, ctx.Err(), "completion must not overtake output")
			delivered = append(delivered, f.Data)
			return true
		}))
	}
	require.Equal(t, []any{"first", "last"}, delivered)
	require.Empty(t, subscriptions)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
}

func TestLiveWebSocketGapRecoveryAndTerminalFailure(t *testing.T) {
	tc, server := liveTestServer(t)
	exec := createRunningChatStreamExecution(t, tc, "")
	client := dialLive(t, server.URL)
	client.send(t, executionCommand("run", exec, 0))
	waitForExecutionStreamSubscribers(t, tc.handler.executionStreamHub, 1)
	// A lost hub delta followed by another delta before persistence catches up.
	tc.handler.executionStreamHub.Publish(events.ExecutionStreamEvent{ExecID: exec.ID, Type: events.ExecutionStreamDelta, Delta: "tail", Offset: 11})
	client.next(t, "run", "retry")
	require.NoError(t, tc.execRepo.FinalizeOutput(targetOwnerContext(t), exec.ID, "missed tail"))
	client.send(t, executionCommand("run", exec, 0))
	require.Equal(t, "missed tail", client.next(t, "run", "message").Data)
	require.NoError(t, tc.execRepo.Complete(targetOwnerContext(t), exec.ID, models.ExecFailed, "missed tail!", "line one\nline two", 0, 0))
	tc.handler.executionStreamHub.CloseTerminal(exec.ID, models.ExecFailed, "line one\nline two")
	require.Equal(t, "!", client.next(t, "run", "message").Data)
	require.Equal(t, "line one\nline two", client.next(t, "run", "error").Data)
}

func TestLiveWebSocketRejectsOriginAndUnauthorizedSubscriptions(t *testing.T) {
	tc, server := liveTestServer(t)
	for _, origin := range []string{"", "null", "https://evil.example", strings.Replace(server.URL, "http:", "https:", 1)} {
		conn, response, err := websocket.Dial(context.Background(), strings.Replace(server.URL, "http", "ws", 1)+"/events/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {origin}}})
		if conn != nil {
			conn.CloseNow()
		}
		require.Error(t, err)
		require.Equal(t, http.StatusForbidden, response.StatusCode)
	}
	exec := createRunningChatStreamExecution(t, tc, "")
	other := createProject(t, tc.handler, "other")
	client := dialLive(t, server.URL)
	bad := executionCommand("foreign", exec, 0)
	bad.ProjectID = other.ID
	client.send(t, bad)
	require.Equal(t, "subscription denied", client.next(t, "foreign", "error").Data)
	client.send(t, liveCommand{Op: "live", ID: "foreign-task", ProjectID: other.ID, TaskID: exec.TaskID})
	client.next(t, "foreign-task", "error")
	client.send(t, liveCommand{Op: "execution", ID: "missing", ProjectID: "default", ExecID: "absent"})
	client.next(t, "missing", "error")
	require.Equal(t, 0, tc.handler.executionStreamHub.SubscriberCount())
	// Rejection affects only that subscription, not valid subscriptions on the socket.
	client.send(t, executionCommand("valid", exec, 0))
	waitForExecutionStreamSubscribers(t, tc.handler.executionStreamHub, 1)
}

// Traefik reports ws/wss in X-Forwarded-Proto for upgrade requests, while
// browsers send an HTTP(S) page origin.
func TestLiveWebSocketForwardedScheme(t *testing.T) {
	_, server := liveTestServer(t)
	for _, tt := range []struct {
		proto, origin string
		allowed       bool
	}{
		{"wss", "https", true},
		{"ws", "http", true},
		{"https", "https", true},
		{"http", "http", true},
		{"wss", "http", false},
		{"ws", "https", false},
		{"wss", "wss", false},
		{"ws", "ws", false},
		{"wss", "https://evil.example", false},
	} {
		t.Run(tt.proto+"/"+tt.origin, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			origin := tt.origin + "://" + strings.TrimPrefix(server.URL, "http://")
			if strings.Contains(tt.origin, "://") {
				origin = tt.origin
			}
			conn, response, err := websocket.Dial(ctx, strings.Replace(server.URL, "http", "ws", 1)+"/events/ws", &websocket.DialOptions{HTTPHeader: http.Header{
				"Origin":            {origin},
				"X-Forwarded-Proto": {tt.proto},
			}})
			if conn != nil {
				defer conn.CloseNow()
			}
			if !tt.allowed {
				require.Error(t, err)
				require.NotNil(t, response)
				require.Equal(t, http.StatusForbidden, response.StatusCode)
				return
			}
			require.NoError(t, err)
			var frame liveFrame
			require.NoError(t, wsjson.Read(ctx, conn, &frame))
			require.Equal(t, "ready", frame.Event)
		})
	}
}

func TestLiveWebSocketScopedNotificationsAndFiles(t *testing.T) {
	tc, server := liveTestServer(t)
	exec := createRunningChatStreamExecution(t, tc, "")
	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "live", ID: "project", ProjectID: "default"})
	client.next(t, "project", "subscribed")
	require.Equal(t, 0, tc.handler.fileChangeBroadcaster.SubscriberCount())
	client.send(t, liveCommand{Op: "unsubscribe", ID: "project"})
	client.send(t, liveCommand{Op: "live", ID: "task", ProjectID: "default", TaskID: exec.TaskID})
	client.next(t, "task", "subscribed")
	tc.handler.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: "foreign"})
	tc.handler.chatBroadcaster.Publish(events.ChatEvent{Type: events.ChatNewMessage, ProjectID: "default", ExecID: exec.ID})
	client.next(t, "task", "chat_new_message")
	tc.handler.fileChangeBroadcaster.Publish(events.FileChangeEvent{Type: events.FileModified, TaskID: exec.TaskID})
	client.next(t, "task", "file_modified")
	// System-update state is on this connection even with an execution subscribed.
	client.send(t, executionCommand("exec", exec, 0))
	client.next(t, "", "system_update")
}

func TestLiveWebSocketLargeReplay(t *testing.T) {
	tc, server := liveTestServer(t)
	output := strings.Repeat("日本語\n", 600000)
	exec := createChatStreamExecution(t, tc, models.ExecCompleted, models.StatusCompleted, output, "")
	client := dialLive(t, server.URL)
	client.send(t, executionCommand("large", exec, 0))
	var got strings.Builder
	for {
		f := client.nextAny(t)
		if f.ID != "large" {
			continue
		}
		if f.Event == "done" {
			break
		}
		require.Equal(t, "message", f.Event)
		require.Equal(t, got.Len(), f.Start)
		got.WriteString(f.Data.(string))
	}
	require.Equal(t, output, got.String())
}
func (c *liveTestClient) nextAny(t testing.TB) liveFrame {
	t.Helper()
	select {
	case f, ok := <-c.frames:
		require.True(t, ok)
		return f
	case <-time.After(10 * time.Second):
		t.Fatal("frame timeout")
		return liveFrame{}
	}
}

func TestLiveWebSocketSlowConsumerResumesWithoutDisconnect(t *testing.T) {
	if testing.Short() {
		t.Skip("backpressure regression")
	}
	tc, server := liveTestServer(t)
	output := strings.Repeat("x", 8<<20)
	exec := createRunningChatStreamExecution(t, tc, output)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, strings.Replace(server.URL, "http", "ws", 1)+"/events/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {server.URL}}})
	require.NoError(t, err)
	defer conn.CloseNow()
	conn.SetReadLimit(-1)
	var ready liveFrame
	require.NoError(t, wsjson.Read(ctx, conn, &ready))
	require.NoError(t, wsjson.Write(ctx, conn, executionCommand("slow", exec, 0)))
	// Stall long enough to fill every queue; backpressure must not end the socket.
	time.Sleep(3 * time.Second)
	received := 0
	for received < len(output) {
		var f liveFrame
		require.NoError(t, wsjson.Read(ctx, conn, &f))
		if f.ID != "slow" || f.Event != "message" {
			continue
		}
		require.Equal(t, received, f.Start)
		received += len(f.Data.(string))
	}
	require.Equal(t, len(output), received)
}

func TestLiveWebSocketTerminalReplayResetsUnpersistedTail(t *testing.T) {
	tc, server := liveTestServer(t)
	exec := createChatStreamExecution(t, tc, models.ExecCancelled, models.StatusCancelled, "durable", "")
	client := dialLive(t, server.URL)
	client.send(t, executionCommand("restart", exec, len("durable lost tail")))
	frame := client.next(t, "restart", "reset")
	require.Equal(t, "durable", frame.Data)
	require.Equal(t, len("durable"), frame.Offset)
	require.Equal(t, "cancelled", client.next(t, "restart", "done").Data)
}

func TestLiveWebSocketSystemUpdateProgressSharesExecutionConnection(t *testing.T) {
	tc, server := liveTestServer(t)
	initializeTestServerAdmin(t, tc.stores)
	coordinator := update.NewCoordinator(nil, update.CurrentBuild{Build: buildinfo.Build{Version: "1.0.0"}, Distribution: "docker"}, "stable", nil, nil, true, "", nil)
	var state atomic.Value
	state.Store(update.ManagedUpdateState{Active: true, State: update.StateWaitingForIdle, DesiredVersion: "1.2.3"})
	coordinator.SetManagedStateProvider(func() update.ManagedUpdateState { return state.Load().(update.ManagedUpdateState) })
	tc.handler.SetUpdateCoordinator(coordinator)
	exec := createRunningChatStreamExecution(t, tc, "output")
	client := dialLive(t, server.URL)
	client.send(t, executionCommand("exec", exec, 0))
	require.Equal(t, "output", client.next(t, "exec", "message").Data)
	snapshot := client.next(t, "", "system_update").Data.(map[string]any)
	require.Equal(t, string(update.StateWaitingForIdle), snapshot["state"])
	state.Store(update.ManagedUpdateState{Active: true, State: update.StateRestarting, DesiredVersion: "1.2.3"})
	snapshot = client.next(t, "", "system_update").Data.(map[string]any)
	require.Equal(t, string(update.StateRestarting), snapshot["state"])
	require.Equal(t, int64(1), tc.handler.liveSocketCount.Load())
}

func TestLiveWebSocketHubErrorReplaysDurableTailBeforeExactError(t *testing.T) {
	tc, server := liveTestServer(t)
	exec := createRunningChatStreamExecution(t, tc, "durable tail")
	client := dialLive(t, server.URL)
	client.send(t, executionCommand("exec", exec, len("durable ")))
	require.Equal(t, "tail", client.next(t, "exec", "message").Data)
	tc.handler.executionStreamHub.Close(exec.ID, events.ExecutionStreamEvent{ExecID: exec.ID, Type: events.ExecutionStreamError, Error: "final write failed\nretry later"})
	require.Equal(t, "final write failed\nretry later", client.next(t, "exec", "error").Data)
}

func TestLiveWebSocketServerRestartRecoversFromPersistence(t *testing.T) {
	tc, server := liveTestServer(t)
	exec := createRunningChatStreamExecution(t, tc, "before")
	client := dialLive(t, server.URL)
	client.send(t, executionCommand("before", exec, 0))
	client.next(t, "before", "message")
	client.conn.CloseNow()
	waitForExecutionStreamSubscribers(t, tc.handler.executionStreamHub, 0)
	address := server.Listener.Addr().String()
	server.Close()
	require.NoError(t, tc.execRepo.Complete(targetOwnerContext(t), exec.ID, models.ExecCompleted, "before after restart", "", 0, 0))
	// New handler and hub, same database and listening address: there is no
	// in-memory stream state available to the replacement server.
	h := &Handler{execRepo: tc.handler.execRepo, taskRepo: tc.handler.taskRepo, projectRepo: tc.handler.projectRepo, executionStreamHub: events.NewExecutionStreamHub()}
	e := echo.New()
	e.GET("/events/ws", func(c echo.Context) error { c.SetRequest(bootstrapRequest(c.Request())); return h.LiveWebSocket(c) })
	listener, err := net.Listen("tcp", address)
	require.NoError(t, err)
	restarted := httptest.NewUnstartedServer(e)
	restarted.Listener.Close()
	restarted.Listener = listener
	restarted.Start()
	defer restarted.Close()
	recovered := dialLive(t, server.URL)
	recovered.send(t, executionCommand("after", exec, len("before")))
	require.Equal(t, " after restart", recovered.next(t, "after", "message").Data)
	require.Equal(t, "completed", recovered.next(t, "after", "done").Data)
}

func TestLiveWebSocketAllProjectsNotifications(t *testing.T) {
	tc, server := liveTestServer(t)
	other := tc.CreateProject().WithName("Another live project").Build()
	exec := createRunningChatStreamExecution(t, tc, "")
	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "live", ID: "all", ProjectID: models.AllProjectsID, TaskID: exec.TaskID})
	client.next(t, "all", "subscribed")
	for _, projectID := range []string{"default", other.ID} {
		tc.handler.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: projectID, TaskID: exec.TaskID, Status: "completed"})
		client.next(t, "all", "task_status_changed")
	}
	tc.handler.fileChangeBroadcaster.Publish(events.FileChangeEvent{Type: events.FileModified, TaskID: exec.TaskID})
	client.next(t, "all", "file_modified")
	require.False(t, tc.handler.liveSubscriptionAllowed(t.Context(), liveCommand{Op: "execution", ProjectID: models.AllProjectsID, ExecID: exec.ID}))
	require.False(t, tc.handler.liveSubscriptionAllowed(t.Context(), liveCommand{Op: "live", ProjectID: models.AllProjectsID, TaskID: "missing"}))
	require.Equal(t, 1, tc.handler.chatBroadcaster.SubscriberCount())
	tc.handler.chatBroadcaster.Publish(events.ChatEvent{Type: events.ChatNewMessage, ProjectID: models.AllProjectsID, Message: "workspace message"})
	client.next(t, "all", "chat_new_message")
}

func TestLiveWebSocketAccountUsageInvalidation(t *testing.T) {
	tc, server := liveTestServer(t)
	tc.handler.SetOrganizationService(service.NewOrganizationService(tc.stores.Organizations, "secret"))
	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "live", ID: "projects", ProjectID: models.AllProjectsID})
	client.next(t, "projects", "subscribed")
	client.send(t, liveCommand{Op: "account_usage", ID: "usage"})
	client.next(t, "usage", "subscribed")
	tc.handler.broadcaster.Publish(events.TaskEvent{Type: events.AccountUsageUpdated, AudienceOrgID: models.DefaultOrgID})
	frame := client.next(t, "usage", "account_usage_updated")
	encoded, err := json.Marshal(frame.Data)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "account_key")
	require.NotContains(t, string(encoded), "project_id")
	// A subsequent task event is a barrier: the project stream must skip usage.
	tc.handler.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: "default"})
	for {
		select {
		case frame := <-client.frames:
			require.NotEqual(t, "account_usage_updated", frame.Event, "usage must not reach project subscriptions")
			if frame.ID == "projects" && frame.Event == "task_status_changed" {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing task event")
		}
	}
}

func TestAccountUsageSubscriptionRequiresCurrentAdmin(t *testing.T) {
	tc := NewStoreTestContext(t)
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	tc.handler.SetOrganizationService(org)
	cmd := liveCommand{Op: "account_usage"}
	require.False(t, tc.handler.liveSubscriptionAllowed(t.Context(), cmd))
	token, err := org.Invite(t.Context(), models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(t.Context(), token, "usage-viewer", "long-password-value", "")
	require.NoError(t, err)
	ctx := models.WithPrincipal(t.Context(), user.Principal)
	require.False(t, tc.handler.liveSubscriptionAllowed(ctx, cmd))
	require.NoError(t, tc.stores.Organizations.ChangeMember(t.Context(), models.BootstrapUserID, user.UserID, "admin", false))
	require.True(t, tc.handler.liveSubscriptionAllowed(ctx, cmd))
	frame := liveFrame{subscription: &liveSubscription{command: cmd}, Data: events.TaskEvent{Type: events.AccountUsageUpdated, AudienceOrgID: user.OrgID}}
	require.True(t, tc.handler.liveEventVisible(ctx, nil, frame))
	require.NoError(t, tc.stores.Organizations.ChangeMember(t.Context(), models.BootstrapUserID, user.UserID, "member", false))
	require.False(t, tc.handler.liveSubscriptionAllowed(ctx, cmd))
	require.False(t, tc.handler.liveEventVisible(ctx, nil, frame))
}

func TestLiveWebSocketAccountUsageRevocation(t *testing.T) {
	tc := NewStoreTestContext(t)
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	tc.handler.SetOrganizationService(org)
	tc.handler.broadcaster = events.NewBroadcaster()
	token, err := org.Invite(t.Context(), models.BootstrapUserID, "admin")
	require.NoError(t, err)
	user, err := org.Accept(t.Context(), token, "usage-admin", "long-password-value", "")
	require.NoError(t, err)
	e := echo.New()
	e.GET("/events/ws", func(c echo.Context) error {
		c.SetRequest(c.Request().WithContext(models.WithPrincipal(c.Request().Context(), user.Principal)))
		return tc.handler.LiveWebSocket(c)
	})
	server := httptest.NewServer(e)
	defer server.Close()
	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "account_usage", ID: "usage"})
	client.next(t, "usage", "subscribed")
	require.NoError(t, tc.stores.Organizations.ChangeMember(t.Context(), models.BootstrapUserID, user.UserID, "member", false))
	org.NotifyUser(user.UserID)
	client.next(t, "usage", "error")
	client.send(t, liveCommand{Op: "account_usage", ID: "denied"})
	client.next(t, "denied", "error")
}

func TestLiveWebSocketPaneCatalogs(t *testing.T) {
	tc, server := liveTestServer(t)
	h := tc.handler
	client := dialLive(t, server.URL)
	for _, id := range []string{"page", "left", "right"} {
		client.send(t, liveCommand{Op: "task_catalog", ID: id, TaskPane: id != "page"})
		client.next(t, id, "task_catalog")
	}
	// One socket must deliver live changes to both panes and the page.
	h.taskPreferences.notify(persistence.PreferenceUser(t.Context()), "")
	var ids []string
	for len(ids) < 3 {
		frame := client.nextAny(t)
		if frame.Event == "task_catalog" {
			ids = append(ids, frame.ID)
		}
	}
	require.ElementsMatch(t, []string{"page", "left", "right"}, ids)
	client.send(t, liveCommand{Op: "unsubscribe", ID: "left"})
	// Replacing the ordinary page catalog also confirms unsubscribe was processed.
	client.send(t, liveCommand{Op: "task_catalog", ID: "new-page"})
	client.next(t, "new-page", "task_catalog")
	h.taskPreferences.Lock()
	remaining := len(h.taskPreferences.watches)
	h.taskPreferences.Unlock()
	require.Equal(t, 2, remaining)
	h.taskPreferences.notify(persistence.PreferenceUser(t.Context()), "")
	client.next(t, "right", "task_catalog")
}

func TestLiveWebSocketProviderCatalogChanges(t *testing.T) {
	tc, server := liveTestServer(t)
	h, ctx := tc.handler, targetOwnerContext(t)
	repo := h.llmConfigRepo
	cfg := &models.LLMConfig{Name: "Personal", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, APIKey: "private-key", Model: "cached"}
	p, err := repo.CreateProviderConnection(ctx, cfg, cfg.Name)
	require.NoError(t, err)
	cached := []models.DiscoveredModel{{ID: "cached", Visible: true}}
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, cached, "live"))
	first, second := dialLive(t, server.URL), dialLive(t, server.URL)
	changed, _ := h.providerCatalogWatch()
	refresh := func(catalog []models.DiscoveredModel, failure error) {
		h.providerCatalogFetch = func(context.Context, models.LLMConfig) ([]models.DiscoveredModel, error) { return catalog, failure }
		current, err := repo.GetProviderConnection(ctx, p.ID)
		require.NoError(t, err)
		h.refreshProviderForAction(ctx, *current)
	}
	refresh(cached, nil)
	refresh(nil, fmt.Errorf("offline"))
	refresh(nil, nil) // persistence rejects empty catalogs
	select {
	case <-changed:
		t.Fatal("unchanged or failed discovery signalled a change")
	default:
	}
	refresh([]models.DiscoveredModel{{ID: "new", Visible: true}}, nil)
	_, revision := h.providerCatalogWatch()
	require.NotEmpty(t, revision)
	for _, client := range []*liveTestClient{first, second} {
		require.Equal(t, revision, client.next(t, "", "provider_models_updated").Data)
	}
}

func TestLiveWebSocketMissingTaskOnReconnect(t *testing.T) {
	tc, server := liveTestServer(t)
	project := createProject(t, tc.handler, "Reconnect")
	task := createTask(t, tc.handler, project.ID, "Open thread")
	cmd := liveCommand{Op: "live", ID: "thread", ProjectID: project.ID, TaskID: task.ID, TaskState: true}
	first := dialLive(t, server.URL)
	first.send(t, cmd)
	first.next(t, cmd.ID, "subscribed")
	first.conn.CloseNow()
	cmd.TaskProjectID = project.ID
	require.False(t, tc.handler.missingLiveTask(targetOwnerContext(t), cmd))
	require.NoError(t, tc.stores.Tasks.Delete(targetOwnerContext(t), task.ID))
	second := dialLive(t, server.URL)
	second.send(t, cmd)
	require.Equal(t, "task_not_found", second.next(t, cmd.ID, "error").Data)
	cmd.ProjectID = models.AllProjectsID
	second.send(t, cmd)
	require.Equal(t, "task_not_found", second.next(t, cmd.ID, "error").Data)
	cmd.ProjectID = "default"
	second.send(t, cmd)
	require.Equal(t, "subscription denied", second.next(t, cmd.ID, "error").Data)
	cmd.ProjectID = project.ID
	cmd.TaskProjectID = ""
	second.send(t, cmd)
	require.Equal(t, "subscription denied", second.next(t, cmd.ID, "error").Data)
	cmd.TaskID = ""
	second.send(t, cmd)
	second.next(t, cmd.ID, "subscribed")
}

func TestMissingLiveTaskRequiresProjectAccess(t *testing.T) {
	tc := NewStoreTestContext(t)
	tc.handler.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	project := createProject(t, tc.handler, "Restricted")
	cmd := liveCommand{Op: "live", TaskState: true, ProjectID: project.ID, TaskProjectID: project.ID, TaskID: "missing"}
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	require.True(t, tc.handler.missingLiveTask(ctx, cmd))
	require.False(t, tc.handler.missingLiveTask(models.WithPrincipal(ctx, models.Principal{UserID: "unknown"}), cmd))
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.False(t, tc.handler.missingLiveTask(cancelled, cmd))
}

func TestLiveWebSocketTaskOnlyKeepsProjectEventsSeparate(t *testing.T) {
	tc, server := liveTestServer(t)
	first := createRunningChatStreamExecution(t, tc, "")
	second := createRunningChatStreamExecution(t, tc, "")
	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "live", ID: "project", ProjectID: "default", TaskState: true})
	client.next(t, "project", "subscribed")
	for _, id := range []string{first.TaskID, second.TaskID} {
		client.send(t, liveCommand{Op: "live", ID: id, ProjectID: "default", TaskID: id, TaskOnly: true})
		client.next(t, id, "subscribed")
		require.Equal(t, 1, tc.handler.broadcaster.SubscriberCount())
		require.Equal(t, 1, tc.handler.chatBroadcaster.SubscriberCount())
		require.Eventually(t, func() bool { return tc.handler.fileChangeBroadcaster.SubscriberCount() == 1 }, time.Second, time.Millisecond)
		tc.handler.fileChangeBroadcaster.Publish(events.FileChangeEvent{Type: events.FileModified, TaskID: id})
		client.next(t, id, "file_modified")
		client.send(t, liveCommand{Op: "unsubscribe", ID: id})
	}
	require.Eventually(t, func() bool { return tc.handler.fileChangeBroadcaster.SubscriberCount() == 0 }, time.Second, time.Millisecond)
	tc.handler.chatBroadcaster.Publish(events.ChatEvent{Type: events.ChatNewMessage, ProjectID: "default", ExecID: second.ID})
	client.next(t, "project", "chat_new_message")
}

func TestLiveWebSocketOpenTaskSnapshots(t *testing.T) {
	tc, server := liveTestServer(t)
	task := tc.CreateTask("default").WithCategory(models.CategoryActive).WithStatus(models.StatusRunning).Build()
	agent, err := tc.llmConfigRepo.GetDefault(targetOwnerContext(t))
	require.NoError(t, err)
	exec := tc.CreateExecution(task.ID, agent.ID).WithPromptSent("socket prompt").Build()
	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "live", ID: "project", ProjectID: task.ProjectID, TaskState: true})
	client.next(t, "project", "subscribed")
	client.send(t, liveCommand{Op: "live", ID: "open", TaskOnly: true, Timing: true, ProjectID: task.ProjectID, TaskID: task.ID})
	client.next(t, "open", "subscribed")
	timing := client.next(t, "open", "task_timing").Data.(map[string]any)
	require.Equal(t, task.ID, timing["task_id"])
	require.Positive(t, timing["started"])
	require.InDelta(t, float64(time.Now().UnixMilli())-timing["started"].(float64), timing["elapsed_ms"], 3000)
	tc.handler.broadcaster.Publish(events.TaskEvent{Type: events.TaskThreadExecutionStarted, ProjectID: task.ProjectID, TaskID: task.ID, ExecID: exec.ID})
	client.next(t, "open", "task_timing")
	for mode, want := range map[string]string{"thread": "task-thread-view", "execution": exec.ID, "composer": "task-thread-form-primary-action", "queue": "pending-thread-inputs"} {
		client.send(t, liveCommand{ID: mode, Op: "task_snapshot", Mode: mode, ProjectID: task.ProjectID, TaskID: task.ID, ExecID: exec.ID})
		data := client.next(t, mode, "done").Data.(map[string]any)
		if mode == "execution" {
			require.Contains(t, data["html"], `id="task-thread-form-primary-action"`)
			state := data["state"].(map[string]any)
			require.Equal(t, string(task.Status), state["status"])
			require.NotEmpty(t, state["revision"])
			client.send(t, liveCommand{ID: "revision", Op: "task_snapshot", Mode: "revision", ProjectID: task.ProjectID, TaskID: task.ID, ExecID: exec.ID})
			revision := client.next(t, "revision", "done").Data.(map[string]any)
			require.NotContains(t, revision, "html")
			require.Equal(t, state, revision["state"])
		}
		if mode == "thread" {
			require.NotContains(t, data["html"], `id="task-message-input"`)
		}
		require.Contains(t, data["html"], want, mode)
	}
	for mode, role := range map[string]string{"thread": "task-thread-view--%x", "execution": "task-thread-form--%x-primary-action", "composer": "task-thread-form--%x-primary-action", "queue": "pending-thread-inputs--%x"} {
		id := "pane-" + mode
		client.send(t, liveCommand{ID: id, Op: "task_snapshot", Mode: mode, TaskPane: true, ProjectID: task.ProjectID, TaskID: task.ID, ExecID: exec.ID})
		html := client.next(t, id, "done").Data.(map[string]any)["html"]
		require.Contains(t, html, `id="`+fmt.Sprintf(role, task.ID)+`"`, mode)
		require.NotContains(t, html, `id="task-thread-form-primary-action"`, mode)
	}
	other := tc.CreateTask("default").WithTitle("Other").Build()
	client.send(t, liveCommand{ID: "foreign", Op: "task_snapshot", Mode: "execution", ProjectID: task.ProjectID, TaskID: other.ID, ExecID: exec.ID})
	client.next(t, "foreign", "error")
	client.send(t, liveCommand{ID: "wrong-project", Op: "task_snapshot", Mode: "thread", ProjectID: tc.CreateProject().Build().ID, TaskID: task.ID})
	client.next(t, "wrong-project", "error")
}

type snapshotOwnershipStore struct {
	persistence.TaskStore
}

func (s snapshotOwnershipStore) IsPageConversation(_ context.Context, id string) (bool, error) {
	if id == "unavailable" {
		return false, fmt.Errorf("temporary database failure")
	}
	return true, nil
}

func TestLiveWebSocketSnapshotOwnershipErrors(t *testing.T) {
	tc, server := liveTestServer(t)
	tc.handler.taskRepo = snapshotOwnershipStore{tc.handler.taskRepo}
	client := dialLive(t, server.URL)
	for id, want := range map[string]string{"unavailable": "task snapshot unavailable", "page": "access blocked"} {
		client.send(t, liveCommand{ID: id, Op: "task_snapshot", Mode: "thread", ProjectID: "default", TaskID: id})
		require.Equal(t, want, client.next(t, id, "error").Data)
	}
}

// Pause after the real display transaction commits so a worker can start
// while the socket is still preparing the queued execution fragment.
type delayedExecutionRead struct {
	persistence.ExecutionStore
	read   chan struct{}
	resume chan struct{}
}

func (r delayedExecutionRead) ListDisplayExecutions(ctx context.Context, project, task, before string, limit, budget int) ([]models.Execution, bool, error) {
	store := r.ExecutionStore.(interface {
		ListDisplayExecutions(context.Context, string, string, string, int, int) ([]models.Execution, bool, error)
	})
	rows, earlier, err := store.ListDisplayExecutions(ctx, project, task, before, limit, budget)
	if len(rows) > 0 && rows[0].Status == models.ExecQueued {
		select {
		case r.read <- struct{}{}:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
		select {
		case <-r.resume:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	return rows, earlier, err
}

func TestLiveWebSocketRunningDuringExecutionSnapshot(t *testing.T) {
	for _, test := range []struct {
		name    string
		kind    events.TaskEventType
		lagging bool
	}{
		{"execution", events.TaskThreadExecutionRunning, false},
		{"status", events.TaskStatusChanged, false},
		{"still queued on reread", events.TaskThreadExecutionRunning, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			kind := test.kind
			tc, server := liveTestServer(t)
			ctx := targetOwnerContext(t)
			task := tc.CreateTask("default").WithCategory(models.CategoryActive).WithStatus(models.StatusQueued).Build()
			agent, err := tc.llmConfigRepo.GetDefault(ctx)
			require.NoError(t, err)
			run := tc.CreateExecution(task.ID, agent.ID).WithPromptSent("test").WithStatus(models.ExecQueued).Build()
			other := tc.CreateTask("default").WithTitle("Independent execution").WithStatus(models.StatusRunning).Build()
			otherRun := tc.CreateExecution(other.ID, agent.ID).Build()
			store := delayedExecutionRead{tc.handler.execRepo, make(chan struct{}, 1), make(chan struct{})}
			tc.handler.execRepo = store
			client := dialLive(t, server.URL)
			client.send(t, liveCommand{Op: "live", ID: "project", ProjectID: task.ProjectID})
			client.next(t, "project", "subscribed")
			client.send(t, liveCommand{Op: "task_snapshot", Mode: "execution", ID: "start", TaskID: task.ID, ProjectID: task.ProjectID, ExecID: run.ID})
			select {
			case <-store.read:
			case <-time.After(3 * time.Second):
				t.Fatal("snapshot did not read queued execution")
			}
			// The blocked read must not serialize another execution on this socket.
			client.send(t, liveCommand{Op: "task_snapshot", Mode: "execution", ID: "other", TaskID: other.ID, ProjectID: other.ProjectID, ExecID: otherRun.ID})
			client.next(t, "other", "done")
			if !test.lagging {
				require.NoError(t, store.MarkRunning(ctx, run.ID))
				require.NoError(t, tc.taskRepo.UpdateStatus(ctx, task.ID, models.StatusRunning))
			}
			ev := events.TaskEvent{Type: kind, TaskID: task.ID, ProjectID: task.ProjectID}
			if kind == events.TaskThreadExecutionRunning {
				ev.ExecID = run.ID
			} else {
				ev.Status = string(models.StatusRunning)
			}
			tc.handler.broadcaster.Publish(ev)
			client.next(t, "project", string(kind))
			close(store.resume)
			if test.lagging {
				require.Equal(t, "task snapshot unavailable", client.next(t, "start", "error").Data)
				return
			}
			data := client.next(t, "start", "done").Data.(map[string]any)
			state := data["state"].(map[string]any)
			require.Equal(t, "running", state["expectedStatus"])
			require.Equal(t, "running", state["status"])
			require.Contains(t, data["html"], `id="streaming-message-`+run.ID+`"`)
		})
	}
}

func TestExecutionReadsScopeAndCleanup(t *testing.T) {
	var reads executionReads
	first, finishFirst := reads.begin(liveCommand{TaskID: "task", ExecID: "first"})
	second, finishSecond := reads.begin(liveCommand{TaskID: "task", ExecID: "second"})
	reads.beforeNotify(taskPatch{Tasks: map[string]liveTask{"task": {Status: models.StatusRunning, Execution: "second"}}})
	require.False(t, first.running)
	require.True(t, second.running)
	finishSecond()
	require.Len(t, reads.byTask["task"], 1)
	reads.beforeNotify(events.TaskEvent{Type: events.TaskThreadExecutionRunning, TaskID: "task", ExecID: "second"})
	require.False(t, first.running)
	finishFirst()
	require.Empty(t, reads.byTask)
}

type snapshotModelStore struct {
	persistence.LLMConfigStore
	reads int
}

func (s *snapshotModelStore) ListPickerOptions(context.Context) ([]models.LLMConfig, error) {
	s.reads++
	return []models.LLMConfig{{ID: "project-model"}}, nil
}

type snapshotProjectStore struct {
	persistence.ProjectStore
	reads int
}

func (s *snapshotProjectStore) GetDefaultAgentConfigID(context.Context, string) (*string, error) {
	s.reads++
	id := "project-model"
	return &id, nil
}

func TestTaskThreadSocketModelLookups(t *testing.T) {
	tc := NewStoreTestContext(t)
	task := tc.CreateTask("default").WithCategory(models.CategoryActive).Build()
	h := tc.handler
	options := &snapshotModelStore{LLMConfigStore: h.llmConfigRepo}
	projects := &snapshotProjectStore{ProjectStore: h.projectRepo}
	h.llmConfigRepo, h.projectRepo = options, projects
	ctx := context.Background()
	explicit := "explicit-model"
	for _, test := range []struct {
		model *string
		want  string
		reads int
	}{
		{&explicit, explicit, 0},
		{nil, "project-model", 1},
	} {
		t.Run(test.want, func(t *testing.T) {
			options.reads, projects.reads = 0, 0
			task.AgentID = test.model
			view := h.taskThreadComponent(ctx, task, nil, false, 10, threadRenderOptions{snapshot: true, keepComposer: true})
			var html strings.Builder
			require.NoError(t, view.Render(ctx, &html))
			require.Contains(t, html.String(), `data-task-agent="`+test.want+`"`)
			require.Equal(t, test.reads, options.reads)
			require.Equal(t, test.reads, projects.reads)
		})
	}
}

func TestAccountUsageDeliveryOrganization(t *testing.T) {
	tc := NewStoreTestContext(t)
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	tc.handler.SetOrganizationService(org)
	require.NoError(t, tc.stores.Fixtures.SeedOrganizationOwner(t.Context(), "other", models.BootstrapUserID))
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "other"})
	frame := liveFrame{subscription: &liveSubscription{command: liveCommand{Op: "account_usage"}}, Data: events.TaskEvent{Type: events.AccountUsageUpdated, AudienceOrgID: "other"}}
	require.True(t, tc.handler.liveEventVisible(ctx, nil, frame))
	require.False(t, tc.handler.liveEventVisible(models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}), nil, frame))
	frame.Data = events.TaskEvent{Type: events.AccountUsageUpdated, AudienceOrgID: models.DefaultOrgID}
	require.False(t, tc.handler.liveEventVisible(ctx, nil, frame))
}

func TestLiveWebSocketWorkerCapacity(t *testing.T) {
	tc, server := liveTestServer(t)
	require.NoError(t, tc.stores.Organizations.InitializeServerAdmin(t.Context(), true))
	project := createProject(t, tc.handler, "Live workers")
	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "worker_capacity", ID: "workers"})
	client.next(t, "workers", "subscribed")
	read := func() string { return client.next(t, "workers", "worker_capacity").Data.(string) }
	require.Contains(t, read(), "0 / ∞ running")
	require.True(t, tc.handler.workerSvc.TryAcquireProjectSlot(project.ID))
	require.Contains(t, read(), "1 / ∞ running")
	tc.handler.workerSvc.ReleaseProjectSlot(project.ID)
	require.Contains(t, read(), "0 / ∞ running")
	assertCode(t, htmxPost(tc.echo, "/workers", map[string][]string{"max_workers": {"3"}}), http.StatusOK)
	require.Contains(t, read(), "0 / 3 running")
	assertCode(t, htmxPost(tc.echo, "/workers/projects/"+project.ID+"/limit", map[string][]string{"max_workers": {"2"}}), http.StatusOK)
	require.Contains(t, read(), `data-unit="running">0 / 2</td>`)
	task := createTask(t, tc.handler, project.ID, "Pending")
	tc.handler.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: project.ID, TaskID: task.ID})
	require.Contains(t, read(), `data-unit="queued">1</td>`)
	require.NoError(t, tc.stores.Tasks.Delete(targetOwnerContext(t), task.ID))
	tc.handler.broadcaster.Publish(events.TaskEvent{Type: events.TaskDeleted, ProjectID: project.ID, TaskID: task.ID})
	require.NotContains(t, read(), `data-unit="queued">1</td>`)
	client.send(t, liveCommand{Op: "unsubscribe", ID: "workers"})
	require.Eventually(t, func() bool { return tc.handler.broadcaster.SubscriberCount() == 0 }, time.Second, 10*time.Millisecond)
	client.conn.CloseNow()
	require.True(t, tc.handler.workerSvc.TryAcquireProjectSlot(project.ID))
	defer tc.handler.workerSvc.ReleaseProjectSlot(project.ID)
	reconnected := dialLive(t, server.URL)
	reconnected.send(t, liveCommand{Op: "worker_capacity", ID: "workers"})
	require.Contains(t, reconnected.next(t, "workers", "worker_capacity").Data, "1 / 3 running")
}

func TestWorkerCapacitySubscriptionRequiresServerAdmin(t *testing.T) {
	tc := NewStoreTestContext(t)
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	tc.handler.SetOrganizationService(org)
	require.NoError(t, org.Bootstrap(t.Context(), "alice", "alice-password-long", true))
	token, err := org.Invite(t.Context(), models.BootstrapUserID, "admin")
	require.NoError(t, err)
	user, err := org.Accept(t.Context(), token, "capacity-admin", "long-password-value", "")
	require.NoError(t, err)
	ctx := models.WithPrincipal(t.Context(), user.Principal)
	cmd := liveCommand{Op: "worker_capacity"}
	require.False(t, tc.handler.liveSubscriptionAllowed(ctx, cmd))
	require.NoError(t, org.Store.SetServerAdmin(t.Context(), models.BootstrapUserID, user.UserID, true))
	require.True(t, tc.handler.liveSubscriptionAllowed(ctx, cmd))
	require.NoError(t, org.Store.SetServerAdmin(t.Context(), models.BootstrapUserID, user.UserID, false))
	require.False(t, tc.handler.liveSubscriptionAllowed(ctx, cmd))
}

type pendingRemoteProjectStore struct {
	persistence.ProjectStore
	remoteID string
	started  chan struct{}
	result   chan *models.Project
}

func (s *pendingRemoteProjectStore) GetByID(ctx context.Context, id string) (*models.Project, error) {
	if id != s.remoteID {
		return s.ProjectStore.GetByID(ctx, id)
	}
	close(s.started)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case project := <-s.result:
		return project, nil
	}
}

func TestLiveWebSocketRemoteProjectDoesNotBlockLocalOpen(t *testing.T) {
	for _, outcome := range []string{"accepted", "denied", "cancelled"} {
		t.Run(outcome, func(t *testing.T) {
			tc, server := liveTestServer(t)
			task := tc.CreateTask("default").Build()
			store := &pendingRemoteProjectStore{tc.handler.projectRepo, "r-0123456789abcdef-project", make(chan struct{}), make(chan *models.Project, 1)}
			tc.handler.projectRepo = store
			client := dialLive(t, server.URL)
			client.send(t, liveCommand{Op: "live", ID: "background", ProjectID: store.remoteID})
			select {
			case <-store.started:
			case <-time.After(5 * time.Second):
				t.Fatal("remote lookup never started")
			}
			// The local snapshot must finish before the remote lookup is released.
			client.send(t, liveCommand{Op: "task_snapshot", ID: "worker", Mode: "open", TaskPane: true, ProjectID: task.ProjectID, TaskID: task.ID})
			client.next(t, "worker", "done")
			switch outcome {
			case "accepted":
				store.result <- &models.Project{ID: store.remoteID}
				client.next(t, "background", "subscribed")
			case "denied":
				store.result <- nil
				require.Equal(t, "subscription denied", client.next(t, "background", "error").Data)
			case "cancelled":
				client.send(t, liveCommand{Op: "unsubscribe", ID: "background"})
				client.send(t, liveCommand{Op: "live", ID: "background", ProjectID: task.ProjectID})
				client.next(t, "background", "subscribed")
			}
		})
	}
}

func TestLiveWebSocketOrganizationAlerts(t *testing.T) {
	tc, server := liveTestServer(t)
	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "live", ID: "org-alerts", ProjectID: "default", AlertBadge: true})
	client.next(t, "org-alerts", "subscribed")
	b := tc.handler.broadcaster
	b.PublishOrganizationAlertsChanged("different-org", "")
	b.PublishOrganizationAlertsChanged(models.DefaultOrgID, "different-user")
	b.PublishOrganizationAlertsChanged(models.DefaultOrgID, "")
	b.Publish(events.TaskEvent{Type: events.AlertCreated, ProjectID: "default", AlertID: "barrier"})
	first := client.next(t, "org-alerts", string(events.AlertCreated))
	data, err := json.Marshal(first.Data)
	require.NoError(t, err)
	require.JSONEq(t, `{"project_id":"default"}`, string(data))
	last := client.next(t, "org-alerts", string(events.AlertCreated))
	data, err = json.Marshal(last.Data)
	require.NoError(t, err)
	require.Contains(t, string(data), "barrier")
}
