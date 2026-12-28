package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/web/templates/pages"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/static"
)

func (h *Handler) SetOrganizationService(s *service.OrganizationService) { h.organizationSvc = s }

// SetDesktopInvitationBaseURL supplies the HTTP address for links created in
// the native window without changing the public base URL used by OAuth.
func (h *Handler) SetDesktopInvitationBaseURL(base string) {
	h.desktopInvitationBaseURL = strings.TrimRight(base, "/")
}

// Native windows have an internal asset origin. Browser clients must retain
// their own reachable origin, including when accessed over a LAN.
func (h *Handler) nativeLinkBaseURL(c echo.Context) string {
	if h.desktopMode && c.Request().Header.Get("X-OpenVibely-Native-Window") == "1" {
		if base := strings.TrimRight(h.appBaseURL, "/"); base != "" {
			return base
		}
		return h.desktopInvitationBaseURL
	}
	return ""
}

func requireOrgSameOrigin(c echo.Context) error {
	raw := c.Request().Header.Get("Origin")
	if raw == "" {
		raw = c.Request().Header.Get("Referer")
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Host == "" || !strings.EqualFold(u.Host, c.Request().Host) || u.Scheme != c.Scheme() {
		return echo.NewHTTPError(http.StatusForbidden, "same-origin request required")
	}
	return nil
}

// Root visits use the last selection. For links and subresources that the
// browser follows itself, inherit only a same-origin document's workspace.
func tabOrganization(c echo.Context) (string, error) {
	r := c.Request()
	if r.Header.Get("Authorization") != "" {
		return "", nil
	}
	id := r.Header.Get("X-OV-Tab-Org")
	if values, ok := r.URL.Query()["ov_org"]; ok {
		if len(values) != 1 || values[0] == "" || (id != "" && id != values[0]) {
			return "", echo.NewHTTPError(http.StatusBadRequest, "Invalid organization selection")
		}
		return values[0], nil
	}
	if id == "" && r.URL.Path != "/" && r.URL.Path != "/invite" && r.URL.Path != "/login" && !strings.HasPrefix(r.URL.Path, "/auth/sso/") {
		if ref, err := url.Parse(r.Referer()); err == nil && ref.Scheme == c.Scheme() && strings.EqualFold(ref.Host, r.Host) {
			id = ref.Query().Get("ov_org")
		}
	}
	return id, nil
}

func (h *Handler) organizationAuth(c echo.Context, next echo.HandlerFunc) error {
	// The inbound handler verifies the endpoint secret and restores its saved
	// actor. A browser cookie or auth-off owner must not select the tenant.
	if c.Request().Method == http.MethodPost && c.Path() == "/webhooks/inbound/:pathToken" {
		return next(c)
	}
	path := c.Request().URL.Path
	if c.Request().Method == http.MethodPost && (path == "/login" || path == "/invite" || strings.HasPrefix(path, "/organization")) {
		c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, 16<<10)
	}
	var principal *models.OrgUser
	var session sessionRecognition
	if !h.authEnabled() {
		var err error
		principal, err = h.localWorkspace(c.Request())
		if principal != nil && principal.SessionExpiresAt != 0 {
			c.Set("workspace_session", true)
		}
		if err != nil {
			return err
		}
	} else {
		session = h.recognizeSession(c.Request(), time.Now())
		if err := session.verificationError(); err != nil {
			return err
		}
		principal = session.orgUser
		if session.localUser != nil {
			c.Set("auth_user", session.localUser)
		} else if session.hostedClaims != nil {
			c.Set("auth_user", session.hostedClaims)
		}
	}
	if principal != nil && !principal.Disabled && principal.Role != "" {
		org, err := tabOrganization(c)
		if err != nil {
			return err
		}
		if org != "" {
			ctx := persistence.WithTabOrganization(c.Request().Context(), org)
			if principal.OrgID != org {
				// Look up the actual role, never carry one across workspaces.
				lookup := models.WithPrincipal(ctx, models.Principal{UserID: principal.UserID, OrgID: org})
				member, err := h.organizationSvc.Store.UserByID(lookup, principal.UserID)
				if err != nil {
					return err
				}
				if member == nil || member.Disabled || member.Role == "" {
					// Let a stale tab navigate to the session's valid membership.
					// Never replay the denied request in another organization.
					if path == "/auth/me" {
						c.Response().Header().Set("Cache-Control", "no-store")
						c.Response().Header().Set("X-OV-Fallback-Org", principal.OrgID)
					}
					return echo.NewHTTPError(http.StatusForbidden, "Organization unavailable")
				}
				member.SessionExpiresAt = principal.SessionExpiresAt
				principal = member
			}
			c.SetRequest(c.Request().WithContext(ctx))
		}
		if h.hostedServer() {
			principal.IsServerAdmin = false
		}
		if expected := c.Request().Header.Get("X-Workspace-Org-ID"); expected != "" && expected != principal.OrgID {
			return echo.NewHTTPError(http.StatusConflict, "Organization changed. Refresh the workspace.")
		}
		ctx := models.WithPrincipal(c.Request().Context(), principal.Principal)
		// A WebSocket listener is a viewer. Mark its individual actions at dispatch.
		switch c.Request().Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			ctx = models.WithUserAction(ctx)
		}
		c.SetRequest(c.Request().WithContext(ctx))
		if path == "/tasks" && c.Request().Method == http.MethodGet && c.QueryParam("resume") == "organization" && c.QueryParam("project_id") == "" {
			h.resumeOrganization(c)
		}
		if session.localToken != "" {
			h.renewLocalSession(c, session.localToken, principal)
		}
		return next(c)
	}
	if h.isAuthPublicPath(c.Request().URL.Path) {
		return next(c)
	}
	if c.Request().Header.Get("Authorization") != "" {
		return echo.NewHTTPError(http.StatusUnauthorized, "Account authorization required")
	}
	loginURL := auth.RedirectURL(authNextURL(c.Request()))
	if h.authMode == auth.AuthModeHostedSSO {
		loginURL = auth.HostedSSOStartURL(authNextURL(c.Request()))
	}
	if c.Request().Header.Get("HX-Request") == "true" {
		c.Response().Header().Set("HX-Redirect", loginURL)
		return c.NoContent(http.StatusUnauthorized)
	}
	return c.Redirect(http.StatusFound, loginURL)
}

