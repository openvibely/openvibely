package service

import (
	"context"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/automationfixture"
	"github.com/stretchr/testify/require"
)

type githubOptionsFixture struct{ *channelFixture }

func (f githubOptionsFixture) Send(ctx context.Context, a channel.Action) channel.Result {
	result := f.channelFixture.Send(ctx, a)
	if a.Subject == "CreateIssue" {
		result.Data = []byte(`{"Number":42}`)
	}
	if a.Subject == "RepositoryOptions" {
		result.Data = []byte(`{"default_branch":"main"}`)
		if a.Target == "github.com/acme/example" {
			result.Data = []byte(`{"parent":{"Owner":"upstream","Name":"example","FullName":"upstream/example","HTMLURL":"https://github.com/upstream/example"}}`)
		}
	}
	return result
}

func TestChannelPermissionDispatch(t *testing.T) {
	ctx, env, _, _, _, _, _, p, r, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, Role: "owner"})
	store := env.ChannelConnections
	m := channel.NewManager(3, store)
	defer m.Shutdown(ctx)
	r.ConfigureConnections(store, m, store.Authorize)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	started := make(chan channel.Generation, 3)
	writes := make(chan channel.Action, 20)
	for _, provider := range []string{"x", "github", "slack"} {
		m.Register(provider, func(_ context.Context, c channel.Connection) (channel.Runtime, error) {
			fixture := &channelFixture{c, started, writes}
			if c.Provider == "github" {
				return githubOptionsFixture{fixture}, nil
			}
			return fixture, nil
		})
		c := channel.Connection{ID: provider, Provider: provider, Scope: "github.com", Account: "42", OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "fixture"}
		require.NoError(t, store.Save(ctx, c, 0))
		require.NoError(t, store.Assign(ctx, p.ID, c.ID, true, false, 0))
	}
	require.NoError(t, r.ReloadConnections(ctx))
	for range 3 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("fixture missing")
		}
	}
	require.NoError(t, env.ChannelTargets.ReplaceProjectTargets(ctx, p.ID, []models.ChannelTarget{
		{ID: "target", ConnectionID: "x", Platform: "x", TargetKind: "account", TargetID: "me", Name: "news", Home: true},
		{ID: "dm", ConnectionID: "slack", Platform: "slack", TargetKind: "channel", TargetID: "D123", Name: "private", Home: true},
	}))
	set := func(provider string, modes map[string]string) {
		t.Helper()
		change := channel.Changes{Provider: provider}
		view, err := r.Permissions(ctx, p.ID, []channel.Changes{change}, false)
		require.NoError(t, err)
		change.Version = view[0].Version
		for field, mode := range modes {
			change.Edits = append(change.Edits, channel.Edit{IDs: []string{""}, Field: field, Op: "mode", Mode: mode})
		}
		_, err = r.Permissions(ctx, p.ID, []channel.Changes{change}, true)
		require.NoError(t, err)
	}
	pending := func() string {
		t.Helper()
		alerts, err := env.Alerts.ListByProject(ctx, p.ID, 30)
		require.NoError(t, err)
		for _, a := range alerts {
			if a.DecisionState == models.AlertDecisionPending {
				return a.ID
			}
		}
		t.Fatal("missing review")
		return ""
	}
	send := func(target string) SendMessageResult {
		return r.Send(ctx, p.ID, SendMessageRequest{Target: target, Message: "exact"})
	}
	t.Run("Slack DM conversation IDs", func(t *testing.T) {
		set("slack", map[string]string{"actions.send": "allow", "outbound.channel": "all", "outbound.user": "all", "actions.dm": "off"})
		for _, target := range []string{"slack:D456", "slack:#private", "slack"} {
			require.False(t, send(target).OK, target)
		}
		require.Empty(t, writes)
		require.True(t, send("slack:C123").OK)
		require.Equal(t, "C123", (<-writes).Target)
		set("slack", map[string]string{"actions.dm": "ask"})
		require.Equal(t, channel.ErrReview.Error(), send("slack:#private").Error)
		require.Empty(t, writes)
		_, err := r.ReviewChannelAction(ctx, p.ID, pending(), "approved")
		require.NoError(t, err)
		require.Len(t, writes, 1)
		require.Equal(t, "D123", (<-writes).Target)
		set("slack", map[string]string{"actions.dm": "allow", "outbound.user": "list"})
		require.False(t, send("slack:D456").OK)
		require.Empty(t, writes)
		set("slack", map[string]string{"outbound.user": "all", "outbound.channel": "list"})
		require.True(t, send("slack:D456").OK)
		require.Equal(t, "D456", (<-writes).Target)
	})
	draft := func() SendMessageResult {
		return r.SendDirectTarget(ctx, p.ID, ChannelTarget{ConnectionID: "x", Platform: "x", TargetKind: "account", TargetID: "me"}, SendMessageRequest{Message: "draft"})
	}
	for _, target := range []string{"x", "x:#news", "x:me"} {
		require.False(t, send(target).OK)
	}
	require.False(t, draft().OK)
	require.Empty(t, writes)
	set("x", map[string]string{"actions.send": "ask", "outbound.account": "all"})
	require.Equal(t, channel.ErrReview.Error(), send("x:#news").Error)
	require.Empty(t, writes)
	id := pending()
	require.Error(t, env.Alerts.SetDecision(ctx, p.ID, id, models.AlertDecisionApproved))
	_, err := r.ReviewChannelAction(ctx, "wrong", id, "approved")
	require.Error(t, err)
	require.Empty(t, writes)
	handled, err := r.ReviewChannelAction(ctx, p.ID, id, "approved")
	require.True(t, handled)
	require.NoError(t, err)
	require.Len(t, writes, 1)
	require.Equal(t, "exact", (<-writes).Body)
	_, err = r.ReviewChannelAction(ctx, p.ID, id, "approved")
	require.Error(t, err)
	require.Empty(t, writes)
	require.Equal(t, channel.ErrReview.Error(), draft().Error)
	id = pending()
	set("x", map[string]string{"actions.send": "allow"})
	_, err = r.ReviewChannelAction(ctx, p.ID, id, "approved")
	require.Error(t, err)
	require.Empty(t, writes)
	for _, target := range []string{"x", "x:#news", "x:me"} {
		require.True(t, send(target).OK, target)
	}
	require.True(t, draft().OK)
	require.Len(t, writes, 4)
	for range 4 {
		<-writes
	}
	o, err := store.Resolve(ctx, p.ID, "x", "x")
	require.NoError(t, err)
	o.Principal = models.BootstrapUserID
	require.NoError(t, store.Queue(ctx, "scheduled", channel.Action{Operation: "send", Origin: o, Kind: "account", Target: "me", Body: "later"}, time.Now()))
	m.SetLimit("x", func(context.Context, channel.Connection, string) error {
		set("x", map[string]string{"actions.send": "off"})
		return nil
	})
	require.NoError(t, r.DeliverJob(ctx, "scheduled"))
	require.Empty(t, writes)
	gh := &GitHubService{channelRouter: r}
	repo := &GitHubRepoRef{ProjectID: p.ID, FullName: "acme/example", Owner: "acme", Name: "example", HTMLURL: "https://github.com/acme/example"}
	require.Error(t, gh.CloseIssue(ctx, repo, 3))
	require.Empty(t, writes)
	set("github", map[string]string{"actions.close": "ask", "outbound.repository": "all"})
	require.ErrorIs(t, gh.CloseIssue(ctx, repo, 3), channel.ErrReview)
	require.Empty(t, writes)
	alerts, err := env.Alerts.ListByProject(ctx, p.ID, 30)
	require.NoError(t, err)
	for _, a := range alerts {
		if a.Title == "Review github close" {
			_, err = r.ReviewChannelAction(ctx, p.ID, a.ID, "approved")
			require.NoError(t, err)
		}
	}
	require.Len(t, writes, 1)
	require.Equal(t, "close", (<-writes).Operation)
	require.Error(t, gh.CommentOnIssue(ctx, repo, 3, "comment"))
	require.Empty(t, writes)

	set("github", map[string]string{"actions.create_issue": "allow", "actions.labels": "off"})
	labeled := GitHubCreateIssueRequest{Title: "Example", Labels: []string{"bug"}}
	_, err = gh.CreateIssue(ctx, repo, labeled)
	require.Empty(t, writes)
	require.ErrorIs(t, err, channel.ErrUnavailable)
	_, err = gh.CreateIssue(ctx, repo, GitHubCreateIssueRequest{Title: "No labels"})
	require.NoError(t, err)
	require.Len(t, writes, 1)
	require.Equal(t, "create_issue", (<-writes).Operation)

	set("github", map[string]string{"actions.labels": "ask"})
	_, err = gh.CreateIssue(ctx, repo, labeled)
	require.ErrorIs(t, err, channel.ErrReview)
	require.Empty(t, writes)
	alerts, err = env.Alerts.ListByProject(ctx, p.ID, 30)
	require.NoError(t, err)
	for _, a := range alerts {
		if a.Title == "Review github create_issue" {
			_, err = r.ReviewChannelAction(ctx, p.ID, a.ID, "approved")
			require.NoError(t, err)
		}
	}
	require.Len(t, writes, 1)
	approved := <-writes
	require.Equal(t, "create_issue", approved.Operation)
	require.Contains(t, approved.Body, `"Labels":["bug"]`)
	set("github", map[string]string{"actions.labels": "allow"})
	_, err = gh.CreateIssue(ctx, repo, labeled)
	require.NoError(t, err)
	require.Len(t, writes, 1)
	require.Equal(t, approved.Body, (<-writes).Body)

	set("github", map[string]string{"actions.read": "allow"})
	fork, err := gh.RepositoryOptions(ctx, repo)
	require.NoError(t, err)
	require.NotNil(t, fork.Parent)
	require.Equal(t, p.ID, fork.Parent.ProjectID)
	require.Equal(t, "github.com/acme/example", (<-writes).Target)
	parent, err := gh.RepositoryOptions(ctx, fork.Parent)
	require.NoError(t, err)
	require.Equal(t, "main", parent.DefaultBranch)
	require.Equal(t, "github.com/upstream/example", (<-writes).Target)
	set("github", map[string]string{"actions.read": "off"})
	_, err = gh.RepositoryOptions(ctx, fork.Parent)
	require.ErrorIs(t, err, channel.ErrUnavailable)
	require.Empty(t, writes)
}

