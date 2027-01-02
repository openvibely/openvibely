package handler

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/machinetype"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/repokey"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/openvibely/openvibely/web/templates/pages"
)

// A subscription ID belongs to one view generation, not to an execution. Late
// frames from an unsubscribed view can therefore never modify its replacement.
type liveCommand struct {
	chatWindow *atomic.Int64 // Shared by the connection reader and project event loop.
	// An empty task ID denotes standalone Chat, as in prompt_navigation.
	PromptTaskIDs   []string `json:"prompt_task_ids,omitempty"`
	promptTasks     *atomic.Pointer[[]string]
	ChatWindow      int        `json:"chat_window,omitempty"`
	Fields          url.Values `json:"fields,omitempty"`
	InputID         string     `json:"input_id,omitempty"`
	Inputs          bool       `json:"inputs,omitempty"`
	inputReads      *executionInputReads
	AlertBadge      bool `json:"alert_badge,omitempty"`
	badgeChanged    chan struct{}
	TaskPane        bool           `json:"task_pane,omitempty"`
	Panel           string         `json:"panel,omitempty"`
	ModelSave       *liveModelSave `json:"model_save,omitempty"`
	FollowUpIDs     [2]string      `json:"follow_up_ids,omitempty"` // Saved draft and open editor.
	CurrentID       string         `json:"current_id,omitempty"`
	CatalogRevision string         `json:"catalog_revision,omitempty"`
	DefaultID       string         `json:"default_id,omitempty"`
	ServerID        string         `json:"server_id,omitempty"`
	Limit           int            `json:"limit,omitempty"`
	Preserved       string         `json:"preserved,omitempty"`
	DeferTiming     bool           `json:"defer_timing,omitempty"`
	Timing          bool           `json:"timing,omitempty"`
	Chat            bool           `json:"chat,omitempty"`
	timingChanged   chan struct{}
	TaskState       bool   `json:"task_state,omitempty"`
	Checklist       bool   `json:"checklist,omitempty"`
	TaskOnly        bool   `json:"task_only,omitempty"` // Watch thread files independently of project notifications.
	BacklogSort     string `json:"backlog_sort,omitempty"`
	CompletedSort   string `json:"completed_sort,omitempty"`
	changed         chan struct{}
	taskLoss        chan struct{}
	updates         chan events.TaskEvent
	resync          chan taskSortPreferences
	AccessToken     string `json:"access_token,omitempty"`
	Mode            string `json:"mode,omitempty"`
	Anchor          string `json:"anchor,omitempty"`
	// LocalOnly keeps server-to-server subscriptions from exporting imported events.
	LocalOnly  bool   `json:"local_only,omitempty"`
	InstanceID string `json:"instance_id,omitempty"`
	Handle     string `json:"handle,omitempty"`
	Op         string `json:"op"`
	ID         string `json:"id"`
	ProjectID  string `json:"project_id"`
	TaskID     string `json:"task_id"`
	ExecID     string `json:"exec_id"`
	Offset     int    `json:"offset"`
	ViewerID   string `json:"viewer_id,omitempty"`
	ViewerMode string `json:"viewer_mode,omitempty"`
	Native     bool   `json:"native,omitempty"`
	// TaskProjectID identifies the previously subscribed thread's real project,
	// even when ProjectID is an aggregate sidebar view.
	TaskProjectID string `json:"task_project_id,omitempty"`
	WorkspaceID   string `json:"workspace_id,omitempty"`
	// Read carries an "op":"read" store call from a desktop/hub client.
	Read *remote.Read `json:"read,omitempty"`
	// Action carries an "op":"action" server action from a desktop/hub client.
	Action *remote.Action `json:"action,omitempty"`
}

func (cmd liveCommand) nonProjectScoped() bool {
	return cmd.Op == "account_usage" || cmd.Op == "organization" || cmd.Op == "worker_capacity"
}

// One-shot reads authorize inside the worker so a remote lookup cannot
// block streaming or the connection loop. Access changes cancel the read.
func (cmd liveCommand) oneShotRead() bool {
	return cmd.Op == "prompt_navigation" || cmd.Op == "task_snapshot"
}

type liveFrame struct {
	PromptReference *models.PromptReference `json:"prompt_reference,omitempty"`
	ChatState       *taskTranscriptState    `json:"chat_state,omitempty"`
	ChatWindow      int                     `json:"chat_window,omitempty"`
	catalogDone     <-chan struct{}
	// Internal owner identity prevents an old worker's terminal frame from
	// retiring a replacement that reused the same wire ID.
	subscription *liveSubscription
	finished     bool   // Internal queue marker; never written to the socket.
	ID           string `json:"id,omitempty"`
	Event        string `json:"event"`
	Data         any    `json:"data,omitempty"`
	Start        int    `json:"start,omitempty"`
	Offset       int    `json:"offset,omitempty"`
}

func (cmd liveCommand) watchesPrompts(taskID string) bool {
	return cmd.promptTasks != nil && slices.Contains(*cmd.promptTasks.Load(), taskID)
}

type liveSubscription struct {
	command liveCommand
	stop    context.CancelFunc
}

// dispatchLiveFrame runs only on the socket loop. Completion shares the output
// queue so it cannot overtake a worker's final output. Cancelled/replaced owners
// are filtered at delivery time, including frames queued before cancellation.
func dispatchLiveFrame(subscriptions map[string]*liveSubscription, frame liveFrame, write func(liveFrame) bool) bool {
	if owner := frame.subscription; owner != nil {
		if subscriptions[frame.ID] != owner {
			return true
		}
		if frame.finished || frame.Event == "retry" || frame.Event == "done" || frame.Event == "error" {
			// Retire before writing: the client can retry immediately on receipt.
			owner.stop()
			delete(subscriptions, frame.ID)
		}
	}
	if frame.finished {
		return true
	}
	if frame.Event == "reconcile" {
		frame.ID = ""
	}
	return write(frame)
}

// liveProjectVisibility is loaded at subscription admission and access changes.
type liveProjectVisibility map[string]bool

func (h *Handler) liveEventVisible(ctx context.Context, cache liveProjectVisibility, frame liveFrame) bool {
	if event, ok := frame.Data.(events.TaskEvent); ok && event.Type == events.AccountUsageUpdated {
		p, ok := models.PrincipalFromContext(ctx)
		return ok && p.OrgID == event.AudienceOrgID && frame.subscription != nil && frame.subscription.command.Op == "account_usage" && h.admitLiveSubscription(ctx, &frame.subscription.command)
	}
	if h.projectAccessSvc == nil {
		return true
	}
	var projectID, remoteUser string
	switch event := frame.Data.(type) {
	case taskPatch:
		return event.visible(cache)
	case events.TaskEvent:
		projectID, remoteUser = event.ProjectID, event.RemoteUserID
	case events.ChatEvent:
		if event.ProjectID == models.AllProjectsID {
			p, ok := models.PrincipalFromContext(ctx)
			return ok && event.AudienceUserID != "" && event.AudienceUserID == p.UserID && liveOrg(event.AudienceOrgID) == liveOrg(p.OrgID)
		}
		projectID, remoteUser = event.ProjectID, event.RemoteUserID
	default:
		return true
	}
	if projectID == "" {
		return false
	}
	if _, ok := remoteid.ServerOf(projectID); ok {
		// The remote filtered this event for the account behind the delivering socket.
		p, ok := models.PrincipalFromContext(ctx)
		return ok && p.UserID != "" && remoteUser == remote.SessionOwner(ctx)
	}
	return cache[projectID]
}

// Refresh only on subscription admission or an access-change notification.
func (h *Handler) refreshLiveVisibility(ctx context.Context, visible liveProjectVisibility) error {
	clear(visible)
	if h.projectAccessSvc == nil {
		return nil
	}
	projects, err := h.projectRepo.ListSelectorOptions(ctx)
	if err != nil {
		return err
	}
	for _, project := range projects {
		visible[project.ID] = h.projectAccessSvc.Require(ctx, project.ID, authz.View) == nil
	}
	return nil
}

