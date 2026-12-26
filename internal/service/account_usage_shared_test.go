package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	openaiclient "github.com/openvibely/openvibely/pkg/openai_client"
	"github.com/stretchr/testify/require"
)

func usageFixtureContext() context.Context {
	return persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
}

func sharedUsageFixture(t *testing.T, n int) (*UsageAnalyticsService, []UsageAccountDescriptor) {
	t.Helper()
	env := teststores.New(t)
	for i := 0; i < n; i++ {
		cfg := models.LLMConfig{Name: fmt.Sprint(i), Provider: models.ProviderOpenAI, Model: "test", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture", OAuthAccountID: fmt.Sprint(i), OAuthExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
		if err := env.LLMConfigs.Create(usageFixtureContext(), &cfg); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"available_count":0,"credits":[]}`)) }))
	t.Cleanup(server.Close)
	old := openaiclient.OpenAIChatGPTAPIBaseURL
	openaiclient.OpenAIChatGPTAPIBaseURL = server.URL + "/backend-api/codex/"
	t.Cleanup(func() { openaiclient.OpenAIChatGPTAPIBaseURL = old })
	svc := NewUsageAnalyticsService(env.Usage, env.LLMConfigs)
	accounts, err := svc.ListUsageAccounts(usageFixtureContext())
	if err != nil {
		t.Fatal(err)
	}
	return svc, accounts
}
func waitShared(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if condition() {
			return
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for shared usage")
		case <-ticker.C:
		}
	}
}

func TestSharedUsageEightAccountsAndReplacement(t *testing.T) {
	svc, accounts := sharedUsageFixture(t, 8)
	started := make(chan string, 100)
	release := make(chan struct{}, 100)
	var mu sync.Mutex
	active := map[string]int{}
	maxActive := 0
	calls := 0
	overlap := false
	svc.SetAccountUsageFetcher(func(ctx context.Context, cfg models.LLMConfig) (*models.AccountUsageResult, error) {
		mu.Lock()
		active[cfg.ID]++
		calls++
		if active[cfg.ID] > 1 {
			overlap = true
		}
		total := 0
		for _, n := range active {
			total += n
		}
		if total > maxActive {
			maxActive = total
		}
		mu.Unlock()
		defer func() { mu.Lock(); active[cfg.ID]--; mu.Unlock() }()
		started <- cfg.ID
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
		}
		p := 40.0
		return &models.AccountUsageResult{PrimaryLabel: "Weekly", PrimaryUsedPercent: &p}, nil
	})
	var evaluations atomic.Int32
	c := svc.EnableSharedAccountUsage(usageFixtureContext(), nil, func(context.Context, string, *models.AnalyticsUsageAccountLimitsViewModel, map[string]any) error {
		evaluations.Add(1)
		return nil
	})
	defer c.Stop()
	if _, err := c.Read(usageFixtureContext(), "", false); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("missing initial read")
		}
	}
	mu.Lock()
	initialCalls := calls
	mu.Unlock()
	if initialCalls != 4 {
		t.Fatalf("initial calls %d", initialCalls)
	}
	release <- struct{}{}
	waitShared(t, func() bool {
		snap, _ := c.Read(usageFixtureContext(), "", false)
		ready := 0
		for _, s := range snap {
			if !s.UpdatedAt.IsZero() {
				ready++
			}
		}
		return ready == 1
	})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("fifth account didn't start")
	}
	if _, err := c.Read(usageFixtureContext(), "", true); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		release <- struct{}{}
	}
	waitShared(t, func() bool {
		snap, _ := c.Read(usageFixtureContext(), "", false)
		for _, a := range accounts {
			if snap[a.Key].Refreshing || snap[a.Key].UpdatedAt.IsZero() {
				return false
			}
		}
		return true
	})
	waitShared(t, func() bool { return evaluations.Load() == 9 })
	mu.Lock()
	defer mu.Unlock()
	if maxActive > 4 || overlap {
		t.Fatalf("max=%d per-account overlap=%v", maxActive, overlap)
	}
}

func TestSharedUsageIgnoresLateCancelledResult(t *testing.T) {
	svc, accounts := sharedUsageFixture(t, 1)
	started := make(chan int, 4)
	release := make(chan struct{})
	var calls atomic.Int32
	svc.SetAccountUsageFetcher(func(ctx context.Context, cfg models.LLMConfig) (*models.AccountUsageResult, error) {
		n := int(calls.Add(1))
		started <- n
		if n == 1 {
			<-release
		}
		p := float64(n * 10)
		return &models.AccountUsageResult{PrimaryLabel: "Weekly", PrimaryUsedPercent: &p}, nil
	})
	var evaluations atomic.Int32
	c := svc.EnableSharedAccountUsage(usageFixtureContext(), nil, func(context.Context, string, *models.AnalyticsUsageAccountLimitsViewModel, map[string]any) error {
		evaluations.Add(1)
		return nil
	})
	defer c.Stop()
	c.Read(usageFixtureContext(), "", false)
	<-started
	c.Read(usageFixtureContext(), accounts[0].Key, true)
	if calls.Load() != 1 {
		t.Fatal("replacement overlapped cancelled fetch")
	}
	close(release)
	waitShared(t, func() bool {
		snap, _ := c.Read(usageFixtureContext(), "", false)
		s := snap[accounts[0].Key]
		return !s.Refreshing && len(s.AccountLimits) > 0
	})
	snap, _ := c.Read(usageFixtureContext(), "", false)
	if got := *snap[accounts[0].Key].AccountLimits[0].Limits[0].UsedPercent; got != 20 {
		t.Fatalf("late result published: %v", got)
	}
	waitShared(t, func() bool { return evaluations.Load() == 1 })
}

func TestSharedUsageResetCannotBeCancelledByRefresh(t *testing.T) {
	svc, accounts := sharedUsageFixture(t, 1)
	var calls atomic.Int32
	svc.SetAccountUsageFetcher(func(context.Context, models.LLMConfig) (*models.AccountUsageResult, error) {
		calls.Add(1)
		p := 50.0
		return &models.AccountUsageResult{PrimaryLabel: "Weekly", PrimaryUsedPercent: &p}, nil
	})
	c := svc.EnableSharedAccountUsage(usageFixtureContext(), nil, nil)
	defer c.Stop()
	key := accounts[0].Key
	c.Read(usageFixtureContext(), key, false)
	waitShared(t, func() bool { s, _ := c.Read(usageFixtureContext(), key, false); return !s[key].Refreshing })
	resetStarted := make(chan struct{})
	finish := make(chan struct{})
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(usageFixtureContext())
	defer cancel()
	go func() {
		_, err := c.reset(ctx, key, func(work context.Context) (map[string]any, error) {
			close(resetStarted)
			<-finish
			return nil, work.Err()
		})
		done <- err
	}()
	<-resetStarted
	cancel()
	before := calls.Load()
	c.Read(usageFixtureContext(), key, true)
	c.Read(usageFixtureContext(), key, true)
	if calls.Load() != before {
		t.Fatal("read started while resetting")
	}
	close(finish)
	if err := <-done; err != nil {
		t.Fatalf("reset was cancelled: %v", err)
	}
	waitShared(t, func() bool {
		s, _ := c.Read(usageFixtureContext(), key, false)
		return !s[key].Refreshing && calls.Load() == before+1
	})
}

func TestSharedUsageRetainsStaleResultAndEvictsDisconnectedAccount(t *testing.T) {
	svc, accounts := sharedUsageFixture(t, 1)
	var fail atomic.Bool
	svc.SetAccountUsageFetcher(func(context.Context, models.LLMConfig) (*models.AccountUsageResult, error) {
		if fail.Load() {
			return nil, fmt.Errorf("provider failed")
		}
		p := 70.0
		return &models.AccountUsageResult{PrimaryLabel: "Weekly", PrimaryUsedPercent: &p}, nil
	})
	c := svc.EnableSharedAccountUsage(usageFixtureContext(), nil, nil)
	defer c.Stop()
	key := accounts[0].Key
	c.Read(usageFixtureContext(), key, false)
	waitShared(t, func() bool { s, _ := c.Read(usageFixtureContext(), key, false); return !s[key].Refreshing })
	fail.Store(true)
	c.Read(usageFixtureContext(), key, true)
	waitShared(t, func() bool {
		s, _ := c.Read(usageFixtureContext(), key, false)
		return !s[key].Refreshing && s[key].Error != "" && len(s[key].AccountLimits) > 0
	})
	configs, _ := svc.llmConfigRepo.List(usageFixtureContext())
	for _, cfg := range configs {
		if cfg.AuthMethod == models.AuthMethodOAuth {
			if err := svc.llmConfigRepo.Delete(usageFixtureContext(), cfg.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	snap, err := c.Read(usageFixtureContext(), "", false)
	if err != nil || len(snap) != 0 {
		t.Fatalf("disconnected snapshot retained: %v %v", snap, err)
	}
}

func TestSharedUsageManualRefreshEvaluatesAndDeduplicatesAlerts(t *testing.T) {
	svc, accounts := sharedUsageFixture(t, 1)
	env := teststores.New(t)
	broadcaster := events.NewBroadcaster()
	sub, _ := broadcaster.Subscribe()
	defer broadcaster.Unsubscribe(sub)
	monitor := NewAccountUsageMonitor(svc, env.Stores.Settings, env.Stores.Projects, NewAlertService(env.Stores.Alerts, broadcaster))
	svc.SetAccountUsageFetcher(func(context.Context, models.LLMConfig) (*models.AccountUsageResult, error) {
		p := 96.0
		window := 300
		reset := time.Now().Add(time.Hour).Truncate(time.Hour).Format(time.RFC3339)
		return &models.AccountUsageResult{PrimaryLabel: "Session", PrimaryUsedPercent: &p, PrimaryWindowMinutes: &window, PrimaryResetsAt: &reset}, nil
	})
	var evaluated atomic.Int32
	c := svc.EnableSharedAccountUsage(usageFixtureContext(), nil, func(ctx context.Context, key string, v *models.AnalyticsUsageAccountLimitsViewModel, r map[string]any) error {
		err := monitor.EvaluateSnapshot(ctx, key, v, r)
		if err != nil {
			t.Error(err)
		}
		evaluated.Add(1)
		return err
	})
	defer c.Stop()
	c.Read(usageFixtureContext(), accounts[0].Key, true)
	waitShared(t, func() bool { return evaluated.Load() == 1 })
	select {
	case ev := <-sub:
		if ev.AlertSource != "account_usage" {
			t.Fatal(ev)
		}
	case <-time.After(time.Second):
		t.Fatal("manual refresh did not emit usage alert")
	}
	c.Read(usageFixtureContext(), accounts[0].Key, true)
	waitShared(t, func() bool { return evaluated.Load() == 2 })
	select {
	case ev := <-sub:
		t.Fatalf("duplicate alert: %+v", ev)
	default:
	}
}

func TestSharedUsageLegacyReportingReplacesRead(t *testing.T) {
	svc, accounts := sharedUsageFixture(t, 1)
	started := make(chan struct{}, 4)
	var calls, active, overlap, evaluated, published atomic.Int32
	release := make(chan struct{})
	svc.SetAccountUsageFetcher(func(ctx context.Context, cfg models.LLMConfig) (*models.AccountUsageResult, error) {
		if active.Add(1) > 1 {
			overlap.Add(1)
		}
		defer active.Add(-1)
		n := calls.Add(1)
		started <- struct{}{}
		if n == 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
		}
		p := 31.0
		return &models.AccountUsageResult{PrimaryUsedPercent: &p}, nil
	})
	c := svc.EnableSharedAccountUsage(usageFixtureContext(), func(string) { published.Add(1) }, func(context.Context, string, *models.AnalyticsUsageAccountLimitsViewModel, map[string]any) error {
		evaluated.Add(1)
		return nil
	})
	defer c.Stop()
	c.Read(usageFixtureContext(), "", true)
	<-started
	result := make(chan error, 1)
	go func() {
		view, err := svc.BuildLiveAnalyticsUsage(usageFixtureContext(), persistence.UsageFilter{AccountGroupKey: accounts[0].Key})
		if err == nil && (len(view.AccountLimits) != 1 || view.AccountLimits[0].Error != "") {
			err = fmt.Errorf("unexpected view: %+v", view)
		}
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("reporting did not replace old read")
	}
	close(release)
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reporting did not complete")
	}
	if overlap.Load() != 0 || evaluated.Load() != 1 || published.Load() != 1 {
		t.Fatalf("overlap=%d evaluated=%d published=%d", overlap.Load(), evaluated.Load(), published.Load())
	}
	snapshots, err := c.Read(usageFixtureContext(), "", false)
	if err != nil || len(snapshots[accounts[0].Key].AccountLimits) != 1 {
		t.Fatal("missing shared result", err)
	}
}

func TestSharedUsageModelChangesPreserveCoordination(t *testing.T) {
	for _, duringReset := range []bool{false, true} {
		for _, remove := range []bool{false, true} {
			t.Run(fmt.Sprintf("reset=%t/remove=%t", duringReset, remove), func(t *testing.T) {
				svc, accounts := sharedUsageFixture(t, 1)
				alias := models.LLMConfig{Name: "alias", Provider: models.ProviderOpenAI, Model: "other", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture", OAuthAccountID: "0", OAuthExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
				if remove {
					if err := svc.llmConfigRepo.Create(usageFixtureContext(), &alias); err != nil {
						t.Fatal(err)
					}
					accounts, _ = svc.ListUsageAccounts(usageFixtureContext())
				}
				gate := make(chan struct{})
				started := make(chan struct{}, 10)
				var calls atomic.Int32
				svc.SetAccountUsageFetcher(func(ctx context.Context, cfg models.LLMConfig) (*models.AccountUsageResult, error) {
					n := calls.Add(1)
					started <- struct{}{}
					if !duringReset && n == 1 {
						<-gate
					} // Simulate a provider that takes time to honour cancellation.
					p := 40.0
					return &models.AccountUsageResult{PrimaryUsedPercent: &p}, nil
				})
				c := svc.EnableSharedAccountUsage(usageFixtureContext(), nil, nil)
				defer c.Stop()
				var release sync.Once
				defer release.Do(func() { close(gate) })
				c.Read(usageFixtureContext(), "", true)
				<-started
				if duringReset {
					waitShared(t, func() bool {
						c.mu.Lock()
						defer c.mu.Unlock()
						return !c.entryLocked(models.DefaultOrgID, accounts[0].Key).snapshot.Refreshing
					})
				}
				c.mu.Lock()
				entry := c.entryLocked(models.DefaultOrgID, accounts[0].Key)
				c.mu.Unlock()
				resetStarted := make(chan struct{})
				resetFinished := make(chan error, 1)
				if duringReset {
					go func() {
						_, err := c.reset(usageFixtureContext(), accounts[0].Key, func(ctx context.Context) (map[string]any, error) { close(resetStarted); <-gate; return nil, nil })
						resetFinished <- err
					}()
					<-resetStarted
				}
				if remove {
					if err := svc.llmConfigRepo.Delete(usageFixtureContext(), alias.ID); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := svc.llmConfigRepo.Create(usageFixtureContext(), &alias); err != nil {
						t.Fatal(err)
					}
				}
				current, err := svc.ListUsageAccounts(usageFixtureContext())
				if err != nil {
					t.Fatal(err)
				}
				if current[0].StableKey == "" || current[0].StableKey != accounts[0].StableKey {
					t.Fatal("model change altered stable account key")
				}
				if current[0].Key == accounts[0].Key {
					t.Fatal("fixture did not change inventory key")
				}
				snapshots, err := c.Read(usageFixtureContext(), "", true)
				if err != nil {
					t.Fatal(err)
				}
				c.mu.Lock()
				same := c.entryLocked(models.DefaultOrgID, current[0].Key) == entry
				c.mu.Unlock()
				if !same {
					t.Fatal("scheduler replaced account entry")
				}
				if duringReset && len(snapshots[current[0].Key].AccountLimits) == 0 {
					t.Fatal("model change lost cached usage")
				}
				select {
				case <-started:
					t.Fatal("replacement overlapped old fetch or reset")
				case <-time.After(50 * time.Millisecond):
				}
				release.Do(func() { close(gate) })
				if duringReset {
					if err := <-resetFinished; err != nil {
						t.Fatal(err)
					}
				}
				waitShared(t, func() bool {
					c.mu.Lock()
					defer c.mu.Unlock()
					e := c.entryLocked(models.DefaultOrgID, current[0].Key)
					return !e.snapshot.Refreshing && len(e.snapshot.AccountLimits) > 0
				})
			})
		}
	}
}

func TestSharedUsageSyncInventoryDetectsAddAndDelete(t *testing.T) {
	svc, initialAccounts := sharedUsageFixture(t, 1)
	ctx := usageFixtureContext()

	var mu sync.Mutex
	callsByAccount := map[string]int{}
	svc.SetAccountUsageFetcher(func(_ context.Context, cfg models.LLMConfig) (*models.AccountUsageResult, error) {
		mu.Lock()
		callsByAccount[cfg.OAuthAccountID]++
		mu.Unlock()
		p := 25.0
		return &models.AccountUsageResult{PrimaryLabel: "Weekly", PrimaryUsedPercent: &p}, nil
	})

	var updatedCount atomic.Int32
	c := svc.EnableSharedAccountUsage(ctx, func(string) { updatedCount.Add(1) }, nil)
	defer c.Stop()

	cachedSnapshot := func(key string) (AccountUsageSnapshot, bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		identity, ok := c.accountKeys[models.DefaultOrgID][key]
		if !ok {
			return AccountUsageSnapshot{}, false
		}
		e, ok := c.entries[usageIdentity{models.DefaultOrgID, identity}]
		if !ok {
			return AccountUsageSnapshot{}, false
		}
		return e.snapshot, true
	}

	// Prime initial account without calling c.Read in the wait loop.
	svc.SyncSharedAccountUsage()
	waitShared(t, func() bool { return updatedCount.Load() >= 1 })
	if s, ok := cachedSnapshot(initialAccounts[0].Key); !ok || s.Refreshing || len(s.AccountLimits) != 1 {
		t.Fatalf("initial account not cached after SyncSharedAccountUsage: ok=%v snap=%+v", ok, s)
	}

	// Add a second OAuth model on a new account and sync inventory.
	added := &models.LLMConfig{
		Name:             "Added OAuth",
		Provider:         models.ProviderOpenAI,
		Model:            "test",
		AuthMethod:       models.AuthMethodOAuth,
		OAuthAccessToken: "fixture-2",
		OAuthAccountID:   "acct-2",
		OAuthExpiresAt:   time.Now().Add(time.Hour).UnixMilli(),
	}
	if err := svc.llmConfigRepo.Create(ctx, added); err != nil {
		t.Fatal(err)
	}
	beforeAddUpdates := updatedCount.Load()
	svc.SyncSharedAccountUsage()
	waitShared(t, func() bool { return updatedCount.Load() > beforeAddUpdates })

	accounts, err := svc.ListUsageAccounts(ctx)
	if err != nil || len(accounts) != 2 {
		t.Fatalf("expected 2 usage accounts, got %+v err=%v", accounts, err)
	}
	var addedKey string
	for _, a := range accounts {
		if a.Key != initialAccounts[0].Key {
			addedKey = a.Key
		}
	}
	if s, ok := cachedSnapshot(addedKey); !ok || s.Refreshing || len(s.AccountLimits) != 1 {
		t.Fatalf("added account not cached after SyncSharedAccountUsage: ok=%v snap=%+v", ok, s)
	}

	// Existing unchanged account must not have been re-fetched.
	mu.Lock()
	firstCalls := callsByAccount["0"]
	secondCalls := callsByAccount["acct-2"]
	mu.Unlock()
	if firstCalls != 1 || secondCalls != 1 {
		t.Fatalf("unexpected fetch counts: first=%d second=%d", firstCalls, secondCalls)
	}

	// Deleting the added OAuth model should evict it and broadcast an update.
	beforeDeleteUpdates := updatedCount.Load()
	if err := svc.llmConfigRepo.Delete(ctx, added.ID); err != nil {
		t.Fatal(err)
	}
	svc.SyncSharedAccountUsage()
	waitShared(t, func() bool { return updatedCount.Load() > beforeDeleteUpdates })
	if _, stillPresent := cachedSnapshot(addedKey); stillPresent {
		t.Fatalf("deleted account %q still present in shared cache after SyncSharedAccountUsage", addedKey)
	}
}

func TestSharedUsageReconnectStateAndRecovery(t *testing.T) {
	svc, accounts := sharedUsageFixture(t, 1)
	ctx := usageFixtureContext()
	configs, err := svc.llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg := accountUsageGroups(configs, "openai")[0][0]
	var calls atomic.Int32
	var revoke atomic.Bool
	svc.SetAccountUsageFetcher(func(ctx context.Context, _ models.LLMConfig) (*models.AccountUsageResult, error) {
		calls.Add(1)
		if revoke.Load() {
			ok, err := svc.llmConfigRepo.MarkLinkedOAuthConnectionNeedsReauthIfRevision(ctx, cfg.ID, cfg.OAuthConnectionID, cfg.OAuthConfigRevision, cfg.Provider)
			if err != nil || !ok {
				return nil, fmt.Errorf("mark reconnect: %v, %v", ok, err)
			}
			return nil, fmt.Errorf("revoked")
		}
		p := 40.0
		return &models.AccountUsageResult{PrimaryLabel: "Weekly", PrimaryUsedPercent: &p}, nil
	})
	c := svc.EnableSharedAccountUsage(ctx, nil, nil)
	defer c.Stop()
	key := accounts[0].Key
	c.Read(ctx, key, false)
	waitShared(t, func() bool {
		s, _ := c.Read(ctx, key, false)
		return !s[key].Refreshing && len(s[key].AccountLimits) > 0
	})
	revoke.Store(true)
	c.Read(ctx, key, true)
	waitShared(t, func() bool { s, _ := c.Read(ctx, key, false); return s[key].NeedsReauth && !s[key].Refreshing })
	before := calls.Load()
	for i := 0; i < 3; i++ {
		s, err := c.Read(ctx, key, true)
		if err != nil || !s[key].NeedsReauth || s[key].Refreshing || len(s[key].AccountLimits) == 0 {
			t.Fatalf("lost reconnect/cached state: %+v %v", s, err)
		}
	}
	if calls.Load() != before {
		t.Fatal("retried revoked credentials")
	}
	revoke.Store(false)
	ok, err := svc.llmConfigRepo.ReplaceLinkedOAuthConnectionWithProfileIfRevision(ctx, cfg.ID, cfg.OAuthConnectionID, cfg.OAuthConfigRevision, cfg.Provider, "new-access", "new-refresh", time.Now().Add(time.Hour).UnixMilli(), cfg.OAuthAccountID, "", "")
	if err != nil || !ok {
		t.Fatalf("reconnect: %v %v", ok, err)
	}
	waitShared(t, func() bool {
		s, _ := c.Read(ctx, key, false)
		return !s[key].NeedsReauth && !s[key].Refreshing && len(s[key].AccountLimits) > 0 && calls.Load() > before
	})
}

func TestAccountUsageReauthStatesAllowsHealthyFallback(t *testing.T) {
	configs := []models.LLMConfig{
		{ID: "one", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "one", OAuthAccountID: "same", OAuthNeedsReauth: true},
		{ID: "two", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "two", OAuthAccountID: "same"},
	}
	key := usageAccountGroupKey(configs)
	if accountUsageReauthStates(configs)[key] {
		t.Fatal("healthy fallback incorrectly requires reconnect")
	}
	configs[1].OAuthNeedsReauth = true
	if !accountUsageReauthStates(configs)[key] {
		t.Fatal("revoked group should require reconnect")
	}
}

func TestSharedUsageInitiallyRevokedAccountReportsWithoutProviderRead(t *testing.T) {
	svc, accounts := sharedUsageFixture(t, 1)
	ctx := usageFixtureContext()
	configs, err := svc.llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg := accountUsageGroups(configs, "openai")[0][0]
	ok, err := svc.llmConfigRepo.MarkLinkedOAuthConnectionNeedsReauthIfRevision(ctx, cfg.ID, cfg.OAuthConnectionID, cfg.OAuthConfigRevision, cfg.Provider)
	if err != nil || !ok {
		t.Fatalf("mark reauth: %v %v", ok, err)
	}
	var calls atomic.Int32
	svc.SetAccountUsageFetcher(func(context.Context, models.LLMConfig) (*models.AccountUsageResult, error) {
		calls.Add(1)
		return nil, fmt.Errorf("should not fetch")
	})
	c := svc.EnableSharedAccountUsage(ctx, nil, nil)
	defer c.Stop()
	snapshots, err := c.Read(ctx, accounts[0].Key, false)
	if err != nil || !snapshots[accounts[0].Key].NeedsReauth || snapshots[accounts[0].Key].Refreshing {
		t.Fatalf("cold reconnect state: %+v %v", snapshots, err)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	view, err := c.freshLimits(ctx, persistence.UsageFilter{AccountGroupKey: accounts[0].Key})
	if err != nil || len(view.Errors) != 1 || view.Errors[0] != "Reconnect required" {
		t.Fatalf("reporting reconnect state: %+v %v", view, err)
	}
	if calls.Load() != 0 {
		t.Fatal("revoked account sent provider requests")
	}
}

func TestSharedUsageOrganizationIsolation(t *testing.T) {
	env := teststores.New(t)
	ctx := t.Context()
	require.NoError(t, env.Fixtures.SeedOrganizationOwner(ctx, "other", models.BootstrapUserID))
	admin := func(org string) context.Context {
		return models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: org})
	}
	other := admin("other")
	first := admin(models.DefaultOrgID)
	project := &models.Project{Name: "Other project"}
	require.NoError(t, env.Projects.Create(other, project))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("Authorization")
		if token != "Bearer default" && token != "Bearer other" {
			t.Errorf("unexpected credential %q", token)
		}
		fmt.Fprint(w, `{"available_count":0,"credits":[]}`)
	}))
	defer server.Close()
	old := openaiclient.OpenAIChatGPTAPIBaseURL
	openaiclient.OpenAIChatGPTAPIBaseURL = server.URL + "/backend-api/codex/"
	defer func() { openaiclient.OpenAIChatGPTAPIBaseURL = old }()
	svc := NewUsageAnalyticsService(env.Usage, env.LLMConfigs)
	svc.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), env.Organizations, false)
	add := func(c context.Context) UsageAccountDescriptor {
		org := usageOrganization(c)
		cfg := models.LLMConfig{Name: org, Provider: models.ProviderOpenAI, Model: "test", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: org, OAuthAccountID: "same-account", OAuthExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
		require.NoError(t, env.LLMConfigs.Create(c, &cfg))
		accounts, err := svc.ListUsageAccounts(c)
		require.NoError(t, err)
		require.Len(t, accounts, 1)
		return accounts[0]
	}
	a, b := add(first), add(other)
	require.Equal(t, a.StableKey, b.StableKey)
	svc.SetAccountUsageFetcher(func(work context.Context, cfg models.LLMConfig) (*models.AccountUsageResult, error) {
		org, ok := persistence.MaintenanceOrg(work)
		if !ok || org != cfg.OAuthAccessToken {
			t.Errorf("wrong provider scope %q", org)
		}
		pct := 85.0
		if org == "other" {
			pct = 97
		}
		minutes := 300
		return &models.AccountUsageResult{Provider: "openai", AccountID: cfg.OAuthAccountID, AgentConfigID: cfg.ID, PrimaryLabel: "Session", PrimaryWindowMinutes: &minutes, PrimaryUsedPercent: &pct}, nil
	})
	monitor := NewAccountUsageMonitor(svc, env.Settings, env.Projects, NewAlertService(env.Alerts, nil))
	var evaluations atomic.Int32
	c := svc.EnableSharedAccountUsage(ctx, nil, func(work context.Context, key string, limits *models.AnalyticsUsageAccountLimitsViewModel, resets map[string]any) error {
		err := monitor.EvaluateSnapshot(work, key, limits, resets)
		if err != nil {
			t.Error(err)
		}
		evaluations.Add(1)
		return err
	})
	defer c.Stop()
	c.Start()
	waitShared(t, func() bool { return evaluations.Load() == 2 })
	check := func(caller context.Context, key, projectID, percent string) {
		t.Helper()
		snapshots, err := c.Read(caller, "", false)
		require.NoError(t, err)
		require.Len(t, snapshots, 1)
		require.Contains(t, snapshots, key)
		require.Len(t, snapshots[key].AccountLimits, 1)
		require.Empty(t, snapshots[key].Error)
		alerts, err := env.Alerts.ListByProject(caller, projectID, 10)
		require.NoError(t, err)
		require.Len(t, alerts, 1)
		require.Contains(t, alerts[0].Title, percent)
	}
	check(first, a.Key, "default", "85%")
	check(other, b.Key, project.ID, "97%")
	_, err := c.Read(first, b.Key, true)
	require.Error(t, err)
	_, err = c.Read(ctx, "", true)
	require.ErrorIs(t, err, persistence.ErrOrgDenied)
	_, err = c.Read(other, b.Key, true)
	require.NoError(t, err)
	waitShared(t, func() bool { return evaluations.Load() == 3 })
	check(first, a.Key, "default", "85%")
	check(other, b.Key, project.ID, "97%")
	c.mu.Lock()
	one, two := c.entryLocked(models.DefaultOrgID, a.Key), c.entryLocked("other", b.Key)
	c.mu.Unlock()
	require.NotSame(t, one, two)
	require.NoError(t, c.syncOrganizations(true))
	waitShared(t, func() bool { return evaluations.Load() == 5 })
	check(first, a.Key, "default", "85%")
	check(other, b.Key, project.ID, "97%")

	configs, err := env.LLMConfigs.List(other)
	require.NoError(t, err)
	for _, cfg := range configs {
		if cfg.OAuthAccountID == "same-account" {
			require.NoError(t, env.LLMConfigs.Delete(other, cfg.ID))
		}
	}
	require.NoError(t, c.syncOrganizations(false))
	c.mu.Lock()
	removed := c.entryLocked("other", b.Key)
	kept := c.entryLocked(models.DefaultOrgID, a.Key)
	c.mu.Unlock()
	require.Nil(t, removed)
	require.Same(t, one, kept)
	check(first, a.Key, "default", "85%")
}

func TestSharedUsageRejectsRevokedAdmin(t *testing.T) {
	env := teststores.New(t)
	org := NewOrganizationService(env.Organizations, "secret")
	ctx := usageFixtureContext()
	invite, err := org.Invite(ctx, models.BootstrapUserID, "admin")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "usage-admin", "long-password-value", "")
	require.NoError(t, err)
	caller := models.WithPrincipal(t.Context(), user.Principal)
	svc := NewUsageAnalyticsService(env.Usage, env.LLMConfigs)
	svc.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), env.Organizations, false)
	shared := svc.EnableSharedAccountUsage(t.Context(), nil, nil)
	defer shared.Stop()
	_, err = shared.Read(caller, "", true)
	require.NoError(t, err)
	require.NoError(t, env.Organizations.ChangeMember(ctx, models.BootstrapUserID, user.UserID, "member", false))
	for _, refresh := range []bool{false, true} {
		_, err = shared.Read(caller, "", refresh)
		require.ErrorIs(t, err, persistence.ErrOrgDenied)
	}
}

func TestSharedUsageHostedWorkspaceIsInstallationScoped(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "true")
	t.Setenv("OPENVIBELY_HOSTED_CONTROL_URL", "https://openvibely.ai")
	t.Setenv("OPENVIBELY_HOSTED_AGENT_TOKEN", "fixture")
	env := teststores.New(t)
	require.NoError(t, env.Fixtures.SeedOrganizationOwner(t.Context(), "other", models.BootstrapUserID))
	svc := NewUsageAnalyticsService(env.Usage, env.LLMConfigs)
	for _, org := range []string{models.DefaultOrgID, "other"} {
		ctx := persistence.WithMaintenanceOrg(t.Context(), org)
		cfg := models.LLMConfig{Name: org, Model: "test", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", BaseURL: "https://openvibely.ai/inference/v1", AuthMethod: models.AuthMethodAPIKey}
		require.NoError(t, env.LLMConfigs.Create(ctx, &cfg))
		accounts, err := svc.ListUsageAccounts(ctx)
		require.NoError(t, err)
		if org == models.DefaultOrgID {
			require.Len(t, accounts, 1)
		} else {
			require.Empty(t, accounts)
		}
	}
}
