package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestChannelAccessGlobalWebhook(t *testing.T) {
	tc := newWebhookTestContext(t)
	ctx := targetOwnerContext(t)
	r := service.NewChannelMessageRouter(tc.stores.ChannelTargets, tc.stores.Settings)
	db := tc.stores.ChannelConnections
	r.ConfigureConnections(db, nil, db.Authorize)
	tc.handler.SetChannelMessageRouter(r)
	tc.handler.projectAccessSvc = service.NewProjectAccessService(tc.stores.ProjectAccess)
	tc.handler.alertSvc = service.NewAlertService(tc.stores.Alerts, nil)
	a := tc.CreateProject().WithName("First").Build()
	b := tc.CreateProject().WithName("Second").Build()
	hook := &models.WebhookEndpoint{Name: "Shared", Enabled: true, PathToken: strings.Repeat("a", 32), Secret: strings.Repeat("b", 64)}
	_, err := r.WebhookConnections().GlobalWebhook(ctx, "save", hook)
	require.NoError(t, err)
	send := func(w *models.WebhookEndpoint, want int) string {
		res := tc.jsonRequest("POST", "/webhooks/inbound/"+w.PathToken, `{"summary":"ping"}`, map[string]string{"X-Webhook-Secret": w.Secret})
		require.Equal(t, want, res.Code, res.Body.String())
		return res.Body.String()
	}
	testWebhook := func() string {
		t.Helper()
		req := httptest.NewRequest("POST", "/channels/endpoints/"+hook.ID+"/test", nil).WithContext(ctx)
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		tc.echo.ServeHTTP(rec, req)
		require.Equal(t, 200, rec.Code, rec.Body.String())
		return rec.Body.String()
	}
	const noTargets = "No active task destinations. Check Permissions → Access and Routing."
	require.Contains(t, testWebhook(), noTargets)
	send(hook, 403)
	access := func(p string) models.ChannelAccess {
		rows, _, e := r.ProjectChannels(ctx, p, nil, false)
		require.NoError(t, e)
		require.Len(t, rows, 1)
		return rows[0]
	}
	setInbound := func(p, mode string) {
		row := access(p)
		snap, err := db.Permissions(ctx, p, []channel.Changes{{Provider: "webhook"}}, false)
		require.NoError(t, err)
		_, err = db.Permissions(ctx, p, []channel.Changes{{Provider: "webhook", Version: snap[0].Version, Edits: []channel.Edit{{IDs: []string{row.ID}, Field: "inbound.endpoint", Op: "mode", Mode: mode}}}}, true)
		require.NoError(t, err)
	}
	upstream := "https://github.com/maintainer/original"
	for _, p := range []string{a.ID, b.ID} {
		row := access(p)
		require.False(t, row.Active)
		row.Active = true
		_, _, err = r.ProjectChannels(ctx, p, []models.ChannelAccess{row}, false)
		require.NoError(t, err)
		row = access(p)
		require.True(t, row.Active)
		row.Routes = []models.ChannelRule{{Destination: "task", Title: p + " {{summary}}", Priority: 3, Auto: models.GitCreatePR,
			Defaults: models.WebhookTaskDefaults{Category: models.CategoryBacklog, AutoPRTargetURL: &upstream}}}
		_, _, err = r.ProjectChannels(ctx, p, []models.ChannelAccess{row}, true)
		require.NoError(t, err)
		setInbound(p, "enabled")
	}
	require.JSONEq(t, `{"accepted":2,"failed":0}`, send(hook, 202))
	for _, p := range []string{a.ID, b.ID} {
		tasks, e := tc.taskRepo.ListByProject(ctx, p, "")
		require.NoError(t, e)
		require.Len(t, tasks, 1)
		require.Equal(t, p+" ping", tasks[0].Title)
		require.Equal(t, models.CategoryBacklog, tasks[0].Category)
		require.Equal(t, &upstream, tasks[0].AutoPRTargetURL)
	}
	// The second project's model is no longer available. The first task must
	// still be created and only the failed project should receive an alert.
	setModel := func(p, model string) {
		row := access(p)
		row.Routes[0].Defaults.AgentID = model
		_, _, err := r.ProjectChannels(ctx, p, []models.ChannelAccess{row}, true)
		require.NoError(t, err)
	}
	setModel(b.ID, "missing-model")
	require.JSONEq(t, `{"accepted":1,"failed":1}`, send(hook, 202))
	alerts := func(p string) []models.Alert {
		items, err := tc.handler.alertSvc.ListByProject(ctx, p, 10)
		require.NoError(t, err)
		return items
	}
	require.Empty(t, alerts(a.ID))
	failed := alerts(b.ID)
	require.Len(t, failed, 1)
	require.Equal(t, models.SeverityError, failed[0].Severity)
	require.Contains(t, failed[0].Message, hook.Name)
	require.Contains(t, failed[0].Message, "model")
	for _, private := range []string{hook.Secret, hook.PathToken, "ping", a.ID} {
		require.NotContains(t, failed[0].Message, private)
	}
	require.Contains(t, testWebhook(), "Test tasks created: 1. 1 could not be created.")
	require.Len(t, alerts(b.ID), 1)
	setModel(a.ID, "missing-model")
	require.JSONEq(t, `{"error":"failed to create task"}`, send(hook, 500))
	require.Len(t, alerts(a.ID), 1)
	require.Len(t, alerts(b.ID), 1)
	require.Contains(t, testWebhook(), "Test tasks created: 0. 2 could not be created.")
	setInbound(a.ID, "off")
	setInbound(b.ID, "off")
	require.JSONEq(t, `{"error":"endpoint access revoked"}`, send(hook, 403))
	setModel(b.ID, "")
	setInbound(b.ID, "enabled")
	row := access(a.ID)
	row.Active = false
	_, _, err = r.ProjectChannels(ctx, a.ID, []models.ChannelAccess{row}, false)
	require.NoError(t, err)
	before := len(alerts(b.ID))
	setModel(b.ID, "missing-again")
	for range 100 {
		send(hook, 500)
	}
	require.Len(t, alerts(b.ID), before+1)
	setModel(b.ID, "")
	require.Contains(t, send(hook, 202), `"task_id"`)
	tasks, e := tc.taskRepo.ListByProject(ctx, a.ID, "")
	require.NoError(t, e)
	require.Len(t, tasks, 3)
	for _, task := range tasks {
		if task.Title == a.ID+" Webhook test" {
			require.False(t, task.HasGitAutomation())
			require.Nil(t, task.AutoPRTargetURL)
		} else {
			require.Equal(t, &upstream, task.AutoPRTargetURL)
		}
	}
	tasks, e = tc.taskRepo.ListByProject(ctx, b.ID, "")
	require.NoError(t, e)
	require.Len(t, tasks, 2)
	// A worker can fail after the task was saved. A backlog task does not
	// attempt startup, and a missing model prevents creation altogether.
	tc.handler.workerSvc.SetRunAuthorization(failingWebhookBinding{tc.stores.RunIdentities}, tc.stores.Organizations, tc.stores.ProjectAccess, true)
	row = access(b.ID)
	row.Routes[0].Defaults.Category = models.CategoryActive
	_, _, err = r.ProjectChannels(ctx, b.ID, []models.ChannelAccess{row}, true)
	require.NoError(t, err)
	require.Contains(t, testWebhook(), "Test task saved but failed to start. See the task for details.")
	row = access(a.ID)
	row.Active = true
	_, _, err = r.ProjectChannels(ctx, a.ID, []models.ChannelAccess{row}, false)
	require.NoError(t, err)
	setInbound(a.ID, "enabled")
	require.Contains(t, testWebhook(), "Test tasks created: 1. 1 failed to start. 1 could not be created.")
	setModel(a.ID, "")
	require.Contains(t, testWebhook(), "Test tasks created: 2. 1 failed to start.")
	require.JSONEq(t, `{"accepted":2,"failed":0}`, send(hook, 202))
	for _, project := range []string{a.ID, b.ID} {
		row := access(project)
		row.Routes[0].Destination = "off"
		_, _, err = r.ProjectChannels(ctx, project, []models.ChannelAccess{row}, true)
		require.NoError(t, err)
	}
	require.Contains(t, testWebhook(), noTargets)
	send(hook, 403)
	tc.handler.workerSvc.SetRunAuthorization(tc.stores.RunIdentities, tc.stores.Organizations, tc.stores.ProjectAccess, true)
	legacy := tc.createEndpoint(t, tc.CreateProject().WithName("Original").Build().ID, "Original", true)
	send(legacy, 202)
}
func TestBrowserFunctional_ChannelAccessRoutingBrowser(t *testing.T) {
	chrome := findChromeForBrowserTest(t)
	if chrome == "" || testing.Short() {
		t.Skip("requires Chrome")
	}
	h, e, _, env := setupTestHandlerWithStores(t)
	p := createProject(t, h, "Studio")
	actor := models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID}
	ctx := models.WithPrincipal(context.Background(), actor)
	db := env.ChannelConnections
	r := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.ConfigureConnections(db, nil, db.Authorize)
	h.SetChannelMessageRouter(r)
	for _, id := range []string{"first", "second"} {
		require.NoError(t, db.Save(ctx, channel.Connection{ID: id, DisplayName: id, Provider: "slack", Scope: "app", Account: id, CredentialRef: "ref", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true}, 0))
	}
	paused := channel.Connection{ID: "third", DisplayName: "third", Provider: "slack", Scope: "app", Account: "third", CredentialRef: "ref", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true}
	require.NoError(t, db.Save(ctx, paused, 0))
	require.NoError(t, db.Assign(ctx, p.ID, paused.ID, true, false, 0))
	paused.Enabled = false
	require.NoError(t, db.Save(ctx, paused, 1))
	base := strings.Split(permissionBrowserCommon, "click('Inbound');")[0]
	checkChannelEditorBrowser(t, chrome, e, actor, p.ID+"&view=access", "/channels/permissions", base+`
 const third=()=>q('input[aria-label="third"]').closest('.cp-row');
 assert(third().textContent.includes('Disabled globally'),'missing status');
 assert(third().querySelector('.cp-fields input').disabled,'paused default editable');
 q('input[aria-label="Select all"]').click(); click('Project access');
 assert(q('.cp-popup').textContent==='Disabled','bulk enable allowed');click('Disabled');click('Cancel');
 third().querySelector('.cp-field').click();assert(q('.cp-popup').textContent==='Disabled','single enable allowed');click('Disabled');click('Cancel');
 const enable=()=>{q('.cp-field').click();click('Enabled')};enable();click('Cancel');assert(q('.cp-field').textContent.includes('Disabled'),'cancel');enable();q('.cp-fields input').click();click('Save changes');await wait(()=>q('[data-save]').hidden);`)
	rows, _, err := r.ProjectChannels(ctx, p.ID, nil, false)
	require.NoError(t, err)
	require.True(t, rows[0].Active && rows[0].Default)
	require.False(t, rows[1].Active)
	checkChannelEditorBrowser(t, chrome, e, actor, p.ID, "/channels/routing", base+`
 assert(!root.querySelector('input[aria-label="third"]'),'disabled rule');
 click('Add rule');click('first');
 const input=(selector,value)=>{const node=q('.cp-popup '+selector);node.value=value;node.dispatchEvent(new Event('input'))};
 input('input','#bugs');click('Done');
 assert(q('.cp-popup [role=alert]').textContent.includes('Slack channel ID'),'missing source validation');
 assert(q('.cp-popup input').value==='#bugs' && q('[data-save]').hidden,'invalid source staged or input lost');
 input('input','C123');click('Done');
 const field=label=>Array.from(root.querySelectorAll('.cp-field')).find(b=>b.querySelector('small').textContent===label && b.parentElement.textContent.includes('C123'));
 field('Destination').click();click('Task');
 field('Task').click();input('input','  Bug {{message}}  ');input('textarea','  \n  ');click('Done');
 field('Git').click();click('Create PR');input('input','develop');click('Done');
 click('Save changes');await wait(()=>q('[data-save]').hidden);
 assert(field('Git').textContent.includes('develop'),'saved target');
 field('Destination').click();click('Chat');
 assert(!field('Git'),'Git should be inactive in Chat');
 field('Destination').click();click('Task');
 assert(q('[data-save]').hidden,'switching back from Chat changed the rule');
 field('Git').click();click('Off');click('Done');
 const disabled=JSON.parse(root.permissionDraftForCopy())[0].Routes.find(r=>r.Source==='C123');
 assert(disabled.Auto==='off' && disabled.Branch==='','explicit Git Off retained the action or target');click('Cancel');`)
	rows, _, err = r.ProjectChannels(ctx, p.ID, nil, false)
	require.NoError(t, err)
	require.Len(t, rows[0].Routes, 2)
	fallback, specific := rows[0].Routes[0], rows[0].Routes[1]
	require.Empty(t, fallback.Source)
	require.Equal(t, "chat", fallback.Destination)
	require.Equal(t, models.GitOff, fallback.Auto)
	require.Equal(t, "C123", specific.Source)
	require.Equal(t, "task", specific.Destination)
	require.Equal(t, "Bug {{message}}", specific.Title)
	require.Empty(t, specific.Prompt)
	require.Equal(t, models.GitCreatePR, specific.Auto)
	require.Equal(t, "develop", specific.Branch)
}