// renewLocalSession keeps a sign-in that is in use alive, so browsers and
// servers connected from other machines are not signed out mid-use.
func (h *Handler) renewLocalSession(c echo.Context, token string, user *models.OrgUser) {
	renewed, err := h.organizationSvc.RenewSession(c.Request().Context(), token, user, time.Now(), h.authCfg.Normalized().SessionTTL)
	if err != nil {
		applog.Infof("[auth] renew session: %v", err)
		return
	}
	if renewed {
		c.SetCookie(h.authCfg.SessionCookie(token, c.Scheme() == "https"))
	}
}

func (h *Handler) orgAttemptKey(c echo.Context) string {
	return h.organizationSvc.ClientIP(c.Request().RemoteAddr, strings.Join(c.Request().Header.Values("X-Forwarded-For"), ","))
}
func (h *Handler) organizationLogin(c echo.Context) error {
	if err := requireOrgSameOrigin(c); err != nil {
		return err
	}
	finish, allowed := h.organizationSvc.BeginLogin(h.orgAttemptKey(c), c.FormValue("username"))
	if !allowed {
		return h.renderLoginPage(c, http.StatusTooManyRequests, c.FormValue("username"), c.FormValue("next"), "Too many attempts. Try again later.")
	}
	token, err := h.organizationSvc.Login(c.Request().Context(), c.FormValue("username"), c.FormValue("password"), h.authCfg.SessionTTL)
	finish(errors.Is(err, service.ErrOrgLogin))
	if err != nil {
		if errors.Is(err, service.ErrOrgLogin) {
			return h.renderLoginPage(c, http.StatusUnauthorized, c.FormValue("username"), c.FormValue("next"), "Incorrect username or password.")
		}
		return err
	}
	if old, err := c.Cookie(h.authCfg.CookieName); err == nil {
		if err := h.organizationSvc.Logout(c.Request().Context(), old.Value); err != nil {
			return err
		}
	}
	c.SetCookie(h.authCfg.SessionCookie(token, c.Scheme() == "https"))
	return h.finishLogin(c)
}
func (h *Handler) organizationMe(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	if h.authMode == auth.AuthModeHostedSSO {
		session := h.recognizeSession(c.Request(), time.Now())
		if err := session.verificationError(); err != nil {
			return err
		}
		if session.orgUser == nil || session.hostedClaims == nil {
			return c.JSON(http.StatusUnauthorized, map[string]any{"authenticated": false})
		}
		p, claims := session.orgUser.Principal, session.hostedClaims
		return h.accountIdentity(c, p, map[string]any{"email": p.Username, "subject": claims.Subject, "auth_source": auth.HostedAuthSource})
	}

	p, ok := models.PrincipalFromContext(c.Request().Context())
	if !ok {
		if !h.authEnabled() {
			u, err := h.localWorkspace(c.Request())
			if err != nil {
				return err
			}
			if u != nil && !u.Disabled && u.Role != "" {
				p = u.Principal
				ok = true
			}
		} else {
			session := h.recognizeSession(c.Request(), time.Now())
			if err := session.verificationError(); err != nil {
				return err
			}
			if session.orgUser != nil {
				p = session.orgUser.Principal
				ok = true
			}
		}
	}
	if !ok {
		return c.JSON(http.StatusUnauthorized, map[string]any{"authenticated": false})
	}
	return h.accountIdentity(c, p, nil)
}
func (h *Handler) requireOrgAdmin(c echo.Context) (models.Principal, error) {
	if h.organizationSvc == nil {
		return models.Principal{}, echo.NewHTTPError(http.StatusNotFound)
	}
	p, ok := models.PrincipalFromContext(c.Request().Context())
	if !ok || !p.IsOrgAdmin() {
		c.Response().Header().Set("X-OpenVibely-Permission-Denied", "true")
		return p, echo.NewHTTPError(http.StatusForbidden, "organization administrator required")
	}
	if c.Request().Method != http.MethodGet {
		if err := requireOrgSameOrigin(c); err != nil {
			return p, err
		}
	}
	return p, nil
}
func orgActionError(err error) error {
	switch {
	case errors.Is(err, persistence.ErrOrgDenied):
		return echo.NewHTTPError(http.StatusForbidden, err.Error())
	case errors.Is(err, persistence.ErrNotFound):
		return echo.NewHTTPError(http.StatusNotFound, "not found")
	case errors.Is(err, persistence.ErrOrgConflict), errors.Is(err, persistence.ErrLastServerAdmin), errors.Is(err, persistence.ErrLastOwner), errors.Is(err, persistence.ErrAccountExists):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case errors.Is(err, persistence.ErrInvitationInvalid), errors.Is(err, service.ErrOrgCredentials), errors.Is(err, service.ErrOrgLogin):
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	default:
		return err
	}
}

