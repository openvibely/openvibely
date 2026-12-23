package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

func TestTaskSubscriptionViewerAccess(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.SetProjectAccessService(service.NewProjectAccessService(stores.ProjectAccess))
	org := service.NewOrganizationService(stores.Organizations, "secret")
	h.SetOrganizationService(org)
	p := createProject(t, h, "subscriptions")
	task := createTask(t, h, p.ID, "Read-only subscriber")
	token, err := org.Invite(t.Context(), models.BootstrapUserID, "member")
	require.NoError(t, err)
	member, err := org.Accept(t.Context(), token, "subscriber", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, stores.ProjectAccess.SetMember(t.Context(), models.BootstrapUserID, p.ID, member.UserID, "viewer"))
	ctx := models.WithPrincipal(t.Context(), member.Principal)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec
	}
	rec := request("POST", "/tasks/"+task.ID+"/subscription", "subscribed=true")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `aria-checked="true"`)
	enabled, err := stores.Alerts.TaskSubscribed(ctx, task.ID)
	require.NoError(t, err)
	require.True(t, enabled)
	rec = request("GET", "/breadcrumb-selectors/tasks?project_id="+p.ID+"&current_id="+task.ID, "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "Notify me")
	a := &models.Alert{ProjectID: p.ID, Title: "Shared alert", Type: models.AlertCustom}
	require.NoError(t, stores.Alerts.Create(t.Context(), a))
	rec = request("POST", "/alerts/"+a.ID+"/read?project_id="+p.ID, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got, err := stores.Alerts.GetByIDForProject(ctx, p.ID, a.ID)
	require.NoError(t, err)
	require.True(t, got.IsRead)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	got, err = stores.Alerts.GetByIDForProject(owner, p.ID, a.ID)
	require.NoError(t, err)
	require.False(t, got.IsRead)
	require.NoError(t, stores.ProjectAccess.SetMember(t.Context(), models.BootstrapUserID, p.ID, member.UserID, ""))
	rec = request("POST", "/tasks/"+task.ID+"/subscription", "subscribed=false")
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

func TestTaskSubscriptionBreadcrumbInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.SetProjectAccessService(service.NewProjectAccessService(stores.ProjectAccess))
	h.SetOrganizationService(service.NewOrganizationService(stores.Organizations, "secret"))
	p := createProject(t, h, "Subscription browser")
	task := createTask(t, h, p.ID, "Subscribe here")
	result := make(chan string, 1)
	runner := `<script>(async()=>{
 const wait=(f)=>new Promise((resolve,reject)=>{const end=Date.now()+12000;(function poll(){if(f()&&!document.querySelector('.htmx-settling,.htmx-swapping,.htmx-request'))return resolve();if(Date.now()>end)return reject(Error('timeout'));setTimeout(poll,30)})();});
 try {
 const root=document.querySelector('[data-breadcrumb-selector][data-searchable-selector-kind="Task"]');
 root.querySelector('[data-searchable-selector-trigger]').click();
 await wait(()=>root.querySelector('[data-task-subscription] button'));
 const button=()=>root.querySelector('[data-task-subscription] button');
 if(button().getAttribute('aria-checked')!=='false')throw Error('initial subscription');
 button().click();await wait(()=>button()?.getAttribute('aria-checked')==='true');
 button().click();await wait(()=>button()?.getAttribute('aria-checked')==='false');
 if(!document.querySelector('[data-task-detail-root]')&&!document.querySelector('[data-task-id]'))throw Error('task lost');
 await fetch('/browser-result',{method:'POST',body:'pass'});
 } catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)});}
})();</script>`
	owner := models.Principal{UserID: models.BootstrapUserID}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/browser-result" {
			body, _ := io.ReadAll(io.LimitReader(r.Body, 8192))
			select {
			case result <- string(body):
			default:
			}
			w.WriteHeader(204)
			return
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, r.WithContext(models.WithPrincipal(r.Context(), owner)))
		for k, v := range rec.Header() {
			for _, s := range v {
				w.Header().Add(k, s)
			}
		}
		w.WriteHeader(rec.Code)
		body := rec.Body.String()
		if r.Header.Get("HX-Request") == "" {
			body = strings.Replace(body, "</body>", runner+"</body>", 1)
		}
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--no-first-run", "--window-size=1280,900", server.URL+"/tasks/"+task.ID+"?project_id="+p.ID)
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	defer stopHandlerBrowserProcess(t, cmd)
	select {
	case outcome := <-result:
		require.Equal(t, "pass", outcome)
	case <-time.After(45 * time.Second):
		t.Fatal("subscription browser timeout")
	}
}

func TestTaskSubscriptionLiveBadgeOnCompletion(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.broadcaster = events.NewBroadcaster()
	h.alertSvc = service.NewAlertService(stores.Alerts, h.broadcaster)
	p := createProject(t, h, "Personal live badge")
	task := createTask(t, h, p.ID, "Complete subscribed task")
	owner := models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}
	ctx := models.WithPrincipal(t.Context(), owner)
	require.NoError(t, stores.Alerts.SetTaskSubscribed(ctx, task.ID, true))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		app.ServeHTTP(w, r.WithContext(models.WithPrincipal(r.Context(), owner)))
	}))
	defer server.Close()
	c := dialLive(t, server.URL)
	c.send(t, liveCommand{Op: "live", ID: "personal", ProjectID: p.ID, AlertBadge: true})
	c.next(t, "personal", "subscribed")
	require.EqualValues(t, 0, c.next(t, "personal", "alert_count").Data)
	execution := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(t, stores.Executions.Create(ctx, execution))
	require.NoError(t, stores.Executions.Complete(ctx, execution.ID, models.ExecCompleted, "done", "", 0, 0))
	h.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: p.ID, TaskID: task.ID})
	require.EqualValues(t, 1, c.next(t, "personal", "alert_count").Data)
	require.NoError(t, h.alertSvc.MarkAllRead(ctx, p.ID))
	require.EqualValues(t, 0, c.next(t, "personal", "alert_count").Data)
}

func TestTaskSubscriptionAllProjectsBadgeOnQuestion(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.broadcaster = events.NewBroadcaster()
	h.chatBroadcaster = events.NewChatBroadcaster()
	h.alertSvc = service.NewAlertService(stores.Alerts, h.broadcaster)
	p := createProject(t, h, "Question badge")
	task := createTask(t, h, p.ID, "Needs input")
	owner := models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}
	ctx := models.WithPrincipal(t.Context(), owner)
	require.NoError(t, stores.Alerts.SetTaskSubscribed(ctx, task.ID, true))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		app.ServeHTTP(w, r.WithContext(models.WithPrincipal(r.Context(), owner)))
	}))
	defer server.Close()
	c := dialLive(t, server.URL)
	c.send(t, liveCommand{Op: "live", ID: "personal", ProjectID: models.AllProjectsID, AlertBadge: true})
	c.next(t, "personal", "subscribed")
	require.EqualValues(t, 0, c.next(t, "personal", "alert_count").Data)
	execution := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(t, stores.Executions.Create(ctx, execution))
	require.NoError(t, stores.ChatInputRequests.Create(ctx, persistence.ChatInputRequestRecord{ID: "question-live", ProjectID: p.ID, ExecutionID: execution.ID, QuestionsJSON: `[]`, ExpiresAt: time.Now().Add(time.Hour)}))
	h.chatBroadcaster.Publish(events.ChatEvent{Type: events.ChatUserInputRequested, ProjectID: p.ID, ExecID: execution.ID})
	require.EqualValues(t, 1, c.next(t, "personal", "alert_count").Data)
}