// LiveWebSocket uses the normal session middleware and additionally checks the
// browser origin, including its scheme. Native windows require a one-use ticket.
func (h *Handler) LiveWebSocket(c echo.Context) error {
	if err := h.consumeNativeLiveTicket(c); err != nil {
		return err
	}
	sortPrefs := getSortPreferences(c)
	r := c.Request()
	native := c.Get(nativeLiveContextKey) == true
	// Proxies such as Traefik report ws/wss for upgraded requests. Browser
	// origins still use the page's http/https scheme, including behind TLS
	// termination. Normalize only the transport scheme, not the supplied origin.
	scheme := c.Scheme()
	switch scheme {
	case "ws":
		scheme = "http"
	case "wss":
		scheme = "https"
	}
	origin, err := url.Parse(r.Header.Get("Origin"))
	if !native && (err != nil || origin == nil || origin.Host != r.Host || origin.Scheme != scheme || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "") {
		return echo.NewHTTPError(http.StatusForbidden, "invalid WebSocket origin")
	}
	limits := h.liveLimits.WithDefaults()
	if h.liveSocketCount.Add(1) > int64(limits.Connections) {
		h.liveSocketCount.Add(-1)
		return echo.NewHTTPError(http.StatusServiceUnavailable, "live connection limit reached")
	}
	defer h.liveSocketCount.Add(-1)
	conn, err := websocket.Accept(c.Response(), r, &websocket.AcceptOptions{InsecureSkipVerify: native, Subprotocols: []string{"openvibely-live"}})
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(8 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	principal, _ := models.PrincipalFromContext(ctx)
	sameWorkspace := func(user *models.OrgUser) bool {
		return user != nil && user.UserID == principal.UserID && user.OrgID == principal.OrgID
	}
	socketAuth := h.newHostedSocketAuth(r)
	authorized := func() bool {
		if socketAuth != nil {
			return socketAuth.valid()
		}
		if !h.authEnabled() {
			if _, err := r.Cookie(workspaceCookie); err != nil || h.organizationSvc == nil {
				return true
			}
			user, err := h.localWorkspace(r)
			return err == nil && sameWorkspace(user)
		}
		session := h.recognizeSession(r, time.Now())
		if h.organizationSvc != nil {
			return sameWorkspace(session.orgUser)
		}
		return session.localUser != nil || session.hostedClaims != nil
	}
	visible := liveProjectVisibility{}
	writeFrame := func(f liveFrame) bool {
		if !h.liveEventVisible(ctx, visible, f) {
			return true
		}
		// Only a dead peer ends the socket; a slow one applies backpressure.
		writeCtx, stop := context.WithTimeout(ctx, 2*time.Minute)
		defer stop()
		if wsjson.Write(writeCtx, conn, f) != nil {
			cancel()
			return false
		}
		return true
	}
	var reconciliation liveReconcileSchedule
	// Apply pacing after dispatch's ownership check. All subscription types
	// share this schedule, and ordinary frames never wait for its cooldown.
	writeSubscriptionFrame := func(f liveFrame) bool {
		if f.Event == "reconcile" && !reconciliation.request(time.Now()) {
			return true
		}
		return writeFrame(f)
	}
	var snapshots executionReads
	inputReads := executionInputReads{ctx: ctx, store: h.chatInputRequestRepo}
	out := make(chan liveFrame, 128)
	// A full queue blocks the producer instead of closing the socket. Execution
	// streams then overflow their hub subscription and catch up from persisted
	// output; live notifications are coalesced by the broadcaster and reconcile.
	send := func(f liveFrame) bool {
		select {
		case out <- f:
			return true
		case <-ctx.Done():
			return false
		}
	}
	// Order this connection's save replies with its preference snapshots.
	// An older snapshot must enter the output queue before a later save reply.
	var pickerOrder sync.Mutex
	var boards remote.BoardSnapshots
	reads := make(chan struct{}, 8)
	commands := make(chan liveCommand, 16)
	router, user := c.Echo(), c.Get("auth_user")
	routes := h.uiRoutes()
	middleware := h.resourceMiddleware()
	for name, route := range routes {
		for i := len(middleware) - 1; i >= 0; i-- {
			route.handle = middleware[i](route.handle)
		}
		routes[name] = route
	}
	// Serialize writes in wire order. Never replay a write on reconnection.
	writes := make(chan liveCommand, 16)
	runUI := func(cmd liveCommand) {
		result := liveUIResult{Status: 403, Message: "Permission denied"}
		if authorized() {
			result = h.runUICommand(ctx, router, r, user, routes[cmd.Mode], cmd)
		}
		send(liveFrame{ID: cmd.ID, Event: "ui_result", Data: result})
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case cmd := <-writes:
				if ctx.Err() != nil {
					return
				}
				runUI(cmd)
			}
		}
	}()
	go func() {
		defer cancel()
		var lastUI uint64
		for {
			var cmd liveCommand
			if wsjson.Read(ctx, conn, &cmd) != nil {
				return
			}
			if cmd.Op == "reauth" {
				if !socketAuth.renew(cmd.AccessToken) {
					return
				}
				continue
			}
			if cmd.Op == "ui" {
				seq, err := strconv.ParseUint(strings.TrimPrefix(cmd.ID, "ui-"), 10, 64)
				if err != nil || seq <= lastUI || !strings.HasPrefix(cmd.ID, "ui-") || routes[cmd.Mode].handle == nil {
					send(liveFrame{ID: cmd.ID, Event: "ui_result", Data: liveUIResult{Status: 400, Message: "Invalid or repeated command"}})
					continue
				}
				lastUI = seq
				if routes[cmd.Mode].method == http.MethodGet {
					select {
					case reads <- struct{}{}:
					case <-ctx.Done():
						return
					}
					go func() { defer func() { <-reads }(); runUI(cmd) }()
				} else {
					select {
					case writes <- cmd:
					case <-ctx.Done():
						return
					}
				}
				continue
			}
			if cmd.Op == "task_model_save" {
				if cmd.ID == "" || len(cmd.ID) > 128 || !authorized() {
					return
				}
				select {
				case reads <- struct{}{}:
				case <-ctx.Done():
					return
				}
				go func(cmd liveCommand) {
					defer func() { <-reads }()
					saveCtx, stop := context.WithTimeout(ctx, 30*time.Second)
					defer stop()
					pickerOrder.Lock()
					defer pickerOrder.Unlock()
					err := h.saveLiveTaskModel(models.WithUserAction(saveCtx), cmd)
					var status *echo.HTTPError
					denied := errors.Is(err, authz.ErrDenied) || (errors.As(err, &status) && status.Code == http.StatusForbidden)
					send(liveFrame{ID: cmd.ID, Event: "task_model_saved", Data: map[string]bool{"ok": err == nil, "denied": denied}})
				}(cmd)
				continue
			}
			if cmd.Op == "read" || cmd.Op == "action" {
				// Reads answer on the shared queue; the slot limit pushes back on the
				// peer's socket rather than on the loop that drains the queue. Actions
				// are uncapped, like HTTP requests, so a slow one never stalls reads.
				if cmd.Op == "read" {
					select {
					case reads <- struct{}{}:
					case <-ctx.Done():
						return
					}
				}
				go func(cmd liveCommand) {
					if cmd.Op == "read" {
						defer func() { <-reads }()
					}
					result := remote.Result{Error: "read unavailable"}
					switch {
					case cmd.ID == "" || len(cmd.ID) > 128 || !authorized():
					case cmd.Read != nil && h.remoteExecutor != nil:
						result = h.remoteExecutor.RunWithBoards(ctx, *cmd.Read, &boards)
					case cmd.Action != nil:
						result = h.runRemoteAction(ctx, *cmd.Action)
					}
					send(liveFrame{ID: cmd.ID, Event: "result", Data: result})
				}(cmd)
				continue
			}
			select {
			case commands <- cmd:
			case <-ctx.Done():
				return
			}
		}
	}()
	subscriptions := make(map[string]*liveSubscription)
	defer func() {
		for _, subscription := range subscriptions {
			subscription.stop()
		}
	}()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastUpdate := ""
	ticks := 0
	// Access is checked when a subscription starts and again only when a change
	// names this user (or a project policy). Frames are never rechecked.
	var projectWatch, userWatch *service.AccessWatch
	var projectChanges, userChanges <-chan struct{}
	if h.projectAccessSvc != nil {
		projectWatch = h.projectAccessSvc.Watch(principal.UserID)
		defer projectWatch.Close()
		projectChanges = projectWatch.C()
	}
	if h.organizationSvc != nil {
		userWatch = h.organizationSvc.WatchMembership(principal.UserID, principal.OrgID)
		defer userWatch.Close()
		userChanges = userWatch.C()
	}
	updateWatchProjects := func() {
		if projectWatch == nil {
			return
		}
		projects := map[string]bool{}
		all := false
		for _, sub := range subscriptions {
			if sub.command.Op == "worker_capacity" {
				all = true
			}
			if sub.command.nonProjectScoped() {
				continue
			}
			projects[sub.command.ProjectID] = true
			all = all || models.IsAggregateProject(sub.command.ProjectID)
		}
		projectWatch.SetProjects(projects, all)
	}
	updateWatchProjects()
	reauthorize := func(changes []service.AccessChange) {
		if len(changes) == 0 {
			return
		}
		all := false
		projects := map[string]bool{}
		for _, change := range changes {
			if change.ProjectID == "" {
				all = true
			}
			projects[change.ProjectID] = true
		}
		if all {
			if err := h.refreshLiveVisibility(ctx, visible); err != nil {
				cancel()
				return
			}
		} else {
			for id := range projects {
				visible[id] = h.projectAccessSvc.Require(ctx, id, authz.View) == nil
			}
		}
		for id, subscription := range subscriptions {
			cmd := subscription.command
			if cmd.Op != "worker_capacity" && !all && !projects[cmd.ProjectID] && !models.IsAggregateProject(cmd.ProjectID) {
				continue
			}
			if cmd.oneShotRead() || !h.liveSubscriptionAllowed(ctx, cmd) {
				subscription.stop()
				delete(subscriptions, id)
				writeFrame(liveFrame{ID: id, Event: "error", Data: "access blocked"})
			} else if cmd.LocalOnly && cmd.ProjectID == models.AllProjectsID {
				// An existing run can become visible without a new start event.
				writeFrame(liveFrame{ID: id, Event: "execution_change"})
			} else {
				cmd.signalBadge()
				cmd.invalidateTasks("task_access")
			}
		}
		updateWatchProjects()
	}
	applyMembershipChanges := func() bool {
		if userWatch == nil {
			return true
		}
		changes := userWatch.Drain()
		if len(changes) == 0 {
			return true
		}
		for _, change := range changes {
			if change.CloseConnections {
				return false
			}
		}
		if !authorized() {
			return false
		}
		reauthorize([]service.AccessChange{{UserID: principal.UserID}})
		return true
	}

	if !authorized() {
		return nil
	}
	repositoryChanged, unwatchRepositories := h.repositoryChanges()
	defer unwatchRepositories()
	serversChanged, unwatchServers := h.remoteSessions.watch(remote.SessionOwner(ctx))
	defer unwatchServers()
	var repositorySnapshot map[string]models.ProjectAPIItem
	// Ordinary pages replace the default watch. Split panes own independent
	// watches on this socket and unsubscribe by command ID when removed.
	type catalogWatch struct {
		command liveCommand
		stop    func()
	}
	catalogs := make(map[string]*catalogWatch)
	defer func() {
		for _, watch := range catalogs {
			if watch.stop != nil {
				watch.stop()
			}
		}
	}()
	startCatalog := func(watch *catalogWatch) {
		catalog := watch.command
		server := catalog.ServerID
		if watch.stop != nil {
			watch.stop()
			watch.stop = nil
		}
		if server != "" && (!validServerID(server) || !h.remoteSignedIn(ctx, server) || h.remoteDown(ctx, server)) {
			writeFrame(taskCatalogError(ctx, catalog))
			return
		}
		catalogCtx, stop := context.WithCancel(ctx)
		changed, unwatch := h.taskPreferences.watch(ctx, server)
		watch.stop = func() { stop(); unwatch() }
		go h.pushTaskCatalog(catalogCtx, catalog, changed, &pickerOrder, send)
	}
	// All task panes share one destination list. Never send saved server records
	// or fetch their projects just to populate the composer.
	var serverCatalogID string
	serverPrefsChanged, stopServerPrefs := h.serverPreferences.watch(ctx, taskServerKey(ctx, ""))
	defer stopServerPrefs()
	pushServers := func(servers []pages.SavedServer, err error) {
		if serverCatalogID == "" {
			return
		}
		choices := make([]map[string]string, 0, len(servers))
		for _, server := range servers {
			if server.Enabled && h.connectedServer(remote.SessionOwner(ctx), server.ID) {
				choices = append(choices, map[string]string{"id": server.ID, "name": server.Name})
			}
		}
		writeFrame(liveFrame{ID: serverCatalogID, Event: "server_catalog", Data: map[string]any{"user": persistence.PreferenceUser(ctx), "servers": choices, "error": err != nil}})
	}
	notifyServers := func() {
		// Refresh in the existing board worker, retaining the viewer's sort and scope.
		for _, sub := range subscriptions {
			if sub.command.TaskState || sub.command.Op == "worker_capacity" {
				sub.command.invalidateTasks("task_scope")
			}
		}
		data := map[string]any{"board_refresh": true}
		servers, err := h.serverViews(ctx)
		pushServers(servers, err)
		if err == nil {
			data["statuses"] = pages.ServerConnectionStates(servers)
		}
		writeFrame(liveFrame{Event: "servers_changed", Data: data})
	}
	catalogChanged, catalogRevision := h.providerCatalogWatch()
	writeFrame(liveFrame{Event: "ready", Data: map[string]string{"org_id": principal.OrgID, "ui_commands": "1", "git_properties": "1", "git_actions": "1", "git_targets": "1", "execution_discovery": "1", "execution_inputs": "1", "task_catalog": "1", "server_catalog": "1", "chat_snapshots": "1", "task_panes": "2", "task_questions": "1", "version": h.buildIdentity.Version, "machine_type": machinetype.Local(), "provider_catalog_revision": catalogRevision}})
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-serverPrefsChanged:
			if serverCatalogID != "" {
				if !authorized() {
					return nil
				}
				writeFrame(liveFrame{ID: serverCatalogID, Event: "server_preferences_changed"})
			}
		case <-catalogChanged:
			if !authorized() {
				return nil
			}
			catalogChanged, catalogRevision = h.providerCatalogWatch()
			for _, watch := range catalogs {
				if watch.command.ServerID == "" {
					startCatalog(watch)
				}
			}
			if !writeFrame(liveFrame{Event: "provider_models_updated", Data: catalogRevision}) {
				return nil
			}
		case <-repositoryChanged:
			if !authorized() {
				return nil
			}
			var projects []models.ProjectAPIItem
			var err error
			if h.remoteExecutor != nil && h.remoteExecutor.Projects != nil {
				projects, err = h.remoteExecutor.Projects.ListAPIProjects(repokey.CachedOnly(ctx))
			} else {
				projects, err = h.projectSvc.ListAPIProjects(repokey.CachedOnly(ctx))
			}
			if err == nil {
				next := make(map[string]models.ProjectAPIItem, len(projects))
				changes := remote.ProjectChanges{}
				for _, p := range projects {
					next[p.ID] = p
					if previous, ok := repositorySnapshot[p.ID]; !ok || previous != p {
						changes.Projects = append(changes.Projects, p)
					}
				}
				for id := range repositorySnapshot {
					if _, ok := next[id]; !ok {
						changes.RemovedIDs = append(changes.RemovedIDs, id)
					}
				}
				if repositorySnapshot == nil {
					writeFrame(liveFrame{Event: "repository_projects", Data: projects})
				} else if len(changes.Projects)+len(changes.RemovedIDs) > 0 {
					writeFrame(liveFrame{Event: "repository_project_changes", Data: changes})
				}
				if repositorySnapshot == nil || len(changes.Projects)+len(changes.RemovedIDs) > 0 {
					notifyServers()
				}
				repositorySnapshot = next
			}
		case <-serversChanged:
			if !authorized() {
				return nil
			}
			for _, watch := range catalogs {
				if watch.command.ServerID != "" {
					startCatalog(watch)
				}
			}
			for _, sub := range subscriptions {
				sub.command.signalTiming()
				sub.command.signalBadge()
			}
			// A saved server came or went: pages reload their project list and content.
			notifyServers()
		case <-projectChanges:
			reauthorize(projectWatch.Drain())
		case <-userChanges:
			if !applyMembershipChanges() {
				return nil
			}
		case cmd := <-commands:
			if cmd.Op == "live" || cmd.Op == "refresh_tasks" {
				if !isValidBacklogSort(cmd.BacklogSort) {
					cmd.BacklogSort = sortPrefs.Backlog
				}
				if !isValidCompletedSort(cmd.CompletedSort) {
					cmd.CompletedSort = sortPrefs.Completed
				}
			}
			if cmd.ID == "" || len(cmd.ID) > 128 {
				return nil
			}
			if cmd.Op == "server_catalog" {
				if !authorized() {
					return nil
				}
				serverCatalogID = cmd.ID
				pushServers(h.loadSavedServers(ctx))
				continue
			}
			if cmd.Op == "task_catalog" {
				if !authorized() {
					return nil
				}
				key := ""
				if cmd.TaskPane {
					key = cmd.ID
				}
				watch := catalogs[key]
				if watch == nil {
					if cmd.TaskPane && len(catalogs) >= limits.SubscriptionsPerConnection {
						writeFrame(taskCatalogError(ctx, cmd))
						continue
					}
					watch = &catalogWatch{}
					catalogs[key] = watch
				}
				watch.command = cmd
				startCatalog(watch)
				continue
			}
			if cmd.Op == "unsubscribe" {
				if watch := catalogs[cmd.ID]; watch != nil {
					if watch.stop != nil {
						watch.stop()
					}
					delete(catalogs, cmd.ID)
				}
				if subscription := subscriptions[cmd.ID]; subscription != nil {
					subscription.stop()
					delete(subscriptions, cmd.ID)
					updateWatchProjects()
				}
				continue
			}
			if cmd.Op == "set_prompt_tasks" {
				if sub := subscriptions[cmd.ID]; sub != nil && sub.command.promptTasks != nil {
					ids := cmd.PromptTaskIDs
					sub.command.promptTasks.Store(&ids)
				}
				continue
			}
			if cmd.Op == "set_chat_window" {
				if sub := subscriptions[cmd.ID]; sub != nil && sub.command.chatWindow != nil && cmd.ChatWindow >= 0 && cmd.ChatWindow <= chatUIWindowLimitMax {
					sub.command.chatWindow.Store(int64(cmd.ChatWindow))
				}
				continue
			}
			if cmd.Op == "refresh_tasks" {
				if sub := subscriptions[cmd.ID]; sub != nil && sub.command.resync != nil {
					ch := sub.command.resync
					select {
					case <-ch:
					default:
					}
					ch <- taskSortPreferences{Backlog: cmd.BacklogSort, Completed: cmd.CompletedSort}
				}
				continue
			}
			if _, exists := subscriptions[cmd.ID]; exists {
				continue
			}
			if cmd.Op == "execution_discovery" {
				duplicate := false
				for _, sub := range subscriptions {
					if sub.command.Op == cmd.Op {
						duplicate = true
						break
					}
				}
				if duplicate {
					writeFrame(liveFrame{ID: cmd.ID, Event: "error", Data: "already discovering executions"})
					continue
				}
				cmd.ProjectID = models.AllProjectsID
				cmd.changed = make(chan struct{}, 1)
			}
			if len(subscriptions) >= limits.SubscriptionsPerConnection {
				writeFrame(liveFrame{ID: cmd.ID, Event: "error", Data: "subscription limit reached"})
				continue
			}
			if cmd.Op != "execution" && cmd.Op != "live" && cmd.Op != "execution_discovery" && cmd.Op != "computer" && !cmd.nonProjectScoped() && cmd.Op != "page" && !cmd.oneShotRead() {
				return nil
			}
			if !authorized() {
				return nil
			}
			// Register interest before admission so a concurrent revocation is queued.
			// Existing subscriptions remain registered throughout this check.
			if projectWatch != nil {
				projects := map[string]bool{}
				if !cmd.nonProjectScoped() {
					projects[cmd.ProjectID] = true
				}
				all := cmd.Op == "worker_capacity" || models.IsAggregateProject(cmd.ProjectID)
				for _, sub := range subscriptions {
					all = all || sub.command.Op == "worker_capacity"
					if sub.command.nonProjectScoped() {
						continue
					}
					projects[sub.command.ProjectID] = true
					all = all || models.IsAggregateProject(sub.command.ProjectID)
				}
				projectWatch.SetProjects(projects, all)
			}
			if server, remote := remoteid.ServerOf(cmd.ProjectID); remote && cmd.Op == "computer" && !h.remoteSignedIn(ctx, server) {
				updateWatchProjects()
				writeFrame(liveFrame{ID: cmd.ID, Event: "error", Data: map[string]string{"reconnect": "/servers?reconnect=" + url.QueryEscape(server)}})
				continue
			}
			// Inactive tabs subscribe to project notifications at startup. Check
			// remote feeds in their own worker so an offline peer cannot stall
			// local opens. Remote events use the session owner, not visible.
			_, remoteProject := remoteid.ServerOf(cmd.ProjectID)
			backgroundFeed := remoteProject && cmd.Op == "live" && cmd.TaskID == "" && !cmd.TaskState && !cmd.LocalOnly
			if cmd.Offset < 0 || (!cmd.oneShotRead() && !backgroundFeed && !h.admitLiveSubscription(ctx, &cmd)) {
				updateWatchProjects()
				reason := "subscription denied"
				if cmd.Offset >= 0 && h.missingLiveTask(ctx, cmd) {
					reason = "task_not_found"
				}
				writeFrame(liveFrame{ID: cmd.ID, Event: "error", Data: reason})
				continue
			}
			if !cmd.oneShotRead() && models.IsAggregateProject(cmd.ProjectID) {
				if err := h.refreshLiveVisibility(ctx, visible); err != nil {
					updateWatchProjects()
					writeFrame(liveFrame{ID: cmd.ID, Event: "error", Data: "subscription denied"})
					continue
				}
			} else if !cmd.nonProjectScoped() && !cmd.oneShotRead() && !backgroundFeed {
				visible[cmd.ProjectID] = true
			}
			if cmd.Op == "live" && !cmd.LocalOnly && cmd.PromptTaskIDs != nil {
				cmd.promptTasks = new(atomic.Pointer[[]string])
				ids := cmd.PromptTaskIDs
				cmd.promptTasks.Store(&ids)
			}
			if cmd.Op == "live" && cmd.TaskState && !cmd.LocalOnly {
				cmd.chatWindow = new(atomic.Int64)
				cmd.chatWindow.Store(int64(cmd.ChatWindow))
			}
			if cmd.Op == "live" && (cmd.TaskState || cmd.paneInspector()) && !cmd.LocalOnly && h.taskSvc != nil {
				cmd.changed = make(chan struct{}, 1)
				cmd.taskLoss = make(chan struct{}, 1)
				if cmd.TaskState {
					cmd.updates = make(chan events.TaskEvent, 256)
					cmd.resync = make(chan taskSortPreferences, 1)
				} else {
					// The inspector also needs the actor, but only for its single task.
					cmd.updates = make(chan events.TaskEvent, 8)
				}
			}
			if cmd.Op == "live" && cmd.AlertBadge && !cmd.TaskOnly && !cmd.LocalOnly && h.alertSvc != nil {
				cmd.badgeChanged = make(chan struct{}, 1)
			}
			if cmd.Op == "live" && cmd.TaskID != "" && cmd.Timing && !cmd.LocalOnly {
				cmd.timingChanged = make(chan struct{}, 1)
				if !cmd.DeferTiming {
					cmd.signalTiming()
				}
			}
			if cmd.Op == "worker_capacity" {
				cmd.changed = make(chan struct{}, 1)
			}
			subctx, stop := context.WithCancel(ctx)
			subscription := &liveSubscription{stop: stop, command: cmd}
			subscriptions[cmd.ID] = subscription
			updateWatchProjects()
			// Apply changes queued during admission before starting any output.
			if projectWatch != nil {
				reauthorize(projectWatch.Drain())
				if subscriptions[cmd.ID] != subscription {
					continue
				}
			}
			go func(cmd liveCommand) {
				defer func() {
					// Use the connection queue even after subctx is cancelled.
					// Ownership checks discard obsolete completion markers.
					send(liveFrame{ID: cmd.ID, subscription: subscription, finished: true})
				}()
				emit := func(f liveFrame) bool {
					if subctx.Err() != nil {
						return false
					}
					f.ID = cmd.ID
					f.subscription = subscription
					return send(f)
				}
				if backgroundFeed && !h.admitLiveSubscription(subctx, &cmd) {
					emit(liveFrame{Event: "error", Data: "subscription denied"})
					return
				}
				if cmd.oneShotRead() {
					requestctx, cancelRequest := context.WithTimeout(subctx, 30*time.Second)
					defer cancelRequest()
					if cmd.Op == "task_snapshot" {
						h.sendTaskSnapshot(requestctx, cmd, &snapshots, emit)
						return
					}
					result, err := h.readPromptNavigation(requestctx, cmd)
					if err != nil {
						if subctx.Err() == nil {
							applog.Infof("[prompt-navigation] request failed project=%s task=%s instance=%s mode=%s: %v", cmd.ProjectID, cmd.TaskID, cmd.InstanceID, cmd.Mode, err)
							emit(liveFrame{Event: "error", Data: "Prompt request failed"})
						}
					} else {
						emit(liveFrame{Event: "done", Data: result})
					}
				} else if cmd.Op == "worker_capacity" {
					h.streamWorkerCapacity(subctx, cmd, emit)
				} else if cmd.Op == "organization" {
					joins := h.organizationSvc.WatchJoins(principal.OrgID)
					defer joins.Close()
					if !emit(liveFrame{Event: "subscribed"}) {
						return
					}
					for {
						select {
						case <-subctx.Done():
							return
						case <-joins.C():
							joins.Drain()
							if !h.liveSubscriptionAllowed(subctx, cmd) || !emit(liveFrame{Event: "invitation_accepted"}) {
								return
							}
						}
					}
				} else if cmd.Op == "execution_discovery" {
					h.streamDiscovery(subctx, cmd, emit)
				} else if cmd.Op == "execution" {
					if cmd.Inputs && inputReads.store != nil {
						cmd.inputReads = &inputReads
					}
					h.streamExecution(subctx, cmd, emit)
				} else if cmd.Op == "page" {
					h.streamPluginEvents(subctx, cmd, emit)
				} else if cmd.Op == "computer" {
					if server, remote := remoteid.ServerOf(cmd.ProjectID); remote {
						h.relayComputerStatus(subctx, server, cmd, emit)
					} else {
						h.streamComputerStatus(subctx, cmd, emit)
					}
				} else {
					h.streamLive(subctx, cmd, func(f liveFrame) bool {
						snapshots.beforeNotify(f.Data)
						return emit(f)
					})
				}
			}(cmd)
		case f := <-out:
			// select may choose a queued frame before a pending revocation. Drain
			// access changes before dispatch, without a database query per frame.
			if !applyMembershipChanges() {
				return nil
			}
			if projectWatch != nil {
				reauthorize(projectWatch.Drain())
			}
			if ctx.Err() != nil {
				return nil
			}
			if f.catalogDone != nil {
				select {
				case <-f.catalogDone:
					continue
				default:
				}
				if !authorized() {
					return nil
				}
			}
			// Use the existing project feed to wake only the matching open thread.
			if ev, ok := f.Data.(events.TaskEvent); ok && h.liveEventVisible(ctx, visible, f) {
				switch ev.Type {
				case events.TaskStatusChanged, events.TaskThreadExecutionStarted, events.TaskThreadExecutionRunning, events.TaskThreadInputApplied:
					for _, sub := range subscriptions {
						if sub.command.TaskID == ev.TaskID {
							sub.command.signalTiming()
						}
					}
				}
			}
			// Frames from a subscription retired by revocation are discarded here.
			if !dispatchLiveFrame(subscriptions, f, writeSubscriptionFrame) {
				return nil
			}
			if f.finished || f.Event == "done" || f.Event == "error" || f.Event == "retry" {
				updateWatchProjects()
			}
		case <-ticker.C:
			if reconciliation.due(time.Now()) && !writeFrame(liveFrame{Event: "reconcile"}) {
				return nil
			}
			ticks++
			if ticks%15 == 0 {
				if !authorized() {
					return nil
				}
				// Ping runs alongside the reader; a stalled peer is bounded by the timeout.
				go func() {
					pingctx, stop := context.WithTimeout(ctx, 10*time.Second)
					defer stop()
					if conn.Ping(pingctx) != nil {
						cancel()
					}
				}()
			}
			var snapshot any
			if h.updateCoordinator != nil && h.updateCoordinator.Visible() && h.requireServerAdmin(ctx) == nil {
				snapshot = h.updateCoordinator.Snapshot()
			}
			encoded, _ := json.Marshal(snapshot)
			if string(encoded) != lastUpdate {
				lastUpdate = string(encoded)
				writeFrame(liveFrame{Event: "system_update", Data: snapshot})
			}
		}
	}
}

