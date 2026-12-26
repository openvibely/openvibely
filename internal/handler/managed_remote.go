package handler

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	customauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/pages"
)

const accountRemoteAuth = "ov_account"

// The desktop reconciles metadata saved by sign-in and by any token refresher.
// Tokens remain in their existing credential store; saved servers only reference it.
func (h *Handler) StartManagedRemotes(ctx context.Context) {
	if !h.desktopMode || h.llmConfigRepo == nil || h.settingsRepo == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			if err := h.syncManagedRemotes(ctx); err != nil && ctx.Err() == nil {
				applog.Infof("[remote] hosted connection sync: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func managedAccountConfig(c *models.LLMConfig) bool {
	return c != nil && c.PresetSlug == "openvibely" && c.Provider == models.ProviderOpenAICompatible && c.AuthMethod == models.AuthMethodOAuth && c.OAuthTokenURL == "https://openvibely.ai/oauth/token" && !c.IsManagedGuest()
}

func workspaceActor(state customauth.State) string {
	if state.WorkspaceActor == "" {
		return models.BootstrapUserID
	}
	return state.WorkspaceActor
}

func (h *Handler) remoteOrganizations(ctx context.Context) ([]string, error) {
	if _, identified := models.PrincipalFromContext(ctx); identified {
		return nil, authz.ErrDenied
	}
	if org, scoped := persistence.MaintenanceOrg(ctx); scoped {
		return []string{org}, nil
	}
	if h.organizationSvc != nil {
		if inventory, ok := h.organizationSvc.Store.(interface {
			ManagedRemoteOrganizations(context.Context) ([]string, error)
		}); ok {
			return inventory.ManagedRemoteOrganizations(persistence.WithServerMaintenance(ctx))
		}
	}
	return []string{models.DefaultOrgID}, nil
}

func (h *Handler) syncManagedRemotes(ctx context.Context) error {
	orgs, err := h.remoteOrganizations(ctx)
	if err != nil {
		return err
	}
	var result error
	for _, org := range orgs {
		result = errors.Join(result, h.syncManagedRemoteOrg(persistence.WithMaintenanceOrg(ctx, org), org))
	}
	return result
}

func (h *Handler) syncManagedRemoteOrg(ctx context.Context, org string) error {
	actorContext := func(actor string) context.Context {
		return models.WithPrincipal(ctx, models.Principal{UserID: actor, OrgID: org})
	}
	// Membership removal also removes access to preferences. Close those sessions
	// directly, without relying on being able to read the former member's list.
	actors := map[string]bool{models.BootstrapUserID: true}
	if h.organizationSvc != nil {
		members, err := h.organizationSvc.Store.Members(ctx)
		if err != nil {
			return err
		}
		actors = map[string]bool{}
		for _, member := range members {
			if !member.Disabled && member.IsOrgAdmin() {
				actors[member.UserID] = true
			}
		}
		var revoked []remoteSessionKey
		h.remoteSessions.Lock()
		for key, session := range h.remoteSessions.entries {
			if session.managedOrg == org && !actors[remote.SessionPrincipal(key.userID).UserID] {
				revoked = append(revoked, key)
			}
		}
		h.remoteSessions.Unlock()
		for _, key := range revoked {
			h.remoteSessions.put(key.userID, key.serverID, nil)
		}
	}
	providers, err := h.llmConfigRepo.ListProviderConnections(ctx)
	if err != nil {
		return err
	}
	desired := map[string]map[string]pages.SavedServer{}
	for _, provider := range providers {
		if provider.PresetSlug != "openvibely" {
			continue
		}
		cfg, err := h.llmConfigRepo.GetByID(ctx, provider.ConfigID)
		if err != nil {
			return err
		}
		if cfg == nil {
			return fmt.Errorf("hosted account lookup unavailable")
		}
		if !managedAccountConfig(cfg) {
			continue
		}
		state, err := customauth.ParseState(cfg.CustomAuthStateJSON)
		if err != nil {
			return err
		}
		actor := workspaceActor(state)
		if h.organizationSvc != nil && !actors[actor] {
			continue
		}
		actors[actor] = true
		if cfg.OAuthAccessToken == "" || cfg.OAuthNeedsReauth {
			continue
		}
		actorCtx := actorContext(actor)
		if err := h.requireOAuthActor(actorCtx, actor); err != nil {
			return err
		}
		// Refresh even without a workspace, so one provisioned after sign-in appears.
		if cfg.OAuthExpiresAt > 0 && cfg.OAuthExpiresAt <= time.Now().Add(2*time.Minute).UnixMilli() {
			callCtx, cancel := context.WithTimeout(actorCtx, 20*time.Second)
			_ = h.refreshCustomCompatibleOAuth(callCtx, cfg, customauth.NewHTTPClient(15*time.Second, false), cfg.OAuthAccessToken)
			cancel()
			// A transient refresh failure must not delete the stable server entry.
			// Invalid grants mark the credential as needing reauthentication.
			cfg, err = h.llmConfigRepo.GetByID(actorCtx, cfg.ID)
			if err != nil {
				return err
			}
			if cfg == nil {
				return fmt.Errorf("hosted account lookup unavailable")
			}
			if cfg.OAuthNeedsReauth || cfg.OAuthAccessToken == "" {
				continue
			}
			state, err = customauth.ParseState(cfg.CustomAuthStateJSON)
			if err != nil {
				return err
			}
			if workspaceActor(state) != actor {
				return fmt.Errorf("hosted workspace actor changed")
			}
		}
		if state.Workspace != nil && !customauth.ValidWorkspace(state.Workspace) {
			return fmt.Errorf("invalid hosted workspace")
		}
		if state.Workspace == nil {
			continue
		}
		w := state.Workspace
		if desired[actor] == nil {
			desired[actor] = map[string]pages.SavedServer{}
		}
		desired[actor][actor+":"+w.ID] = pages.SavedServer{Name: "Cloud", URL: strings.TrimRight(w.URL, "/"), Enabled: true, AuthType: accountRemoteAuth, AccountConnectionID: cfg.OAuthConnectionID, AccountConfigID: cfg.ID, AccountUserID: actor, WorkspaceID: w.ID, WorkspaceStatus: w.Status}
	}
	for actor := range actors {
		if err := h.syncManagedRemotesForUser(actorContext(actor), desired[actor]); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) syncManagedRemotesForUser(ctx context.Context, desired map[string]pages.SavedServer) error {
	h.savedServersMu.Lock()
	servers, err := h.loadSavedServers(ctx)
	if err != nil {
		h.savedServersMu.Unlock()
		return err
	}
	before, _ := json.Marshal(servers)
	next := make([]pages.SavedServer, 0, len(servers)+len(desired))
	for _, s := range servers {
		if s.AuthType != accountRemoteAuth {
			next = append(next, s)
			continue
		}
		key := s.AccountUserID + ":" + s.WorkspaceID
		d, ok := desired[key]
		if !ok {
			h.remoteSessions.dropServer(ctx, s.ID)
			continue
		}
		d.ID, d.Enabled = s.ID, s.Enabled
		if d.URL != s.URL || d.AccountConnectionID != s.AccountConnectionID || d.AccountConfigID != s.AccountConfigID {
			h.remoteSessions.dropServer(ctx, s.ID)
		}
		next = append(next, d)
		delete(desired, key)
	}
	for _, s := range desired {
		s.ID = newServerID()
		next = append(next, s)
	}
	after, _ := json.Marshal(next)
	if string(before) != string(after) {
		err = h.storeSavedServers(ctx, next)
	}
	h.savedServersMu.Unlock()
	if err != nil {
		return err
	}
	for _, s := range next {
		if s.AuthType != accountRemoteAuth || !s.Enabled {
			continue
		}
		// Token-response metadata can lag workspace startup. Let the hub's
		// existing retry loop discover availability instead of gating on it.
		h.remoteSessions.Lock()
		current := h.remoteSessions.entries[remoteSessionKey{remote.SessionOwner(ctx), s.ID}]
		active := current != nil && !current.expired
		h.remoteSessions.Unlock()
		if active {
			continue
		}
		if err := h.connectManagedRemote(ctx, s); err != nil && ctx.Err() != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) managedRemoteCredential(ctx context.Context, server pages.SavedServer) (*models.LLMConfig, error) {
	if err := h.requireOAuthActor(ctx, server.AccountUserID); err != nil {
		return nil, err
	}
	cfg, err := h.llmConfigRepo.GetByID(ctx, server.AccountConfigID)
	if err != nil {
		return nil, err
	}
	if !managedAccountConfig(cfg) || cfg.OAuthConnectionID != server.AccountConnectionID || cfg.OAuthAccessToken == "" || cfg.OAuthNeedsReauth {
		return nil, fmt.Errorf("OV account is disconnected")
	}
	state, err := customauth.ParseState(cfg.CustomAuthStateJSON)
	if err != nil || workspaceActor(state) != server.AccountUserID || state.Workspace == nil || !customauth.ValidWorkspace(state.Workspace) || state.Workspace.ID != server.WorkspaceID || strings.TrimRight(state.Workspace.URL, "/") != server.URL {
		return nil, fmt.Errorf("Hosted workspace changed")
	}
	return cfg, nil
}

func (h *Handler) managedRemoteHeader(server pages.SavedServer, org string) func(context.Context, http.Header) error {
	return func(ctx context.Context, header http.Header) error {
		// The hub retries without a browser session. Restore only the local identity.
		if p, ok := models.PrincipalFromContext(ctx); ok && (p.UserID != server.AccountUserID || (p.OrgID != "" && p.OrgID != org)) {
			return authz.ErrDenied
		}
		ctx = models.WithPrincipal(ctx, models.Principal{UserID: server.AccountUserID, OrgID: org})
		cfg, err := h.managedRemoteCredential(ctx, server)
		if err != nil {
			return err
		}
		if cfg.OAuthExpiresAt > 0 && cfg.OAuthExpiresAt <= time.Now().Add(2*time.Minute).UnixMilli() {
			if err := h.refreshCustomCompatibleOAuth(ctx, cfg, customauth.NewHTTPClient(15*time.Second, false), cfg.OAuthAccessToken); err != nil {
				return err
			}
			cfg, err = h.managedRemoteCredential(ctx, server)
			if err != nil {
				return err
			}
		}
		header.Del("Cookie")
		header.Set("Authorization", "Bearer "+cfg.OAuthAccessToken)
		return nil
	}
}

func (h *Handler) connectManagedRemote(ctx context.Context, server pages.SavedServer) error {
	p, ok := models.PrincipalFromContext(ctx)
	if !ok || p.UserID == "" || p.UserID != server.AccountUserID {
		return fmt.Errorf("This hosted workspace belongs to another local account")
	}
	base, err := url.Parse(server.URL)
	if err != nil {
		return err
	}
	if p.OrgID == "" {
		p.OrgID = models.DefaultOrgID
	}
	session := &remoteSession{managedOrg: p.OrgID, base: base, jar: newRemoteJar(), at: time.Now(), user: "OV account", authorize: h.managedRemoteHeader(server, p.OrgID)}
	// Validate the reference before installing it. The hub retries network failures.
	if err := session.authorize(ctx, http.Header{}); err != nil {
		return err
	}
	current := func() bool {
		saved, err := h.findSavedServer(ctx, server.ID)
		return err == nil && saved != nil && saved.Enabled && saved.AuthType == accountRemoteAuth && saved.URL == server.URL && saved.AccountConnectionID == server.AccountConnectionID && saved.AccountConfigID == server.AccountConfigID
	}
	if !h.remoteSessions.connect(remote.SessionOwner(ctx), server.ID, session, current) {
		return fmt.Errorf("Hosted workspace changed")
	}
	return nil
}

// Revoke before forgetting local credentials, so failed network revocations can
// be retried instead of leaving an inaccessible live authorization behind.
func (h *Handler) revokeManagedAccount(ctx context.Context, cfg *models.LLMConfig) error {
	if !managedAccountConfig(cfg) || (cfg.OAuthAccessToken == "" && cfg.OAuthRefreshToken == "") {
		return nil
	}
	token := cfg.OAuthRefreshToken
	if token == "" {
		token = cfg.OAuthAccessToken
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://openvibely.ai/oauth/revoke", strings.NewReader(url.Values{"token": {token}}.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := h.managedAccountClient
	if client == nil {
		client = customauth.NewHTTPClient(15*time.Second, false)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("Unable to sign out of OV; try again: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Unable to sign out of OV; try again")
	}
	servers, err := h.loadSavedServers(ctx)
	if err != nil {
		return err
	}
	for _, s := range servers {
		if s.AuthType == accountRemoteAuth && s.AccountConnectionID == cfg.OAuthConnectionID && (s.AccountConnectionID != "" || s.AccountConfigID == cfg.ID) {
			h.remoteSessions.dropServer(ctx, s.ID)
		}
	}
	return nil
}

// Share the database refresh lease with inference, preventing a rotating refresh
// token from racing sign-out. Disconnect is committed before releasing the lease.
func (h *Handler) disconnectAccount(ctx context.Context, cfg *models.LLMConfig) (bool, error) {
	if !managedAccountConfig(cfg) {
		return h.llmConfigRepo.DisconnectLinkedOAuthConnection(ctx, cfg.ID, cfg.OAuthConnectionID, cfg.OAuthConfigRevision, cfg.Provider)
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	owner := rand.Text()
	for {
		acquired, err := h.llmConfigRepo.TryAcquireOAuthRefreshLease(ctx, cfg.ID, owner, time.Now(), 30*time.Second)
		if err != nil {
			return false, err
		}
		if acquired {
			break
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	defer h.llmConfigRepo.ReleaseOAuthRefreshLease(context.WithoutCancel(ctx), cfg.ID, owner)
	current, err := h.llmConfigRepo.GetByID(ctx, cfg.ID)
	if err != nil {
		return false, err
	}
	if current == nil || current.OAuthConnectionID != cfg.OAuthConnectionID || current.OAuthConfigRevision != cfg.OAuthConfigRevision {
		return false, nil
	}
	if err := h.revokeManagedAccount(ctx, current); err != nil {
		return false, err
	}
	return h.llmConfigRepo.DisconnectLinkedOAuthConnection(ctx, current.ID, current.OAuthConnectionID, current.OAuthConfigRevision, current.Provider)
}
