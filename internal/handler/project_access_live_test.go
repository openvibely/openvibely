package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestProjectAccessWebSocketRevokesOnlyDeniedSubscription(t *testing.T) {
	tc, e := organizationTestApp(t, true)
	tc.handler.computerSvc = service.NewProjectComputerService(tc.handler.projectRepo, liveComputerFixture{})
	tc.handler.broadcaster = events.NewBroadcaster()
	access := service.NewProjectAccessService(tc.stores.ProjectAccess)
	tc.handler.SetProjectAccessService(access)
	ctx, cancel := context.WithTimeout(targetOwnerContext(t), 10*time.Second)
	defer cancel()
	org := tc.handler.organizationSvc
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	bob, err := org.Accept(ctx, invite, "bob", "bob-password-long", "")
	require.NoError(t, err)
	token, err := org.NewSession(ctx, bob.UserID, time.Hour)
	require.NoError(t, err)
	project := &models.Project{Name: "Restricted live fixture"}
	require.NoError(t, tc.stores.Projects.Create(ctx, project))
	policy, err := tc.stores.ProjectAccess.Get(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), project.ID)
	require.NoError(t, err)
	policy.Visibility = "private"
	require.NoError(t, tc.stores.ProjectAccess.Update(ctx, models.BootstrapUserID, *policy))
	ownerCtx := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	require.NoError(t, access.SetMember(ownerCtx, project.ID, bob.UserID, "viewer"))
	require.NoError(t, access.SetMember(ownerCtx, "default", bob.UserID, "viewer"))
	server := httptest.NewServer(e)
	defer server.Close()
	conn, _, err := websocket.Dial(ctx, strings.Replace(server.URL, "http", "ws", 1)+"/events/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {server.URL}, "Cookie": {auth.DefaultCookieName + "=" + token}}})
	require.NoError(t, err)
	defer conn.CloseNow()
	next := func(id, event string) {
		t.Helper()
		for {
			var frame liveFrame
			require.NoError(t, wsjson.Read(ctx, conn, &frame))
			if frame.ID == id {
				require.Equal(t, event, frame.Event)
				return
			}
		}
	}
	next("", "ready")
	task := createTask(t, tc.handler, project.ID, "Protected task", func(tk *models.Task) { tk.Category = models.CategoryBacklog })
	require.NoError(t, wsjson.Write(ctx, conn, liveCommand{Op: "ui", ID: "ui-1", Mode: "property", TaskID: task.ID, ProjectID: project.ID, Fields: url.Values{"field": {"priority"}, "value": {"4"}}}))
	for {
		var frame liveFrame
		require.NoError(t, wsjson.Read(ctx, conn, &frame))
		if frame.ID != "ui-1" {
			continue
		}
		require.Equal(t, "ui_result", frame.Event)
		require.Equal(t, float64(403), frame.Data.(map[string]any)["status"], "%+v", frame)
		break
	}

	require.NoError(t, wsjson.Write(ctx, conn, liveCommand{Op: "live", ID: "private", ProjectID: project.ID}))
	next("private", "subscribed")
	require.NoError(t, wsjson.Write(ctx, conn, liveCommand{Op: "live", ID: "shared", ProjectID: "default"}))
	next("shared", "subscribed")

	require.NoError(t, wsjson.Write(ctx, conn, liveCommand{Op: "computer", ID: "computer-denied", ProjectID: project.ID}))
	next("computer-denied", "error")
	require.NoError(t, access.SetMember(ownerCtx, project.ID, bob.UserID, "editor"))
	require.NoError(t, wsjson.Write(ctx, conn, liveCommand{Op: "computer", ID: "computer", ProjectID: project.ID}))
	next("computer", "subscribed")
	next("computer", "computer_status")
	require.NoError(t, access.SetMember(ownerCtx, project.ID, bob.UserID, "viewer"))
	next("computer", "error")
	require.NoError(t, access.SetMember(ownerCtx, project.ID, bob.UserID, ""))
	next("private", "error")
	// The same socket remains usable for accessible projects.
	require.NoError(t, wsjson.Write(ctx, conn, liveCommand{Op: "live", ID: "still-shared", ProjectID: "default"}))
	next("still-shared", "subscribed")
	require.NoError(t, wsjson.Write(ctx, conn, liveCommand{Op: "execution", ID: "replay", ProjectID: project.ID, ExecID: "any-execution", Offset: 0}))
	next("replay", "error")
}

