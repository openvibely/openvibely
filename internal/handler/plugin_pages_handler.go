package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"

	"github.com/a-h/templ"
	"os"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/labstack/echo/v4"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/pageintegration"
	"github.com/openvibely/openvibely/internal/pageplugins"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/openvibely/openvibely/web/templates/pages"
)

const (
	maxPluginChatMessage   = 8000
	maxPluginAnalyzePrompt = 4000
	pluginEventHeartbeat   = 25 * time.Second
)

var errPluginChatBusy = errPageChatBusy

// SetPagePlugins wires the plugin page manager.
func (h *Handler) SetPagePlugins(m *pageplugins.Manager) {
	h.pagePlugins = m
	if m != nil {
		m.AuthorizeOperation = h.authorizePageOperation
		m.OnDisable = func(ctx context.Context, instanceID string) error {
			return h.cancelPluginConversation(ctx, instanceID)
		}
	}
}

func (h *Handler) registerPluginPageRoutes(e *echo.Echo) {
	e.GET("/p/:instanceId", h.PluginPage)
	e.GET("/plugin-pages/nav", h.PluginPagesNav)
	e.GET("/plugin-assets/:handle/*", h.PluginAsset)
	api := e.Group("/api/plugin-pages/:instanceId")
	api.POST("/bridge", h.PluginBridge)
	api.GET("/events", h.PluginEvents)
	api.POST("/handle/retire", h.PluginRetireHandle)
	api.POST("/chat", h.PluginChatSend)
	api.POST("/chat/stop", h.PluginChatStop)
	api.GET("/chat/thread", h.PluginChatThread)
	api.GET("/chat/thread/pending-inputs", h.PluginChatThreadPending)
	api.GET("/chat/thread/composer-action", h.PluginChatComposerAction)
	api.GET("/chat/thread/executions/:execId/fragment", h.PluginChatThreadFragment)
	api.GET("/chat/thread/steering-access", h.PluginChatSteeringAccess)
	api.POST("/chat/thread/steer", h.PluginChatSteer)
	api.POST("/chat/thread/queued/:inputId/steer", h.PluginChatQueuedSteer)
	e.GET("/settings/plugin-pages", h.PluginSettings)
	e.POST("/settings/plugin-pages/install", h.PluginSettingsInstall)
	e.POST("/settings/plugin-pages/upload", h.PluginSettingsUpload)
	e.POST("/settings/plugin-pages/instances", h.PluginSettingsCreateInstance)
	e.POST("/settings/plugin-pages/instances/:instanceId/:action", h.PluginSettingsInstanceAction)
	e.POST("/settings/plugin-pages/packages/:packageId/remove", h.PluginSettingsRemovePackage)
}

func pluginNotFound() error { return echo.NewHTTPError(http.StatusNotFound, "plugin page not found") }

func (h *Handler) requirePagePlugins() error {
	if h.pagePlugins == nil {
		return pluginNotFound()
	}
	return nil
}

// requirePluginMutation blocks cross-site form posts: every mutating plugin
// request must carry a non-simple header (HTMX or the host bridge) and, when
// the browser sends one, a same-origin Origin header.
func requirePluginMutation(c echo.Context) error {
	r := c.Request()
	if r.Header.Get("HX-Request") != "true" && r.Header.Get("X-OpenVibely-Plugin-Bridge") != "1" {
		return echo.NewHTTPError(http.StatusForbidden, "plugin requests must come from the OpenVibely page")
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return echo.NewHTTPError(http.StatusForbidden, "same-origin request required")
		}
	}
	return nil
}

// resolvePluginForRequest authorizes the instance against the request's project.
// API calls must name the owning project; the instance is never looked up by a
// project ID supplied by the plugin itself.
func (h *Handler) resolvePluginForRequest(c echo.Context, allowAllProjects bool) (*pageplugins.Resolved, error) {
	if err := h.requirePagePlugins(); err != nil {
		return nil, err
	}
	projectID := strings.TrimSpace(c.QueryParam("project_id"))
	if projectID == "" || (models.IsAggregateProject(projectID) && !allowAllProjects) {
		return nil, pluginNotFound()
	}
	r, err := h.pagePlugins.Resolve(c.Request().Context(), c.Param("instanceId"), projectID)
	if err != nil {
		if errors.Is(err, pageplugins.ErrNotFound) || errors.Is(err, pageplugins.ErrDisabled) {
			return nil, pluginNotFound()
		}
		return nil, err
	}
	permission := authz.View
	if c.Request().Method == http.MethodPost && strings.Contains(c.Path(), "/chat") {
		permission = authz.Edit
	}
	if err := h.requirePageAccess(c.Request().Context(), r.Instance.ProjectID, permission); err != nil {
		return nil, err
	}
	return r, nil
}

func (h *Handler) pluginHandleFor(c echo.Context, r *pageplugins.Resolved, token string) (pageplugins.Handle, error) {
	hd, ok := h.pagePlugins.LookupHandle(token)
	if !ok || hd.InstanceID != r.Instance.ID || hd.ProjectID != r.Instance.ProjectID || hd.PrincipalID != h.authPrincipalID(c) {
		return pageplugins.Handle{}, echo.NewHTTPError(http.StatusForbidden, "plugin page session expired; reload the page")
	}
	return hd, nil
}

func pluginView(r *pageplugins.Resolved, hd pageplugins.Handle) pages.PluginPageView {
	return pages.PluginPageView{
		InstanceID:      r.Instance.ID,
		Title:           r.Instance.Title,
		OwningProjectID: r.Instance.ProjectID,
		Handle:          hd.Token,
		AssetURL:        "/plugin-assets/" + url.PathEscape(hd.Token) + "/" + strings.TrimPrefix(r.Page.Entry, "/") + "?handle=" + url.QueryEscape(hd.Token),
	}
}

