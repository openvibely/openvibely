package handler

import (
	"fmt"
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
	require.NoError(t, stores.ProjectAccess.SetMember(targetOwnerContext(t), models.BootstrapUserID, p.ID, member.UserID, "viewer"))
	ctx := models.WithPrincipal(t.Context(), member.Principal)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec
	}
	selector := "/breadcrumb-selectors/tasks?project_id=" + p.ID + "&mention_project=" + p.ID + "&people=1"
	rec := request("GET", selector, "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `data-mention-username=`)
	require.Contains(t, rec.Body.String(), `data-mention-user-id=`)
	require.NotContains(t, rec.Body.String(), `data-mention-username="subscriber"`)
	require.Contains(t, rec.Body.String(), `data-searchable-selector-id="`+task.ID+`"`)
	rec = request("POST", "/tasks/"+task.ID+"/subscription", "subscribed=true")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `aria-checked="true"`)
	enabled, err := stores.Alerts.TaskSubscribed(ctx, task.ID)
	require.NoError(t, err)
	require.True(t, enabled)
	rec = request("GET", "/breadcrumb-selectors/tasks?project_id="+p.ID+"&current_id="+task.ID, "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "Notify me")
	a := &models.Alert{ProjectID: p.ID, Title: "Shared alert", Type: models.AlertCustom}
	require.NoError(t, stores.Alerts.Create(targetOwnerContext(t), a))
	rec = request("POST", "/alerts/"+a.ID+"/read?project_id="+p.ID, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got, err := stores.Alerts.GetByIDForProject(ctx, p.ID, a.ID)
	require.NoError(t, err)
	require.True(t, got.IsRead)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	got, err = stores.Alerts.GetByIDForProject(owner, p.ID, a.ID)
	require.NoError(t, err)
	require.False(t, got.IsRead)
	require.NoError(t, stores.ProjectAccess.SetMember(targetOwnerContext(t), models.BootstrapUserID, p.ID, member.UserID, ""))
	rec = request("GET", selector, "")
	require.NotContains(t, rec.Body.String(), `data-mention-username=`)
	rec = request("POST", "/tasks/"+task.ID+"/subscription", "subscribed=false")
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

func TestBrowserFunctional_TaskSubscriptionBreadcrumbInChrome(t *testing.T) {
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
	owner := models.Principal{UserID: models.BootstrapUserID}
	task := &models.Task{ProjectID: p.ID, Title: "Subscribe here", Prompt: "test", Category: models.CategoryActive, Status: models.StatusPending}
	require.NoError(t, stores.Tasks.Create(models.WithPrincipal(t.Context(), owner), task))
	for i := range 25 {
		other := &models.Task{ProjectID: p.ID, Title: fmt.Sprintf("Scrollable task %d", i), Prompt: "test", Category: models.CategoryActive, Status: models.StatusPending}
		require.NoError(t, stores.Tasks.Create(models.WithPrincipal(t.Context(), owner), other))
	}
	result := make(chan string, 1)
	runner := `<script>(async()=>{
 const wait=(f)=>new Promise((resolve,reject)=>{const end=Date.now()+12000;(function poll(){if(f()&&!document.querySelector('.htmx-settling,.htmx-swapping,.htmx-request'))return resolve();if(Date.now()>end)return reject(Error('timeout'));setTimeout(poll,30)})();});
 try {
 const root=document.querySelector('[data-breadcrumb-selector][data-searchable-selector-kind="Task"]');
 root.querySelector('[data-searchable-selector-trigger]').click();
 await wait(()=>root.querySelector('[data-task-subscription] button'));
 const button=()=>root.querySelector('[data-task-subscription] button');
 const create=root.querySelector('a[data-searchable-selector-action]');
 const results=root.querySelector('[data-searchable-selector-results]');
 if(results.scrollHeight<=results.clientHeight)throw Error('Expected scrollable results');
 const checkRow=()=>{
   if(root.querySelectorAll('[data-task-subscription]').length!==1)throw Error('Duplicate subscription row');
   const row=button(), rect=el=>el.getBoundingClientRect();
   for(const el of [row,create]) el.setAttribute('data-selector-active','');
   for(const key of ['x','width','height']) {
     if(rect(row)[key]!==rect(create)[key])throw Error('Notify me highlight '+key);
     if(rect(row.closest('[data-task-subscription]'))[key]!==rect(create.parentElement)[key])throw Error('Notify me divider '+key);
   }
   if(getComputedStyle(row).backgroundColor!==getComputedStyle(create).backgroundColor)throw Error('Notify me highlight color');
   for(const el of [row,create]) el.removeAttribute('data-selector-active');
 };
 checkRow();
 const before=button().getBoundingClientRect().top;
 results.scrollTop=results.scrollHeight;
 if(!results.scrollTop||button().getBoundingClientRect().top!==before)throw Error('Notify me scrolled with tasks');
 if(button().getAttribute('aria-checked')!=='true')throw Error('creator should follow');
 button().click();await wait(()=>button()?.getAttribute('aria-checked')==='false');
 checkRow();
 button().click();await wait(()=>button()?.getAttribute('aria-checked')==='true');
 const search=root.querySelector('[data-searchable-selector-search]');
 search.value='Subscribe here';search.dispatchEvent(new Event('input',{bubbles:true}));
 await wait(()=>results.querySelectorAll('[data-breadcrumb-selector-option]').length===1);
 checkRow();
 if(!document.querySelector('[data-task-detail-root]')&&!document.querySelector('[data-task-id]'))throw Error('task lost');
 await fetch('/browser-result',{method:'POST',body:'pass'});
 } catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)});}
})();</script>`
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

func TestTaskSubscriptionCreatorAndViewer(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.broadcaster = events.NewBroadcaster()
	h.alertSvc = service.NewAlertService(stores.Alerts, h.broadcaster)
	p := createProject(t, h, "Follower delivery")
	org := service.NewOrganizationService(stores.Organizations, "secret")
	token, err := org.Invite(t.Context(), models.BootstrapUserID, "member")
	require.NoError(t, err)
	member, err := org.Accept(t.Context(), token, "viewer", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, stores.ProjectAccess.SetMember(t.Context(), models.BootstrapUserID, p.ID, member.UserID, "viewer"))
	creator := models.Principal{UserID: models.BootstrapUserID, Username: "local"}
	ctx := models.WithPrincipal(t.Context(), creator)
	viewer := models.WithPrincipal(t.Context(), member.Principal)
	task := &models.Task{ProjectID: p.ID, Title: "Follow test", Prompt: "check", Category: models.CategoryActive, Status: models.StatusPending}
	require.NoError(t, stores.Tasks.Create(ctx, task))
	connect := func(user models.Principal) *liveTestClient {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			app.ServeHTTP(w, r.WithContext(models.WithPrincipal(r.Context(), user)))
		}))
		t.Cleanup(server.Close)
		c := dialLive(t, server.URL)
		c.send(t, liveCommand{Op: "live", ID: "sidebar", ProjectID: p.ID, AlertBadge: true})
		c.next(t, "sidebar", "subscribed")
		c.next(t, "sidebar", "alert_count")
		return c
	}
	authorClient, viewerClient := connect(creator), connect(member.Principal)
	check := func(authorFollows bool) {
		t.Helper()
		for _, status := range []string{"completed", "failed", "cancelled"} {
			h.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: p.ID, TaskID: task.ID, Status: status})
			for client, want := range map[*liveTestClient]bool{authorClient: authorFollows, viewerClient: !authorFollows} {
				data := client.next(t, "sidebar", "task_status_changed").Data.(map[string]any)
				require.Equal(t, status, data["status"])
				require.Equal(t, want, data["show_task_toast"] == true)
			}
		}
	}
	check(true)
	execution := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(t, stores.Executions.Create(ctx, execution))
	require.NoError(t, stores.Executions.Complete(ctx, execution.ID, models.ExecCompleted, "done", "", 0, 0))
	require.NoError(t, stores.Alerts.SetTaskSubscribed(ctx, task.ID, false))
	require.NoError(t, stores.Alerts.SetTaskSubscribed(viewer, task.ID, true))
	check(false)
	failure := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(t, stores.Executions.Create(ctx, failure))
	require.NoError(t, stores.Executions.Complete(ctx, failure.ID, models.ExecFailed, "", "failed", 0, 0))
	authorCards, err := stores.Alerts.ListByProject(ctx, p.ID, 10)
	require.NoError(t, err)
	require.Len(t, authorCards, 1)
	require.Contains(t, authorCards[0].Title, "completed")
	viewerCards, err := stores.Alerts.ListByProject(viewer, p.ID, 10)
	require.NoError(t, err)
	require.Len(t, viewerCards, 1)
	require.Contains(t, viewerCards[0].Title, "failed")
}