func TestProjectAccessChangeEndsOnlyThatUsersSubscriptions(t *testing.T) {
	tc, e := organizationTestApp(t, true)
	tc.handler.broadcaster = events.NewBroadcaster()
	tc.handler.chatBroadcaster = events.NewChatBroadcaster()
	access := service.NewProjectAccessService(tc.stores.ProjectAccess)
	tc.handler.SetProjectAccessService(access)
	ctx, cancel := context.WithTimeout(targetOwnerContext(t), 10*time.Second)
	defer cancel()
	org := tc.handler.organizationSvc
	ownerCtx := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	project := &models.Project{Name: "Shared live fixture"}
	require.NoError(t, tc.stores.Projects.Create(ctx, project))
	policy, err := tc.stores.ProjectAccess.Get(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), project.ID)
	require.NoError(t, err)
	policy.Visibility = "private"
	require.NoError(t, tc.stores.ProjectAccess.Update(ctx, models.BootstrapUserID, *policy))
	server := httptest.NewServer(e)
	defer server.Close()
	type client struct {
		conn  *websocket.Conn
		token string
	}
	dial := func(name string) client {
		invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
		require.NoError(t, err)
		user, err := org.Accept(ctx, invite, name, name+"-password-long", "")
		require.NoError(t, err)
		require.NoError(t, access.SetMember(ownerCtx, project.ID, user.UserID, "viewer"))
		token, err := org.NewSession(ctx, user.UserID, time.Hour)
		require.NoError(t, err)
		conn, _, err := websocket.Dial(ctx, strings.Replace(server.URL, "http", "ws", 1)+"/events/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {server.URL}, "Cookie": {auth.DefaultCookieName + "=" + token}}})
		require.NoError(t, err)
		t.Cleanup(func() { conn.CloseNow() })
		return client{conn: conn, token: token}
	}
	next := func(c client, id string) liveFrame {
		t.Helper()
		for {
			var frame liveFrame
			require.NoError(t, wsjson.Read(ctx, c.conn, &frame))
			if frame.ID == id {
				return frame
			}
		}
	}
	bob, carol := dial("bob"), dial("carol")
	for _, c := range []client{bob, carol} {
		require.Equal(t, "ready", next(c, "").Event)
		require.NoError(t, wsjson.Write(ctx, c.conn, liveCommand{Op: "live", ID: "watch", ProjectID: project.ID}))
		require.Equal(t, "subscribed", next(c, "watch").Event)
	}
	_, err = actClearChat(tc.handler, ownerCtx, project.ID)
	require.NoError(t, err)
	for _, c := range []client{bob, carol} {
		frame := next(c, "watch")
		require.Equal(t, string(events.ChatHistoryCleared), frame.Event)
		require.Equal(t, models.BootstrapUserID, frame.Data.(map[string]any)["actor_user_id"])
	}
	bobUser, err := org.Session(ctx, bob.token)
	require.NoError(t, err)
	require.NoError(t, access.SetMember(ownerCtx, project.ID, bobUser.UserID, ""))
	denied := next(bob, "watch")
	require.Equal(t, "error", denied.Event)
	require.Equal(t, "access blocked", denied.Data)
	require.NoError(t, wsjson.Write(ctx, bob.conn, liveCommand{Op: "live", ID: "again", ProjectID: project.ID}))
	require.Equal(t, "error", next(bob, "again").Event, "a removed user cannot subscribe again")

	// Carol's subscription is untouched: a broadcast still reaches her.
	tc.handler.broadcaster.Publish(events.TaskEvent{ActorUserID: models.BootstrapUserID, Type: events.TaskStatusChanged, ProjectID: project.ID, TaskID: "still-visible"})
	frame := next(carol, "watch")
	require.Equal(t, string(events.TaskStatusChanged), frame.Event)
	require.Equal(t, models.BootstrapUserID, frame.Data.(map[string]any)["actor_user_id"])

	// Logout closes that user's socket.
	require.NoError(t, org.Logout(ctx, carol.token))
	readCtx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	for {
		var f liveFrame
		if err := wsjson.Read(readCtx, carol.conn, &f); err != nil {
			require.NoError(t, readCtx.Err(), "logout must close the socket, not wait for a timeout")
			break
		}
	}
}