// PluginPage renders a plugin page instance in the main content area.
func (h *Handler) PluginPage(c echo.Context) error {
	if _, ok := remoteid.ServerOf(c.Param("instanceId")); ok {
		return h.remotePluginPage(c)
	}
	if err := h.requirePagePlugins(); err != nil {
		return err
	}
	ctx := c.Request().Context()
	requested := strings.TrimSpace(c.QueryParam("project_id"))
	in, err := h.pagePlugins.Store().GetInstance(ctx, c.Param("instanceId"))
	if err != nil {
		return err
	}
	if in == nil {
		return pluginNotFound()
	}
	if err := h.requirePageAccess(ctx, in.ProjectID, authz.View); err != nil {
		return err
	}
	if requested == "" || models.IsAggregateProject(requested) {
		// Opening from All Projects (or a bare deep link) keeps the page's own project.
		target := "/p/" + url.PathEscape(in.ID) + "?project_id=" + url.QueryEscape(in.ProjectID)
		if isHTMX(c) {
			c.Response().Header().Set("HX-Redirect", target)
			return c.NoContent(http.StatusOK)
		}
		return c.Redirect(http.StatusSeeOther, target)
	}
	r, err := h.resolvePluginForRequest(c, false)
	if err != nil {
		return err
	}
	hd, err := h.pagePlugins.IssueHandle(r, h.authPrincipalID(c))
	if err != nil {
		return err
	}
	v := pluginView(r, hd)
	v.OpenChat = c.QueryParam("chat") == "open"
	v.ChatAgents, err = h.llmConfigRepo.ListPickerOptions(ctx)
	if err != nil {
		return err
	}
	binding := h.pagePlugins.Conversation(r.Ref())
	// A viewer can open a new page before its first chat exists.
	if h.projectAccessSvc == nil || h.projectAccessSvc.Require(ctx, in.ProjectID, authz.Edit) == nil {
		unlock := persistence.LockTaskLifecycle(binding.LockKey())
		_, err = h.pageConversationTask(ctx, binding, "", "")
		unlock()
	}
	if err != nil {
		return err
	}
	if err := h.loadPluginChatHistory(ctx, &v); err != nil {
		return err
	}
	if v.ChatTask == nil {
		v.ChatTask = &models.Task{ProjectID: in.ProjectID, Category: pageConversationCategory}
	}
	c.SetRequest(c.Request().WithContext(components.WithThreadSurface(ctx, pluginThreadSurface(r.Instance.ID, r.Instance.ProjectID))))
	c.Response().Header().Set("Cache-Control", "no-store")
	if isHTMX(c) {
		return render(c, http.StatusOK, pages.PluginPageContent(v))
	}
	projects, err := h.projectSvc.ListSelectorOptions(ctx)
	if err != nil {
		return err
	}
	return render(c, http.StatusOK, pages.PluginPage(projects, r.Instance.ProjectID, v))
}

