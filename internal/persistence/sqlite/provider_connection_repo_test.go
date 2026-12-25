package sqlite

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestConcurrentProviderCreatesForSameAccount(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewLLMConfigRepo(db)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, name := range []string{"First", "Second"} {
		go func() {
			cfg := &models.LLMConfig{Name: name, Model: "model", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth,
				PendingOAuthConnection: &models.PendingModelOAuth{OAuthConnection: models.OAuthConnection{
					Provider: models.ProviderOpenAI, PrincipalHash: "same-account", AccessToken: name,
				}},
			}
			<-start
			_, err := repo.CreateProviderConnection(ctx, cfg, name)
			results <- err
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	var conflict *persistence.ProviderAccountConflict
	require.ErrorAs(t, second, &conflict)
	var savedName, savedToken string
	err := db.QueryRowContext(ctx, `SELECT p.name, c.oauth_access_token FROM provider_connections p
		JOIN agent_configs a ON a.id=p.config_id JOIN oauth_connections c ON c.id=a.oauth_connection_id
		WHERE c.oauth_principal_hash='same-account'`).Scan(&savedName, &savedToken)
	require.NoError(t, err)
	require.Equal(t, savedName, conflict.CardName)
	require.Equal(t, savedName, savedToken)
	var configs, cards int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(DISTINCT provider_connection_id) FROM agent_configs WHERE name IN ('First','Second')`).Scan(&configs, &cards))
	require.Equal(t, 1, configs)
	require.Equal(t, 1, cards)
}

func TestProviderCatalogAccountIsolationAndLastGoodCache(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewLLMConfigRepo(testutil.NewTestDB(t))
	create := func(name, key string) (*models.ProviderConnection, *models.LLMConfig) {
		cfg := &models.LLMConfig{Name: name, Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, APIKey: key, Model: "legacy"}
		p, err := repo.CreateProviderConnection(ctx, cfg, name)
		require.NoError(t, err)
		return p, cfg
	}
	a, seed := create("Personal", "secret-a")
	b, _ := create("Work", "secret-b")
	catalog := []models.DiscoveredModel{{ID: "new-model", Name: "New model", Visible: true, ContextWindow: 123456, ReasoningEfforts: []string{"low", "high"}}, {ID: "internal", Visible: false}}
	require.NoError(t, repo.SaveProviderCatalog(ctx, a.ID, catalog, "live"))
	require.NoError(t, repo.SaveProviderCatalog(ctx, b.ID, catalog, "live"))
	picker, err := repo.ListPickerOptions(ctx)
	require.NoError(t, err)
	require.Len(t, picker, 3)
	picker = picker[1:]
	require.NotEqual(t, picker[0].ID, picker[1].ID)
	for _, option := range picker {
		require.Empty(t, option.APIKey)
		require.Equal(t, "new-model", option.Model)
		full, err := repo.GetByID(ctx, option.ID)
		require.NoError(t, err)
		if option.ProviderConnectionID == a.ID {
			require.Equal(t, "secret-a", full.APIKey)
		} else {
			require.Equal(t, "secret-b", full.APIKey)
		}
		require.True(t, full.SupportedForConnection())
		require.Equal(t, 123456, full.ProviderContextWindow)
	}
	require.Error(t, repo.SaveProviderCatalog(ctx, a.ID, nil, "live"))
	require.NoError(t, repo.SetProviderDiscoveryError(ctx, a.ID, "provider unavailable"))
	require.NoError(t, repo.SaveProviderCatalog(ctx, a.ID, []models.DiscoveredModel{{ID: "bundled", Visible: true}}, "bundled"))
	cached, err := repo.GetProviderConnection(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, catalog, cached.Catalog)
	require.Equal(t, "live", cached.CatalogSource)
	// Historical references continue to resolve even after the model is hidden.
	old, err := repo.GetByID(ctx, seed.ID)
	require.NoError(t, err)
	require.Equal(t, "legacy", old.Model)
	require.NoError(t, repo.SaveProviderCatalog(ctx, a.ID, catalog, "live"))
	again, err := repo.ListPickerOptions(ctx)
	require.NoError(t, err)
	require.Equal(t, picker, again[1:])
}

func TestProviderKeyRotationAndRemoval(t *testing.T) {
	repo := NewLLMConfigRepo(testutil.NewTestDB(t))
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	seed := &models.LLMConfig{Name: "Personal", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, APIKey: "old", Model: "old-model"}
	p, err := repo.CreateProviderConnection(ctx, seed, "Personal")
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "new-model", Visible: true}}, "live"))
	seed, err = repo.GetByID(ctx, seed.ID)
	require.NoError(t, err)
	require.False(t, seed.DiscoveryVisible)
	seed.APIKey = "rotated"
	require.NoError(t, repo.Update(ctx, seed))
	options, err := repo.ListPickerOptions(ctx)
	require.NoError(t, err)
	for _, option := range options {
		if option.ProviderConnectionID == p.ID {
			full, err := repo.GetByID(ctx, option.ID)
			require.NoError(t, err)
			require.Equal(t, "rotated", full.APIKey)
			require.True(t, full.DiscoveryVisible)
		}
	}
	require.NoError(t, repo.DeleteProviderConnection(ctx, p.ID))
	p, err = repo.GetProviderConnection(ctx, p.ID)
	require.NoError(t, err)
	require.Nil(t, p)
}

func TestProviderRemovalDeletesOnlyItsUnsharedOAuthCredential(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewLLMConfigRepo(db)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	var accounts []*models.ProviderConnection
	var oauthIDs []string
	for _, name := range []string{"Personal OAuth", "Work OAuth"} {
		cfg := &models.LLMConfig{Name: name, Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, Model: "gpt-5.6-luna"}
		p, err := repo.CreateProviderConnection(ctx, cfg, name)
		require.NoError(t, err)
		accounts = append(accounts, p)
		oauthIDs = append(oauthIDs, cfg.OAuthConnectionID)
	}
	require.NotEqual(t, oauthIDs[0], oauthIDs[1])
	require.NoError(t, repo.DeleteProviderConnection(ctx, accounts[0].ID))
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM oauth_connections WHERE id=?`, oauthIDs[0]).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM oauth_connections WHERE id=?`, oauthIDs[1]).Scan(&count))
	require.Equal(t, 1, count)
}

func TestProviderDiscoveryFenceRejectsChangedCredentialsAndEndpoints(t *testing.T) {
	for _, kind := range []string{"key", "endpoint", "account", "reconnect", "key-aba"} {
		t.Run(kind, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			repo := NewLLMConfigRepo(db)
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			cfg := &models.LLMConfig{Name: "Fence", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, APIKey: "old", Model: "saved"}
			if kind == "account" || kind == "reconnect" {
				cfg.AuthMethod = models.AuthMethodOAuth
			}
			p, err := repo.CreateProviderConnection(ctx, cfg, "Fence")
			require.NoError(t, err)
			require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "saved", Visible: true}}, "live"))
			before, err := repo.GetByID(ctx, cfg.ID)
			require.NoError(t, err)
			switch kind {
			case "key", "key-aba":
				_, err = db.Exec(`UPDATE agent_configs SET api_key='changed' WHERE id=?`, cfg.ID)
				if kind == "key-aba" {
					require.NoError(t, err)
					_, err = db.Exec(`UPDATE agent_configs SET api_key='old' WHERE id=?`, cfg.ID)
				}
			case "endpoint":
				_, err = db.Exec(`UPDATE agent_configs SET models_url='https://other.example/models' WHERE id=?`, cfg.ID)
			case "account":
				_, err = db.Exec(`UPDATE oauth_connections SET oauth_account_id='other-account' WHERE id=?`, before.OAuthConnectionID)
			case "reconnect":
				_, err = db.Exec(`UPDATE oauth_connections SET oauth_access_token='new-token',oauth_revision=oauth_revision+1 WHERE id=?`, before.OAuthConnectionID)
			}
			require.NoError(t, err)
			require.ErrorIs(t, repo.SaveProviderCatalogIfCurrent(ctx, p.ID, []models.DiscoveredModel{{ID: "stale", Visible: true}}, "live", before.DiscoveryFingerprint()), persistence.ErrProviderDiscoveryStale)
			require.ErrorIs(t, repo.SetProviderDiscoveryErrorIfCurrent(ctx, p.ID, "stale failure", before.DiscoveryFingerprint()), persistence.ErrProviderDiscoveryStale)
			cached, err := repo.GetProviderConnection(ctx, p.ID)
			require.Empty(t, cached.LastError)
			require.NoError(t, err)
			require.Equal(t, "saved", cached.Catalog[0].ID)
			fresh, err := repo.GetByID(ctx, cfg.ID)
			require.NoError(t, err)
			require.NoError(t, repo.SaveProviderCatalogIfCurrent(ctx, p.ID, []models.DiscoveredModel{{ID: "fresh", Visible: true}}, "live", fresh.DiscoveryFingerprint()))
		})
	}
}

func TestProviderCatalogDisappearancePreservesAccountReferences(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewLLMConfigRepo(db)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	var accounts []*models.ProviderConnection
	var selected []*models.LLMConfig
	for _, name := range []string{"Personal", "Work"} {
		cfg := &models.LLMConfig{Name: name, Provider: models.ProviderOpenAI, Model: "same-model", AuthMethod: models.AuthMethodAPIKey, APIKey: name + "-key"}
		p, err := repo.CreateProviderConnection(ctx, cfg, name)
		require.NoError(t, err)
		accounts = append(accounts, p)
		selected = append(selected, cfg)
	}
	personal, work := selected[0].ID, selected[1].ID
	chatJSON := `{"agent_id":"` + work + `"}`
	favoritesJSON := `{"` + personal + `":true}`
	for _, statement := range []struct {
		query string
		value string
	}{
		{`UPDATE agent_configs SET is_default=(id=?)`, personal},
		{`INSERT INTO projects(id,name,default_agent_config_id) VALUES('keep-project','Keep',?)`, work},
		{`INSERT INTO tasks(id,project_id,title,agent_id) VALUES('keep-task','keep-project','Task',?)`, personal},
		{`INSERT INTO tasks(id,project_id,title,agent_id,category) VALUES('keep-chat','keep-project','Chat',?,'chat')`, work},
		{`INSERT INTO app_settings(key,value) VALUES('conversation.chat.model.keep-project',?)`, chatJSON},
		{`INSERT INTO user_preferences(user_id,key,value) VALUES('local-owner','ui.model_favorites',?)`, favoritesJSON},
	} {
		_, err := db.Exec(statement.query, statement.value)
		require.NoError(t, err)
	}
	for _, p := range accounts {
		require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "replacement", Visible: true}}, "live"))
	}
	for query, want := range map[string]string{
		`SELECT id FROM agent_configs WHERE is_default=1`:                                             personal,
		`SELECT default_agent_config_id FROM projects WHERE id='keep-project'`:                        work,
		`SELECT agent_id FROM tasks WHERE id='keep-task'`:                                             personal,
		`SELECT agent_id FROM tasks WHERE id='keep-chat'`:                                             work,
		`SELECT value FROM app_settings WHERE key='conversation.chat.model.keep-project'`:             chatJSON,
		`SELECT value FROM user_preferences WHERE user_id='local-owner' AND key='ui.model_favorites'`: favoritesJSON,
	} {
		var got string
		require.NoError(t, db.QueryRow(query).Scan(&got))
		require.Equal(t, want, got, query)
	}
	for i, cfg := range selected {
		full, err := repo.GetByID(ctx, cfg.ID)
		require.NoError(t, err)
		require.False(t, full.DiscoveryVisible)
		require.Equal(t, accounts[i].ID, full.ProviderConnectionID)
		require.Equal(t, cfg.APIKey, full.APIKey)
	}
	options, err := repo.ListPickerOptions(ctx)
	require.NoError(t, err)
	foundDefault := false
	for _, cfg := range options {
		if cfg.IsDefault {
			require.Equal(t, personal, cfg.ID)
			foundDefault = true
		}
	}
	require.True(t, foundDefault, "hidden default must remain the effective default")
}

func TestProviderHiddenDefaultStillCountsAsConfigured(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewLLMConfigRepo(db)
	_, err := db.Exec(`UPDATE agent_configs SET discovery_visible=0`)
	require.NoError(t, err)
	configured, err := repo.HasAny(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID))
	require.NoError(t, err)
	require.True(t, configured, "discovery visibility must not disable an existing default")
}

func TestConcurrentProviderCreationRejectsDuplicateNames(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewLLMConfigRepo(testutil.NewTestDB(t))
	configs := []*models.LLMConfig{
		{Name: "seed-a", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, Model: "test"},
		{Name: "seed-b", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, Model: "test"},
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for i, cfg := range configs {
		go func(cfg *models.LLMConfig, name string) {
			<-start
			_, err := repo.CreateProviderConnection(ctx, cfg, name)
			results <- err
		}(cfg, []string{"Backup", " backup "}[i])
	}
	close(start)
	successes, conflicts := 0, 0
	for range configs {
		err := <-results
		if err == nil {
			successes++
		} else {
			require.ErrorIs(t, err, persistence.ErrProviderNameConflict)
			conflicts++
		}
	}
	require.Equal(t, 1, successes)
	require.Equal(t, 1, conflicts)
	connections, err := repo.ListProviderConnections(ctx)
	require.NoError(t, err)
	require.Len(t, connections, 1)
	rolledBack := 0
	for _, cfg := range configs {
		saved, err := repo.GetByID(ctx, cfg.ID)
		require.NoError(t, err)
		if saved == nil {
			rolledBack++
			_, err = repo.CreateProviderConnection(ctx, cfg, "Other")
			require.NoError(t, err, "rejected creation must leave no partial connection")
		}
	}
	require.Equal(t, 1, rolledBack, "rejected creation must roll back its model config")
}

func TestProviderAccountIdentityProjection(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewLLMConfigRepo(db)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	identities := map[string]string{}
	for _, tc := range []struct {
		name, identity string
		provider       models.LLMProvider
		auth           models.AuthMethod
	}{
		{"Personal", "personal@example.com", models.ProviderOpenAI, models.AuthMethodOAuth},
		{"Work", "work@example.com", models.ProviderOpenAI, models.AuthMethodOAuth},
		{"Claude", "Claude user", models.ProviderAnthropic, models.AuthMethodOAuth},
		{"Google", "google@example.com", models.ProviderGemini, models.AuthMethodOAuth},
		{"OV", "ov@example.com", models.ProviderOpenAICompatible, models.AuthMethodOAuth},
		{"API", "", models.ProviderOpenAI, models.AuthMethodAPIKey},
		{"Unknown", "", models.ProviderAnthropic, models.AuthMethodOAuth},
	} {
		cfg := &models.LLMConfig{Name: tc.name, Provider: tc.provider, AuthMethod: tc.auth, Model: "test", OAuthAccessToken: "access-" + tc.name, OAuthRefreshToken: "refresh-" + tc.name}
		if tc.provider == models.ProviderOpenAICompatible {
			cfg.PresetSlug = "openvibely"
			cfg.BaseURL = "https://openvibely.ai/inference/v1"
		}
		p, err := repo.CreateProviderConnection(ctx, cfg, tc.name)
		require.NoError(t, err)
		if cfg.OAuthConnectionID != "" {
			_, err := db.ExecContext(ctx, `UPDATE oauth_connections SET oauth_provider_display_name=? WHERE id=?`, tc.identity, cfg.OAuthConnectionID)
			require.NoError(t, err)
		}
		identities[p.ID] = tc.identity
		loaded, err := repo.GetProviderConnection(ctx, p.ID)
		require.NoError(t, err)
		require.Equal(t, tc.identity, loaded.AccountIdentity)
	}
	providers, err := repo.ListProviderConnections(ctx)
	require.NoError(t, err)
	require.Len(t, providers, len(identities))
	for _, p := range providers {
		require.Equal(t, identities[p.ID], p.AccountIdentity, p.Name)
	}
}

func TestProviderCardReflectsOAuthSignout(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewLLMConfigRepo(db)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	for _, provider := range []models.LLMProvider{models.ProviderOpenAI, models.ProviderAnthropic, models.ProviderGemini, models.ProviderOpenAICompatible} {
		cfg := &models.LLMConfig{Name: string(provider), Provider: provider, AuthMethod: models.AuthMethodOAuth, Model: "one", OAuthAccessToken: "access", OAuthRefreshToken: "refresh"}
		if provider == models.ProviderOpenAICompatible {
			cfg.PresetSlug = "openvibely"
			cfg.BaseURL = "https://openvibely.ai/inference/v1"
		}
		p, err := repo.CreateProviderConnection(ctx, cfg, cfg.Name)
		require.NoError(t, err)
		require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "one", Visible: true}}, "live"))
		p, err = repo.GetProviderConnection(ctx, p.ID)
		require.NoError(t, err)
		require.False(t, p.NeedsReauth)
		current, err := repo.GetByID(ctx, cfg.ID)
		require.NoError(t, err)
		changed, err := repo.DisconnectLinkedOAuthConnection(ctx, cfg.ID, current.OAuthConnectionID, current.OAuthConfigRevision, provider)
		require.NoError(t, err)
		require.True(t, changed)
		p, err = repo.GetProviderConnection(ctx, p.ID)
		require.NoError(t, err)
		require.True(t, p.NeedsReauth)
		require.Equal(t, "live", p.CatalogSource)
		all, err := repo.ListProviderConnections(ctx)
		require.NoError(t, err)
		for _, card := range all {
			require.True(t, card.NeedsReauth)
		}
	}
}

func TestGeminiAccountTypeSurvivesLegacySignout(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewLLMConfigRepo(db)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	credential := func(kind string) string {
		return "ov-gemini-v1:" + base64.RawURLEncoding.EncodeToString([]byte(`{"account_type":"`+kind+`","token":"refresh"}`))
	}
	for _, kind := range []string{"personal", "business"} {
		t.Run(kind, func(t *testing.T) {
			cfg := &models.LLMConfig{Name: kind, Provider: models.ProviderGemini, Model: "test", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "access", OAuthRefreshToken: credential(kind)}
			require.NoError(t, repo.Create(ctx, cfg))
			connection, err := repo.GetOAuthConnectionByID(ctx, cfg.OAuthConnectionID)
			require.NoError(t, err)
			require.Equal(t, kind, connection.AccountType)
			// Existing installations begin with an empty account-type column.
			_, err = db.ExecContext(ctx, `UPDATE oauth_connections SET oauth_account_type='' WHERE id=?`, cfg.OAuthConnectionID)
			require.NoError(t, err)
			changed, err := repo.DisconnectLinkedOAuthConnection(ctx, cfg.ID, cfg.OAuthConnectionID, cfg.OAuthConfigRevision, models.ProviderGemini)
			require.NoError(t, err)
			require.True(t, changed)
			connection, err = repo.GetOAuthConnectionByID(ctx, cfg.OAuthConnectionID)
			require.NoError(t, err)
			require.Equal(t, kind, connection.AccountType)
			require.Empty(t, connection.AccessToken)
			require.Empty(t, connection.RefreshToken)
			// An explicit account-type change replaces the saved preference.
			other := "business"
			if kind == "business" {
				other = "personal"
			}
			changed, err = repo.ReplaceLinkedOAuthConnectionWithProfileIfRevision(ctx, cfg.ID, cfg.OAuthConnectionID, connection.Revision, models.ProviderGemini, "new-access", credential(other), 0, "", "", "")
			require.NoError(t, err)
			require.True(t, changed)
			connection, err = repo.GetOAuthConnectionByID(ctx, cfg.OAuthConnectionID)
			require.NoError(t, err)
			require.Equal(t, other, connection.AccountType)
		})
	}
}

func TestProviderRemovalPinsOnlyAffectedRegularTasks(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewLLMConfigRepo(db)
	projects := NewProjectRepo(db)
	tasks := NewTaskRepo(db, nil)
	global, err := repo.GetDefault(ctx)
	require.NoError(t, err)
	require.NotNil(t, global)
	seed := &models.LLMConfig{Name: "Removed", Provider: models.ProviderOpenAI, Model: "legacy", APIKey: "test"}
	connection, err := repo.CreateProviderConnection(ctx, seed, seed.Name)
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(ctx, connection.ID, []models.DiscoveredModel{{ID: "first", Visible: true}, {ID: "second", Visible: true}}, "live"))
	configs, err := repo.ListPickerOptions(ctx)
	require.NoError(t, err)
	var deleted []string
	for _, m := range configs {
		if m.ProviderConnectionID == connection.ID {
			deleted = append(deleted, m.ID)
		}
	}
	require.Len(t, deleted, 2)
	project := &models.Project{Name: "Project", DefaultAgentConfigID: &deleted[1]}
	require.NoError(t, projects.Create(ctx, project))
	create := func(name string, id *string, mode string) string {
		task := &models.Task{ProjectID: project.ID, Title: name, Status: models.StatusPending, Category: models.CategoryBacklog, AgentID: id, ModelSelection: mode}
		require.NoError(t, tasks.Create(ctx, task))
		return task.ID
	}
	other := &models.LLMConfig{Name: "Other", Provider: models.ProviderTest, Model: "other"}
	require.NoError(t, repo.Create(ctx, other))
	expected := map[string]string{
		create("First", &deleted[0], models.TaskModelExplicit):   global.ID,
		create("Second", &deleted[1], models.TaskModelExplicit):  global.ID,
		create("Auto", nil, models.TaskModelAuto):                models.TaskModelAuto,
		create("Unrelated", &other.ID, models.TaskModelExplicit): other.ID,
	}
	require.NoError(t, repo.DeleteProviderConnection(ctx, connection.ID))
	require.NoError(t, repo.SetDefault(ctx, other.ID))
	for id, want := range expected {
		task, err := tasks.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, want, task.ModelChoice(), task.Title)
	}
}

func TestDeletedModelReplacementSkipsUnsupportedDefaults(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		providerRemoval, staleGlobal bool
	}{
		{name: "model"}, {name: "provider", providerRemoval: true}, {name: "neither default supported", staleGlobal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			db := testutil.NewTestDB(t)
			repo := NewLLMConfigRepo(db)
			tasks := NewTaskRepo(db, nil)
			global, err := repo.GetDefault(ctx)
			require.NoError(t, err)
			require.NotNil(t, global)
			retired := &models.LLMConfig{Name: "Retired project default", Provider: models.ProviderOpenAI, Model: "gpt-5.2-codex"}
			require.False(t, retired.SupportedForConnection())
			require.NoError(t, repo.Create(ctx, retired))
			project := &models.Project{Name: "Project", DefaultAgentConfigID: &retired.ID}
			require.NoError(t, NewProjectRepo(db).Create(ctx, project))
			removed := &models.LLMConfig{Name: "Removed", Provider: models.ProviderOpenAI, Model: "gpt-6.1-sol", APIKey: "test"}
			var remove func() error
			if tc.providerRemoval {
				connection, err := repo.CreateProviderConnection(ctx, removed, removed.Name)
				require.NoError(t, err)
				remove = func() error { return repo.DeleteProviderConnection(ctx, connection.ID) }
			} else {
				require.NoError(t, repo.Create(ctx, removed))
				remove = func() error { return repo.Delete(ctx, removed.ID) }
			}
			task := &models.Task{ProjectID: project.ID, Title: "Pinned", Category: models.CategoryBacklog, Status: models.StatusPending, AgentID: &removed.ID, ModelSelection: models.TaskModelExplicit}
			require.NoError(t, tasks.Create(ctx, task))
			if tc.staleGlobal {
				// A previously supported global default can outlive its catalog entry.
				_, err = db.ExecContext(ctx, `UPDATE agent_configs SET provider=?, model=? WHERE id=?`, retired.Provider, retired.Model, global.ID)
				require.NoError(t, err)
				require.NoError(t, repo.Create(ctx, &models.LLMConfig{Name: "Not a default", Provider: models.ProviderTest, Model: "other"}))
			}
			require.NoError(t, remove())
			saved, err := tasks.GetByID(ctx, task.ID)
			require.NoError(t, err)
			if tc.staleGlobal {
				require.Nil(t, saved.AgentID)
				require.NotEqual(t, models.TaskModelAuto, saved.ModelSelection)
			} else {
				require.Equal(t, &global.ID, saved.AgentID)
			}
		})
	}
}