func TestBrowserFunctional_ChannelAccessRoutingBulkGitBrowser(t *testing.T) {
	chrome := findChromeForBrowserTest(t)
	if chrome == "" || testing.Short() {
		t.Skip("requires Chrome")
	}
	h, e, _, env := setupTestHandlerWithStores(t)
	project := createProject(t, h, "Studio").ID
	actor := models.Principal{UserID: models.BootstrapUserID, Role: "owner", OrgID: models.DefaultOrgID}
	ctx := models.WithPrincipal(context.Background(), actor)
	db := env.ChannelConnections
	r := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.ConfigureConnections(db, nil, db.Authorize)
	h.SetChannelMessageRouter(r)
	require.NoError(t, db.Save(ctx, channel.Connection{ID: "first", DisplayName: "first", Provider: "slack", Scope: "app", Account: "first", CredentialRef: "ref", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true}, 0))
	require.NoError(t, db.Assign(ctx, project, "first", true, false, 0))
	rows, _, err := r.ProjectChannels(ctx, project, nil, true)
	require.NoError(t, err)
	defaults := models.WebhookTaskDefaults{Goal: "Tests pass", GitAutoTrigger: models.GitCompletion}
	rows[0].Routes = []models.ChannelRule{
		{Destination: "task", Priority: 2, Auto: models.GitCreatePR, Branch: "develop", Defaults: defaults},
		{Source: "C123", Destination: "task", Priority: 2, Auto: models.GitMerge, Branch: "main", Defaults: defaults},
	}
	_, _, err = r.ProjectChannels(ctx, project, rows, true)
	require.NoError(t, err)
	base := strings.Split(permissionBrowserCommon, "click('Inbound');")[0]
	checkChannelEditorBrowser(t, chrome, e, actor, project, "/channels/routing", base+`
	 const selectAll=()=>q('input[aria-label="Select all"]').click();
	 const draft=()=>JSON.parse(root.permissionDraftForCopy())[0].Routes;
	 const setGoal=()=>{const trigger=q('.cp-popup select');trigger.value='goal_achieved';trigger.dispatchEvent(new Event('change'))};
	 selectAll();click('Git');click('Done');
	 assert(q('[data-save]').hidden,'Done changed mixed Git settings without an edit');
	 click('Git');
	 assert(!q('.cp-popup .btn-active'),'mixed actions shown as a single action');
	 assert(q('.cp-popup input').value==='' && q('.cp-popup input').placeholder.includes('Mixed'),'mixed branches shown as a single branch');
	 click('Auto-merge');click('Done');
	 assert(draft().every(r=>r.Auto==='merge') && draft()[0].Branch==='develop' && draft()[1].Branch==='main','action edit changed targets');
	 click('Cancel');
	 Array.from(root.querySelectorAll('.cp-field')).find(b=>b.querySelector('small').textContent==='Git').click();setGoal();click('Done');
	 selectAll();click('Git');
	 assert(q('.cp-popup select').selectedOptions[0].text==='Mixed','mixed triggers shown as a single trigger');
	 const target=q('.cp-popup input');target.value='release';target.dispatchEvent(new Event('input'));click('Done');
	 assert(draft().every(r=>r.Branch==='release') && draft()[0].Auto==='create_pr' && draft()[1].Auto==='merge','target edit changed actions');
	 assert(draft()[0].Defaults.git_auto_trigger==='goal_achieved' && draft()[1].Defaults.git_auto_trigger==='completion','target edit changed triggers');
	 click('Cancel');selectAll();click('Git');setGoal();click('Done');click('Save changes');await wait(()=>q('[data-save]').hidden);
	 selectAll();click('Destination');click('Off');click('Save changes');await wait(()=>q('[data-save]').hidden);`)
	checkChannelEditorBrowser(t, chrome, e, actor, project, "/channels/routing", base+`
	 q('input[aria-label="Select all"]').click();
	 assert(!q('[data-bulk]').textContent.includes('Git'),'Git should be inactive while Off');
	 click('Destination');click('Task');click('Save changes');await wait(()=>q('[data-save]').hidden);`)
	updated, _, err := r.ProjectChannels(ctx, project, nil, true)
	require.NoError(t, err)
	require.Len(t, updated[0].Routes, 2)
	for i, rule := range updated[0].Routes {
		require.Equal(t, "task", rule.Destination)
		require.Equal(t, models.GitGoal, rule.Defaults.GitAutoTrigger)
		require.Equal(t, rows[0].Routes[i].Auto, rule.Auto)
		require.Equal(t, rows[0].Routes[i].Branch, rule.Branch)
	}
}