// A reconnect may refer to a task deleted while offline. Never infer deletion
// from a rejected subscription. Ask the authorized owner for a positive result.
func (h *Handler) missingLiveTask(ctx context.Context, cmd liveCommand) bool {
	owner := cmd.TaskProjectID
	if cmd.Op != "live" || (!cmd.TaskState && !cmd.TaskOnly) || cmd.LocalOnly || cmd.TaskID == "" || h.taskRepo == nil || h.projectRepo == nil {
		return false
	}
	if owner == "" || models.IsAggregateProject(owner) {
		return false
	}
	server, _ := remoteid.ServerOf(owner)
	if taskServer, _ := remoteid.ServerOf(cmd.TaskID); taskServer != server {
		return false
	}
	if server != "" && (!h.remoteSignedIn(ctx, server) || h.remoteDown(ctx, server)) {
		return false
	}
	if owner != cmd.ProjectID && cmd.ProjectID != models.AllProjectsID {
		shared := h.sharedProject(ctx, cmd.ProjectID)
		if shared == nil || !sharedHasMember(shared, owner) {
			return false
		}
	}
	if h.projectAccessSvc != nil && h.projectAccessSvc.Require(ctx, owner, authz.View) != nil {
		return false
	}
	missing, err := h.taskRepo.MissingFromProject(ctx, owner, cmd.TaskID)
	return err == nil && missing
}