func TestLiveFramesDoNoAccessQueries(t *testing.T) {
	tc, e := organizationTestApp(t, true)
	sessions := &countingSessionStore{OrganizationStore: tc.handler.organizationSvc.Store}
	tc.handler.organizationSvc.Store = sessions
	tc.handler.broadcaster = events.NewBroadcaster()
	counting := &countingAccessStore{ProjectAccessStore: tc.stores.ProjectAccess}
	tc.handler.SetProjectAccessService(service.NewProjectAccessService(counting))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	token, err := tc.handler.organizationSvc.NewSession(ctx, models.BootstrapUserID, time.Hour)
	require.NoError(t, err)
	server := httptest.NewServer(e)
	defer server.Close()
	conn, _, err := websocket.Dial(ctx, strings.Replace(server.URL, "http", "ws", 1)+"/events/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {server.URL}, "Cookie": {auth.DefaultCookieName + "=" + token}}})
	require.NoError(t, err)
	defer conn.CloseNow()
	read := func(id string) liveFrame {
		for {
			var frame liveFrame
			require.NoError(t, wsjson.Read(ctx, conn, &frame))
			if frame.ID == id {
				return frame
			}
		}
	}
	read("")
	require.NoError(t, wsjson.Write(ctx, conn, liveCommand{Op: "live", ID: "all", ProjectID: models.AllProjectsID}))
	require.Equal(t, "subscribed", read("all").Event)
	tc.handler.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: "default", TaskID: "first"})
	read("all")
	before := counting.roles.Load()
	sessionBefore := sessions.calls.Load()
	for i := 0; i < 20; i++ {
		tc.handler.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: "default", TaskID: "next"})
		read("all")
	}
	// Cross the removed one-second authorization tick too.
	timer := time.NewTimer(1200 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.Equal(t, before, counting.roles.Load(), "frames and idle ticks must not recheck access")
	require.Equal(t, sessionBefore, sessions.calls.Load(), "frames must not reload the session")
}

type countingAccessStore struct {
	persistence.ProjectAccessStore
	roles atomic.Int64
}

func (s *countingAccessStore) Role(ctx context.Context, userID, projectID string) (string, error) {
	s.roles.Add(1)
	return s.ProjectAccessStore.Role(ctx, userID, projectID)
}

type countingSessionStore struct {
	persistence.OrganizationStore
	calls atomic.Int64
}

func (s *countingSessionStore) SessionUser(ctx context.Context, hash string, now int64) (*models.OrgUser, error) {
	s.calls.Add(1)
	return s.OrganizationStore.SessionUser(ctx, hash, now)
}

func TestDisabledUserLiveConnectionCloses(t *testing.T) {
	tc, e := organizationTestApp(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	org := tc.handler.organizationSvc
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "disable-live", "long-password-value", "")
	require.NoError(t, err)
	token, err := org.NewSession(ctx, user.UserID, time.Hour)
	require.NoError(t, err)
	server := httptest.NewServer(e)
	defer server.Close()
	conn, _, err := websocket.Dial(ctx, strings.Replace(server.URL, "http", "ws", 1)+"/events/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {server.URL}, "Cookie": {auth.DefaultCookieName + "=" + token}}})
	require.NoError(t, err)
	defer conn.CloseNow()
	var frame liveFrame
	require.NoError(t, wsjson.Read(ctx, conn, &frame))
	require.Equal(t, "ready", frame.Event)
	require.NoError(t, org.Store.ChangeMember(ctx, models.BootstrapUserID, user.UserID, "member", true))
	org.NotifyUser(user.UserID)
	for wsjson.Read(ctx, conn, &frame) == nil {
	}
	require.NoError(t, ctx.Err(), "disabled account should close immediately")
}

func TestPromptRequestCannotExpandLiveVisibility(t *testing.T) {
	tc, e := organizationTestApp(t, true)
	h := tc.handler
	h.broadcaster = events.NewBroadcaster()
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	ctx, cancel := context.WithTimeout(targetOwnerContext(t), 10*time.Second)
	defer cancel()
	project := &models.Project{Name: "Private prompt scope"}
	require.NoError(t, tc.stores.Projects.Create(ctx, project))
	policy, err := tc.stores.ProjectAccess.Get(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), project.ID)
	require.NoError(t, err)
	policy.Visibility = "private"
	require.NoError(t, tc.stores.ProjectAccess.Update(ctx, models.BootstrapUserID, *policy))
	invite, err := h.organizationSvc.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := h.organizationSvc.Accept(ctx, invite, "prompt-reader", "long-prompt-password", "")
	require.NoError(t, err)
	public := &models.Project{Name: "Visible prompt scope"}
	require.NoError(t, tc.stores.Projects.Create(ctx, public))
	ownerCtx := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	require.NoError(t, h.projectAccessSvc.SetMember(ownerCtx, public.ID, user.UserID, "viewer"))
	token, err := h.organizationSvc.NewSession(ctx, user.UserID, time.Hour)
	require.NoError(t, err)
	server := httptest.NewServer(e)
	defer server.Close()
	conn, _, err := websocket.Dial(ctx, strings.Replace(server.URL, "http", "ws", 1)+"/events/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {server.URL}, "Cookie": {auth.DefaultCookieName + "=" + token}}})
	require.NoError(t, err)
	defer conn.CloseNow()
	read := func(id string) liveFrame {
		t.Helper()
		for {
			var f liveFrame
			require.NoError(t, wsjson.Read(ctx, conn, &f))
			if f.ID == id {
				return f
			}
		}
	}
	read("")
	require.NoError(t, wsjson.Write(ctx, conn, liveCommand{Op: "live", ID: "all", ProjectID: models.AllProjectsID}))
	require.Equal(t, "subscribed", read("all").Event)
	require.NoError(t, wsjson.Write(ctx, conn, liveCommand{Op: "prompt_navigation", ID: "denied", ProjectID: project.ID, Mode: "index"}))
	require.Equal(t, "error", read("denied").Event)
	h.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: project.ID, TaskID: "secret"})
	h.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: public.ID, TaskID: "visible"})
	frame := read("all")
	data, ok := frame.Data.(map[string]any)
	require.True(t, ok)
	require.Equal(t, "visible", data["task_id"], "denied read must not authorize unrelated notifications")
}