func (h *Handler) loadPluginChatHistory(ctx context.Context, v *pages.PluginPageView) error {
	in, err := h.pagePlugins.Store().GetInstance(ctx, v.InstanceID)
	if err != nil || in == nil {
		return err
	}
	ref := pageintegration.PageRef{Kind: pageplugins.Kind, InstanceID: in.ID, ProjectID: in.ProjectID, PageID: in.PageID, Title: in.Title}
	task, execs, hasEarlier, err := h.loadPageChatWindow(ctx, h.pagePlugins.Conversation(ref), "")
	v.ChatHasEarlier = hasEarlier
	if err != nil {
		return err
	}
	if task != nil {
		v.ChatTask, v.ChatExecutions = task, execs
		if h.threadInputRepo != nil {
			v.ChatPending, err = h.threadInputRepo.ListPendingForTask(ctx, task.ID)
			if err != nil {
				return err
			}
		}
		if h.chatAttachmentRepo != nil {
			v.ChatAttachments, err = h.chatAttachmentRepo.ListByExecutionIDs(ctx, executionIDs(execs))
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// PluginPagesNav renders enabled plugin pages for the left rail.
func (h *Handler) PluginPagesNav(c echo.Context) error {
	projectID, err := h.getCurrentProjectID(c)
	if err != nil || projectID == "" {
		return c.NoContent(http.StatusOK)
	}
	entries, err := h.pluginNavigation(c.Request().Context(), projectID)
	if err != nil {
		return err
	}
	c.SetRequest(c.Request().WithContext(layout.WithWorkspaceProject(c.Request().Context(), projectID)))
	return render(c, http.StatusOK, pages.PluginNav(entries, models.IsAggregateProject(projectID)))
}

func (h *Handler) localPluginNavigation(ctx context.Context, projectID string) ([]pages.PluginNavEntry, error) {
	if h.pagePlugins == nil {
		return nil, nil
	}
	ins, err := h.pagePlugins.ListEnabled(ctx, projectID)
	if err != nil {
		return nil, err
	}
	entries := make([]pages.PluginNavEntry, 0, len(ins))
	for _, in := range ins {
		if err := h.requirePageAccess(ctx, in.ProjectID, authz.View); err != nil {
			if errors.Is(err, authz.ErrDenied) {
				continue
			}
			return nil, err
		}
		label := in.ProjectName
		if label == "" {
			label = in.ProjectID
		}
		icon := ""
		pkg, err := h.pagePlugins.Store().GetPackage(ctx, in.PackageID)
		if err != nil {
			return nil, err
		}
		if pkg != nil {
			manifest, err := h.pagePlugins.Manifest(pkg)
			if err != nil {
				return nil, err
			}
			if page, ok := manifest.Page(in.PageID); ok {
				icon = strings.TrimSpace(page.Icon)
				if icon == "chart" {
					icon = "📊"
				}
			}
		}
		entries = append(entries, pages.PluginNavEntry{InstanceID: in.ID, Title: in.Title, Icon: icon, ProjectID: in.ProjectID, ProjectLabel: label})
	}
	return entries, nil
}

var pluginAssetTypes = map[string]string{
	".html": "text/html; charset=utf-8", ".htm": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".mjs": "text/javascript; charset=utf-8",
	".css": "text/css; charset=utf-8", ".json": "application/json", ".svg": "image/svg+xml", ".png": "image/png", ".jpg": "image/jpeg",
	".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp", ".ico": "image/x-icon", ".woff": "font/woff", ".woff2": "font/woff2", ".txt": "text/plain; charset=utf-8", ".map": "application/json",
}

const pluginAssetCSP = "sandbox allow-scripts allow-forms allow-popups allow-popups-to-escape-sandbox; default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; media-src 'self' data: blob:; connect-src 'none'; frame-src 'none'; worker-src 'none'; object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'"

// WebKit does not match 'self' for subresources of sandboxed documents on
// Wails' custom scheme. Allow only this load's capability-scoped asset directory;
// keep frame ancestors, sandbox isolation and network restrictions unchanged.
func nativePluginAssetCSP(handle string) string {
	assetSource := "wails://localhost/plugin-assets/" + url.PathEscape(handle) + "/"
	policy := pluginAssetCSP
	for _, directive := range []string{"script-src", "style-src", "img-src", "font-src", "media-src"} {
		policy = strings.Replace(policy, directive+" 'self'", directive+" 'self' "+assetSource, 1)
	}
	return policy
}

// PluginAsset serves a static file from the instance's package. The unguessable
// per-load handle is the capability: sandboxed (opaque-origin) frames do not
// send session cookies for subresources.
func (h *Handler) PluginAsset(c echo.Context) error {
	if _, ok := remoteid.ServerOf(c.Param("handle")); ok {
		return h.remotePluginAsset(c)
	}
	if err := h.requirePagePlugins(); err != nil {
		return err
	}
	hd, ok := h.pagePlugins.LookupHandle(c.Param("handle"))
	if !ok {
		return pluginNotFound()
	}
	// The capability replaces cookie authentication only for its static assets.
	ctx := c.Request().Context()
	if h.projectAccessSvc != nil {
		var err error
		if strings.HasPrefix(hd.PrincipalID, "user:") {
			ctx, err = h.projectAccessSvc.ResourceActor(ctx, "project", hd.ProjectID, hd.ProjectID, strings.TrimPrefix(hd.PrincipalID, "user:"))
			if err != nil {
				return pluginNotFound()
			}
		}
		ctx, err = h.pagePrincipalContext(ctx, hd.PrincipalID, hd.ProjectID, authz.View)
		if err != nil {
			return pluginNotFound()
		}
	} else {
		if h.organizationSvc != nil {
			if !strings.HasPrefix(hd.PrincipalID, "user:") {
				return pluginNotFound()
			}
			user, err := h.organizationSvc.Store.UserByID(ctx, strings.TrimPrefix(hd.PrincipalID, "user:"))
			if err != nil || user == nil || user.Disabled || user.Role == "" {
				return pluginNotFound()
			}
		}
		ctx = persistence.WithServerMaintenance(ctx)
	}
	r, err := h.pagePlugins.Resolve(ctx, hd.InstanceID, hd.ProjectID)
	if err != nil {
		return pluginNotFound()
	}
	rel := c.Param("*")
	if unescaped, err := url.PathUnescape(rel); err == nil {
		rel = unescaped
	}
	rel = strings.TrimPrefix(path.Clean("/"+rel), "/")
	if rel == pageplugins.ManifestFile || r.Manifest.Backend != nil && isPluginExecutable(r.Manifest.Backend, rel) {
		return pluginNotFound()
	}
	ctype, ok := pluginAssetTypes[strings.ToLower(path.Ext(rel))]
	if !ok {
		if guessed := mime.TypeByExtension(path.Ext(rel)); strings.HasPrefix(guessed, "image/") {
			ctype = guessed
		} else {
			return pluginNotFound()
		}
	}
	full, err := h.pagePlugins.AssetPath(r, rel)
	if err != nil {
		return pluginNotFound()
	}
	f, err := os.Open(full)
	if err != nil {
		return pluginNotFound()
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return pluginNotFound()
	}
	hdr := c.Response().Header()
	policy := pluginAssetCSP
	if h.desktopMode && c.Request().Header.Get("X-OpenVibely-Native-Window") == "1" {
		policy = nativePluginAssetCSP(hd.Token)
	}
	hdr.Set("Content-Security-Policy", policy)
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Referrer-Policy", "no-referrer")
	hdr.Set("Cache-Control", "no-store")
	hdr.Set("Content-Type", ctype)
	// Sandboxed pages have an opaque origin. Modules and fonts need CORS;
	// the page-load capability above still authorizes every asset request.
	hdr.Set("Access-Control-Allow-Origin", "*")
	hdr.Set("X-Frame-Options", "SAMEORIGIN")
	if rel == r.Page.Entry {
		head := make([]byte, pluginHTMLPrefixBytes)
		n, err := io.ReadFull(f, head)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return err
		}
		instrumented := instrumentPluginHTML(string(head[:n]), hd.Token)
		return c.Stream(http.StatusOK, ctype, io.MultiReader(strings.NewReader(instrumented), f))
	}
	return c.Stream(http.StatusOK, ctype, f)
}

func isPluginExecutable(b *pageplugins.Backend, rel string) bool {
	for _, exe := range b.Executables {
		if clean, err := pageplugins.CleanRelPath(exe); err == nil && clean == rel {
			return true
		}
	}
	return false
}

type pluginBridgeResponse struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty" swaggertype:"object"`
	Error  string          `json:"error,omitempty"`
}

func bridgeError(c echo.Context, status int, msg string) error {
	return c.JSON(status, pluginBridgeResponse{OK: false, Error: msg})
}

// PluginBridge executes one validated v1 bridge message relayed by the host page.
// @Summary Run a plugin page bridge call
// @Description Executes one validated v1 bridge message relayed by the host page. Body is the bridge envelope including the page-load handle.
// @Tags plugin-pages
// @Param instanceId path string true "Plugin page instance ID"
// @Accept json
// @Produce json
// @Success 200 {object} pluginBridgeResponse
// @Failure 400 {object} pluginBridgeResponse
// @Failure 403 {object} pluginBridgeResponse
// @Failure 404 {object} ErrorResponse
// @Router /api/plugin-pages/{instanceId}/bridge [post]
func (h *Handler) PluginBridge(c echo.Context) error {
	if _, ok := remoteid.ServerOf(c.Param("instanceId")); ok {
		return h.remotePluginBridge(c)
	}
	if err := requirePluginMutation(c); err != nil {
		return err
	}
	r, err := h.resolvePluginForRequest(c, false)
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request().Body, pageplugins.MaxBridgeMessageBytes+1))
	if err != nil {
		return bridgeError(c, http.StatusBadRequest, "unreadable bridge message")
	}
	var envelope struct {
		Handle string `json:"handle"`
	}
	_ = json.Unmarshal(raw, &envelope)
	hd, err := h.pluginHandleFor(c, r, envelope.Handle)
	if err != nil {
		return bridgeError(c, http.StatusForbidden, "plugin page session expired; reload the page")
	}
	msg, err := pageplugins.ParseBridgeMessage(raw, hd.Token)
	if err != nil {
		return bridgeError(c, http.StatusBadRequest, err.Error())
	}
	out, err := h.runPluginBridge(c.Request().Context(), r, hd, msg, h.authPrincipalID(c), c.QueryParam("agent_id"), parseEffortForm(c))
	if err != nil {
		var he *echo.HTTPError
		if errors.As(err, &he) {
			return bridgeError(c, he.Code, fmt.Sprint(he.Message))
		}
		return err
	}
	return c.JSON(http.StatusOK, pluginBridgeResponse{OK: true, Result: out})
}