// Check project access and ownership at subscription admission and access changes.
func (h *Handler) liveSubscriptionAllowed(ctx context.Context, cmd liveCommand) bool {
	return h.admitLiveSubscription(ctx, &cmd)
}

// Keep the verified thread owner for peer recovery, even on the first subscription
// when the browser has not yet learned which project owns the task.
func (h *Handler) admitLiveSubscription(ctx context.Context, cmd *liveCommand) bool {
	if cmd.TaskOnly && (cmd.Op != "live" || cmd.TaskID == "" || cmd.TaskState || cmd.LocalOnly) {
		return false
	}
	if cmd.Op == "execution_discovery" {
		return h.execRepo != nil && cmd.TaskID == "" && !cmd.LocalOnly
	}
	if cmd.Op == "worker_capacity" {
		return cmd.ProjectID == "" && cmd.TaskID == "" && !cmd.LocalOnly && h.workerSvc != nil && h.requireServerAdmin(ctx) == nil
	}
	if cmd.nonProjectScoped() {
		if h.organizationSvc == nil {
			return false
		}
		principal, ok := models.PrincipalFromContext(ctx)
		if !ok || principal.UserID == "" || principal.OrgID == "" {
			return false
		}
		if cmd.Op == "organization" && (principal.OrgID == "" || cmd.ProjectID != "" || cmd.LocalOnly) {
			return false
		}
		if cmd.Op == "organization" && (principal.OrgID == "" || cmd.ProjectID != "" || cmd.LocalOnly) {
			return false
		}
		user, err := h.organizationSvc.Store.UserByID(ctx, principal.UserID)
		return err == nil && user != nil && !user.Disabled && user.IsOrgAdmin() && (cmd.Op != "organization" || user.OrgID == principal.OrgID)
	}

	if cmd.ProjectID == "" || h.projectRepo == nil {
		return false
	}
	if models.IsAggregateProject(cmd.ProjectID) && cmd.Op == "live" {
		// The virtual scope receives notifications filtered by current project access
		// at delivery. Execution streams still require their real project.
		var shared *layout.SharedProject
		if cmd.ProjectID != models.AllProjectsID {
			if shared = h.sharedProject(ctx, cmd.ProjectID); shared == nil {
				return false
			}
		}
		if cmd.TaskID == "" {
			return true
		}
		if h.taskRepo == nil {
			return false
		}
		task, err := h.taskRepo.GetByID(ctx, cmd.TaskID)
		if err != nil || task == nil || (shared != nil && !sharedHasMember(shared, task.ProjectID)) || (h.projectAccessSvc != nil && h.projectAccessSvc.Require(ctx, task.ProjectID, authz.View) != nil) {
			return false
		}
		if cmd.TaskOnly || cmd.Timing {
			cmd.TaskProjectID = task.ProjectID
		}
		return true
	}
	permission := authz.View
	if cmd.Op == "computer" {
		permission = authz.Edit
		_, remote := remoteid.ServerOf(cmd.ProjectID)
		if !remote && h.computerSvc == nil || cmd.ProjectID == models.AllProjectsID {
			return false
		}
	}
	if h.projectAccessSvc != nil && h.projectAccessSvc.Require(ctx, cmd.ProjectID, permission) != nil {
		return false
	}
	project, err := h.projectRepo.GetByID(ctx, cmd.ProjectID)
	if err != nil || project == nil {
		return false
	}
	if cmd.Op == "page" {
		projectID, _, err := pluginHandleOwner(h, ctx, PluginHandleArgs{PluginRefArgs: PluginRefArgs{ProjectID: cmd.ProjectID, InstanceID: cmd.InstanceID}, Handle: cmd.Handle})
		if err != nil || projectID != cmd.ProjectID {
			return false
		}
		return true
	}
	taskID := cmd.TaskID
	if cmd.Op == "execution" {
		if _, remote := remoteid.ServerOf(cmd.ExecID); remote {
			if _, sameServer := remoteid.ServerOf(cmd.ProjectID); !sameServer {
				return false
			}
		}
		if h.execRepo == nil {
			return false
		}
		var err error
		taskID, err = h.execRepo.GetExecutionTaskID(ctx, cmd.ExecID)
		if err != nil || taskID == "" {
			return false
		}
	}
	if taskID != "" {
		if h.taskRepo == nil {
			return false
		}
		task, err := h.taskRepo.GetThreadRenderMetadata(ctx, taskID)
		if err != nil || task == nil || task.ProjectID != cmd.ProjectID {
			return false
		}
		if cmd.TaskOnly || cmd.Timing || (cmd.paneInspector() && cmd.Checklist) {
			cmd.TaskProjectID = task.ProjectID
		}
		return true
	}

	return cmd.Op == "live" || cmd.Op == "computer"
}