type discordPublicationProvider struct {
	*deliveryProvider
	recipient string
}

func (p *discordPublicationProvider) DiscordDMRecipient(_ context.Context, id string) (string, error) {
	if id != "111" || p.recipient == "" {
		return "", channel.ErrUnavailable
	}
	return p.recipient, nil
}

func TestChannelPermissionPublication(t *testing.T) {
	t.Run("email", func(t *testing.T) { testManagedPublication(t, false) })
	t.Run("discord", func(t *testing.T) { testManagedPublication(t, true) })
}
func testManagedPublication(t *testing.T, discord bool) {
	h := newAutomationSaveStoreHarness(t, "Managed publication")
	project := h.project.ID
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	human := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	s := h.stores.ChannelConnections
	c := channel.Connection{ID: "mail", Provider: "email", Scope: "fixture", Account: "sender@example.org", OwnerKind: "organization", OwnerID: "default", CredentialRef: "fixture", Enabled: true}
	if discord {
		c.Provider, c.ID, c.Account = "discord", "bot", "42"
	}
	require.NoError(t, s.Save(human, c, 0))
	require.NoError(t, s.Assign(human, project, c.ID, true, false, 0))
	change := channel.Changes{Provider: c.Provider}
	snap, err := s.Permissions(human, project, []channel.Changes{change}, false)
	require.NoError(t, err)
	change.Version = snap[0].Version
	origin, err := s.Resolve(human, project, c.Provider, c.ID)
	require.NoError(t, err)
	recipient := channel.Member{ID: "team@example.org"}
	if !discord {
		require.NoError(t, s.RecordMember(human, origin, "outbound.email", recipient, false))
	}
	change.Edits = []channel.Edit{
		{IDs: []string{""}, Field: "actions.send", Op: "mode", Mode: "ask"},
		{IDs: []string{""}, Field: "outbound.email", Op: "add", Members: []channel.Member{recipient}},
	}
	if discord {
		change.Edits = append(change.Edits[:1], channel.Edit{IDs: []string{""}, Field: "actions.dm", Op: "mode", Mode: "ask"}, channel.Edit{IDs: []string{""}, Field: "outbound.user", Op: "mode", Mode: "all"})
	}
	snap, err = s.Permissions(human, project, []channel.Changes{change}, true)
	require.NoError(t, err)
	target := models.ChannelTarget{ID: "news", ConnectionID: c.ID, ProjectID: project, Name: "news", Platform: "email", TargetKind: "email", TargetID: recipient.ID}
	if discord {
		target.Platform, target.TargetKind, target.TargetID = "discord", "channel", "111"
	}
	require.NoError(t, h.stores.ChannelTargets.ReplaceProjectTargets(human, project, []models.ChannelTarget{target}))
	h.drafts.SetPublicationTargets(h.stores.ChannelTargets)
	candidate := automationfixture.Publication()
	for i, n := range candidate.Nodes {
		if n.Role == "publish_to_channel" {
			candidate.Nodes[i].Config["destination"] = target.ID
		}
	}
	saved, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: candidate})
	require.NoError(t, err)
	d := saved.Definition
	binding := func(key string) models.AutomationBinding {
		return models.AutomationBinding{AutomationID: d.Automation.ID, VersionID: d.Version.ID, NodeID: automationNodeByKey(t, d, key).ID}
	}
	source := WithAutomationContext(ctx, models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{binding("draft")}})
	task := automationResourceID(t, d, "draft", "task")
	svc := NewAlertService(h.stores.Alerts, nil)
	m := channel.NewManager(1, s)
	defer m.Shutdown(ctx)
	writes := make(chan channel.Action, 3)
	started := make(chan channel.Generation, 1)
	provider := &deliveryProvider{}
	dm := &discordPublicationProvider{provider, "222"}
	m.Register(c.Provider, func(_ context.Context, c channel.Connection) (channel.Runtime, error) {
		provider.channelFixture = channelFixture{c, started, writes}
		if discord {
			return dm, nil
		}
		return provider, nil
	})
	r := NewChannelMessageRouter(h.stores.ChannelTargets, h.stores.Settings)
	r.ConfigureConnections(s, m, s.Authorize)
	svc.SetChannelMessageRouter(r)
	require.NoError(t, r.ReloadConnections(human))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture missing")
	}
	approve := func(text string) *models.Alert {
		a, err := svc.CreateActionable(source, &models.Alert{ProjectID: project, SourceTaskID: &task, Title: "Draft", Body: text, Metadata: map[string]any{"subject": "Subject"}})
		require.NoError(t, err)
		require.NoError(t, svc.ReviewPublication(human, project, a.ID, a.Publication.Revision, "approve", "", ""))
		require.Empty(t, writes)
		return a
	}
	first := approve("first")
	if discord {
		stored, err := svc.GetByID(human, project, first.ID)
		require.NoError(t, err)
		require.Equal(t, "111", stored.Publication.Target.TargetID)
		require.Equal(t, "222", stored.Publication.DiscordRecipient)
		dm.recipient = "333"
		require.NoError(t, svc.deliverPublications(human, r, project, binding("inbox")))
		require.Empty(t, writes)
		retry := func() error {
			return svc.ReviewPublication(human, project, first.ID, first.Publication.Revision, "retry", "", "")
		}
		require.Error(t, retry())
		dm.recipient = ""
		require.Error(t, retry())
		dm.recipient = "222"
		require.NoError(t, retry())
		require.Empty(t, writes)
		require.NoError(t, svc.deliverPublications(human, r, project, binding("inbox")))
		require.Len(t, writes, 1)
		got := <-writes
		require.Equal(t, "user", got.Kind)
		require.Equal(t, "222", got.Target)
		require.Equal(t, "111", got.DiscordConversation)
		return
	}
	require.NoError(t, s.RecordMember(human, origin, "outbound.email", recipient, true))
	require.NoError(t, svc.deliverPublications(human, r, project, binding("inbox")))
	require.Empty(t, writes)
	blocked, err := svc.GetByID(human, project, first.ID)
	require.NoError(t, err)
	require.Contains(t, blocked.ProcessingError, "Nothing was sent")
	require.True(t, blocked.CanRetryPublication())
	require.NoError(t, s.RecordMember(human, origin, "outbound.email", recipient, false))
	require.NoError(t, svc.ReviewPublication(human, project, first.ID, first.Publication.Revision, "retry", "", ""))
	require.NoError(t, svc.deliverPublications(human, r, project, binding("inbox")))
	require.Len(t, writes, 1)
	require.Equal(t, "first", (<-writes).Body)

	provider.afterWrite = func(context.Context) channel.Result { return channel.Result{} }
	uncertain := approve("uncertain")
	require.NoError(t, svc.deliverPublications(human, r, project, binding("inbox")))
	require.Len(t, writes, 1)
	require.Equal(t, "uncertain", (<-writes).Body)
	require.Error(t, svc.ReviewPublication(human, project, uncertain.ID, uncertain.Publication.Revision, "retry", "", ""))

	approve("second")
	change.Version = snap[0].Version
	change.Edits = []channel.Edit{{IDs: []string{""}, Field: "actions.send", Op: "mode", Mode: "off"}}
	_, err = s.Permissions(human, project, []channel.Changes{change}, true)
	require.NoError(t, err)
	require.NoError(t, svc.deliverPublications(human, r, project, binding("inbox")))
	require.Empty(t, writes)
}