func TestBrowserFunctional_TaskSubscriptionToastsInChrome(t *testing.T) {
	chrome := findChromeForBrowserTest(t)
	if chrome == "" || testing.Short() {
		t.Skip("Chrome regression")
	}
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.broadcaster = events.NewBroadcaster()
	h.alertSvc = service.NewAlertService(stores.Alerts, h.broadcaster)
	user := models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}
	ctx := models.WithPrincipal(t.Context(), user)
	makeTask := func(title string, category models.TaskCategory) *models.Task {
		task := &models.Task{ProjectID: "default", Title: title, Prompt: "test", Category: category, Status: models.StatusPending}
		require.NoError(t, stores.Tasks.Create(ctx, task))
		return task
	}
	muted, followed := makeTask("Muted", models.CategoryActive), makeTask("Following", models.CategoryActive)
	page := makeTask("Page chat: Test [plugin:example]", models.CategoryPageChat)
	chat := makeTask("Project Chat", models.CategoryChat)
	require.NoError(t, stores.Alerts.SetTaskSubscribed(ctx, muted.ID, false))
	runner := `<script>window.addEventListener('load',async()=>{
 const wait=async f=>{for(let i=0;i<250;i++){if(f())return;await new Promise(r=>setTimeout(r,25))}throw Error('timeout')};
 let result='pass';try{
 await wait(()=>window._sidebarSSE && document.querySelector('#alert-badge .badge'));
 const [muted,followed,page,chat]=await (await fetch('/test-status',{method:'POST'})).json();
 const popup=id=>document.querySelector('.toast-notification[data-task-id="'+id+'"]');
 await wait(()=>popup(followed) && popup(page));
 if(popup(chat))throw Error('project chat showed a toast');
 if(popup(muted))throw Error('unfollowed task showed a toast');
 }catch(e){result=String(e)}
 await fetch('/browser-result',{method:'POST',body:result});
 });</script>`
	createAlert(t, h, "default", "Ready")
	runLiveBoardBrowser(t, chrome, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/test-status" {
			for _, task := range []*models.Task{muted, chat, page, followed} {
				h.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, ProjectID: task.ProjectID, TaskID: task.ID, TaskName: task.Title, Category: string(task.Category), Status: "completed"})
			}
			io.WriteString(w, `["`+muted.ID+`","`+followed.ID+`","`+page.ID+`","`+chat.ID+`"]`)
			return
		}
		app.ServeHTTP(w, r.WithContext(models.WithPrincipal(r.Context(), user)))
	}), "default", runner)
}