// liveMembers lists the copies a shared project's live events come from.
var liveMembers = func(ctx context.Context, h *Handler, projectID string) map[string]bool {
	members := map[string]bool{}
	if shared := h.sharedProject(ctx, projectID); shared != nil {
		for _, id := range sharedMemberIDs(shared) {
			members[id] = true
		}
	}
	return members
}

func (h *Handler) streamLive(ctx context.Context, cmd liveCommand, send func(liveFrame) bool) {
	// One live subscription can attach to several broadcasters; count it once,
	// across all projects and connections, and release it on every exit path.
	if h.liveSubscriptionCount.Add(1) > int64(h.liveLimits.WithDefaults().LiveSubscriptions) {
		h.liveSubscriptionCount.Add(-1)
		send(liveFrame{Event: "retry", Data: "live subscription limit reached"})
		return
	}
	defer h.liveSubscriptionCount.Add(-1)
	var tasks events.Subscriber
	var chats events.ChatSubscriber
	var files events.FileChangeSubscriber
	var taskMissed, chatMissed, fileMissed <-chan struct{}
	var err error
	load := liveMembers
	var members map[string]bool
	if !cmd.TaskOnly {
		members = load(ctx, h, cmd.ProjectID)
	}
	// Remote project lists can take seconds; reload them off the event loop so
	// events keep flowing, filtered by the previous copies, meanwhile.
	reloaded := make(chan map[string]bool, 1)
	reloading, stale := false, false
	reload := func() {
		reloading = true
		go func() { reloaded <- load(ctx, h, cmd.ProjectID) }()
	}
	watchChecklist := cmd.Checklist && (cmd.TaskOnly || cmd.paneInspector()) && !cmd.LocalOnly
	var peerLoss chan struct{}
	if server, isRemote := remoteid.ServerOf(cmd.TaskID); (cmd.TaskOnly || watchChecklist) && isRemote {
		if hub := h.remoteHub(); hub != nil {
			peerLoss = make(chan struct{}, 1)
			defer hub.WatchReconcile(remote.SessionOwner(ctx), server, peerLoss)()
		}
	}
	var serversChanged <-chan struct{}
	if !cmd.TaskOnly && models.IsSharedProjectID(cmd.ProjectID) {
		ch, unwatch := h.remoteSessions.watch(remote.SessionOwner(ctx))
		defer unwatch()
		serversChanged = ch
	}
	if !cmd.TaskOnly && h.broadcaster != nil {
		if cmd.Op == "account_usage" {
			p, _ := models.PrincipalFromContext(ctx)
			tasks, err = h.broadcaster.SubscribeAccountUsage(p.OrgID)
		} else if cmd.changed != nil || cmd.LocalOnly {
			scope := cmd.ProjectID
			if models.IsAggregateProject(scope) {
				scope = ""
			}
			tasks, err = h.broadcaster.SubscribeTaskView(scope)
		} else if models.IsAggregateProject(cmd.ProjectID) {
			tasks, err = h.broadcaster.Subscribe()
		} else {
			tasks, err = h.broadcaster.SubscribeProject(cmd.ProjectID)
		}
		if err != nil {
			send(liveFrame{Event: "retry", Data: "live subscription unavailable"})
			return
		}
		defer h.broadcaster.Unsubscribe(tasks)
		taskMissed = h.broadcaster.Missed(tasks)
	}
	// The remote hub also carries execution questions from individual projects.
	hubInputs := cmd.LocalOnly && cmd.ProjectID == models.AllProjectsID
	if !cmd.TaskOnly && h.chatBroadcaster != nil && cmd.Op != "account_usage" {
		// Repository tabs can cover multiple copies while Chat belongs to one
		// concrete project. Receive those copies' events and filter below, just
		// as for task events, instead of subscribing to the synthetic tab ID.
		if hubInputs || models.IsSharedProjectID(cmd.ProjectID) || (cmd.AlertBadge && cmd.ProjectID == models.AllProjectsID) {
			chats, err = h.chatBroadcaster.Subscribe()
		} else {
			chats, err = h.chatBroadcaster.SubscribeProject(cmd.ProjectID)
		}
		if err != nil {
			send(liveFrame{Event: "retry", Data: "live subscription unavailable"})
			return
		}
		defer h.chatBroadcaster.Unsubscribe(chats)
		chatMissed = h.chatBroadcaster.Missed(chats)
	}
	// Project events still come through the hub's typed, user-owned imports.
	// Only file events need a task-specific subscription on the owning server.
	var remoteFiles <-chan remote.Frame
	var remoteOverflow func() bool
	server, remoteTask := remoteid.ServerOf(cmd.TaskID)
	if remoteTask && cmd.Op != "account_usage" {
		conn := h.remoteHub().Get(remote.SessionOwner(ctx), server)
		if conn == nil || !h.remoteSignedIn(ctx, server) {
			send(liveFrame{Event: "retry", Data: "remote server unavailable"})
			return
		}
		var stop func()
		remoteFiles, remoteOverflow, stop, err = conn.Subscribe(ctx, map[string]any{"op": "live", "project_id": remoteid.Strip(server, cmd.ProjectID), "task_id": remoteid.Strip(server, cmd.TaskID), "local_only": true})
		if err != nil {
			send(liveFrame{Event: "retry", Data: "remote server unavailable"})
			return
		}
		defer stop()
	}
	if !remoteTask && h.fileChangeBroadcaster != nil && cmd.TaskID != "" && cmd.Op != "account_usage" {
		files, err = h.fileChangeBroadcaster.SubscribeTask(cmd.TaskID)
		if err != nil {
			send(liveFrame{Event: "retry", Data: "live subscription unavailable"})
			return
		}
		defer h.fileChangeBroadcaster.Unsubscribe(files)
		fileMissed = h.fileChangeBroadcaster.Missed(files)
	}
	subscribed := liveFrame{Event: "subscribed"}
	if cmd.TaskState && cmd.changed != nil {
		subscribed.Data = map[string]bool{"task_state": true, "task_recovery": true, "task_queue": tasks != nil}
	}
	if !send(subscribed) {
		return
	}
	if cmd.badgeChanged != nil {
		worker, cancel := context.WithCancel(ctx)
		defer cancel()
		go h.streamAlertBadge(worker, cmd, send)
	}
	var checklistReload chan struct{}
	if watchChecklist && h.taskRepo != nil {
		worker, cancel := context.WithCancel(ctx)
		defer cancel()
		checklistReload = make(chan struct{}, 1)
		go h.streamChecklist(worker, cmd, checklistReload, send)
	}
	if cmd.timingChanged != nil {
		worker, cancel := context.WithCancel(ctx)
		defer cancel()
		go h.streamTaskTiming(worker, cmd, send)
	}
	if cmd.changed != nil {
		worker, cancel := context.WithCancel(ctx)
		defer cancel()
		go h.streamTasks(worker, cmd, send)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-peerLoss:
			select {
			case checklistReload <- struct{}{}:
			default:
			}
			cmd.signalTiming()
			// A peer can lose the deletion while the browser stays connected. Only
			// retire this thread if its authorized owner confirms the task is gone.
			if h.missingLiveTask(ctx, cmd) {
				send(liveFrame{Event: "error", Data: "task_not_found"})
				return
			}
		case <-serversChanged:
			if reloading {
				stale = true
			} else {
				reload()
			}
		case next := <-reloaded:
			// The server change already requested a board refresh. Only repeat it
			// if the shared project's set of copies changed.
			if !maps.Equal(members, next) {
				members = next
				cmd.invalidateTasks("task_scope")
			}
			cmd.signalBadge()
			reloading = false
			if stale {
				stale = false
				reload()
			}
		case <-taskMissed:
			discardLiveBacklog(tasks)
			cmd.signalBadge()
			// The task worker owns recovery. Coalesce losses without changing sort preferences.
			select {
			case cmd.taskLoss <- struct{}{}:
			default:
			}
			if !send(liveFrame{Event: "reconcile"}) {
				return
			}
		case <-chatMissed:
			discardLiveBacklog(chats)
			if !send(liveFrame{Event: "reconcile"}) {
				return
			}
		case <-fileMissed:
			discardLiveBacklog(files)
			if !send(liveFrame{Event: "reconcile"}) {
				return
			}
		case ev, ok := <-tasks:
			if !ok {
				return
			}
			if ev.Type == events.AlertCreated && ev.AudienceOrgID != "" {
				p, ok := models.PrincipalFromContext(h.projectRuntimePrincipalContext(ctx))
				if ok && cmd.AlertBadge && !cmd.LocalOnly && liveOrg(p.OrgID) == ev.AudienceOrgID && (ev.AudienceUserID == "" || ev.AudienceUserID == p.UserID) {
					cmd.signalBadge()
					// No alert fields cross the socket. The list and badge
					// reload under the subscriber's current permissions.
					if !send(liveFrame{Event: string(ev.Type), Data: map[string]string{"project_id": cmd.ProjectID}}) {
						return
					}
				}
				continue
			}
			if ev.Type == events.AgentsChanged && ev.ProjectID == "" {
				// Global agents belong to this instance. Don't relay them to peers.
				if !cmd.LocalOnly && !send(liveFrame{Event: string(ev.Type), Data: struct{}{}}) {
					return
				}
				continue
			}
			if ev.RemoteUserID != "" && (cmd.LocalOnly || ev.RemoteUserID != remote.SessionOwner(ctx)) {
				continue
			}
			if (ev.Type == events.AccountUsageUpdated && cmd.Op != "account_usage") || (models.IsSharedProjectID(cmd.ProjectID) && !members[ev.ProjectID]) {
				continue
			}
			if ev.RemoteUserID == "" && ev.InputAuthorID != "" {
				viewer, _ := models.PrincipalFromContext(ctx)
				ev.OwnInput = viewer.UserID == ev.InputAuthorID
			}
			// Keep status updates visible to all project members. Only the sidebar
			// and the peer relay need the signed-in user's toast preference.
			if ev.Type == events.TaskStatusChanged && models.IsTerminalStatus(models.TaskStatus(ev.Status)) && ev.RemoteUserID == "" && (cmd.AlertBadge || cmd.LocalOnly) && h.alertSvc != nil {
				following, err := h.alertSvc.TaskSubscribed(ctx, ev.TaskID)
				ev.ShowTaskToast = err == nil && following
			}
			if ev.Type == events.MentionToast {
				// Only the active sidebar and authenticated peer relay receive toasts.
				if !cmd.AlertBadge && !cmd.LocalOnly {
					continue
				}
				p, ok := models.PrincipalFromContext(ctx)
				if !ok || p.UserID == "" {
					continue
				}
				if ev.RemoteUserID == "" {
					if ev.MentionRecipient != p.UserID || h.alertSvc == nil {
						continue
					}
					// Recheck access and read the title only on the recipient's stream.
					a, err := h.alertSvc.GetByID(ctx, ev.ProjectID, ev.AlertID)
					if err != nil || a == nil || a.IsRead || a.TaskID == nil || a.Source != "task_mention" {
						continue
					}
					ev.AlertTitle = a.Title
				}
				cmd.signalBadge()
				if !send(liveFrame{Event: string(ev.Type), Data: ev}) {
					return
				}
				continue
			}
			if ev.Type == events.GitActionChanged {
				// Keep the typed event for the delivery-time project visibility check.
				if (cmd.LocalOnly || cmd.TaskID == "" || cmd.TaskID == ev.TaskID) && !send(liveFrame{Event: string(ev.Type), Data: ev}) {
					return
				}
				continue
			}
			if ev.Type == events.ChecklistChanged && !cmd.LocalOnly {
				continue
			}
			if ev.Type == events.AlertCreated || strings.HasPrefix(string(ev.Type), "task_") {
				cmd.signalBadge()
			}
			single := ev.TaskID != "" && (!cmd.paneInspector() || cmd.TaskID == ev.TaskID)
			bulk := ev.Type == events.TaskProjectionChanged && len(ev.TaskIDs) > 0
			if cmd.updates != nil && (single || bulk) && ev.Type != events.TaskFilesChanged && strings.HasPrefix(string(ev.Type), "task_") {
				select {
				case cmd.updates <- ev:
					if ev.Type == events.TaskMerged && cmd.TaskState {
						continue
					}
				default:
					select {
					case cmd.taskLoss <- struct{}{}:
					default:
					}
				}
			} else if !cmd.paneInspector() || ev.TaskID == "" || ev.TaskID == cmd.TaskID {
				cmd.invalidateTasks(string(ev.Type))
			}
			if ev.Type == events.TaskProjectionChanged && !cmd.LocalOnly {
				continue
			}
			frame := liveFrame{Event: string(ev.Type), Data: ev}
			if cmd.ProjectID == ev.ProjectID && ev.TaskID != "" && ev.ExecID != "" &&
				(ev.Type == events.TaskThreadExecutionStarted || ev.Type == events.TaskThreadInputApplied) && cmd.watchesPrompts(ev.TaskID) {
				frame.PromptReference = h.livePromptReference(ctx, ev.ProjectID, ev.TaskID, ev.ExecID)
			}
			if !send(frame) {
				return
			}
		case ev, ok := <-chats:
			if !ok {
				return
			}
			if ev.RemoteUserID != "" && (cmd.LocalOnly || ev.RemoteUserID != remote.SessionOwner(ctx)) {
				continue
			}
			// All-project badge subscriptions need invalidation, not other projects' chat frames.
			if cmd.AlertBadge && !cmd.LocalOnly && cmd.ProjectID == models.AllProjectsID && ev.ProjectID != models.AllProjectsID {
				if ev.Type == events.ChatUserInputRequested || ev.ChangesExecutions() {
					cmd.signalBadge()
				}
				continue
			}
			if hubInputs && ev.ProjectID != models.AllProjectsID && ev.Type != events.ChatUserInputRequested && ev.Type != events.ChatUserInputResolved {
				// Let peers discover project chats without forwarding their transcript.
				if ev.ChangesExecutions() && !send(liveFrame{Event: "execution_change", Data: events.ChatEvent{ActorUserID: ev.ActorUserID, ProjectID: ev.ProjectID}}) {
					return
				}
				continue
			}
			if models.IsSharedProjectID(cmd.ProjectID) && !members[ev.ProjectID] {
				continue
			}
			if ev.Type == events.ChatUserInputRequested || ev.ChangesExecutions() {
				cmd.signalBadge()
			}
			frame := liveFrame{Event: string(ev.Type), Data: ev}
			if !cmd.LocalOnly && cmd.ProjectID == ev.ProjectID && !ev.IsTaskFollowup && ev.ExecID != "" {
				if ev.Type == events.ChatNewMessage && !ev.Queued && cmd.watchesPrompts("") {
					frame.PromptReference = h.livePromptReference(ctx, ev.ProjectID, "", ev.ExecID)
				}
				window := cmd.ChatWindow
				if cmd.chatWindow != nil {
					window = int(cmd.chatWindow.Load())
				}
				if ev.Type == events.ChatResponseDone && window > 0 && window <= chatUIWindowLimitMax {
					readCtx, cancel := context.WithTimeout(ctx, time.Second)
					snapshot, err := h.readChatSnapshot(readCtx, liveCommand{ProjectID: ev.ProjectID, ExecID: ev.ExecID, Mode: "revision", Limit: window})
					cancel()
					if err == nil {
						frame.ChatState, frame.ChatWindow = snapshot.State, window
					}
				}
			}
			if !send(frame) {
				return
			}
		case frame, ok := <-remoteFiles:
			if !ok || remoteOverflow() {
				send(liveFrame{Event: "retry", Data: "remote file stream interrupted"})
				return
			}
			switch frame.Event {
			case "file_modified", "file_deleted", "diff_snapshot":
				var event events.FileChangeEvent
				if json.Unmarshal(frame.Data, &event) != nil {
					continue
				}
				remote.Tag(server, &event)
				if !send(liveFrame{Event: frame.Event, Data: event}) {
					return
				}
			case "reconcile":
				if !send(liveFrame{Event: "reconcile"}) {
					return
				}
			case "error", "retry", "done":
				send(liveFrame{Event: "retry", Data: "remote file stream interrupted"})
				return
			}
			// Ignore project events here: the shared hub already supplies them.
		case ev, ok := <-files:
			if !ok {
				return
			}
			if !send(liveFrame{Event: string(ev.Type), Data: ev}) {
				return
			}
		}
	}
}

