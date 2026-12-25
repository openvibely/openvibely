package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// AccountUsageSnapshot is the latest server-owned result, never usage history.
// Published values are immutable; readers must not mutate nested provider data.
type AccountUsageSnapshot struct {
	AccountLimits []models.AccountUsageView `json:"account_limits"`
	Resets        map[string]any            `json:"resets,omitempty"`
	Error         string                    `json:"error,omitempty"`
	ResetError    string                    `json:"reset_error,omitempty"`
	NeedsReauth   bool                      `json:"needs_reauth"`
	Refreshing    bool                      `json:"refreshing"`
	UpdatedAt     time.Time                 `json:"updated_at,omitempty"`
}
type usageIdentity struct{ org, account string }

type accountUsageEntry struct {
	identity    usageIdentity
	key         string
	fingerprint string
	snapshot    AccountUsageSnapshot
	cancel      context.CancelFunc
	done        chan struct{}
	generation  uint64
	resetMu     sync.Mutex
	resetDone   chan struct{}
}

// SharedAccountUsage owns the scheduler and all account read generations. A
// replacement waits for its predecessor to exit before taking a concurrency slot.
type SharedAccountUsage struct {
	usage       *UsageAnalyticsService
	ctx         context.Context
	cancel      context.CancelFunc
	readMu      sync.Mutex
	mu          sync.Mutex
	entries     map[usageIdentity]*accountUsageEntry
	accountKeys map[string]map[string]string
	slots       chan struct{}
	wg          sync.WaitGroup
	stopped     bool
	syncing     bool
	syncPending bool
	updated     func(string)
	evaluate    func(context.Context, string, *models.AnalyticsUsageAccountLimitsViewModel, map[string]any) error
}

func (s *UsageAnalyticsService) EnableSharedAccountUsage(ctx context.Context, updated func(string), evaluate func(context.Context, string, *models.AnalyticsUsageAccountLimitsViewModel, map[string]any) error) *SharedAccountUsage {
	ctx, cancel := context.WithCancel(ctx)
	c := &SharedAccountUsage{usage: s, ctx: ctx, cancel: cancel, entries: map[usageIdentity]*accountUsageEntry{}, accountKeys: map[string]map[string]string{}, slots: make(chan struct{}, 4), updated: updated, evaluate: evaluate}
	s.sharedUsage = c
	return c
}
func (c *SharedAccountUsage) Start() {
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.refreshAll()
		ticker := time.NewTicker(2 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-c.ctx.Done():
				return
			case <-ticker.C:
				c.refreshAll()
			}
		}
	}()
}
func (c *SharedAccountUsage) Stop() {
	c.mu.Lock()
	c.stopped = true
	c.cancel()
	c.mu.Unlock()
	c.wg.Wait()
}

func usageOrganization(ctx context.Context) string {
	if p, ok := models.PrincipalFromContext(ctx); ok {
		return p.OrgID
	}
	org, _ := persistence.MaintenanceOrg(ctx)
	return org
}