func pluginBridgeValue(v any) (json.RawMessage, error) { return json.Marshal(v) }
func pluginBridgeFailure(status int, message string) (json.RawMessage, error) {
	return nil, echo.NewHTTPError(status, message)
}
func (h *Handler) runPluginBridge(ctx context.Context, r *pageplugins.Resolved, hd pageplugins.Handle, msg *pageplugins.BridgeMessage, principal, agentID string, effort effortForm) (json.RawMessage, error) {
	integration := h.pagePlugins.Integration(r)
	switch msg.Type {
	case pageplugins.BridgePageLoaded, pageplugins.BridgePageFailed:
		var report struct {
			Error string `json:"error,omitempty"`
		}
		if err := pageplugins.DecodeStrict(msg.Payload, &report); err != nil {
			return pluginBridgeFailure(http.StatusBadRequest, "invalid startup report")
		}
		state := "loaded"
		if msg.Type == pageplugins.BridgePageFailed {
			state = "failed"
		}
		if err := h.pagePlugins.ReportStartup(hd.Token, state, report.Error); err != nil {
			return pluginBridgeFailure(http.StatusBadRequest, err.Error())
		}
		return pluginBridgeValue(h.pagePlugins.StartupStatus(r.Instance.ID, r.Package.ContentHash))
	case pageplugins.BridgeReady:
		type opInfo struct {
			Name        string `json:"name"`
			Kind        string `json:"kind"`
			Description string `json:"description"`
		}
		ops := []opInfo{}
		for _, op := range integration.Operations() {
			ops = append(ops, opInfo{Name: op.Name, Kind: string(op.Kind), Description: op.Description})
		}
		return pluginBridgeValue(map[string]any{
			"bridge_version": pageplugins.BridgeVersion,
			"instance":       map[string]string{"id": r.Instance.ID, "page_id": r.Page.ID, "title": r.Instance.Title, "project_id": r.Instance.ProjectID},
			"permissions":    r.Manifest.Permissions,
			"operations":     ops,
		})
	case pageplugins.BridgeOpInvoke:
		var p pageplugins.OpInvokePayload
		if err := pageplugins.DecodeStrict(msg.Payload, &p); err != nil {
			return pluginBridgeFailure(http.StatusBadRequest, "invalid op.invoke payload")
		}
		out, err := pageintegration.Run(ctx, integration, pageintegration.Caller{PrincipalID: principal, Via: "page"}, p.Operation, p.Input)
		if err != nil {
			if errors.Is(err, authz.ErrDenied) {
				return nil, err
			}
			status := http.StatusBadRequest
			if errors.Is(err, pageintegration.ErrOperationNotFound) {
				status = http.StatusNotFound
			}
			return pluginBridgeFailure(status, err.Error())
		}
		return out, nil
	case pageplugins.BridgeContextSet:
		var pc pageintegration.Context
		if err := pageplugins.DecodeStrict(msg.Payload, &pc); err != nil {
			return pluginBridgeFailure(http.StatusBadRequest, "invalid context payload")
		}
		snap, err := h.pagePlugins.Contexts.Set(principal, r.Ref(), pc, "page:"+r.Page.ID)
		if err != nil {
			return pluginBridgeFailure(http.StatusBadRequest, err.Error())
		}
		return pluginBridgeValue(map[string]any{"revision": snap.Revision})
	case pageplugins.BridgeEventsSubscribe:
		if !r.Manifest.HasPermission(pageplugins.PermissionEvents) {
			return pluginBridgeFailure(http.StatusForbidden, "plugin lacks the events permission")
		}
		return pluginBridgeValue(map[string]bool{"subscribed": true})
	case pageplugins.BridgeAnalyzeRequest:
		var p pageplugins.AnalyzePayload
		if err := pageplugins.DecodeStrict(msg.Payload, &p); err != nil || strings.TrimSpace(p.Prompt) == "" || utf8.RuneCountInString(p.Prompt) > maxPluginAnalyzePrompt {
			return pluginBridgeFailure(http.StatusBadRequest, "analyze.request needs a prompt (max 4000 characters)")
		}
		exec, _, err := h.startPageChatTurnOnOwner(ctx, h.pagePlugins.Conversation(r.Ref()), strings.TrimSpace(p.Prompt), pageChatInput{AgentID: agentID}, principal, effort)
		if err != nil {
			if errors.Is(err, authz.ErrDenied) {
				return nil, err
			}
			return pluginBridgeFailure(pluginChatStatus(err), err.Error())
		}
		return pluginBridgeValue(map[string]string{"exec_id": exec.ID})
	}
	return pluginBridgeFailure(http.StatusBadRequest, "unsupported message")
}

func pluginChatStatus(err error) int {
	var he *echo.HTTPError
	if errors.As(err, &he) {
		return he.Code
	}
	if errors.Is(err, errPluginChatBusy) {
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

// PluginEvents streams instance events to the host page.
// @Summary Stream plugin page events
// @Description Server-sent events for page refreshes.
// @Tags plugin-pages
// @Param instanceId path string true "Plugin page instance ID"
// @Param handle query string true "Page-load handle"
// @Produce text/event-stream
// @Success 200 {string} string "event stream"
// @Failure 404 {object} ErrorResponse
// @Router /api/plugin-pages/{instanceId}/events [get]
func (h *Handler) PluginEvents(c echo.Context) error {
	if _, ok := remoteid.ServerOf(c.Param("instanceId")); ok {
		return h.remotePluginEvents(c)
	}
	r, err := h.resolvePluginForRequest(c, false)
	if err != nil {
		return err
	}
	hd, err := h.pluginHandleFor(c, r, c.QueryParam("handle"))
	if err != nil {
		return err
	}
	var projectWatch, userWatch *service.AccessWatch
	var projectChanges, userChanges <-chan struct{}
	userID := strings.TrimPrefix(hd.PrincipalID, "user:")
	if h.projectAccessSvc != nil {
		projectWatch = h.projectAccessSvc.Watch(userID)
		defer projectWatch.Close()
		projectWatch.SetProjects(map[string]bool{hd.ProjectID: true}, false)
		projectChanges = projectWatch.C()
	}
	if h.organizationSvc != nil {
		p, _ := models.PrincipalFromContext(c.Request().Context())
		userWatch = h.organizationSvc.WatchMembership(userID, p.OrgID)
		defer userWatch.Close()
		userChanges = userWatch.C()
	}
	if !h.pluginSubscriptionAuthorized(c, r, hd) {
		return pluginNotFound()
	}
	ch, unsubscribe, ok := h.pagePlugins.Hub.Subscribe(r.Instance.ID)
	if !ok {
		return echo.NewHTTPError(http.StatusTooManyRequests, "too many subscribers for this page")
	}
	defer unsubscribe()
	w := c.Response()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, ": ok\n\n")
	w.Flush()
	ticker := time.NewTicker(pluginEventHeartbeat)
	defer ticker.Stop()
	ctx := c.Request().Context()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-projectChanges:
			projectWatch.Drain()
			if !h.pluginSubscriptionAuthorized(c, r, hd) {
				h.pagePlugins.RetireHandle(hd.Token)
				_, _ = io.WriteString(w, "event: closed\ndata: {}\n\n")
				w.Flush()
				return nil
			}
		case <-userChanges:
			userWatch.Drain()
			if !h.pluginSubscriptionAuthorized(c, r, hd) {
				h.pagePlugins.RetireHandle(hd.Token)
				_, _ = io.WriteString(w, "event: closed\ndata: {}\n\n")
				w.Flush()
				return nil
			}
		case <-hd.Done():
			_, _ = io.WriteString(w, "event: closed\ndata: {}\n\n")
			w.Flush()
			return nil
		case <-ticker.C:
			if !h.pluginSubscriptionAuthorized(c, r, hd) {
				return nil
			}
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return nil
			}
			w.Flush()
		case ev, ok := <-ch:
			if !ok {
				_, _ = io.WriteString(w, "event: closed\ndata: {}\n\n")
				w.Flush()
				return nil
			}
			if !h.pluginSubscriptionAuthorized(c, r, hd) {
				return nil
			}
			raw, _ := json.Marshal(ev)
			if _, err := fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
				return nil
			}
			w.Flush()
		}
	}
}