type organizationPageData struct {
	Error       string
	Username    string
	Status      int
	CSS         string
	Utilities   string
	Org         *models.Organization
	Principal   models.Principal
	Members     []models.OrgUser
	Photos      map[string]string
	Invitations []models.OrgInvitation
	Admin       bool
	Local       bool
	AuthOff     bool
	InviteURL   string
	Token       string
	Joining     bool
	SignedIn    bool
	LastOwnerID string
	Now         int64
}

var organizationTemplate = template.Must(template.New("organization").Parse(`{{if .Joining}}<!doctype html>
<html lang="en" data-theme="dark"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Organization - OpenVibely</title><link href="{{.CSS}}" rel="stylesheet"><link href="{{.Utilities}}" rel="stylesheet"></head>
<body class="min-h-screen bg-base-200 p-6"><main class="max-w-3xl mx-auto space-y-6"><a href="/" class="link">Back to OpenVibely</a>
<section class="card bg-base-100 shadow-sm border border-base-300 mb-6 w-full min-w-0"><div class="card-body min-w-0"><h3 class="card-title text-lg">Join {{.Org.Name}}</h3>
<p>Joining does not grant access to projects. A project owner or organization admin must grant you a project role.</p>
{{if .Error}}<p role="alert" class="text-sm text-error">{{.Error}}</p>{{end}}
<form id="org-join-form" method="post" action="/invite" class="space-y-4"><input type="hidden" name="token" value="{{.Token}}">
{{if .SignedIn}}<p>Join as <strong>{{.Principal.Username}}</strong>.</p>{{else}}
<p>Create an account to join this organization.</p>
<label class="flex items-center gap-2 text-sm"><input id="org-existing-account" type="checkbox" class="checkbox checkbox-sm">Use an existing account</label>
<label class="form-control">Username<input id="org-join-username" class="input input-bordered" name="username" value="{{.Username}}" autocomplete="username" maxlength="64" aria-describedby="org-username-help" required></label>
<p id="org-username-help" class="text-sm opacity-70" aria-live="polite">Use 3–64 letters, numbers, dots, dashes, or underscores.</p>
<label class="form-control">Password<input id="org-join-password" class="input input-bordered" name="password" type="password" autocomplete="new-password" aria-describedby="org-password-help" required></label>
<p id="org-password-help" class="text-sm opacity-70" aria-live="polite">Use at least 12 characters.</p>
{{end}}<button id="org-join-submit" class="btn btn-primary" type="submit">Join organization</button></form>
{{if not .SignedIn}}<script>
(function() {
    var form = document.getElementById('org-join-form');
    var username = document.getElementById('org-join-username');
    var password = document.getElementById('org-join-password');
    var existing = document.getElementById('org-existing-account');
    var button = document.getElementById('org-join-submit');
    function validate() {
        var name = username.value.trim();
        var nameError = existing.checked ? (name ? '' : 'Enter your username.') : (/^[a-zA-Z0-9_.-]{3,64}$/.test(name) ? '' : 'Use 3–64 letters, numbers, dots, dashes, or underscores.');
        var count = Array.from(password.value).length;
        var passwordError = '';
        if (!count) passwordError = existing.checked ? 'Enter your password.' : 'Use at least 12 characters.';
        else if (!existing.checked && count < 12) passwordError = 'Use at least 12 characters (' + count + ' entered).';
        else if (new TextEncoder().encode(password.value).length > 72) passwordError = 'This password is too long. Try a shorter password.';
        username.setCustomValidity(nameError);
        password.setCustomValidity(passwordError);
        password.autocomplete = existing.checked ? 'current-password' : 'new-password';
        document.getElementById('org-username-help').textContent = nameError || 'Username looks good.';
        document.getElementById('org-password-help').textContent = passwordError || (existing.checked ? 'Your credentials will be checked when you join.' : 'Password meets the length requirement.');
        username.setAttribute('aria-invalid', String(!!nameError && !!name));
        password.setAttribute('aria-invalid', String(!!passwordError && !!count));
        button.disabled = !!nameError || !!passwordError;
        return !button.disabled;
    }
    form.addEventListener('input', validate);
    form.addEventListener('change', validate);
    form.addEventListener('submit', function(event) { if (!validate()) { event.preventDefault(); form.reportValidity(); } });
    window.addEventListener('pageshow', validate);
    validate();
})();
</script>{{end}}
</div></section></main></body></html>{{else}}
<div id="organization-container" class="focused-settings" data-owner="{{eq .Principal.Role "owner"}}" hx-history="false">
<div class="org-header"><h1>Manage organization</h1>
<select id="org-picker" aria-label="Switch organization" class="select select-bordered" hidden></select></div>
<div id="organization-error" role="alert" tabindex="-1" class="text-error hidden"></div>
<h2>General</h2>
<form id="organization-settings" method="post" action="/organization" hx-post="/organization" hx-target="#main-content" class="setting-row">
<div><label for="org-name">Organization name</label><div class="muted">Signed in as {{.Principal.Username}} · {{.Principal.Role}}</div></div>
{{if .Admin}}
<input type="hidden" name="org_id" value="{{.Org.ID}}">
<input type="hidden" name="original_name" value="{{.Org.Name}}">
<input class="input input-bordered" id="org-name" name="name" value="{{.Org.Name}}" required>
{{else}}<span id="org-name">{{.Org.Name}}</span>{{end}}
</form>
{{if .AuthOff}}<p class="text-warning">Authentication is off. Anyone who can reach this app acts as the owner. Enable authentication before inviting people.</p>{{end}}
<h2>Members</h2>
<p class="muted">Owners and admins can access every project. Members need a role on each project they use.</p>
<div id="org-members">{{range .Members}}
<div class="setting-row" data-user="{{.UserID}}">
<div class="org-identity"><span class="account-avatar" aria-hidden="true" data-photo="{{index $.Photos .UserID}}" data-username="{{.Username}}" data-display="{{.DisplayName}}"></span>
<div>{{or .DisplayName .Username}}{{if eq .UserID $.Principal.UserID}} <span class="muted">(you)</span>{{end}}
{{if and .DisplayName (ne .DisplayName .Username)}}<div class="muted">{{.Username}}</div>{{end}}</div></div>
{{if and $.Admin $.Local (or (eq $.Principal.Role "owner") (eq .Role "member"))}}
<form method="post" action="/organization/members/{{.UserID}}" hx-post="/organization/members/{{.UserID}}" hx-target="this" hx-disabled-elt="find button" class="org-actions" data-remove>
<select class="select select-bordered select-sm" aria-label="New role for {{.Username}}" data-member="{{.UserID}}" data-active="{{not .Disabled}}" data-original="{{.Role}}" {{if or (eq .UserID $.LastOwnerID) (ne $.Principal.Role "owner")}}disabled{{end}}>
<option value="member" {{if eq .Role "member"}}selected{{end}}>Member</option>
{{if eq $.Principal.Role "owner"}}<option value="admin" {{if eq .Role "admin"}}selected{{end}}>Admin</option><option value="owner" {{if eq .Role "owner"}}selected{{end}}>Owner</option>{{end}}
</select>
<button class="btn btn-ghost btn-xs btn-square text-error" aria-label="Remove {{.Username}} from organization" title="Remove member" name="action" value="remove" {{if eq .UserID $.LastOwnerID}}disabled{{end}}>
<svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" aria-hidden="true"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M19 7l-.867 12.142A2 2 0 0116.138 21H7.862a2 2 0 01-1.995-1.858L5 7m5 4v6m4-6v6m1-10V4a1 1 0 00-1-1h-4a1 1 0 00-1 1v3M4 7h16"></path></svg>
</button></form>
{{else}}<span>{{.Role}}</span>{{end}}
</div>
{{end}}</div>
{{if and .Local .Admin}}{{if ne .Principal.Role "owner"}}<p class="muted">Only owners can change roles.</p>{{else}}<p class="muted" data-owner-hint {{if not .LastOwnerID}}hidden{{end}}>Promote another owner before changing this owner’s role or removing them.</p>{{end}}{{end}}
{{if .Admin}}
<h2>Invitations</h2>
{{if .Local}}
<form method="post" action="/organization/invitations" hx-post="/organization/invitations" hx-target="#org-invitations" hx-swap="afterbegin" hx-disabled-elt="find button" class="setting-row" data-create>
<div>Invite by link<div class="muted">Each link works once and expires after seven days. Anyone with the link can join.</div></div>
<div class="org-actions"><select name="role" aria-label="Invitation role" class="select select-bordered select-sm"><option value="member">Member</option>{{if eq .Principal.Role "owner"}}<option value="admin">Admin</option>{{end}}</select><button class="btn btn-primary btn-sm" type="submit">Create invite link</button></div></form>
<div id="org-invitations">{{template "inviteRows" .}}</div>
{{else}}<p class="muted">{{if .AuthOff}}Enable local authentication to create invitations.{{else}}Hosted invitations are managed through workspace settings when hosted teams support is available.{{end}}</p>{{end}}
<div class="settings-footer"><span class="muted" role="status" id="org-feedback"></span><button class="btn btn-primary" type="submit" form="organization-settings" disabled>Save changes</button></div>
{{end}}
</div>
{{end}}{{define "inviteRows"}}{{if .InviteURL}}<div id="organization-invite-link" class="chat-markdown"><p class="muted">Share this link (shown only once)</p><pre class="relative"><code>{{.InviteURL}}</code></pre></div>{{end}}
{{range .Invitations}}
<div class="setting-row" data-invitation="{{.ID}}" data-used="{{.Used}}" data-issuer="{{.CreatedBy}}" data-role="{{.Role}}"><div>{{if eq .Role "admin"}}Admin{{else}}Member{{end}} invitation</div>
<div class="org-actions"><span class="muted">{{if .Used}}Accepted{{else if .Revoked}}Revoked{{else if le .ExpiresAt $.Now}}Expired{{else}}Pending{{end}}</span>
{{if and (not .Used) (not .Revoked) (gt .ExpiresAt $.Now)}}<form method="post" action="/organization/invitations/{{.ID}}/revoke" hx-post="/organization/invitations/{{.ID}}/revoke" hx-target="this" hx-disabled-elt="find button" data-revoke><button class="btn btn-sm" type="submit" {{if and (ne $.Principal.Role "owner") (ne .CreatedBy $.Principal.UserID)}}disabled title="Only the invitation creator or an owner can revoke this invitation"{{end}}>Revoke</button></form>{{end}}</div></div>
{{else}}<p class="muted" data-no-invites>No invitations yet.</p>{{end}}
{{end}}`))