// Only the scheduler discovers organizations. Provider calls always run in a
// single organization, including refreshes initiated by an administrator.
func (c *SharedAccountUsage) syncOrganizations(refresh bool) error {
	ctx := c.ctx
	if org := usageOrganization(ctx); org != "" {
		_, err := c.Read(ctx, "", refresh)
		return err
	}
	if _, ok := models.PrincipalFromContext(ctx); ok {
		return persistence.ErrOrgDenied
	}
	inventory, ok := c.usage.llmConfigRepo.(interface {
		OAuthOrganizations(context.Context) ([]string, error)
	})
	if !ok {
		return fmt.Errorf("account usage inventory unavailable")
	}
	ids, err := inventory.OAuthOrganizations(persistence.WithServerMaintenance(ctx))
	if err != nil {
		return err
	}
	// The installation's managed workspace can use an API key without OAuth.
	orgs := map[string]bool{models.DefaultOrgID: true}
	for _, org := range ids {
		orgs[org] = true
	}
	// Reconcile disconnected organizations once to evict their last account.
	c.mu.Lock()
	for org := range c.accountKeys {
		orgs[org] = true
	}
	c.mu.Unlock()
	var failures []error
	for org := range orgs {
		if _, err := c.Read(persistence.WithMaintenanceOrg(ctx, org), "", refresh); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (c *SharedAccountUsage) refreshAll() {
	if err := c.syncOrganizations(true); err != nil && c.ctx.Err() == nil {
		applog.Infof("[account-usage] background refresh: %v", err)
	}
}

// SyncInventory reconciles OAuth account inventory asynchronously so newly
// added, re-authorized, moved, or removed OAuth models update usage promptly.
func (c *SharedAccountUsage) SyncInventory() {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	if c.syncing {
		c.syncPending = true
		c.mu.Unlock()
		return
	}
	c.syncing = true
	c.wg.Add(1)
	c.mu.Unlock()
	go func() {
		defer c.wg.Done()
		for {
			if err := c.syncOrganizations(false); err != nil && c.ctx.Err() == nil {
				applog.Infof("[account-usage] inventory sync: %v", err)
			}
			c.mu.Lock()
			if c.stopped || !c.syncPending {
				c.syncing = false
				c.syncPending = false
				c.mu.Unlock()
				return
			}
			c.syncPending = false
			c.mu.Unlock()
		}
	}()
}

// Read validates inventory on every call, evicts disconnected accounts and starts
// missing reads. Refresh replaces existing work; ordinary reads only read memory.
func (c *SharedAccountUsage) Read(ctx context.Context, key string, refresh bool) (map[string]AccountUsageSnapshot, error) {
	return c.read(ctx, key, "", refresh)
}

func (c *SharedAccountUsage) read(ctx context.Context, key, provider string, refresh bool) (map[string]AccountUsageSnapshot, error) {
	result, changed, err := c.readLocked(ctx, key, provider, refresh)
	if err != nil {
		return nil, err
	}
	if changed && c.updated != nil {
		c.updated(usageOrganization(ctx))
	}
	return result, nil
}

func (c *SharedAccountUsage) readLocked(ctx context.Context, key, provider string, refresh bool) (map[string]AccountUsageSnapshot, bool, error) {
	org := usageOrganization(ctx)
	if org == "" {
		return nil, false, persistence.ErrOrgDenied
	}
	if p, ok := models.PrincipalFromContext(ctx); ok {
		if c.usage.organizations == nil || p.UserID == "" {
			return nil, false, persistence.ErrOrgDenied
		}
		user, err := c.usage.organizations.UserByID(ctx, p.UserID)
		if err != nil {
			return nil, false, err
		}
		if user == nil || user.Disabled || !user.IsOrgAdmin() {
			return nil, false, persistence.ErrOrgDenied
		}
	}
	if bound := usageOrganization(c.ctx); bound != "" && org != bound {
		return nil, false, persistence.ErrOrgDenied
	}
	c.readMu.Lock()
	defer c.readMu.Unlock()

	var accounts []UsageAccountDescriptor
	configs, err := c.usage.accountUsageConfigs(ctx)
	if err != nil {
		return nil, false, err
	}
	fingerprints := map[string]string{}
	identities := map[string]string{}
	reauth := accountUsageReauthStates(configs)
	for _, provider := range accountUsageProviders {
		for _, group := range accountUsageGroups(configs, provider) {
			parts := []string{}
			for _, cfg := range group {
				parts = append(parts, fmt.Sprintf("%s:%s:%s:%d", cfg.ID, cfg.OAuthConnectionID, cfg.OAuthAccountID, cfg.OAuthConfigRevision))
			}
			groupKey := usageAccountGroupKey(group)
			accounts = append(accounts, UsageAccountDescriptor{Key: groupKey, Provider: provider})
			identities[groupKey] = usageAccountStableKey(group)
			sort.Strings(parts)
			fingerprints[groupKey] = strings.Join(parts, "|")
		}
	}
	if key != "" && identities[key] == "" {
		return nil, false, fmt.Errorf("account configuration changed; reload accounts")
	}
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return nil, false, context.Canceled
	}
	changed := false
	validIdentities := map[string]bool{}
	for _, a := range accounts {
		validIdentities[identities[a.Key]] = true
	}
	if len(identities) == 0 {
		delete(c.accountKeys, org)
	} else {
		c.accountKeys[org] = identities
	}
	for k, e := range c.entries {
		if k.org == org && !validIdentities[k.account] {
			if e.cancel != nil {
				e.cancel()
			}
			delete(c.entries, k)
			changed = true
		}
	}
	result := map[string]AccountUsageSnapshot{}
	for _, a := range accounts {
		if (key != "" && a.Key != key) || (provider != "" && a.Provider != provider) {
			continue
		}
		identity := usageIdentity{org, identities[a.Key]}
		e := c.entries[identity]
		if e == nil {
			e = &accountUsageEntry{identity: identity, key: a.Key, fingerprint: fingerprints[a.Key], snapshot: AccountUsageSnapshot{NeedsReauth: reauth[a.Key]}}
			c.entries[identity] = e
			c.startLocked(a.Key, e)
		} else if e.key != a.Key || e.fingerprint != fingerprints[a.Key] {
			changed = true
			// Preserve the predecessor and reset lock across model-list changes.
			// Credential revisions invalidate cached results, but never coordination.
			if e.key == a.Key {
				e.snapshot = AccountUsageSnapshot{NeedsReauth: reauth[a.Key]}
			}
			e.key = a.Key
			e.fingerprint = fingerprints[a.Key]
			e.snapshot.NeedsReauth = reauth[a.Key]
			c.startLocked(a.Key, e)
		} else if refresh || e.snapshot.NeedsReauth != reauth[a.Key] {
			changed = changed || e.snapshot.NeedsReauth != reauth[a.Key]
			e.snapshot.NeedsReauth = reauth[a.Key]
			c.startLocked(a.Key, e)
		}
		result[a.Key] = e.snapshot
	}
	c.mu.Unlock()
	return result, changed, nil
}
func (c *SharedAccountUsage) startLocked(key string, e *accountUsageEntry) {
	previous := e.done
	if e.cancel != nil {
		e.cancel()
	}
	if e.snapshot.NeedsReauth {
		e.generation++
		e.snapshot.Refreshing = false
		e.snapshot.Resets = nil
		return
	}
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(c.ctx, e.identity.org))
	e.cancel = cancel
	e.generation++
	generation := e.generation
	done := make(chan struct{})
	e.done = done
	e.snapshot.Refreshing = true
	resetDone := e.resetDone
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		defer close(done)
		defer cancel()
		// Even a cancelled generation waits for its predecessor, so repeated refreshes
		// cannot bypass the per-account exclusion chain.
		if previous != nil {
			<-previous
		}
		if resetDone != nil {
			select {
			case <-resetDone:
			case <-ctx.Done():
				return
			}
		}
		if ctx.Err() != nil {
			return
		}
		select {
		case c.slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-c.slots }()
		ctx, timeout := context.WithTimeout(ctx, time.Minute)
		defer timeout()
		var view *models.AnalyticsUsageAccountLimitsViewModel
		var resets map[string]any
		var limitErr, resetErr error
		var reads sync.WaitGroup
		reads.Add(2)
		go func() {
			defer reads.Done()
			view, limitErr = c.usage.BuildLiveAnalyticsAccountLimits(ctx, persistence.UsageFilter{AccountGroupKey: key, Refresh: true})
		}()
		go func() { defer reads.Done(); resets, resetErr = c.usage.usageResetRequest(ctx, key, "", "") }()
		reads.Wait()
		// Refresh can discover revocation. Read persisted state rather than parsing
		// provider error text, before publishing this generation's result.
		currentConfigs, stateErr := c.usage.accountUsageConfigs(ctx)
		reauth := accountUsageReauthStates(currentConfigs)
		if ctx.Err() != nil && c.ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		if c.entries[e.identity] != e || e.generation != generation {
			c.mu.Unlock()
			return
		}
		// A cancelled timeout is an unavailable result; a superseded generation never publishes.
		if limitErr == nil && (view == nil || len(view.AccountLimits) == 0) {
			limitErr = fmt.Errorf("usage unavailable")
		}
		if limitErr == nil {
			for _, a := range view.AccountLimits {
				if a.Error != "" {
					limitErr = fmt.Errorf("%s", a.Error)
					break
				}
			}
		}
		next := e.snapshot
		next.Refreshing = false
		if stateErr == nil {
			next.NeedsReauth = reauth[key]
		}
		next.Error = ""
		next.ResetError = ""
		if limitErr != nil {
			next.Error = limitErr.Error()
		} else {
			next.AccountLimits = view.AccountLimits
			next.UpdatedAt = time.Now()
		}
		if resetErr != nil {
			next.ResetError = resetErr.Error()
			next.Resets = nil
		} else {
			next.Resets = resets
		}
		if next.NeedsReauth {
			next.Resets = nil
		}
		e.snapshot = next
		c.mu.Unlock()
		if c.updated != nil {
			c.updated(usageOrganization(ctx))
		}
		if c.evaluate != nil && (limitErr == nil || resetErr == nil) && ctx.Err() == nil {
			if limitErr != nil {
				view = nil
			}
			if resetErr != nil {
				resets = nil
			}
			if err := c.evaluate(ctx, key, view, resets); err != nil && ctx.Err() == nil {
				applog.Infof("[account-usage] alert evaluation: %v", err)
			}
		}
	}()
}