// Recheck the capability and current account/instance on heartbeat and before
// delivery. Disable/retire additionally close the handle immediately.
func (h *Handler) pluginSubscriptionAuthorized(c echo.Context, r *pageplugins.Resolved, hd pageplugins.Handle) bool {
	if _, err := h.pagePrincipalContext(c.Request().Context(), hd.PrincipalID, hd.ProjectID, authz.View); err != nil {
		return false
	}
	if _, err := h.pluginHandleFor(c, r, hd.Token); err != nil {
		return false
	}
	if _, err := h.pagePlugins.Resolve(c.Request().Context(), r.Instance.ID, r.Instance.ProjectID); err != nil {
		return false
	}
	if h.organizationSvc != nil {
		if !strings.HasPrefix(hd.PrincipalID, "user:") {
			return false
		}
		user, err := h.organizationSvc.Store.UserByID(c.Request().Context(), strings.TrimPrefix(hd.PrincipalID, "user:"))
		if err != nil || user == nil || user.Disabled || user.Role == "" {
			return false
		}
	}
	return true
}

// PluginRetireHandle invalidates a page-load handle (unload or navigation).
// @Summary Retire a page-load handle
// @Tags plugin-pages
// @Param instanceId path string true "Plugin page instance ID"
// @Param handle query string true "Page-load handle"
// @Success 204
// @Router /api/plugin-pages/{instanceId}/handle/retire [post]
func (h *Handler) PluginRetireHandle(c echo.Context) error {
	if _, ok := remoteid.ServerOf(c.Param("instanceId")); ok {
		if err := requirePluginMutation(c); err != nil {
			return err
		}
		token := c.QueryParam("handle")
		_, err := actPluginRetire(h, c.Request().Context(), PluginHandleArgs{PluginRefArgs: pluginRequestRef(c), Handle: token})
		if err != nil {
			return err
		}
		h.remotePluginHandles.Delete(token)
		return c.NoContent(http.StatusNoContent)
	}

	if err := h.requirePagePlugins(); err != nil {
		return err
	}
	if hd, ok := h.pagePlugins.LookupHandle(c.QueryParam("handle")); ok && hd.InstanceID == c.Param("instanceId") && hd.PrincipalID == h.authPrincipalID(c) {
		h.pagePlugins.RetireHandle(hd.Token)
	}
	return c.NoContent(http.StatusNoContent)
}

// PluginChatSend starts a side-chat turn bound to this page instance.
// @Summary Send a page side-chat message
// @Tags plugin-pages
// @Param instanceId path string true "Plugin page instance ID"
// @Accept x-www-form-urlencoded
// @Param message formData string true "Message (max 8000 characters)"
// @Produce html
// @Success 200 {string} string "Rendered chat turn"
// @Failure 400 {object} ErrorResponse
// @Failure 404 {object} ErrorResponse
// @Failure 409 {object} ErrorResponse
// @Router /api/plugin-pages/{instanceId}/chat [post]
func (h *Handler) PluginChatSend(c echo.Context) error {
	if _, ok := remoteid.ServerOf(c.Param("instanceId")); ok {
		return h.remotePluginChat(c)
	}

	if err := requirePluginMutation(c); err != nil {
		return err
	}
	r, err := h.resolvePluginForRequest(c, false)
	if err != nil {
		return err
	}
	message := strings.TrimSpace(c.FormValue("message"))
	if message == "" || utf8.RuneCountInString(message) > maxPluginChatMessage {
		return echo.NewHTTPError(http.StatusBadRequest, "message is required (max 8000 characters)")
	}
	exec, attachments, err := h.startPluginChatTurn(c, r, message, pageChatInput{AllowQueue: true, AgentID: c.FormValue("agent_id"), AttachmentSessionID: strings.TrimSpace(c.FormValue("attachment_session_id"))})
	if err != nil {
		var queued *pageChatQueued
		if errors.As(err, &queued) {
			q := queued.Input
			if acknowledgeLiveQueue(c, q.TaskID, h.broadcaster != nil) {
				return c.NoContent(http.StatusNoContent)
			}
			return render(c, http.StatusOK, components.ChatQueuedInputRowOOBForTask(q.ID, q.Content, pluginQueuedSteerURL(r.Instance.ID, r.Instance.ProjectID, q), q.AttachmentSessionID != "", q.TaskID, q.RunExecutionID, q.AuthorName))
		}
		if pluginChatStatus(err) == http.StatusConflict {
			return echo.NewHTTPError(http.StatusConflict, err.Error())
		}
		return err
	}
	if c.Get("liveUI") == true {
		return acknowledgeStartedMessage(c)
	}
	return render(c, http.StatusOK, templ.Join(
		components.TaskThreadFollowupResponse(exec.PromptSent, exec.ID, attachments, r.Instance.ProjectID, *exec),
		components.ChatComposerActionButtonOOB(components.PageChatFormID+"-primary-action", pluginAPI(r.Instance.ID, r.Instance.ProjectID, "/chat/stop"), true, exec.ID),
	))
}

// The plugin adapter supplies identity, authorization, storage and lifetime;
// conversation execution itself is independent of plugins and iframes.
func (h *Handler) startPluginChatTurn(c echo.Context, r *pageplugins.Resolved, message string, input pageChatInput) (*models.Execution, []models.ChatAttachment, error) {
	return h.startPageChatTurn(c, h.pagePlugins.Conversation(r.Ref()), message, input)
}

func pluginAPI(instanceID, projectID, suffix string) string {
	return "/api/plugin-pages/" + url.PathEscape(instanceID) + suffix + "?project_id=" + url.QueryEscape(projectID)
}