func TestChannelPermissionLegacyRecipientCutover(t *testing.T) {
	ctx, env, _, _, _, auth, _, project, r, _, _, email, _ := setupChannelMessageRouterTest(t)
	require.NoError(t, auth.Create(ctx, &models.EmailAuthorizedSender{ProjectID: project.ID, EmailAddress: "recipient@example.org", AddedBy: "fixture"}))
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	s := env.ChannelConnections
	m := channel.NewManager(1, s)
	defer m.Shutdown(ctx)
	r.ConfigureConnections(s, m, s.Authorize)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	send := func(id string) SendMessageResult {
		return r.Send(ctx, project.ID, SendMessageRequest{Target: "email:" + id, Message: "hello"})
	}
	require.False(t, send("recipient@example.org").OK)
	require.Empty(t, email.to)
	require.False(t, send("other@example.org").OK)
	c := channel.Connection{ID: "managed", Account: "bot@example.org", Provider: "email", Scope: "fixture", OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "fixture"}
	require.NoError(t, s.Save(ctx, c, 0))
	require.NoError(t, s.Assign(ctx, project.ID, c.ID, true, false, 0))
	o, err := s.Resolve(ctx, project.ID, c.Provider, c.ID)
	require.NoError(t, err)
	writes := make(chan channel.Action, 4)
	started := make(chan channel.Generation, 1)
	m.Register("email", func(_ context.Context, c channel.Connection) (channel.Runtime, error) {
		return &channelFixture{c, started, writes}, nil
	})
	require.NoError(t, r.ReloadConnections(ctx))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture missing")
	}
	require.False(t, send("recipient@example.org").OK)
	require.Empty(t, writes)
	require.Empty(t, email.to)
	key := "outbound.email"
	other := channel.Member{ID: "other@example.org"}
	require.NoError(t, s.RecordMember(ctx, o, key, other, false))
	changes := []channel.Changes{{Provider: "email"}}
	snap, err := s.Permissions(ctx, project.ID, changes, false)
	require.NoError(t, err)
	changes[0].Version = snap[0].Version
	changes[0].Edits = []channel.Edit{{IDs: []string{""}, Field: "actions.send", Op: "mode", Mode: "allow"}, {IDs: []string{""}, Field: key, Op: "add", Members: []channel.Member{other}}}
	snap, err = s.Permissions(ctx, project.ID, changes, true)
	require.NoError(t, err)
	require.False(t, send("recipient@example.org").OK)
	require.True(t, send(other.ID).OK)
	require.Len(t, writes, 1)
	sent := <-writes
	require.Equal(t, other.ID, sent.Target)
	require.Equal(t, c.ID, sent.Origin.ConnectionID)

	req := SendMessageRequest{Target: "email:" + other.ID, Message: "hello"}
	require.False(t, r.Send(t.Context(), project.ID, req).OK)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), true)
	require.True(t, r.Send(t.Context(), project.ID, req).OK)
	require.Len(t, writes, 1)
	require.Equal(t, c.ID, (<-writes).Origin.ConnectionID)

	changes[0].Version = snap[0].Version
	changes[0].Edits = []channel.Edit{{IDs: []string{c.ID}, Field: key, Op: "replace", Members: []channel.Member{}}}
	_, err = s.Permissions(ctx, project.ID, changes, true)
	require.NoError(t, err)
	require.False(t, send(other.ID).OK)
	require.Empty(t, writes)
	require.Empty(t, email.to)
}