func (c *SharedAccountUsage) entryLocked(org, key string) *accountUsageEntry {
	return c.entries[usageIdentity{org, c.accountKeys[org][key]}]
}

// reset serializes mutations per account, independently of refresh cancellation.
func (c *SharedAccountUsage) reset(ctx context.Context, key string, fn func(context.Context) (map[string]any, error)) (map[string]any, error) {
	if _, err := c.Read(ctx, key, false); err != nil {
		return nil, err
	}
	c.mu.Lock()
	e := c.entryLocked(usageOrganization(ctx), key)
	c.mu.Unlock()
	if e == nil {
		return nil, fmt.Errorf("account disconnected")
	}
	e.resetMu.Lock()
	defer e.resetMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.stopped || c.entries[e.identity] != e {
		c.mu.Unlock()
		return nil, fmt.Errorf("account configuration changed")
	}
	c.wg.Add(1)
	defer c.wg.Done()
	e.resetDone = make(chan struct{})
	if e.cancel != nil {
		e.cancel()
	}
	e.generation++
	c.mu.Unlock()
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	result, err := fn(work)
	c.mu.Lock()
	close(e.resetDone)
	e.resetDone = nil
	if !c.stopped && c.entries[e.identity] == e {
		c.startLocked(e.key, e)
	}
	c.mu.Unlock()
	return result, err
}
func (s *UsageAnalyticsService) SharedAccountUsage(ctx context.Context, key string, refresh bool) (map[string]AccountUsageSnapshot, error) {
	if s.sharedUsage == nil {
		return nil, fmt.Errorf("shared usage service unavailable")
	}
	return s.sharedUsage.Read(ctx, key, refresh)
}