func (h *Handler) renderOrganization(c echo.Context, data organizationPageData) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	// Preserve the origin on HTTP form submissions without exposing the
	// invitation token in a Referer URL. no-referrer can produce Origin: null.
	c.Response().Header().Set("Referrer-Policy", "strict-origin")
	data.Now = time.Now().Unix()
	data.CSS = static.URL("app.css")
	data.Utilities = static.URL("app-utilities.css")
	var b bytes.Buffer
	if err := organizationTemplate.Execute(&b, data); err != nil {
		return err
	}
	if data.Joining {
		status := data.Status
		if status == 0 {
			status = http.StatusOK
		}
		return h.renderAuthDocument(c, status, b.String())
	}
	content := templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		_, err := io.WriteString(w, b.String())
		return err
	})
	if isHTMX(c) {
		return render(c, http.StatusOK, pages.OrganizationContent(content))
	}
	currentProjectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	projects, err := h.projectSvc.List(c.Request().Context())
	if err != nil {
		return err
	}
	return render(c, http.StatusOK, pages.Organization(projects, currentProjectID, content))
}
func (h *Handler) organizationData(c echo.Context) (organizationPageData, error) {
	if h.organizationSvc == nil {
		return organizationPageData{}, echo.NewHTTPError(http.StatusNotFound)
	}
	p, ok := models.PrincipalFromContext(c.Request().Context())
	if !ok {
		return organizationPageData{}, echo.NewHTTPError(http.StatusUnauthorized)
	}
	org, err := h.organizationSvc.Store.Organization(c.Request().Context())
	if err != nil {
		return organizationPageData{}, orgActionError(err)
	}
	members, err := h.organizationSvc.Store.Members(c.Request().Context())
	if err != nil {
		return organizationPageData{}, orgActionError(err)
	}
	photos, err := h.organizationSvc.Store.MemberPhotos(c.Request().Context())
	if err != nil {
		return organizationPageData{}, orgActionError(err)
	}
	data := organizationPageData{Org: org, Principal: p, Members: members, Photos: photos, Admin: p.IsOrgAdmin(), Local: h.authMode == auth.AuthModeLocal, AuthOff: !h.authEnabled()}
	owners := 0
	for _, member := range members {
		if member.Role == "owner" && !member.Disabled {
			owners++
			data.LastOwnerID = member.UserID
		}
	}
	if owners != 1 {
		data.LastOwnerID = ""
	}

	if data.Admin {
		data.Invitations, err = h.organizationSvc.Store.Invitations(c.Request().Context())
	}
	return data, orgActionError(err)
}
func (h *Handler) OrganizationPage(c echo.Context) error {
	data, err := h.organizationData(c)
	if err != nil {
		return err
	}
	return h.renderOrganization(c, data)
}