// Subscribe before reading persistence, closing the replay/live race. Hub events
// can precede persistence, so never move the delivered byte cursor backwards.
func (h *Handler) streamExecution(ctx context.Context, cmd liveCommand, send func(liveFrame) bool) {
	if server, ok := remoteid.ServerOf(cmd.ExecID); ok {
		h.relayExecution(ctx, server, cmd, send)
		return
	}
	sub, unsubscribe, err := h.executionStreamHub.Subscribe(cmd.ExecID)
	if err != nil {
		send(liveFrame{Event: "retry", Data: "execution subscription unavailable"})
		return
	}
	defer unsubscribe()
	// Do not hold back text while waiting for the question batch. A newer
	// invalidation replaces the pending read, so an old result cannot win.
	inputs := cmd.inputReads.read(cmd.ProjectID, cmd.ExecID)
	deliverInputs := func(state executionInputs) bool {
		inputs = nil
		if state.err != nil {
			return send(liveFrame{Event: "input_unavailable"})
		}
		return sendExecutionInputs(ctx, cmd, state.items, send)
	}
	finish := func(frame liveFrame) {
		if inputs != nil {
			select {
			case <-ctx.Done():
				return
			case state := <-inputs:
				if !deliverInputs(state) {
					return
				}
			}
		}
		send(frame)
	}
	sent := cmd.Offset
	replay := func() bool {
		exec, err := h.execRepo.ReadOutputAfter(ctx, cmd.ExecID, sent)
		if err != nil {
			send(liveFrame{Event: "retry", Data: "execution replay unavailable"})
			return true
		}
		if exec == nil {
			send(liveFrame{Event: "error", Data: "execution not found"})
			return true
		}
		if exec.Total < sent && (exec.Status == models.ExecCompleted || exec.Status == models.ExecCancelled || exec.Status == models.ExecFailed) {
			if !send(liveFrame{Event: "reset", Data: exec.Output, Offset: exec.Total}) {
				return true
			}
			sent = exec.Total
		}
		if exec.Total > sent {
			start := 0
			// Bound frame/queue memory even for very large historical outputs.
			for start < len(exec.Output) {
				end := start + 32*1024
				if end > len(exec.Output) {
					end = len(exec.Output)
				}
				end = clampOffsetToUTF8Boundary(end, exec.Output)
				if !send(liveFrame{Event: "message", Data: exec.Output[start:end], Start: exec.Start + start, Offset: exec.Start + end}) {
					return true
				}
				start = end
				sent = exec.Start + end
			}
		}
		switch exec.Status {
		case models.ExecCompleted, models.ExecCancelled:
			finish(liveFrame{Event: "done", Data: string(exec.Status), Offset: sent})
			return true
		case models.ExecFailed:
			finish(liveFrame{Event: "error", Data: exec.ErrorMessage, Offset: sent})
			return true
		}
		return false
	}
	if replay() {
		return
	}
	var pending events.ExecutionStreamEvent
	var hasPending bool
	for ctx.Err() == nil {
		ev := pending
		if hasPending {
			// Large deltas can keep the next batch pending indefinitely. Give a
			// ready snapshot a turn without overtaking an input invalidation.
			if ev.Type == events.ExecutionStreamDelta && inputs != nil {
				select {
				case state := <-inputs:
					if !deliverInputs(state) {
						return
					}
				default:
				}
			}
			hasPending = false
			pending = events.ExecutionStreamEvent{}
		} else {
			select {
			case <-ctx.Done():
				return
			case state := <-inputs:
				if !deliverInputs(state) {
					return
				}
				continue
			case event, ok := <-sub:
				if !ok {
					// Closed after terminal delivery or overflow. Recover the durable tail.
					if !replay() {
						send(liveFrame{Event: "retry", Data: "execution stream interrupted"})
					}
					return
				}
				ev = event
			}
		}
		if ev.Type == events.ExecutionStreamInputs {
			inputs = cmd.inputReads.read(cmd.ProjectID, cmd.ExecID)
			continue
		}
		if ev.Type == events.ExecutionStreamPersisted && ev.Offset <= sent {
			continue
		}
		if ev.Type != events.ExecutionStreamDelta {
			if replay() {
				return
			}
			// Terminal hub events remain authoritative even if the final
			// status write failed; retain the original error/status contract.
			if ev.Type == events.ExecutionStreamError {
				finish(liveFrame{Event: "error", Data: ev.Error, Offset: sent})
				return
			}
			if ev.Type == events.ExecutionStreamDone {
				status := ev.Status
				if status == "" {
					status = string(models.ExecCompleted)
				}
				finish(liveFrame{Event: "done", Data: status, Offset: sent})
				return
			}
			continue
		}
		if ev.Offset <= sent {
			continue
		}
		start := ev.Offset - len(ev.Delta)
		if start > sent {
			if replay() {
				return
			}
			if start > sent {
				send(liveFrame{Event: "retry", Data: "execution output gap"})
				return
			}
		}
		if ev.Offset <= sent {
			continue
		}
		skip := sent - start
		if skip < 0 || skip > len(ev.Delta) {
			continue
		}
		ev.Delta = ev.Delta[skip:]
		pending, hasPending = batchExecutionDeltas(&ev, sub)
		if !send(liveFrame{Event: "message", Data: ev.Delta, Start: sent, Offset: ev.Offset}) {
			return
		}
		sent = ev.Offset
	}
}