func (s *UsageAnalyticsService) HasSharedAccountUsage() bool { return s.sharedUsage != nil }

func (s *UsageAnalyticsService) SyncSharedAccountUsage() {
	if s == nil || s.sharedUsage == nil {
		return
	}
	s.sharedUsage.SyncInventory()
}

// freshLimits serves synchronous reporting callers through the same scheduler.
// If another refresh replaces our generation, wait for its result instead.
func (c *SharedAccountUsage) freshLimits(ctx context.Context, filter persistence.UsageFilter) (*models.AnalyticsUsageAccountLimitsViewModel, error) {
	requested, err := c.read(ctx, filter.AccountGroupKey, filter.Provider, true)
	if err != nil {
		return nil, err
	}
	accounts, err := c.usage.ListUsageAccounts(ctx)
	if err != nil {
		return nil, err
	}
	view := &models.AnalyticsUsageAccountLimitsViewModel{AccountLimits: []models.AccountUsageView{}}
	for _, account := range accounts {
		if _, ok := requested[account.Key]; !ok {
			continue
		}
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			c.mu.Lock()
			e := c.entryLocked(usageOrganization(ctx), account.Key)
			if e == nil || c.stopped {
				c.mu.Unlock()
				return nil, fmt.Errorf("account configuration changed or usage service stopped")
			}
			if e.snapshot.NeedsReauth {
				c.mu.Unlock()
				message := "Reconnect required"
				view.AccountLimits = append(view.AccountLimits, models.AccountUsageView{Provider: account.Provider, AccountIdentity: account.Identity, Error: message})
				view.Errors = append(view.Errors, message)
				break
			}
			done := e.done
			resetDone := e.resetDone
			c.mu.Unlock()
			if resetDone != nil {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-resetDone:
				}
				continue
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-done:
			}
			c.mu.Lock()
			if c.entries[e.identity] != e || e.done != done || e.snapshot.Refreshing {
				c.mu.Unlock()
				continue
			}
			snapshot := e.snapshot
			c.mu.Unlock()
			if snapshot.Error != "" {
				// Reporting must not present a retained stale allowance as a fresh result.
				view.AccountLimits = append(view.AccountLimits, models.AccountUsageView{Provider: account.Provider, AccountIdentity: account.Identity, Error: snapshot.Error})
				view.Errors = append(view.Errors, snapshot.Error)
			} else {
				view.AccountLimits = append(view.AccountLimits, snapshot.AccountLimits...)
				if view.LastUpdatedAt == nil || snapshot.UpdatedAt.After(*view.LastUpdatedAt) {
					updated := snapshot.UpdatedAt
					view.LastUpdatedAt = &updated
				}
			}
			break
		}
	}
	return view, nil
}

// An account may have independently connected fallback credentials. Only require
// reconnect when every eligible credential is flagged; one healthy owner can
// still supply current usage for the group.
func accountUsageReauthStates(configs []models.LLMConfig) map[string]bool {
	states := make(map[string]bool)
	for _, provider := range accountUsageProviders {
		for _, group := range accountUsageGroups(configs, provider) {
			needsReauth := true
			for _, cfg := range group {
				needsReauth = needsReauth && cfg.OAuthNeedsReauth && !cfg.IsManagedGuest()
			}
			states[usageAccountGroupKey(group)] = needsReauth
		}
	}
	return states
}