// Refresh through a new request so role/removal changes re-check authorization.
// A raw 303 on an HTMX request is not followed by the Linux native transport.
func redirectToOrganization(c echo.Context) error {
	if isHTMX(c) {
		c.Response().Header().Set("HX-Location", `{"path":"/organization","target":"#main-content","swap":"innerHTML"}`)
		return c.NoContent(http.StatusOK)
	}
	return c.Redirect(http.StatusSeeOther, "/organization")
}

func organizationName(c echo.Context) (string, error) {
	name := strings.TrimSpace(c.FormValue("name"))
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 100 {
		return "", echo.NewHTTPError(http.StatusBadRequest, "Organization name must be 1–100 characters.")
	}
	return name, nil
}

func (h *Handler) RenameOrganization(c echo.Context) error {
	p, err := h.requireOrgAdmin(c)
	if err != nil {
		return err
	}
	name, err := organizationName(c)
	if err != nil {
		return err
	}
	if orgID := c.FormValue("org_id"); orgID != "" {
		var roles map[string]persistence.OrgRoleEdit
		if err := json.Unmarshal([]byte(c.FormValue("roles")), &roles); err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, "Invalid member changes")
		}
		if len(roles) > 0 && h.authMode != auth.AuthModeLocal {
			return echo.NewHTTPError(http.StatusForbidden, "local authentication is required for member changes")
		}
		if err := h.organizationSvc.Store.SaveOrganizationSettings(c.Request().Context(), p.UserID, orgID, c.FormValue("original_name"), name, roles); err != nil {
			return orgActionError(err)
		}
		for id := range roles {
			h.organizationSvc.NotifyMembership(id, p.OrgID)
		}
		if _, self := roles[p.UserID]; !self && isHTMX(c) && c.FormValue("inline") == "1" {
			c.Response().Header().Set("HX-Trigger", "accountChanged")
			return c.NoContent(http.StatusNoContent)
		}
	} else if err := h.organizationSvc.Store.RenameOrganization(c.Request().Context(), p.UserID, name); err != nil {
		return orgActionError(err)
	}
	c.Response().Header().Set("HX-Trigger", "accountChanged")
	return redirectToOrganization(c)
}
func (h *Handler) CreateOrgInvitation(c echo.Context) error {
	p, err := h.requireOrgAdmin(c)
	if err != nil {
		return err
	}
	if h.authMode != auth.AuthModeLocal {
		return echo.NewHTTPError(http.StatusForbidden, "local authentication is required for invitations")
	}
	token, invite, err := h.organizationSvc.CreateInvite(c.Request().Context(), p.UserID, c.FormValue("role"))
	if err != nil {
		return orgActionError(err)
	}
	base := strings.TrimRight(h.appBaseURL, "/")
	if base == "" {
		base = h.nativeLinkBaseURL(c)
	}
	if base == "" {
		base = c.Scheme() + "://" + c.Request().Host
	}
	link := base + "/invite?token=" + url.QueryEscape(token)
	if isHTMX(c) && c.FormValue("inline") == "1" {
		c.Response().Header().Set("Cache-Control", "no-store")
		var rows bytes.Buffer
		if err := organizationTemplate.ExecuteTemplate(&rows, "inviteRows", organizationPageData{Principal: p, InviteURL: link, Invitations: []models.OrgInvitation{invite}, Now: time.Now().Unix()}); err != nil {
			return err
		}
		return c.HTMLBlob(http.StatusOK, rows.Bytes())
	}
	data, err := h.organizationData(c)
	if err != nil {
		return err
	}
	data.InviteURL = link
	return h.renderOrganization(c, data)
}
func (h *Handler) RevokeOrgInvitation(c echo.Context) error {
	p, err := h.requireOrgAdmin(c)
	if err != nil {
		return err
	}
	if err := h.organizationSvc.Store.RevokeInvitation(c.Request().Context(), p.UserID, c.Param("id")); err != nil {
		if errors.Is(err, persistence.ErrInvitationAccepted) {
			if isHTMX(c) && c.FormValue("inline") == "1" {
				c.Response().Header().Set("X-Invitation-Status", "accepted")
				return c.NoContent(http.StatusNoContent)
			}
			return redirectToOrganization(c)
		}
		return orgActionError(err)
	}
	if isHTMX(c) && c.FormValue("inline") == "1" {
		return c.NoContent(http.StatusNoContent)
	}
	return redirectToOrganization(c)
}
func (h *Handler) ChangeOrgMember(c echo.Context) error {
	p, err := h.requireOrgAdmin(c)
	if err != nil {
		return err
	}
	if h.authMode != auth.AuthModeLocal {
		return echo.NewHTTPError(http.StatusForbidden, "local authentication is required for member changes")
	}
	remove := c.FormValue("action") == "remove"
	if err := h.organizationSvc.Store.ChangeMember(c.Request().Context(), p.UserID, c.Param("id"), c.FormValue("role"), remove); err != nil {
		return orgActionError(err)
	}
	h.organizationSvc.NotifyMembership(c.Param("id"), p.OrgID)
	if remove && c.Param("id") != p.UserID && isHTMX(c) && c.FormValue("inline") == "1" {
		return c.NoContent(http.StatusNoContent)
	}
	return redirectToOrganization(c)
}
func (h *Handler) OrgInvitePage(c echo.Context) error {
	if h.organizationSvc == nil || h.authMode != auth.AuthModeLocal {
		return echo.NewHTTPError(http.StatusForbidden, "local authentication is required to join")
	}
	org, err := h.organizationSvc.InvitationOrganization(c.Request().Context(), c.QueryParam("token"))
	if errors.Is(err, persistence.ErrInvitationInvalid) {
		return h.invitationError(c, http.StatusBadRequest, err.Error())
	}
	if err != nil {
		return err
	}
	p, ok := models.PrincipalFromContext(c.Request().Context())
	return h.renderOrganization(c, organizationPageData{Org: org, Principal: p, SignedIn: ok, Joining: true, Token: c.QueryParam("token")})
}
func (h *Handler) invitationError(c echo.Context, status int, message string) error {
	org, err := h.organizationSvc.InvitationOrganization(c.Request().Context(), c.FormValue("token"))
	if errors.Is(err, persistence.ErrInvitationInvalid) {
		org = &models.Organization{Name: "organization"}
	} else if err != nil {
		return err
	}
	p, signedIn := models.PrincipalFromContext(c.Request().Context())
	return h.renderOrganization(c, organizationPageData{Org: org, Principal: p, SignedIn: signedIn, Joining: true, Token: c.FormValue("token"), Username: c.FormValue("username"), Error: message, Status: status})
}