func TestChannelPermissionWebhookEndpoint(t *testing.T) {
	ctx, env, _, _, _, _, _, p, r, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	store := env.ChannelConnections
	r.ConfigureConnections(store, nil, store.Authorize)
	allowed := func(endpoint string) bool { return r.WebhookAllowed(ctx, p.ID, endpoint) }
	require.True(t, allowed("legacy"))
	for _, id := range []string{"a", "b"} {
		c := channel.Connection{ID: id, Provider: "webhook", Scope: p.ID, Account: "endpoint-" + id, OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "fixture"}
		require.NoError(t, store.Save(ctx, c, 0))
		require.NoError(t, store.Assign(ctx, p.ID, id, true, id == "a", 0))
	}
	change := channel.Changes{Provider: "webhook"}
	view, err := store.Permissions(ctx, p.ID, []channel.Changes{change}, false)
	require.NoError(t, err)
	change.Version = view[0].Version
	change.Edits = []channel.Edit{{IDs: []string{"b"}, Field: "inbound.endpoint", Op: "mode", Mode: "enabled"}}
	_, err = store.Permissions(ctx, p.ID, []channel.Changes{change}, true)
	require.NoError(t, err)
	require.True(t, allowed("endpoint-b"))
	require.False(t, allowed("endpoint-a"))
	require.False(t, allowed("unknown"))
	require.NoError(t, store.Assign(ctx, p.ID, "a", true, false, 1))
	require.True(t, allowed("endpoint-b"))
	duplicate := channel.Connection{ID: "duplicate", Provider: "webhook", Scope: "other", Account: "endpoint-b", OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "fixture"}
	require.NoError(t, store.Save(ctx, duplicate, 0))
	require.NoError(t, store.Assign(ctx, p.ID, duplicate.ID, true, false, 0))
	require.False(t, allowed("endpoint-b"))
	duplicate.Enabled = false
	require.NoError(t, store.Save(ctx, duplicate, 1))
	require.True(t, allowed("endpoint-b"))
	require.NoError(t, store.Assign(ctx, p.ID, "b", false, false, 1))
	require.False(t, allowed("endpoint-b"))
}