// PluginChatStop cancels the running side-chat turn for this page.
// @Summary Stop the page side-chat turn
// @Tags plugin-pages
// @Param instanceId path string true "Plugin page instance ID"
// @Success 204
// @Failure 404 {object} ErrorResponse
// @Router /api/plugin-pages/{instanceId}/chat/stop [post]
func (h *Handler) PluginChatStop(c echo.Context) error {
	if _, ok := remoteid.ServerOf(c.Param("instanceId")); ok {
		if err := requirePluginMutation(c); err != nil {
			return err
		}
		_, err := actPluginStop(h, c.Request().Context(), pluginStopArgs{PluginRefArgs: pluginRequestRef(c), ExecID: c.QueryParam("expected_turn_id")})
		if err != nil {
			return err
		}
		if isHTMX(c) {
			return h.PluginChatComposerAction(c)
		}
		return c.NoContent(http.StatusNoContent)
	}

	if err := requirePluginMutation(c); err != nil {
		return err
	}
	r, err := h.resolvePluginForRequest(c, false)
	if err != nil {
		return err
	}
	if err := h.cancelPluginConversation(c.Request().Context(), r.Instance.ID, c.QueryParam("expected_turn_id")); err != nil {
		return err
	}
	if isHTMX(c) {
		return h.PluginChatComposerAction(c)
	}
	return c.NoContent(http.StatusNoContent)
}

// PluginChatComposerAction renders the side-chat Send/Stop control for the current turn state.
// @Summary Page side-chat composer action
// @Tags plugin-pages
// @Param instanceId path string true "Plugin page instance ID"
// @Success 200 {string} string "HTML fragment"
// @Failure 404 {object} ErrorResponse
// @Router /api/plugin-pages/{instanceId}/chat/thread/composer-action [get]
func (h *Handler) PluginChatComposerAction(c echo.Context) error {
	if _, ok := remoteid.ServerOf(c.Param("instanceId")); ok {
		out, err := actPluginThread(h, c.Request().Context(), pluginRequestRef(c))
		if err != nil {
			return err
		}
		c.Response().Header().Set("Cache-Control", "no-store")
		return render(c, http.StatusOK, components.ChatComposerActionButtonOOB(components.PageChatFormID+"-primary-action", pluginAPI(out.InstanceID, out.ProjectID, "/chat/stop"), out.ExecID != "", out.ExecID))
	}

	r, err := h.resolvePluginForRequest(c, false)
	if err != nil {
		return err
	}
	running, err := h.pluginChatRunningExec(c.Request().Context(), r.Instance.ID)
	if err != nil {
		return err
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return render(c, http.StatusOK, components.ChatComposerActionButtonOOB(components.PageChatFormID+"-primary-action", pluginAPI(r.Instance.ID, r.Instance.ProjectID, "/chat/stop"), running != "", running))
}

// Shared by the Stop button and disable/remove. Inline analysis uses the same
// conversation task, so it is cancelled through the same execution machinery.
func (h *Handler) cancelPluginConversation(ctx context.Context, instanceID string, expectedTurn ...string) error {
	in, err := h.pagePlugins.Store().GetInstance(ctx, instanceID)
	if err != nil || in == nil {
		return err
	}
	ref := pageintegration.PageRef{Kind: pageplugins.Kind, PageID: in.PageID, InstanceID: in.ID, ProjectID: in.ProjectID, Title: in.Title}
	return h.cancelPageConversation(ctx, h.pagePlugins.Conversation(ref), expectedTurn...)
}

func (h *Handler) pluginChatRunningExec(ctx context.Context, instanceID string) (string, error) {
	in, err := h.pagePlugins.Store().GetInstance(ctx, instanceID)
	if err != nil || in == nil {
		return "", err
	}
	ref := pageintegration.PageRef{Kind: pageplugins.Kind, PageID: in.PageID, InstanceID: in.ID, ProjectID: in.ProjectID, Title: in.Title}
	taskID, err := h.pagePlugins.Conversation(ref).Store.TaskID(ctx)
	if err != nil || taskID == "" {
		return "", err
	}
	exec, err := h.pageChatActiveExecution(ctx, taskID)
	if err != nil || exec == nil {
		return "", err
	}
	return exec.ID, nil
}

// requirePluginAdmin enforces administrator access for package-management actions.
func (h *Handler) requirePluginAdmin(c echo.Context) (string, error) {
	remoteTarget := c.QueryParam("project_id")
	for _, key := range []string{"instanceId", "packageId"} {
		if _, ok := remoteid.ServerOf(c.Param(key)); ok {
			remoteTarget = c.Param(key)
		}
	}
	if _, ok := remoteid.ServerOf(remoteTarget); ok {
		if c.Request().Method != http.MethodGet {
			if err := requirePluginMutation(c); err != nil {
				return "", err
			}
		}
		return h.authPrincipalID(c), nil
	}

	if err := h.requirePagePlugins(); err != nil {
		return "", err
	}
	if c.Request().Method != http.MethodGet {
		if err := requirePluginMutation(c); err != nil {
			return "", err
		}
	}
	if h.organizationSvc != nil {
		p, ok := models.PrincipalFromContext(c.Request().Context())
		if !ok || !p.IsOrgAdmin() {
			if ok && p.UserID != "" && c.Request().Method == http.MethodGet && c.Path() == "/settings/plugin-pages" {
				return "", organizationSettingsAccessResponse(c)
			}
			return "", echo.NewHTTPError(http.StatusForbidden, "organization administrator required")
		}
	}
	return h.authPrincipalID(c), nil
}

func (h *Handler) pluginSettingsProject(c echo.Context) (string, error) {
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return "", err
	}
	if projectID == "" {
		return "", echo.NewHTTPError(http.StatusBadRequest, "choose a project to manage its plugin pages")
	}
	return projectID, nil
}

func (h *Handler) pluginSettingsDestination(c echo.Context, scope string) (string, error) {
	destination := scope
	if models.IsAggregateProject(scope) {
		destination = c.QueryParam("destination_project")
		if destination == "" {
			destination = c.FormValue("destination_project")
		}
	}
	if destination == "" || models.IsAggregateProject(destination) || !models.InScope(c.Request().Context(), destination) {
		return "", echo.NewHTTPError(http.StatusBadRequest, "choose a project")
	}
	if err := h.requirePageAccess(c.Request().Context(), destination, authz.Edit); err != nil {
		return "", err
	}
	return destination, nil
}

