package handler

import (
	"context"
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
	a := tc.CreateProject().WithName("First").Build()
	b := tc.CreateProject().WithName("Second").Build()
	hook := &models.WebhookEndpoint{Name: "Shared", Enabled: true, PathToken: strings.Repeat("a", 32), Secret: strings.Repeat("b", 64)}
	_, err := r.WebhookConnections().GlobalWebhook(ctx, "save", hook)
	require.NoError(t, err)
	send := func(w *models.WebhookEndpoint, want int) {
		res := tc.jsonRequest("POST", "/webhooks/inbound/"+w.PathToken, `{"summary":"ping"}`, map[string]string{"X-Webhook-Secret": w.Secret})
		require.Equal(t, want, res.Code, res.Body.String())
	}
	send(hook, 403)
	access := func(p string) models.ChannelAccess {
		rows, _, e := r.ProjectChannels(ctx, p, nil, false)
		require.NoError(t, e)
		require.Len(t, rows, 1)
		return rows[0]
	}
	for _, p := range []string{a.ID, b.ID} {
		row := access(p)
		require.False(t, row.Active)
		row.Active = true
		_, _, err = r.ProjectChannels(ctx, p, []models.ChannelAccess{row}, false)
		require.NoError(t, err)
		row = access(p)
		require.True(t, row.Active)
		row.Routes = []models.ChannelRule{{Destination: "task", Title: p + " {{summary}}", Priority: 3, Auto: models.GitOff, Defaults: models.WebhookTaskDefaults{Category: models.CategoryBacklog}}}
		_, _, err = r.ProjectChannels(ctx, p, []models.ChannelAccess{row}, true)
		require.NoError(t, err)
		snap, err := db.Permissions(ctx, p, []channel.Changes{{Provider: "webhook"}}, false)
		require.NoError(t, err)
		_, err = db.Permissions(ctx, p, []channel.Changes{{Provider: "webhook", Version: snap[0].Version, Edits: []channel.Edit{{IDs: []string{row.ID}, Field: "inbound.endpoint", Op: "mode", Mode: "enabled"}}}}, true)
		require.NoError(t, err)
	}
	send(hook, 202)
	for _, p := range []string{a.ID, b.ID} {
		tasks, e := tc.taskRepo.ListByProject(ctx, p, "")
		require.NoError(t, e)
		require.Len(t, tasks, 1)
		require.Equal(t, p+" ping", tasks[0].Title)
		require.Equal(t, models.CategoryBacklog, tasks[0].Category)
	}
	row := access(a.ID)
	row.Active = false
	_, _, err = r.ProjectChannels(ctx, a.ID, []models.ChannelAccess{row}, false)
	require.NoError(t, err)
	send(hook, 202)
	tasks, e := tc.taskRepo.ListByProject(ctx, a.ID, "")
	require.NoError(t, e)
	require.Len(t, tasks, 1)
	legacy := tc.createEndpoint(t, tc.CreateProject().WithName("Original").Build().ID, "Original", true)
	send(legacy, 202)
}
func TestChannelAccessRoutingBrowser(t *testing.T) {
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
	base := strings.Split(permissionBrowserCommon, "click('Inbound');")[0]
	checkChannelEditorBrowser(t, chrome, e, actor, p.ID+"&view=access", "/channels/permissions", base+`
 const enable=()=>{q('.cp-field').click();click('Enabled')};enable();click('Cancel');assert(q('.cp-field').textContent.includes('Disabled'),'cancel');enable();q('.cp-fields input').click();click('Save changes');await wait(()=>q('[data-save]').hidden);`)
	rows, _, err := r.ProjectChannels(ctx, p.ID, nil, false)
	require.NoError(t, err)
	require.True(t, rows[0].Active && rows[0].Default)
	require.False(t, rows[1].Active)
	checkChannelEditorBrowser(t, chrome, e, actor, p.ID, "/channels/routing", base+`
 click('Add rule');click('first');
 const input=(selector,value)=>{const node=q('.cp-popup '+selector);node.value=value;node.dispatchEvent(new Event('input'))};
 input('input','C123');click('Done');
 const field=label=>Array.from(root.querySelectorAll('.cp-field')).find(b=>b.querySelector('small').textContent===label && b.parentElement.textContent.includes('C123'));
 field('Destination').click();click('Task');
 field('Task').click();input('input','Bug {{message}}');click('Done');
 field('Git').click();click('Create PR');input('input','develop');click('Done');
 click('Save changes');await wait(()=>q('[data-save]').hidden);
 assert(field('Git').textContent.includes('develop'),'saved target');`)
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
	require.Equal(t, models.GitCreatePR, specific.Auto)
	require.Equal(t, "develop", specific.Branch)
}

func TestChannelAccessWebhookBrowser(t *testing.T) {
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
