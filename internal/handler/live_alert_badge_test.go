package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestLiveAlertBadge(t *testing.T) {
	h, e, _, stores := setupTestHandlerWithStores(t)
	h.broadcaster = events.NewBroadcaster()
	h.alertSvc = service.NewAlertService(stores.Alerts, h.broadcaster)
	p := createProject(t, h, "Badge")
	other := createProject(t, h, "Other")
	createAlert(t, h, other.ID, "Elsewhere")
	a := createAlert(t, h, p.ID, "First")
	server := httptest.NewServer(e)
	defer server.Close()
	connect := func() *liveTestClient {
		c := dialLive(t, server.URL)
		c.send(t, liveCommand{Op: "live", ID: "sidebar", ProjectID: p.ID, AlertBadge: true})
		c.next(t, "sidebar", "subscribed")
		return c
	}
	c := connect()
	want := func(n int) { t.Helper(); require.EqualValues(t, n, c.next(t, "sidebar", "alert_count").Data) }
	want(1)
	b := createAlert(t, h, p.ID, "Second")
	want(2)
	require.NoError(t, h.alertSvc.MarkRead(targetOwnerContext(t), p.ID, a.ID))
	want(1)
	require.NoError(t, h.alertSvc.Delete(targetOwnerContext(t), p.ID, b.ID))
	want(0)
	c.conn.CloseNow()
	createAlert(t, h, p.ID, "Offline")
	c = connect()
	want(1)
	require.NoError(t, h.alertSvc.MarkAllRead(targetOwnerContext(t), p.ID))
	want(0)
}

func TestBrowserFunctional_LiveAlertBadgeInChrome(t *testing.T) {
	chrome := findChromeForBrowserTest(t)
	if chrome == "" || testing.Short() {
		t.Skip("Chrome regression")
	}
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: b})
	h := env.Handler
	h.alertSvc = service.NewAlertService(env.AlertRepo, b)
	other := createProject(t, h, "Second")
	createAlert(t, h, other.ID, "Other")
	createAlert(t, h, other.ID, "Another")
	a := createAlert(t, h, "default", "First")
	env.Echo.POST("/test-alert", func(c echo.Context) error {
		return h.alertSvc.Create(c.Request().Context(), &models.Alert{ProjectID: "default", Title: "New", Type: models.AlertTaskFailed, Severity: models.SeverityError, Message: "New"})
	})
	runner := fmt.Sprintf(`<script>window.addEventListener('load',async()=>{
 const wait=async value=>{for(let i=0;i<200;i++){if(document.getElementById('alert-badge')?.textContent.trim()===value)return;await new Promise(r=>setTimeout(r,25))}throw Error('expected count '+value)};
 let result='pass';try{
 await wait('1');
 await fetch('/alerts/'+%q+'/read?project_id=default',{method:'POST',headers:{'HX-Request':'true'}});await wait('');
 await fetch('/test-alert',{method:'POST'});await wait('1');
 const select=document.getElementById('project-selector');select.value=%q;select.dispatchEvent(new Event('change'));await wait('2');
 }catch(e){result=String(e)}
 await fetch('/browser-result',{method:'POST',body:result});
 });</script>`, a.ID, other.ID)
	runLiveBoardBrowser(t, chrome, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/alerts/unread-count" {
			t.Error("unexpected HTTP badge refresh")
		}
		env.Echo.ServeHTTP(w, r)
	}), "default", runner)
}