func (h *Handler) localPluginSettingsView(ctx context.Context, projectID string) (pages.PluginSettingsView, error) {
	v := pages.PluginSettingsView{ProjectID: projectID}
	if h.pagePlugins == nil {
		return v, nil
	}
	store := h.pagePlugins.Store()
	pkgs, err := store.ListPackages(ctx)
	if err != nil {
		return v, err
	}
	descriptions := make(map[string]string, len(pkgs))
	for i := range pkgs {
		man, err := h.pagePlugins.Manifest(&pkgs[i])
		if err != nil {
			continue
		}
		n, _ := store.CountInstancesForPackage(ctx, pkgs[i].ID)
		descriptions[pkgs[i].ID] = man.Description
		row := pages.PluginSettingsPackage{Package: pkgs[i], Description: man.Description, InUse: n}
		for _, p := range man.Pages {
			row.Pages = append(row.Pages, p.ID)
		}
		v.Packages = append(v.Packages, row)
	}
	projects, err := h.projectSvc.ListSelectorOptions(ctx)
	if err != nil {
		return v, err
	}
	for _, project := range projects {
		if project.ID != models.AllProjectsID && models.InScope(ctx, project.ID) && h.requirePageAccess(ctx, project.ID, authz.Edit) == nil {
			v.Projects = append(v.Projects, project)
		}
	}
	ins, err := store.ListInstances(ctx, projectID, false)
	if models.IsAggregateProject(projectID) {
		ins, err = store.ListAllInstances(ctx, false)
	}
	if err != nil {
		return v, err
	}
	for _, in := range ins {
		if !models.InScope(ctx, in.ProjectID) {
			continue
		}
		if err := h.requirePageAccess(ctx, in.ProjectID, authz.View); err != nil {
			if errors.Is(err, authz.ErrDenied) {
				continue
			}
			return v, err
		}
		v.Instances = append(v.Instances, pages.PluginSettingsRow{Instance: in, Description: descriptions[in.PackageID]})
	}
	return v, nil
}

func (h *Handler) renderPluginSettings(c echo.Context, projectID, notice string, actionErr error) error {
	ctx := c.Request().Context()
	v, err := h.pluginSettingsView(ctx, projectID)
	if err != nil {
		return err
	}
	c.Response().Header().Set("X-OpenVibely-Card-Page-Has-More", "false")
	_, remoteProject := remoteid.ServerOf(projectID)
	v.NativePicker = h.isLocalRepoPathEnabled() && !remoteProject
	if models.IsAggregateProject(projectID) {
		for _, p := range v.Projects {
			if _, remote := remoteid.ServerOf(p.ID); remote {
				v.NativePicker = false
				break
			}
		}
	}
	v.Search = strings.TrimSpace(c.QueryParam("search"))
	v.Sort = c.QueryParam("sort")
	v.Enabled = c.QueryParam("enabled")
	v.OpenInstall = (c.FormValue("open_install") == "true" || c.Path() == "/settings/plugin-pages/upload") && actionErr != nil
	if v.OpenInstall && actionErr != nil {
		v.InstallPath = c.FormValue("path")
	}
	// Show installed pages once. Packages without a page here remain manageable
	// on the card list instead of being hidden inside the install modal.
	used := make(map[string]bool)
	for _, row := range v.Instances {
		used[row.Instance.PackageID+":"+row.Instance.PageID] = true
	}
	available := v.Packages[:0]
	for _, pkg := range v.Packages {
		remaining := pkg.Pages[:0]
		for _, page := range pkg.Pages {
			if !used[pkg.Package.ID+":"+page] {
				remaining = append(remaining, page)
			}
		}
		pkg.Pages = remaining
		if len(pkg.Pages) > 0 && v.Enabled == "" && strings.Contains(strings.ToLower(pkg.Package.Name+" "+pkg.Package.PluginID), strings.ToLower(v.Search)) {
			available = append(available, pkg)
		}
	}
	v.Packages = available
	sort.SliceStable(v.Packages, func(i, j int) bool {
		a, b := strings.ToLower(v.Packages[i].Package.Name), strings.ToLower(v.Packages[j].Package.Name)
		if v.Sort == "name_desc" {
			return a > b
		}
		return a < b
	})
	if v.Search != "" || v.Enabled != "" {
		filtered := v.Instances[:0]
		for _, row := range v.Instances {
			if strings.Contains(strings.ToLower(row.Instance.Title+" "+row.Instance.PluginID), strings.ToLower(v.Search)) && (v.Enabled == "" || v.Enabled == fmt.Sprint(row.Instance.Enabled)) {
				filtered = append(filtered, row)
			}
		}
		v.Instances = filtered
	}
	sort.SliceStable(v.Instances, func(i, j int) bool {
		a, b := strings.ToLower(v.Instances[i].Instance.Title), strings.ToLower(v.Instances[j].Instance.Title)
		if v.Sort == "name_desc" {
			return a > b
		}
		return a < b
	})
	if actionErr != nil {
		v.Error = actionErr.Error()
	} else if c.Request().Method == http.MethodPost {
		setHTMXToastWithOptionsAndTriggers(c, notice, "success", "", "", "", "", "", map[string]any{"plugin-nav-refresh": true})
	}
	if isHTMX(c) {
		return render(c, http.StatusOK, pages.PluginSettingsContent(v))
	}
	projects, err := h.projectSvc.ListSelectorOptions(ctx)
	if err != nil {
		return err
	}
	return render(c, http.StatusOK, pages.PluginSettings(projects, projectID, v))
}

// PluginSettings shows installed packages and this project's page instances.
func (h *Handler) PluginSettings(c echo.Context) error {
	if _, err := h.requirePluginAdmin(c); err != nil {
		return err
	}
	projectID, err := h.pluginSettingsProject(c)
	if err != nil {
		return err
	}
	return h.renderPluginSettings(c, projectID, "", nil)
}

func (h *Handler) PluginSettingsInstall(c echo.Context) error {
	by, err := h.requirePluginAdmin(c)
	if err != nil {
		return err
	}
	projectID, err := h.pluginSettingsProject(c)
	if err != nil {
		return err
	}
	destination, err := h.pluginSettingsDestination(c, projectID)
	if err != nil {
		return h.renderPluginSettings(c, projectID, "", err)
	}
	var pkg *models.PagePluginPackage
	if _, remote := remoteid.ServerOf(destination); remote {
		pkg, err = actPluginInstall(h, c.Request().Context(), pluginSettingsArgs{ProjectID: destination, Path: strings.TrimSpace(c.FormValue("path")), AddPages: models.IsAggregateProject(projectID)})
	} else {
		pkg, err = h.pagePlugins.InstallFromDir(c.Request().Context(), strings.TrimSpace(c.FormValue("path")), by)
	}
	if err != nil {
		return h.renderPluginSettings(c, projectID, "", err)
	}
	if _, remote := remoteid.ServerOf(destination); !remote && models.IsAggregateProject(projectID) {
		if err := h.addInstalledPluginPages(c.Request().Context(), destination, pkg); err != nil {
			return h.renderPluginSettings(c, projectID, "", err)
		}
	}
	return h.renderPluginSettings(c, projectID, fmt.Sprintf("Installed %s %s", pkg.Name, pkg.Version), nil)
}