func (h *Handler) AcceptOrgInvitation(c echo.Context) error {
	if h.organizationSvc == nil || h.authMode != auth.AuthModeLocal {
		return echo.NewHTTPError(http.StatusForbidden, "local authentication is required to join")
	}
	if err := requireOrgSameOrigin(c); err != nil {
		return err
	}
	if !h.organizationSvc.AllowSignup(h.orgAttemptKey(c)) {
		return h.invitationError(c, http.StatusTooManyRequests, "Too many attempts. Try again later.")
	}
	sessionToken := ""
	if _, signedIn := models.PrincipalFromContext(c.Request().Context()); signedIn {
		cookie, err := c.Cookie(h.authCfg.CookieName)
		if err != nil || cookie.Value == "" {
			return echo.NewHTTPError(http.StatusUnauthorized, "Sign in again to join")
		}
		sessionToken = cookie.Value
	}
	// Joining can authenticate an existing account too. Keep that path under
	// the same credential-failure limits so it cannot bypass /login protection.
	var finish func(bool)
	if sessionToken == "" {
		var allowed bool
		finish, allowed = h.organizationSvc.BeginLogin(h.orgAttemptKey(c), c.FormValue("username"))
		if !allowed {
			return h.invitationError(c, http.StatusTooManyRequests, "Too many attempts. Try again later.")
		}
	}
	user, err := h.organizationSvc.Accept(c.Request().Context(), c.FormValue("token"), c.FormValue("username"), c.FormValue("password"), sessionToken)
	if finish != nil {
		finish(errors.Is(err, service.ErrOrgLogin))
	}
	if err != nil {
		if errors.Is(err, persistence.ErrOrgDenied) {
			return echo.NewHTTPError(http.StatusUnauthorized, "Sign in again to join")
		}
		if errors.Is(err, service.ErrOrgCredentials) || errors.Is(err, service.ErrOrgLogin) || errors.Is(err, persistence.ErrInvitationInvalid) || errors.Is(err, persistence.ErrAccountExists) {
			return h.invitationError(c, http.StatusBadRequest, err.Error())
		}
		return err
	}
	landing := "/organization?resume=organization"
	if persistence.TabOrganization(c.Request().Context()) != "" {
		landing += "&ov_org=" + url.QueryEscape(user.OrgID)
	}
	if sessionToken != "" {
		// A signed-in member already has a session. Do not replace a revoked one.
		return c.Redirect(http.StatusSeeOther, landing)
	}
	token, err := h.organizationSvc.NewPasswordSession(models.WithPrincipal(c.Request().Context(), user.Principal), user.UserID, user.PasswordHash, h.authCfg.SessionTTL)
	if errors.Is(err, service.ErrOrgLogin) {
		return c.Redirect(http.StatusSeeOther, "/login")
	}
	if err != nil {
		return err
	}
	if old, err := c.Cookie(h.authCfg.CookieName); err == nil {
		if err := h.organizationSvc.Logout(c.Request().Context(), old.Value); err != nil {
			return err
		}
	}
	c.SetCookie(h.authCfg.SessionCookie(token, c.Scheme() == "https"))
	return c.Redirect(http.StatusSeeOther, landing)
}