func TestLiveAlertBadgeGrouped(t *testing.T) {
	viewer, e := setupHubHandler(t)
	viewer.broadcaster = events.NewBroadcaster()
	viewer.remoteHub().OnTask = viewer.broadcaster.Publish
	b := events.NewBroadcaster()
	srv, _, owner := fakeRemoteOV(t, "secret", teststores.WithBroadcaster(b))
	owner.broadcaster = b
	local := createProject(t, viewer, "Local")
	project := createProject(t, owner, "Remote")
	const repo = "https://github.com/acme/badge.git"
	setRepoURL(t, viewer, local.ID, repo)
	setRepoURL(t, owner, project.ID, repo)
	createAlert(t, viewer, local.ID, "Local")
	createAlert(t, owner, project.ID, "Remote")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Owner"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	user := models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}
	ctx := models.WithPrincipal(t.Context(), user)
	var scope string
	require.Eventually(t, func() bool {
		scope = viewer.sharedTabOf(ctx, local.ID)
		return len(viewer.sharedProjects(ctx, viewer.remoteServerGroups(ctx))) == 1 && scope != "" && owner.broadcaster.SubscriberCount() > 0
	}, 5*time.Second, 20*time.Millisecond)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.ServeHTTP(w, r.WithContext(models.WithPrincipal(r.Context(), user)))
	}))
	defer server.Close()
	c := dialLive(t, server.URL)
	c.send(t, liveCommand{Op: "live", ID: "group", ProjectID: scope, AlertBadge: true})
	c.next(t, "group", "subscribed")
	require.EqualValues(t, 2, c.next(t, "group", "alert_count").Data)
	a := createAlert(t, owner, project.ID, "More")
	owner.broadcaster.Publish(events.TaskEvent{Type: events.AlertCreated, ProjectID: project.ID, AlertID: a.ID})
	require.EqualValues(t, 3, c.next(t, "group", "alert_count").Data)
	mention := &models.Task{ProjectID: project.ID, Title: "Remote review", Prompt: "[local](ov://user/local-owner)", Category: models.CategoryActive, Status: models.StatusPending}
	require.NoError(t, owner.remoteExecutor.Stores.Tasks.Create(ctx, mention))
	data := c.next(t, "group", "mention_toast").Data.(map[string]any)
	sid := savedServerID(t, viewer)
	require.Equal(t, remoteid.ID(sid, project.ID), data["project_id"])
	require.Equal(t, remoteid.ID(sid, mention.ID), data["task_id"])
	for _, following := range []bool{true, false} {
		if !following {
			require.NoError(t, owner.remoteExecutor.Stores.Alerts.SetTaskSubscribed(ctx, mention.ID, false))
		}
		b.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: project.ID, TaskID: mention.ID, Status: "completed"})
		status := c.next(t, "group", "task_status_changed").Data.(map[string]any)
		require.Equal(t, following, status["show_task_toast"] == true)
	}
}

func TestBrowserFunctional_LiveMentionToastInChrome(t *testing.T) {
	chrome := findChromeForBrowserTest(t)
	if chrome == "" || testing.Short() {
		t.Skip("Chrome regression")
	}
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: b})
	env.Handler.alertSvc = service.NewAlertService(env.AlertRepo, b)
	owner := models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}
	ctx := models.WithPrincipal(t.Context(), owner)
	task := &models.Task{ProjectID: "default", Title: "Fix login", Prompt: "[local](ov://user/local-owner) please review", Category: models.CategoryActive, Status: models.StatusPending}
	env.Echo.POST("/test-mention", func(c echo.Context) error {
		if err := stores.Stores.Tasks.Create(models.WithPrincipal(ctx, models.Principal{UserID: owner.UserID, Username: "Alice"}), task); err != nil {
			return err
		}
		for range 2 {
			b.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: task.ProjectID, TaskID: task.ID})
		}
		return c.String(200, task.ID)
	})
	runner := `<script>window.addEventListener('load',async()=>{
 const wait=async f=>{for(let i=0;i<250;i++){if(f())return;await new Promise(r=>setTimeout(r,25))}throw Error('timeout: '+document.getElementById('alert-badge')?.textContent+' '+document.querySelector('.toast-notification')?.textContent)};
 let result='pass';try{
 await wait(()=>window._sidebarSSE && document.querySelector('#alert-badge .badge'));
 if(document.querySelector('[data-toast-key^="mention:"]'))throw Error('replayed old mention');
 const id=await (await fetch('/test-mention',{method:'POST'})).text();
 const selector='[data-toast-key^="mention:"]';
 await wait(()=>document.querySelector(selector)&&document.getElementById('alert-badge').textContent.trim()==='2');
 const toast=document.querySelector(selector);
 if(!toast.textContent.includes('Alice mentioned you in Fix login')||document.querySelectorAll(selector).length!==1)throw Error('wrong toast '+toast.textContent);
 toast.click();await wait(()=>location.pathname==='/tasks/'+id && new URLSearchParams(location.search).get('project_id')==='default');
 }catch(e){result=String(e)}
 await fetch('/browser-result',{method:'POST',body:result});
 });</script>`
	old := &models.Task{ProjectID: "default", Title: "Old", Prompt: "[local](ov://user/local-owner)", Category: models.CategoryActive, Status: models.StatusPending}
	require.NoError(t, stores.Stores.Tasks.Create(ctx, old))
	runLiveBoardBrowser(t, chrome, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.Echo.ServeHTTP(w, r.WithContext(models.WithPrincipal(r.Context(), owner)))
	}), "default", runner)
}