func TestLiveEventActorsLocalAndRemote(t *testing.T) {
	tc, _ := organizationTestApp(t, true)
	h := tc.handler
	h.broadcaster = events.NewBroadcaster()
	h.chatBroadcaster = events.NewChatBroadcaster()
	access := service.NewProjectAccessService(tc.stores.ProjectAccess)
	h.SetProjectAccessService(access)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	invite, err := h.organizationSvc.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	bob, err := h.organizationSvc.Accept(ctx, invite, "bob", "bob-password-long", "")
	require.NoError(t, err)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, Role: "owner"})
	member := models.WithPrincipal(ctx, bob.Principal)
	project := createProject(t, h, "Actor fixture")
	require.NoError(t, access.SetMember(owner, project.ID, bob.UserID, "editor"))
	task := createTask(t, h, project.ID, "Actor fixture", backlog)
	tasks, err := h.broadcaster.SubscribeProject(project.ID)
	require.NoError(t, err)
	defer h.broadcaster.Unsubscribe(tasks)
	chats, err := h.chatBroadcaster.SubscribeProject(project.ID)
	require.NoError(t, err)
	defer h.chatBroadcaster.Unsubscribe(chats)
	args := taskChainArgs{TaskRef: TaskRef{TaskID: task.ID, ProjectID: project.ID}}
	for _, remote := range []bool{false, true} {
		for _, actor := range []context.Context{owner, member} {
			p, _ := models.PrincipalFromContext(actor)
			args.Form = chainForm{Enabled: p.UserID == models.BootstrapUserID, Trigger: "on_completion"}
			if remote {
				_, res := runAction[*models.Task](t, h, actor, "task.chain", args)
				requireOK(t, res)
				_, res = runAction[struct{}](t, h, actor, "chat.clear", project.ID)
				requireOK(t, res)
			} else {
				_, err := actTaskChain(h, actor, args)
				require.NoError(t, err)
				_, err = actClearChat(h, actor, project.ID)
				require.NoError(t, err)
			}
			select {
			case ev := <-tasks:
				require.Equal(t, events.TaskChainChanged, ev.Type)
				require.Equal(t, p.UserID, ev.ActorUserID)
			case <-ctx.Done():
				t.Fatal("missing task event")
			}
			select {
			case ev := <-chats:
				require.Equal(t, events.ChatHistoryCleared, ev.Type)
				require.Equal(t, p.UserID, ev.ActorUserID)
			case <-ctx.Done():
				t.Fatal("missing chat event")
			}
		}
	}
	require.NoError(t, access.SetMember(owner, project.ID, bob.UserID, ""))
	_, res := runAction[struct{}](t, h, member, "chat.clear", project.ID)
	require.NotEmpty(t, res.Code)
	require.Empty(t, chats)
	// Queued work retains the original sender; a system input can run with the
	// same permissions without being presented as a message from that user.
	for _, source := range []string{models.TaskOriginWeb, models.TaskOriginSystemAgent} {
		h.publishThreadInputQueuedEvents([]models.ThreadInput{{ProjectID: project.ID, Scope: models.ThreadInputScopeChat, Source: source, AuthorUserID: models.BootstrapUserID}})
		select {
		case ev := <-chats:
			if source == models.TaskOriginWeb {
				require.Equal(t, models.BootstrapUserID, ev.ActorUserID)
			} else {
				require.Empty(t, ev.ActorUserID)
			}
		case <-ctx.Done():
			t.Fatal("missing queued event")
		}
	}
}