func (tc *webhookTestContext) saveRoutingRule(t *testing.T, project string, row models.ChannelAccess, want int) string {
	t.Helper()
	body, err := json.Marshal([]models.ChannelAccess{row})
	require.NoError(t, err)
	req := httptest.NewRequest("POST", "/channels/access?view=routing&project_id="+project, bytes.NewReader(body)).WithContext(targetOwnerContext(t))
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	tc.echo.ServeHTTP(res, req)
	require.Equal(t, want, res.Code, res.Body.String())
	return res.Body.String()
}

func TestChannelAccessRoutingSourceIDs(t *testing.T) {
	for _, test := range []struct {
		provider       string
		valid, invalid []string
	}{
		{"slack", []string{"C123", "G456", "U789"}, []string{"#bugs", "bugs", "D123", "C123!"}},
		{"discord", []string{"123456789012345678"}, []string{"#bugs", "0", "0123", "-123", "18446744073709551616"}},
		{"telegram", []string{"123", "-1001234567890", "-1001234567890:42"}, []string{"@mygroup", "0", "-012", "123:4", "-123:", "-123:0", "-123:2:3"}},
	} {
		t.Run(test.provider, func(t *testing.T) {
			tc := newWebhookTestContext(t)
			ctx := targetOwnerContext(t)
			project := tc.CreateProject().WithName("Studio").Build().ID
			db := tc.stores.ChannelConnections
			r := service.NewChannelMessageRouter(tc.stores.ChannelTargets, tc.stores.Settings)
			r.ConfigureConnections(db, nil, db.Authorize)
			tc.handler.SetChannelMessageRouter(r)
			require.NoError(t, db.Save(ctx, channel.Connection{ID: "first", DisplayName: "first", Provider: test.provider, Scope: "app", Account: "first", CredentialRef: "ref", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true}, 0))
			require.NoError(t, db.Assign(ctx, project, "first", true, false, 0))
			load := func() models.ChannelAccess {
				rows, _, err := r.ProjectChannels(ctx, project, nil, true)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				return rows[0]
			}
			row := load()
			row.Routes = []models.ChannelRule{{Destination: "chat"}, {Destination: "off"}}
			for i, source := range test.invalid {
				row.Routes[1] = models.ChannelRule{Source: source, Destination: []string{"off", "chat", "task"}[i%3], Priority: 2}
				require.Contains(t, tc.saveRoutingRule(t, project, row, 400), "ID", source)
			}
			row.Routes = row.Routes[:1]
			for _, source := range test.valid {
				row.Routes = append(row.Routes, models.ChannelRule{Source: source, Destination: "off"})
			}
			tc.saveRoutingRule(t, project, row, 200)
			require.Equal(t, row.Routes, load().Routes)

			// An old invalid source must not prevent editing another rule.
			row = load()
			row.Routes[1].Source = test.invalid[0]
			_, _, err := r.ProjectChannels(ctx, project, []models.ChannelAccess{row}, true)
			require.NoError(t, err)
			row = load()
			row.Routes[0].Destination = "off"
			tc.saveRoutingRule(t, project, row, 200)
			row = load()
			row.Routes[1].Destination = "chat"
			tc.saveRoutingRule(t, project, row, 400)
			row.Routes[1].Source = test.valid[0]
			tc.saveRoutingRule(t, project, row, 200)
		})
	}
}