// Only join already queued, contiguous byte ranges. Never wait to fill a frame.
// Return the first event that must be handled separately, in original order.
func batchExecutionDeltas(ev *events.ExecutionStreamEvent, sub <-chan events.ExecutionStreamEvent) (events.ExecutionStreamEvent, bool) {
	var buf strings.Builder
	// This subscription has one reader. Limit work to the queue snapshot so
	// even a continuous producer cannot delay delivery or input snapshots.
	for n := range len(sub) {
		if len(ev.Delta) >= 32*1024 {
			break
		}
		next := <-sub
		if next.Type != events.ExecutionStreamDelta || next.Offset-len(next.Delta) != ev.Offset || len(ev.Delta)+len(next.Delta) > 32*1024 {
			return next, true
		}
		if n == 0 {
			buf.WriteString(ev.Delta)
		}
		buf.WriteString(next.Delta)
		ev.Delta = buf.String()
		ev.Offset = next.Offset
	}
	return events.ExecutionStreamEvent{}, false
}

// Kept with the transport because offsets are UTF-8 byte counts, not JS lengths.
func clampOffsetToUTF8Boundary(offset int, s string) int {
	if offset <= 0 {
		return 0
	}
	if offset >= len(s) {
		return len(s)
	}
	for offset > 0 && !utf8.RuneStart(s[offset]) {
		offset--
	}
	return offset
}