func (h *Handler) PluginSettingsCreateInstance(c echo.Context) error {
	if _, err := h.requirePluginAdmin(c); err != nil {
		return err
	}
	projectID, err := h.pluginSettingsProject(c)
	if err != nil {
		return err
	}
	destination, err := h.pluginSettingsDestination(c, projectID)
	if err != nil {
		return h.renderPluginSettings(c, projectID, "", err)
	}
	var in *models.PagePluginInstance
	if _, remote := remoteid.ServerOf(destination); remote {
		in, err = actPluginCreate(h, c.Request().Context(), pluginSettingsArgs{ProjectID: destination, PackageID: c.FormValue("package_id"), PageID: c.FormValue("page_id")})
	} else {
		in, err = h.pagePlugins.CreateInstance(c.Request().Context(), destination, c.FormValue("package_id"), c.FormValue("page_id"))
	}
	if err != nil {
		return h.renderPluginSettings(c, projectID, "", err)
	}
	return h.renderPluginSettings(c, projectID, fmt.Sprintf("Added %q to this project (disabled until enabled)", in.Title), nil)
}

// PluginSettingsInstanceAction enables, disables, or removes one project instance.
func (h *Handler) PluginSettingsInstanceAction(c echo.Context) error {
	_, err := h.requirePluginAdmin(c)
	if err != nil {
		return err
	}
	projectID, err := h.pluginSettingsProject(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	if _, remote := remoteid.ServerOf(c.Param("instanceId")); remote {
		_, err := actPluginManage(h, ctx, pluginSettingsArgs{ProjectID: projectID, InstanceID: c.Param("instanceId"), Action: c.Param("action")})
		return h.renderPluginSettings(c, projectID, "Page updated", err)
	}
	in, err := h.pagePlugins.Store().GetInstance(ctx, c.Param("instanceId"))
	if err != nil {
		return err
	}
	if in == nil || (!models.IsAggregateProject(projectID) && in.ProjectID != projectID) || !models.InScope(ctx, in.ProjectID) {
		return pluginNotFound()
	}
	if err := h.requirePageAccess(ctx, in.ProjectID, authz.Edit); err != nil {
		return err
	}
	var actionErr error
	notice := ""
	switch c.Param("action") {
	case "enable":
		actionErr, notice = h.pagePlugins.Enable(ctx, in.ID), "Enabled"
	case "disable":
		actionErr, notice = h.pagePlugins.Disable(ctx, in.ID), "Disabled"
	case "remove":
		actionErr, notice = h.pagePlugins.RemoveInstance(ctx, in.ID), "Removed"
	default:
		return pluginNotFound()
	}
	return h.renderPluginSettings(c, projectID, notice, actionErr)
}

func (h *Handler) PluginSettingsRemovePackage(c echo.Context) error {
	if _, err := h.requirePluginAdmin(c); err != nil {
		return err
	}
	projectID, err := h.pluginSettingsProject(c)
	if err != nil {
		return err
	}
	if _, remote := remoteid.ServerOf(c.Param("packageId")); remote {
		_, err = actPluginManage(h, c.Request().Context(), pluginSettingsArgs{ProjectID: projectID, PackageID: c.Param("packageId"), Action: "remove-package"})
	} else {
		err = h.pagePlugins.RemovePackage(c.Request().Context(), c.Param("packageId"))
	}
	return h.renderPluginSettings(c, projectID, "Package removed", err)
}

// Resolve only persisted bindings; task titles and client IDs never select a page.
func (h *Handler) recoverPageConversation(ctx context.Context, task *models.Task) (pageintegration.Conversation, error) {
	if h.pagePlugins == nil {
		return pageintegration.Conversation{}, errors.New("page adapter unavailable")
	}
	ref, err := h.pagePlugins.Store().ConversationPage(ctx, task.ID)
	if err != nil {
		return pageintegration.Conversation{}, err
	}
	if ref == nil || ref.ProjectID != task.ProjectID {
		return pageintegration.Conversation{}, errors.New("page binding unavailable")
	}
	binding := h.pagePlugins.Conversation(*ref)
	if _, err = binding.Resolve(ctx); err != nil {
		return pageintegration.Conversation{}, err
	}
	return binding, nil
}

// Page endpoints authorize the owning surface, then use the task-scoped
// conversation handlers shared with task threads.
func (h *Handler) pluginSteeringTask(c echo.Context) error {
	if _, ok := remoteid.ServerOf(c.Param("instanceId")); ok {
		if err := requirePluginMutation(c); err != nil {
			return err
		}
		return h.remotePluginThreadContext(c)
	}

	if err := requirePluginMutation(c); err != nil {
		return err
	}
	_, taskID, err := h.pluginConversationTask(c)
	if err != nil {
		return err
	}
	if taskID == "" {
		return echo.NewHTTPError(http.StatusConflict, "no active response to steer")
	}
	return nil
}

// PluginChatSteer serves page-scoped chat.
// @Summary PluginChatSteer
// @Tags plugin-pages
// @Param instanceId path string true "Page instance ID"
// @Success 200 {string} string "Chat response"
// @Failure 404 {object} ErrorResponse
// @Router /api/plugin-pages/{instanceId}/chat/thread/steer [post]
func (h *Handler) PluginChatSteer(c echo.Context) error {
	if err := h.pluginSteeringTask(c); err != nil {
		return err
	}
	return h.TaskThreadSteer(c)
}

// PluginChatQueuedSteer serves page-scoped chat.
// @Summary PluginChatQueuedSteer
// @Tags plugin-pages
// @Param instanceId path string true "Page instance ID"
// @Param inputId path string true "Resource ID"
// @Success 200 {string} string "Chat response"
// @Failure 404 {object} ErrorResponse
// @Router /api/plugin-pages/{instanceId}/chat/thread/queued/{inputId}/steer [post]
func (h *Handler) PluginChatQueuedSteer(c echo.Context) error {
	if err := h.pluginSteeringTask(c); err != nil {
		return err
	}
	return h.TaskThreadQueuedInputSteer(c)
}
func pluginQueuedSteerURL(instanceID, projectID string, input models.ThreadInput) string {
	return pluginAPI(instanceID, projectID, "/chat/thread/queued/"+url.PathEscape(input.ID)+"/steer") + "&expected_turn_id=" + url.QueryEscape(input.RunExecutionID)
}

func (h *Handler) addInstalledPluginPages(ctx context.Context, projectID string, pkg *models.PagePluginPackage) error {
	man, err := h.pagePlugins.Manifest(pkg)
	if err != nil {
		return err
	}
	for _, page := range man.Pages {
		if _, err := h.pagePlugins.CreateInstance(ctx, projectID, pkg.ID, page.ID); err != nil {
			return err
		}
	}
	return nil
}