func TestChannelAccessRoutingTaskWhitespace(t *testing.T) {
	tc := newWebhookTestContext(t)
	ctx := targetOwnerContext(t)
	project := tc.CreateProject().WithName("Studio").Build().ID
	db := tc.stores.ChannelConnections
	r := service.NewChannelMessageRouter(tc.stores.ChannelTargets, tc.stores.Settings)
	r.ConfigureConnections(db, nil, db.Authorize)
	tc.handler.SetChannelMessageRouter(r)
	tc.createEndpoint(t, project, "Build", true)
	rows, _, err := r.ProjectChannels(ctx, project, nil, true)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	rows[0].Routes = []models.ChannelRule{{
		Destination: "task", Priority: 2, Title: " \t", Prompt: " \n ",
		Auto: models.GitCreatePR, Branch: "main",
		Defaults: models.WebhookTaskDefaults{Goal: " \t\n", GitAutoTrigger: models.GitGoal},
	}}
	require.Contains(t, tc.saveRoutingRule(t, project, rows[0], 400), "Set a task goal")
	rows[0].Routes[0].Defaults.Goal = "  Tests pass\n  on both platforms \t"
	tc.saveRoutingRule(t, project, rows[0], 200)
	rows, _, err = r.ProjectChannels(ctx, project, nil, true)
	require.NoError(t, err)
	rule := rows[0].Routes[0]
	require.Empty(t, rule.Title)
	require.Empty(t, rule.Prompt)
	require.Equal(t, "Tests pass\n  on both platforms", rule.Defaults.Goal)
}