// relayExecution streams a remote execution over the server's hub socket. If
// this reader falls behind, the hub drops the stream and it resumes from the
// last delivered offset, so the remote socket never blocks.
func (h *Handler) relayExecution(ctx context.Context, server string, cmd liveCommand, send func(liveFrame) bool) {
	conn := h.remoteHub().Get(remote.SessionOwner(ctx), server)
	if conn == nil {
		send(liveFrame{Event: "retry", Data: "remote server unavailable"})
		return
	}
	strip := func(id string) string { return remoteid.Strip(server, id) }
	sent := cmd.Offset
	for ctx.Err() == nil {
		frames, overflowed, stop, err := conn.Subscribe(ctx, map[string]any{
			"op": "execution", "project_id": strip(cmd.ProjectID), "task_id": strip(cmd.TaskID),
			"exec_id": strip(cmd.ExecID), "offset": sent, "inputs": cmd.Inputs, "local_only": true,
		})
		if err != nil {
			send(liveFrame{Event: "retry", Data: "remote server unavailable"})
			return
		}
		for f := range frames {
			if f.Event == "subscribed" {
				continue
			}
			if f.Event == "input_snapshot" {
				var items []*events.ChatInputRequestEvent
				if json.Unmarshal(f.Data, &items) != nil {
					stop()
					send(liveFrame{Event: "retry", Data: "remote questions unavailable"})
					return
				}
				for _, item := range items {
					if item == nil || item.ExecID != strip(cmd.ExecID) || item.ProjectID != strip(cmd.ProjectID) {
						stop()
						send(liveFrame{Event: "retry", Data: "invalid remote questions"})
						return
					}
					item.ProjectID = cmd.ProjectID
					item.ExecID = cmd.ExecID
					item.ID = remoteid.ID(server, item.ID)
				}
				if !sendExecutionInputs(ctx, cmd, items, send) {
					stop()
					return
				}
				continue
			}
			var data any
			if len(f.Data) > 0 {
				_ = json.Unmarshal(f.Data, &data)
			}
			if !send(liveFrame{Event: f.Event, Data: data, Start: f.Start, Offset: f.Offset}) {
				stop()
				return
			}
			if f.Offset > sent {
				sent = f.Offset
			}
			if f.Event == "done" || f.Event == "error" || f.Event == "retry" {
				stop()
				return
			}
		}
		stop()
		if !overflowed() {
			send(liveFrame{Event: "retry", Data: "remote stream interrupted"})
			return
		}
	}
}

// Once delivery has a gap, discard the already-buffered stale notifications
// before requesting authoritative state. Bound draining so publishers cannot
// starve recovery by continuing to produce events.
func discardLiveBacklog[T any](events <-chan T) {
	for remaining := len(events); remaining > 0; remaining-- {
		select {
		case <-events:
		default:
			return
		}
	}
}

func liveOrg(id string) string {
	if id == "" {
		return models.DefaultOrgID
	}
	return id
}
