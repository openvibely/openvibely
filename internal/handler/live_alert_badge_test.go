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
	require.NoError(t, h.alertSvc.MarkRead(t.Context(), p.ID, a.ID))
	want(1)
	require.NoError(t, h.alertSvc.Delete(t.Context(), p.ID, b.ID))
	want(0)
	c.conn.CloseNow()
	createAlert(t, h, p.ID, "Offline")
	c = connect()
	want(1)
	require.NoError(t, h.alertSvc.MarkAllRead(t.Context(), p.ID))
	want(0)
}

func TestLiveAlertBadgeInChrome(t *testing.T) {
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
	srv, _, owner := fakeRemoteOV(t, "secret")
	owner.broadcaster = events.NewBroadcaster()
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
}