func TestChannelAccessRoutingUnchangedUnavailableRule(t *testing.T) {
	tc := newWebhookTestContext(t)
	ctx := targetOwnerContext(t)
	project := tc.CreateProject().WithName("Studio").Build().ID
	db := tc.stores.ChannelConnections
	r := service.NewChannelMessageRouter(tc.stores.ChannelTargets, tc.stores.Settings)
	r.ConfigureConnections(db, nil, db.Authorize)
	tc.handler.SetChannelMessageRouter(r)
	require.NoError(t, db.Save(ctx, channel.Connection{ID: "first", DisplayName: "first", Provider: "slack", Scope: "app", Account: "first", CredentialRef: "ref", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true}, 0))
	require.NoError(t, db.Assign(ctx, project, "first", true, false, 0))
	load := func() models.ChannelAccess {
		rows, _, err := r.ProjectChannels(ctx, project, nil, true)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		return rows[0]
	}
	for _, broken := range []models.ChannelRule{
		{Source: "C123", Destination: "task", Priority: 2, Defaults: models.WebhookTaskDefaults{AgentID: "deleted-model"}},
		{Source: "C123", Destination: "task", Priority: 2, Agent: "deleted-agent"},
	} {
		row := load()
		row.Routes = []models.ChannelRule{broken, {Source: "C456", Destination: "task", Priority: 2}}
		_, _, err := r.ProjectChannels(ctx, project, []models.ChannelAccess{row}, true)
		require.NoError(t, err)
		row = load()
		row.Routes[1].Destination = "chat"
		tc.saveRoutingRule(t, project, row, 200)
		tc.saveRoutingRule(t, project, row, 409)
		row = load()
		require.Equal(t, broken, row.Routes[0])
		require.Equal(t, "chat", row.Routes[1].Destination)

		row.Routes[0].Priority++
		tc.saveRoutingRule(t, project, row, 400)
		row.Routes[0] = broken
		row.Routes[0].Source = "C789"
		tc.saveRoutingRule(t, project, row, 400)
		row.Routes[0] = broken
		row.Routes[0].Destination = "off"
		tc.saveRoutingRule(t, project, row, 200)
	}
}

func TestBrowserFunctional_ChannelAccessRoutingHiddenModelBrowser(t *testing.T) {
	chrome := findChromeForBrowserTest(t)
	if chrome == "" || testing.Short() {
		t.Skip("requires Chrome")
	}
	h, e, repo, env := setupTestHandlerWithStores(t)
	ctx := targetOwnerContext(t)
	actor, _ := models.PrincipalFromContext(ctx)
	project := createProject(t, h, "Studio").ID
	db := env.ChannelConnections
	r := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.ConfigureConnections(db, nil, db.Authorize)
	h.SetChannelMessageRouter(r)
	require.NoError(t, db.Save(ctx, channel.Connection{ID: "first", DisplayName: "first", Provider: "slack", Scope: "app", Account: "first", CredentialRef: "ref", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true}, 0))
	require.NoError(t, db.Assign(ctx, project, "first", true, false, 0))
	hidden := &models.LLMConfig{Name: "Saved model", Provider: models.ProviderOpenAI, Model: "saved", AuthMethod: models.AuthMethodAPIKey, APIKey: "test-key"}
	provider, err := repo.CreateProviderConnection(ctx, hidden, "Work")
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(ctx, provider.ID, []models.DiscoveredModel{{ID: hidden.Model, Visible: false}, {ID: "other", Visible: true}}, "live"))
	base := strings.Split(permissionBrowserCommon, "click('Inbound');")[0]
	for _, destination := range []string{"off", "chat"} {
		t.Run(destination, func(t *testing.T) {
			rows, _, err := r.ProjectChannels(ctx, project, nil, true)
			require.NoError(t, err)
			rows[0].Routes = []models.ChannelRule{
				{Destination: destination, Priority: 2, Defaults: models.WebhookTaskDefaults{AgentID: hidden.ID}},
				{Source: "C456", Destination: "task", Priority: 2},
			}
			_, _, err = r.ProjectChannels(ctx, project, rows, true)
			require.NoError(t, err)
			checkChannelEditorBrowser(t, chrome, e, actor, project, "/channels/routing", base+`
 const field=(label,other)=>Array.from(root.querySelectorAll('.cp-field')).find(b=>b.querySelector('small').textContent===label && b.parentElement.textContent.includes('C456')===other);
 const model=()=>Array.from(root.querySelectorAll('.cp-popup label')).find(l=>l.querySelector('span').textContent==='Model').querySelector('select');
 field('Destination',false).click();click('Task');field('Task',false).click();
 const saved=model().selectedOptions[0];
 assert(saved.value==='`+hidden.ID+`' && saved.disabled && saved.text==='Saved model','wrong saved model label: '+saved.text);
 click('Done');field('Task',true).click();
 assert(!Array.from(model().options).some(o=>o.value===saved.value),'hidden model offered on another rule');
 click('Done');click('Save changes');await wait(()=>q('[data-save]').hidden);`)
			rows, _, err = r.ProjectChannels(ctx, project, nil, true)
			require.NoError(t, err)
			require.Equal(t, "task", rows[0].Routes[0].Destination)
			require.Equal(t, hidden.ID, rows[0].Routes[0].Defaults.AgentID)
		})
	}
}