func TestLiveMentionToastAudience(t *testing.T) {
	b := events.NewBroadcaster()
	h, app, _, stores := setupTestHandlerWithStores(t, teststores.WithBroadcaster(b))
	h.broadcaster = b
	org := service.NewOrganizationService(stores.Organizations, "secret")
	p := createProject(t, h, "Mentions")
	token, err := org.Invite(t.Context(), models.BootstrapUserID, "member")
	require.NoError(t, err)
	member, err := org.Accept(t.Context(), token, "recipient", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, stores.ProjectAccess.SetMember(t.Context(), models.BootstrapUserID, p.ID, member.UserID, "viewer"))

	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, Username: "alice"})
	connect := func(user models.Principal) *liveTestClient {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			app.ServeHTTP(w, r.WithContext(models.WithPrincipal(r.Context(), user)))
		}))
		t.Cleanup(server.Close)
		c := dialLive(t, server.URL)
		c.send(t, liveCommand{Op: "live", ID: "sidebar", ProjectID: models.AllProjectsID, AlertBadge: true})
		c.next(t, "sidebar", "subscribed")
		c.next(t, "sidebar", "alert_count")
		return c
	}
	sender := connect(models.Principal{UserID: models.BootstrapUserID})
	recipient := connect(member.Principal)
	task := &models.Task{ProjectID: p.ID, Title: "Review", Prompt: "[recipient](ov://user/" + member.UserID + ")", Category: models.CategoryActive, Status: models.StatusPending}
	require.NoError(t, stores.Tasks.Create(owner, task))
	data := recipient.next(t, "sidebar", "mention_toast").Data.(map[string]any)
	require.Equal(t, "alice mentioned you in Review", data["alert_title"])
	require.Equal(t, task.ID, data["task_id"])
	require.NoError(t, stores.ProjectAccess.SetMember(t.Context(), models.BootstrapUserID, p.ID, member.UserID, ""))
	b.Publish(events.TaskEvent{Type: events.MentionToast, ProjectID: p.ID, TaskID: task.ID, MentionRecipient: member.UserID, AlertID: data["alert_id"].(string)})
	// A later event fences the two streams without relying on sleeps.
	b.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: p.ID, TaskID: task.ID})
	for _, client := range []*liveTestClient{sender, recipient} {
		for {
			select {
			case frame, ok := <-client.frames:
				require.True(t, ok)
				require.NotEqual(t, "mention_toast", frame.Event)
				if frame.Event != "task_status_changed" {
					continue
				}
			case <-time.After(5 * time.Second):
				t.Fatal("missing fence")
			}
			break
		}
	}
}

func TestMentionHistoryDoesNotReplayOnDeleteReadOrReconnect(t *testing.T) {
	b := events.NewBroadcaster()
	h, app, _, stores := setupTestHandlerWithStores(t, teststores.WithBroadcaster(b))
	h.broadcaster = b
	h.alertSvc = service.NewAlertService(stores.Alerts, b)
	user := models.Principal{UserID: models.BootstrapUserID, Username: "local"}
	ctx := models.WithPrincipal(t.Context(), user)
	for i := range 101 {
		require.NoError(t, stores.Tasks.Create(ctx, &models.Task{ProjectID: "default", Title: fmt.Sprintf("Old mention %d", i), Prompt: "[local](ov://user/local-owner)", Category: models.CategoryActive, Status: models.StatusPending}))
	}
	old, err := stores.Alerts.ListByProject(ctx, "default", 2)
	require.NoError(t, err)
	require.Len(t, old, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		app.ServeHTTP(w, r.WithContext(models.WithPrincipal(r.Context(), user)))
	}))
	defer server.Close()
	connect := func() *liveTestClient {
		c := dialLive(t, server.URL)
		c.send(t, liveCommand{Op: "live", ID: "sidebar", ProjectID: "default", AlertBadge: true})
		return c
	}
	c := connect()
	check := func(count int) {
		t.Helper()
		for {
			select {
			case f, ok := <-c.frames:
				require.True(t, ok)
				require.NotEqual(t, "mention_toast", f.Event)
				if f.Event == "alert_count" {
					require.EqualValues(t, count, f.Data)
					return
				}
			case <-time.After(5 * time.Second):
				t.Fatal("missing badge update")
			}
		}
	}
	check(101)
	require.NoError(t, h.alertSvc.Delete(ctx, "default", old[0].ID))
	check(100)
	require.NoError(t, h.alertSvc.MarkRead(ctx, "default", old[1].ID))
	check(99)
	c.conn.CloseNow()
	c = connect()
	check(99)
}