func TestBrowserFunctional_ChannelAccessRoutingDeletedAgentBrowser(t *testing.T) {
	chrome := findChromeForBrowserTest(t)
	if chrome == "" || testing.Short() {
		t.Skip("requires Chrome")
	}
	tc := newWebhookTestContext(t)
	ctx := targetOwnerContext(t)
	actor, _ := models.PrincipalFromContext(ctx)
	project := tc.CreateProject().WithName("Studio").Build().ID
	agent := tc.createProjectAgent(t, project, "Developer")
	// Keep Reviewer beyond the automation query's maximum page size.
	for i := range 101 {
		tc.createProjectAgent(t, project, "Agent "+strconv.Itoa(i))
	}
	tc.createProjectAgent(t, project, "Reviewer")
	other := tc.CreateProject().WithName("Other").Build()
	tc.createProjectAgent(t, other.ID, "Other project agent")
	db := tc.stores.ChannelConnections
	r := service.NewChannelMessageRouter(tc.stores.ChannelTargets, tc.stores.Settings)
	r.ConfigureConnections(db, nil, db.Authorize)
	tc.handler.SetChannelMessageRouter(r)
	require.NoError(t, db.Save(ctx, channel.Connection{ID: "first", DisplayName: "first", Provider: "slack", Scope: "app", Account: "first", CredentialRef: "ref", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true}, 0))
	require.NoError(t, db.Assign(ctx, project, "first", true, false, 0))
	rows, _, err := r.ProjectChannels(ctx, project, nil, true)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	rows[0].Routes = []models.ChannelRule{{Destination: "task", Agent: agent.ID, Priority: 3, Auto: models.GitOff, Defaults: models.WebhookTaskDefaults{AgentID: "removed-model"}}}
	_, _, err = r.ProjectChannels(ctx, project, rows, true)
	require.NoError(t, err)
	require.NoError(t, tc.agentRepo.Delete(ctx, agent.ID))

	base := strings.Split(permissionBrowserCommon, "click('Inbound');")[0]
	checkChannelEditorBrowser(t, chrome, tc.echo, actor, project, "/channels/routing", base+`
 const task=()=>Array.from(root.querySelectorAll('.cp-field')).find(b=>b.querySelector('small').textContent==='Task');
 const editor=()=>{task().click();return Array.from(root.querySelectorAll('.cp-popup label')).find(l=>l.querySelector('span').textContent==='Agent').querySelector('select')};
 assert(task().textContent.includes('Unavailable · High'),'missing agent shown as '+task().textContent);
 const model=()=>Array.from(root.querySelectorAll('.cp-popup label')).find(l=>l.querySelector('span').textContent==='Model').querySelector('select');
 const agents=editor();
 const options=Array.from(agents.options, o=>o.text);
 assert(options.includes('Reviewer'),'missing eligible agent beyond first 100');
 assert(!options.includes('Other project agent'),'agent from another project offered');
 const missing=agents.selectedOptions[0];
 const unavailable=model().selectedOptions[0];
 assert(unavailable.value==='removed-model' && unavailable.text==='Unavailable' && unavailable.disabled,'deleted model not marked unavailable');
 assert(missing.value && missing.text==='Unavailable' && missing.disabled,'missing agent must be shown but unavailable');
 click('Done');assert(q('[data-save]').hidden,'opening the editor changed the saved agent');
 click('Add rule');click('first');
 const source=q('.cp-popup input');source.value='C456';source.dispatchEvent(new Event('input'));click('Done');
 const other=()=>Array.from(root.querySelectorAll('.cp-field')).find(b=>b.querySelector('small').textContent==='Destination' && b.parentElement.textContent.includes('C456'));
 other().click();click('Task');click('Save changes');await wait(()=>q('[data-save]').hidden);
 assert(other().textContent.includes('Task') && task().textContent.includes('Unavailable'),'saving another source changed the broken rule');
 for(const name of ['Reviewer','Default']){
   const s=editor();
   if(name==='Default') assert(s.selectedOptions[0].text==='Reviewer','saved agent missing on reopen');
   s.value=Array.from(s.options).find(o=>o.text===name).value;s.dispatchEvent(new Event('change'));
   if(name==='Reviewer'){
     assert(model().value==='removed-model','missing selection was discarded');
     model().value='';model().dispatchEvent(new Event('change'));
   }else assert(model().selectedOptions[0].text==='Default','model not reset');
   click('Done');click('Save changes');await wait(()=>q('[data-save]').hidden);
   assert(task().textContent.includes(name+' · High'),'wrong saved agent');
 }`)
	rows, _, err = r.ProjectChannels(ctx, project, nil, true)
	require.NoError(t, err)
	require.Empty(t, rows[0].Routes[0].Agent)
	require.Empty(t, rows[0].Routes[0].Defaults.AgentID)
}

func TestBrowserFunctional_ChannelAccessWebhookBrowser(t *testing.T) {
	chrome := findChromeForBrowserTest(t)
	if testing.Short() || chrome == "" {
		t.Skip("requires Chrome")
	}
	tc := newWebhookTestContext(t)
	ctx := targetOwnerContext(t)
	actor, _ := models.PrincipalFromContext(ctx)
	db := tc.stores.ChannelConnections
	r := service.NewChannelMessageRouter(tc.stores.ChannelTargets, tc.stores.Settings)
	r.ConfigureConnections(db, nil, db.Authorize)
	r.OpenNative(nil, nil, "")
	tc.handler.SetChannelMessageRouter(r)
	tc.CreateProject().WithName("Studio").Build()
	checkChannelEditorBrowser(t, chrome, tc.echo, actor, models.AllProjectsID, "/channels", strings.Split(permissionBrowserCommon, " const root=")[0]+`
 try {
 const q=s=>document.querySelector(s);
 if (!sessionStorage.saved){
 window.openWebhookCreateModal();const name=q('#webhook_name');name.value='Deployment';
 if(!q('#webhook_url_display').value.includes('/webhooks/inbound/') ||q('#webhook_secret_display').value.length!==64)throw Error('credentials');
 sessionStorage.saved='true';name.form.requestSubmit();return;
 }
 const card=q('[data-card-select-id^="channel:endpoint:"]');if(!card ||card.dataset.webhookName!=='Deployment')throw Error('missing saved endpoint');
 await window.openWebhookEditModal(card.dataset.webhookId);
 if(q('#webhook_name').value!=='Deployment'||!q('#webhook_enabled').checked)throw Error('edit');`)
}

func TestChannelAccessBulkAndDefault(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := targetOwnerContext(t)
	db := tc.stores.ChannelConnections
	r := service.NewChannelMessageRouter(tc.stores.ChannelTargets, tc.stores.Settings)
	r.ConfigureConnections(db, nil, db.Authorize)
	project := tc.CreateProject().WithName("Studio").Build().ID
	for _, id := range []string{"one", "two", "three"} {
		provider := "telegram"
		if id == "three" {
			provider = "github"
		}
		require.NoError(t, db.Save(ctx, channel.Connection{ID: id, Provider: provider, DisplayName: id, Account: id, OwnerKind: "organization", OwnerID: models.DefaultOrgID, CredentialRef: "ref", Scope: "app", Enabled: true}, 0))
	}
	require.NoError(t, db.Assign(ctx, project, "three", true, true, 0))
	load := func() map[string]models.ChannelAccess {
		rows, _, err := r.ProjectChannels(ctx, project, nil, false)
		require.NoError(t, err)
		m := map[string]models.ChannelAccess{}
		for _, row := range rows {
			m[row.ID] = row
		}
		require.Len(t, m, 3)
		return m
	}
	save := func(rows ...models.ChannelAccess) error {
		_, _, err := r.ProjectChannels(ctx, project, rows, false)
		return err
	}
	m := load()
	one, two, gh := m["one"], m["two"], m["three"]
	require.True(t, gh.Active && gh.Default)
	gh.Active, gh.Default = false, false
	one.Active, one.Default, two.Active = true, true, true
	require.ErrorIs(t, save(one, gh), channel.ErrConflict)
	require.False(t, load()["one"].Active)
	require.NoError(t, save(one, two))
	stale := one
	m = load()
	one, two = m["one"], m["two"]
	require.True(t, one.Default)
	require.True(t, two.Active && !two.Default)
	one.Default, two.Default = false, true
	require.ErrorIs(t, save(two, stale), channel.ErrConflict)
	require.True(t, load()["one"].Default)
	require.NoError(t, save(two, one))
	m = load()
	require.True(t, m["two"].Default && !m["one"].Default)
	two = m["two"]
	two.Active, two.Default = false, false
	require.NoError(t, save(two))
	require.False(t, load()["two"].Default)
}

func TestChannelAccessDisabledConnection(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := targetOwnerContext(t)
	db := tc.stores.ChannelConnections
	r := service.NewChannelMessageRouter(tc.stores.ChannelTargets, tc.stores.Settings)
	r.ConfigureConnections(db, nil, db.Authorize)
	project := tc.CreateProject().WithName("Studio").Build().ID
	c := channel.Connection{ID: "one", Provider: "email", Scope: "acct", Account: "a@example.com", OwnerKind: "organization", OwnerID: models.DefaultOrgID, CredentialRef: "ref", Enabled: true}
	require.NoError(t, db.Save(ctx, c, 0))
	require.NoError(t, db.Assign(ctx, project, c.ID, true, true, 0))
	read := func(routing bool) []models.ChannelAccess {
		rows, _, err := r.ProjectChannels(ctx, project, nil, routing)
		require.NoError(t, err)
		return rows
	}
	save := func(a models.ChannelAccess, routing bool) error {
		_, _, err := r.ProjectChannels(ctx, project, []models.ChannelAccess{a}, routing)
		return err
	}
	a := read(true)[0]
	a.Routes = []models.ChannelRule{{Destination: "task", Title: "Preserved"}}
	require.NoError(t, save(a, true))
	c.Enabled = false
	require.NoError(t, db.Save(ctx, c, 1))
	require.Empty(t, read(true))
	_, err := r.Permissions(ctx, project, []channel.Changes{{Provider: c.Provider}}, false)
	require.ErrorIs(t, err, channel.ErrUnavailable)
	a = read(false)[0]
	require.True(t, a.Active && a.Default && !a.Enabled)
	a.Routes = nil
	a.Enabled = true
	require.ErrorIs(t, save(a, true), channel.ErrConflict)
	c.Enabled = true
	require.NoError(t, db.Save(ctx, c, 2))
	require.Equal(t, "Preserved", read(true)[0].Routes[0].Title)
	c.Enabled = false
	require.NoError(t, db.Save(ctx, c, 3))
	a = read(false)[0]
	a.Active, a.Default = false, false
	require.NoError(t, save(a, false))
	a = read(false)[0]
	a.Enabled, a.Active = true, true
	require.ErrorIs(t, save(a, false), channel.ErrConflict)
	require.ErrorIs(t, db.Assign(ctx, project, c.ID, true, false, a.Revision), channel.ErrConflict)
	require.False(t, read(false)[0].Active)
}

func TestChannelAccessWebhookAutoPRRepository(t *testing.T) {
	tc := newWebhookTestContext(t)
	ctx := targetOwnerContext(t)
	project := tc.CreateProject().WithName("Fork").Build()
	project.RepoURL = "https://github.com/contributor/fork"
	require.NoError(t, tc.handler.projectSvc.UpdateSettings(ctx, project))
	db := tc.stores.ChannelConnections
	r := service.NewChannelMessageRouter(tc.stores.ChannelTargets, tc.stores.Settings)
	r.ConfigureConnections(db, nil, db.Authorize)
	tc.handler.SetChannelMessageRouter(r)
	upstream := "https://github.com/maintainer/original"
	hook := &models.WebhookEndpoint{ProjectID: project.ID, Name: "Deploy", Enabled: true, DefaultPriority: 2,
		GitAutoAction: models.GitCreatePR, MergeTargetBranch: "develop", TaskDefaults: models.WebhookTaskDefaults{AutoPRTargetURL: &upstream}}
	require.NoError(t, tc.webhookRepo.Create(ctx, hook))
	load := func() models.ChannelAccess {
		t.Helper()
		rows, _, err := r.ProjectChannels(ctx, project.ID, nil, true)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Len(t, rows[0].Routes, 1)
		return rows[0]
	}
	row := load()
	require.Equal(t, &upstream, row.Routes[0].Defaults.AutoPRTargetURL)
	row.Routes[0].Priority = 3
	tc.saveRoutingRule(t, project.ID, row, 200)
	row = load()
	require.Equal(t, &upstream, row.Routes[0].Defaults.AutoPRTargetURL)
	res := tc.jsonRequest("POST", "/webhooks/inbound/"+hook.PathToken, `{"event_type":"test","summary":"Build","auto_pr_target":"project"}`, map[string]string{"X-Webhook-Secret": hook.Secret})
	require.Equal(t, 202, res.Code, res.Body.String())
	task := tc.expectSubmittedTasks(t, 1)[0]
	require.Equal(t, &upstream, task.AutoPRTargetURL)
	require.Equal(t, "develop", task.MergeTargetBranch)
	require.Equal(t, 3, task.Priority)

	// The form can select a repository, but it cannot assign an arbitrary URL.
	other := "https://github.com/other/repo"
	row.Routes[0].Defaults.AutoPRTargetURL = &other
	row.Routes[0].Destination = "off"
	tc.saveRoutingRule(t, project.ID, row, 200)
	row = load()
	require.Equal(t, &upstream, row.Routes[0].Defaults.AutoPRTargetURL)
	row.Routes[0].Destination = "task"
	row.Routes[0].AutoPRTarget = other
	tc.saveRoutingRule(t, project.ID, row, 400)
	row.Routes[0].AutoPRTarget = "project"
	tc.saveRoutingRule(t, project.ID, row, 200)
	row = load()
	require.Empty(t, row.Routes[0].AutoPRTarget)
	require.Equal(t, "", *row.Routes[0].Defaults.AutoPRTargetURL)
	row.Routes[0].AutoPRTarget = "inherit"
	tc.saveRoutingRule(t, project.ID, row, 200)
	require.Nil(t, load().Routes[0].Defaults.AutoPRTargetURL)
}

func TestBrowserFunctional_ChannelRoutingAutoPRRepository(t *testing.T) {
	chrome := findChromeForBrowserTest(t)
	if testing.Short() || chrome == "" {
		t.Skip("requires Chrome")
	}
	tc := newWebhookTestContext(t)
	ctx := targetOwnerContext(t)
	actor, _ := models.PrincipalFromContext(ctx)
	project := tc.CreateProject().WithName("Fork").Build()
	project.RepoURL = "https://github.com/contributor/fork"
	require.NoError(t, tc.handler.projectSvc.UpdateSettings(ctx, project))
	provider := &changesGitHubProvider{fakeGitHubService: &fakeGitHubService{resolveRepoFn: func(_ context.Context, raw, path string) (*service.GitHubRepoRef, error) {
		ref, err := service.ParseGitHubRepoURL(raw)
		return &ref, err
	}}}
	tc.handler.SetGitHubService(provider)
	db := tc.stores.ChannelConnections
	r := service.NewChannelMessageRouter(tc.stores.ChannelTargets, tc.stores.Settings)
	r.ConfigureConnections(db, nil, db.Authorize)
	tc.handler.SetChannelMessageRouter(r)
	tc.createEndpoint(t, project.ID, "Build", true)
	base := strings.Split(permissionBrowserCommon, "click('Inbound');")[0] + `
 const git=()=>Array.from(root.querySelectorAll('.cp-field')).find(b=>b.querySelector('small').textContent==='Git').click();
 const repo=()=>Array.from(root.querySelectorAll('.cp-popup label')).find(l=>l.querySelector('span')?.textContent==='Repository')?.querySelector('select');
 const choose=value=>{repo().value=value;repo().dispatchEvent(new Event('change'))};
 const save=async()=>{click('Done');click('Save changes');await wait(()=>q('[data-save]').hidden)};
 git();`
	checkChannelEditorBrowser(t, chrome, tc.echo, actor, project.ID, "/channels/routing", base+`
 assert(!repo(),'repository visible while Git is off');click('Create PR');
 assert(repo().value==='inherit','new rule must inherit');
 await wait(()=>repo().textContent.includes('maintainer/original'));
 choose('upstream:maintainer/original');await save();`)
	provider.parentURL = "https://github.com/maintainer/renamed"
	checkChannelEditorBrowser(t, chrome, tc.echo, actor, project.ID, "/channels/routing", base+`
 await wait(()=>repo().textContent.includes('maintainer/renamed'));
 assert(repo().value==='upstream' && repo().selectedOptions[0].text==='maintainer/original','parent change replaced saved upstream');
 click('Done');assert(q('[data-save]').hidden,'unchanged repository staged');
 git();await wait(()=>repo().textContent.includes('maintainer/renamed'));choose('upstream:maintainer/renamed');await save();`)
	rows, _, err := r.ProjectChannels(ctx, project.ID, nil, true)
	require.NoError(t, err)
	require.Equal(t, &provider.parentURL, rows[0].Routes[0].Defaults.AutoPRTargetURL)

	// Bulk task edits must leave each rule's Git settings alone.
	local := ""
	other := &models.WebhookEndpoint{ProjectID: project.ID, Name: "Other", Enabled: true, DefaultPriority: 2,
		GitAutoAction: models.GitCreatePR, TaskDefaults: models.WebhookTaskDefaults{AutoPRTargetURL: &local}}
	require.NoError(t, tc.webhookRepo.Create(ctx, other))
	checkChannelEditorBrowser(t, chrome, tc.echo, actor, project.ID, "/channels/routing", strings.TrimSuffix(base, "git();")+`
 q('input[aria-label="Select all"]').click();click('Git');
 await wait(()=>repo().textContent.includes('maintainer/renamed'));
 assert(repo().selectedOptions[0].text==='Mixed','mixed repositories displayed as a single target');
 click('Done');assert(q('[data-save]').hidden,'unchanged mixed targets staged');
 window.confirm=()=>true;click('Task');
 const priority=Array.from(root.querySelectorAll('.cp-popup label')).find(l=>l.querySelector('span')?.textContent==='Priority').querySelector('select');
 priority.value='4';priority.dispatchEvent(new Event('change'));await save();`)
	rows, _, err = r.ProjectChannels(ctx, project.ID, nil, true)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Equal(t, 4, row.Routes[0].Priority)
		want := &provider.parentURL
		if row.Name == other.Name {
			want = &local
		}
		require.Equal(t, want, row.Routes[0].Defaults.AutoPRTargetURL)
	}
}
