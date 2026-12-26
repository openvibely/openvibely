// Package server provides a reusable bootstrap function that wires and starts
// the full OpenVibely backend (database, repos, services, HTTP routes, background
// workers, and graceful shutdown).  It is consumed by both cmd/server (web/VPS)
// and cmd/desktop (Wails desktop wrapper).
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/machinetype"
	"github.com/openvibely/openvibely/pkg/knowledgecache"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/openvibely/openvibely/internal/agentlibrary"
	"github.com/openvibely/openvibely/internal/agentplugins"
	"github.com/openvibely/openvibely/internal/agentskills"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/buildinfo"
	"github.com/openvibely/openvibely/internal/builtinskills"
	"github.com/openvibely/openvibely/internal/config"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/handler"
	"github.com/openvibely/openvibely/internal/lifecycle"
	"github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/memory"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/pageplugins"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/persistence/sqlite"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/update"
	"github.com/openvibely/openvibely/pkg/agenttools"
	"github.com/openvibely/openvibely/pkg/gitidentity"

	_ "github.com/openvibely/openvibely/docs" // Swagger docs
)

// Instance holds a running server's state so callers can inspect the bound
// address and trigger graceful shutdown.
type Instance struct {
	// BoundAddr is the address the HTTP server is listening on (e.g. "127.0.0.1:54321").
	BoundAddr string
	// BaseURL is the full http:// URL including scheme and bound address.
	BaseURL string
	// Shutdown gracefully stops all background services, the HTTP server, and the DB.
	// It is safe to call multiple times.
	Shutdown          func()
	ShutdownRequested <-chan struct{}
	UpdateCoordinator *update.Coordinator
}

var (
	openPersistence = func(cfg *config.Config, broadcaster *events.Broadcaster) (persistence.Backend, error) {
		switch cfg.DatabaseDriver {
		case config.DatabaseDriverSQLite:
			return sqlite.Open(cfg.DatabasePath, broadcaster)
		default:
			return nil, fmt.Errorf("unsupported DATABASE_DRIVER %q (supported: %s)", cfg.DatabaseDriver, config.DatabaseDriverSQLite)
		}
	}
	loadAutomationConfirmationSecret = service.LoadOrCreateAutomationConfirmationSecret
)

func migrateLegacyStorage(cfg *config.Config) error {
	if cfg == nil || os.Getenv("OPENVIBELY_DISABLE_LEGACY_STORAGE_MIGRATION") != "" {
		return nil
	}
	if os.Getenv("OPENVIBELY_APP_DATA_DIR") != "" {
		return nil
	}
	if os.Getenv("DATABASE_PATH") == "" {
		if err := migrateLegacyDatabaseFiles(cfg.DatabasePath); err != nil {
			return err
		}
	}
	if os.Getenv("PROJECT_REPO_ROOT") == "" {
		if err := migrateLegacyRepoRoot(cfg.ProjectRepoRoot); err != nil {
			return err
		}
	}
	if err := migrateLegacyDirectory("uploads", filepath.Join(cfg.AppDataDir, "uploads")); err != nil {
		return err
	}
	return nil
}

func migrateLegacyDatabaseFiles(databasePath string) error {
	if strings.TrimSpace(databasePath) == "" {
		return nil
	}
	targetAbs, err := filepath.Abs(databasePath)
	if err != nil {
		return fmt.Errorf("resolving database path: %w", err)
	}
	legacyAbs, err := firstExistingLegacyPath("openvibely.db", targetAbs)
	if err != nil {
		return err
	}
	if legacyAbs == "" {
		return nil
	}
	if info, err := os.Stat(targetAbs); err == nil {
		if info.IsDir() {
			return fmt.Errorf("target database path %s exists and is a directory", targetAbs)
		}
		if info.Size() > 0 && isSQLiteDatabaseFile(targetAbs) {
			applog.Infof("[storage] skipped legacy database migration from %s because target database already exists at %s", legacyAbs, targetAbs)
			return nil
		}
		applog.Infof("[storage] migrating legacy database from %s over empty or invalid target database at %s", legacyAbs, targetAbs)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("checking target database path %s: %w", targetAbs, err)
	}
	if err := os.MkdirAll(filepath.Dir(targetAbs), 0o755); err != nil {
		return fmt.Errorf("creating database directory %s: %w", filepath.Dir(targetAbs), err)
	}
	for _, suffix := range databaseFileSuffixes() {
		if err := backupExistingPath(targetAbs + suffix); err != nil {
			return err
		}
	}
	for _, suffix := range databaseFileSuffixes() {
		from := legacyAbs + suffix
		to := targetAbs + suffix
		if _, err := os.Stat(from); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return fmt.Errorf("checking legacy database file %s: %w", from, err)
		}
		if err := moveOrCopyPath(from, to); err != nil {
			return fmt.Errorf("moving legacy database file %s to %s: %w", from, to, err)
		}
		applog.Infof("[storage] moved legacy database file %s to %s", from, to)
	}
	return nil
}

func migrateLegacyRepoRoot(projectRepoRoot string) error {
	return migrateLegacyDirectory("repos", projectRepoRoot)
}

func migrateLegacyDirectory(name, targetPath string) error {
	if strings.TrimSpace(targetPath) == "" {
		return nil
	}
	targetAbs, err := filepath.Abs(targetPath)
	if err != nil {
		return fmt.Errorf("resolving %s target: %w", name, err)
	}
	legacyAbs, err := firstExistingLegacyPath(name, targetAbs)
	if err != nil {
		return err
	}
	if legacyAbs == "" {
		return nil
	}
	info, err := os.Stat(legacyAbs)
	if err != nil {
		return fmt.Errorf("checking legacy %s %s: %w", name, legacyAbs, err)
	}
	if !info.IsDir() {
		return nil
	}
	if targetInfo, err := os.Stat(targetAbs); err == nil {
		if !targetInfo.IsDir() {
			return fmt.Errorf("target %s path %s exists and is not a directory", name, targetAbs)
		}
		empty, emptyErr := isDirEmpty(targetAbs)
		if emptyErr != nil {
			return fmt.Errorf("checking target %s directory %s: %w", name, targetAbs, emptyErr)
		}
		if !empty {
			applog.Infof("[storage] skipped legacy %s migration from %s because target already exists at %s", name, legacyAbs, targetAbs)
			return nil
		}
		applog.Infof("[storage] migrating legacy %s from %s over empty target at %s", name, legacyAbs, targetAbs)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("checking target %s path %s: %w", name, targetAbs, err)
	}
	if err := os.MkdirAll(filepath.Dir(targetAbs), 0o755); err != nil {
		return fmt.Errorf("creating %s parent %s: %w", name, filepath.Dir(targetAbs), err)
	}
	if err := backupExistingPath(targetAbs); err != nil {
		return err
	}
	if err := moveOrCopyPath(legacyAbs, targetAbs); err != nil {
		return fmt.Errorf("moving legacy %s %s to %s: %w", name, legacyAbs, targetAbs, err)
	}
	applog.Infof("[storage] moved legacy %s %s to %s", name, legacyAbs, targetAbs)
	return nil
}

func databaseFileSuffixes() []string {
	return []string{"", "-wal", "-shm", "-journal"}
}

func firstExistingLegacyPath(name, targetAbs string) (string, error) {
	seen := map[string]bool{}
	for _, base := range legacyStorageSearchDirs() {
		candidate, err := filepath.Abs(filepath.Join(base, name))
		if err != nil {
			return "", fmt.Errorf("resolving legacy path %s: %w", filepath.Join(base, name), err)
		}
		if candidate == targetAbs || seen[candidate] {
			continue
		}
		seen[candidate] = true
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("checking legacy path %s: %w", candidate, err)
		}
	}
	return "", nil
}

func legacyStorageSearchDirs() []string {
	dirs := []string{"."}
	if exe, err := os.Executable(); err == nil && exe != "" {
		dirs = append(dirs, filepath.Dir(exe), filepath.Dir(filepath.Dir(exe)))
	}
	return dirs
}

func backupExistingPath(path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("checking target path %s: %w", path, err)
	}
	backup := path + ".pre-appdata-migration-backup"
	for i := 1; ; i++ {
		candidate := backup
		if i > 1 {
			candidate = fmt.Sprintf("%s.%d", backup, i)
		}
		if _, err := os.Stat(candidate); os.IsNotExist(err) {
			if err := os.Rename(path, candidate); err != nil {
				return fmt.Errorf("backing up existing target path %s to %s: %w", path, candidate, err)
			}
			applog.Infof("[storage] backed up existing target path %s to %s", path, candidate)
			return nil
		} else if err != nil {
			return fmt.Errorf("checking backup path %s: %w", candidate, err)
		}
	}
}

func isDirEmpty(path string) (bool, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return false, err
	}
	return len(entries) == 0, nil
}

func isSQLiteDatabaseFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	header := make([]byte, 16)
	if _, err := io.ReadFull(f, header); err != nil {
		return false
	}
	return string(header) == "SQLite format 3\x00"
}

func moveOrCopyPath(from, to string) error {
	if err := os.Rename(from, to); err == nil {
		return nil
	} else if !isCrossDeviceRename(err) {
		return err
	}
	info, err := os.Stat(from)
	if err != nil {
		return err
	}
	if info.IsDir() {
		if err := copyDir(from, to); err != nil {
			return err
		}
		return os.RemoveAll(from)
	}
	if err := copyFile(from, to, info.Mode()); err != nil {
		return err
	}
	return os.Remove(from)
}

func isCrossDeviceRename(err error) bool {
	if err == nil {
		return false
	}
	// os.Rename wraps the OS error in *os.LinkError. Match the code so
	// Windows' ERROR_NOT_SAME_DEVICE works regardless of the system language.
	return errors.Is(err, crossDeviceRenameError) || strings.Contains(strings.ToLower(err.Error()), "cross-device")
}

func copyFile(from, to string, mode os.FileMode) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(to)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(to)
		return closeErr
	}
	return nil
}

func copyDir(from, to string) error {
	return filepath.WalkDir(from, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		dest := filepath.Join(to, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(dest, info.Mode())
		}
		return copyFile(path, dest, info.Mode())
	})
}

func requestLoggerConfig(output io.Writer) middleware.RequestLoggerConfig {
	if output == nil {
		output = os.Stdout
	}
	return middleware.RequestLoggerConfig{
		HandleError:  true,
		LogLatency:   true,
		LogMethod:    true,
		LogURIPath:   true,
		LogStatus:    true,
		LogRequestID: true,
		LogError:     true,
		LogValuesFunc: func(c echo.Context, values middleware.RequestLoggerValues) error {
			failed := values.Error != nil || values.Status >= http.StatusBadRequest
			contentType, _, _ := strings.Cut(c.Response().Header().Get(echo.HeaderContentType), ";")
			streaming := strings.EqualFold(strings.TrimSpace(contentType), "text/event-stream") || values.Status == http.StatusSwitchingProtocols
			// Stream duration measures connection lifetime, not response slowness.
			if !failed && (values.Latency < time.Second || streaming) {
				return nil
			}
			_, err := fmt.Fprintf(output, "%s method=%s path=%s status=%d failed=%t latency=%s request_id=%s\n",
				time.Now().Format(time.RFC3339), values.Method, values.URIPath, values.Status, failed, values.Latency, values.RequestID)
			return err
		},
	}
}

func configureMethodOverride(e *echo.Echo) {
	authProtocolPaths := map[string]struct{}{
		"/login": {}, "/logout": {}, "/auth/me": {}, "/auth/sso/start": {},
		"/auth/sso/callback": {}, "/logged-out": {},
	}
	e.Pre(middleware.MethodOverrideWithConfig(middleware.MethodOverrideConfig{
		Skipper: func(c echo.Context) bool {
			_, skip := authProtocolPaths[c.Request().URL.Path]
			return skip
		},
	}))
}

func desktopUpdateProtectedPaths(cfg *config.Config) ([]string, error) {
	paths := []string{cfg.AppDataDir, cfg.DatabasePath, cfg.ProjectRepoRoot}
	if cfg.Mode == config.ModeDesktop {
		paths = append(paths, config.DesktopConfigFilePath())
		if pluginRoot := strings.TrimSpace(os.Getenv("OPENVIBELY_PLUGIN_ROOT")); pluginRoot != "" {
			paths = append(paths, pluginRoot)
		}
	}
	if keyFile := strings.TrimSpace(cfg.UpdatePublicKeyFile); keyFile != "" {
		paths = append(paths, keyFile)
	}
	resolved := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		absolute = filepath.Clean(absolute)
		if _, exists := seen[absolute]; exists {
			continue
		}
		seen[absolute] = struct{}{}
		resolved = append(resolved, absolute)
	}
	return resolved, nil
}

type updateCoordinatorStarter interface {
	StartRecovery(context.Context)
	StartChecks(context.Context)
}

type updateCoordinatorCheckStopper interface {
	StopChecks()
}

func syncBuiltinSkills(ctx context.Context, store persistence.OrganizationStore, root string) error {
	if err := builtinskills.SyncTo(root); err != nil {
		return err
	}
	// Reuse the installation inventory used by managed remote discovery.
	inventory, ok := store.(interface {
		ManagedRemoteOrganizations(context.Context) ([]string, error)
	})
	if !ok {
		return nil
	}
	ids, err := inventory.ManagedRemoteOrganizations(persistence.WithServerMaintenance(ctx))
	if err != nil {
		return err
	}
	var syncErr error
	for _, id := range ids {
		if id == models.DefaultOrgID {
			continue
		}
		files := service.AgentFileRoots(persistence.WithMaintenanceOrg(ctx, id), root, "")
		syncErr = errors.Join(syncErr, builtinskills.SyncStandaloneTo(files.Global))
	}
	return syncErr
}

func createMCPStartupAlert(projectRepo persistence.ProjectStore, alertSvc *service.AlertService, mcpErr error) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	alertCtx, alertCancel := context.WithTimeout(ctx, 5*time.Second)
	defer alertCancel()
	projects, projectErr := projectRepo.List(alertCtx)
	if projectErr != nil {
		applog.Infof("warning: could not load project for MCP startup alert: %v", projectErr)
	} else if len(projects) > 0 {
		a := &models.Alert{
			ProjectID: projects[0].ID,
			Type:      models.AlertCustom,
			Severity:  models.SeverityError,
			Title:     "Plugin MCP startup warning",
			Message:   mcpErr.Error(),
		}
		if alertErr := alertSvc.Create(alertCtx, a); alertErr != nil {
			applog.Infof("warning: failed to create MCP startup alert: %v", alertErr)
		}
	}
}

func newUpdateDrain(updateTracker *update.WorkTracker, workerRepo persistence.WorkerStore) *update.DrainManager {
	updateDrain := update.NewDrainManager(
		updateTracker.Active,
		func() int {
			total, _ := workerRepo.CountQueuedWork(persistence.WithServerMaintenance(context.Background()))
			return total
		},
		2*time.Second,
		time.Now,
	)
	updateDrain.SetWorkTracker(updateTracker)
	return updateDrain
}

func startUpdateCoordinator(ctx context.Context, coordinator updateCoordinatorStarter) {
	coordinator.StartRecovery(ctx)
	coordinator.StartChecks(ctx)
}

func stopUpdateCoordinatorChecks(coordinator updateCoordinatorStarter) {
	if stopper, ok := coordinator.(updateCoordinatorCheckStopper); ok {
		stopper.StopChecks()
	}
}

var defaultGuestHTTPClient = func() (*http.Client, error) {
	return customauth.NewHTTPClient(10*time.Second, false), nil
}

// Options supplies optional integrations before HTTP serving starts.
type Options struct {
	// GuestHTTPClient overrides guest issuance and catalog discovery transport.
	GuestHTTPClient     *http.Client
	ProjectFolderPicker handler.ProjectFolderPicker
	DesktopFileSaver    handler.DesktopFileSaver
}

// Start wires the full OpenVibely backend and starts serving HTTP on cfg.Port.
// It blocks until the HTTP listener is bound and background services are started,
// then returns an Instance with the bound address and a shutdown handle.
//
// The caller is responsible for calling Instance.Shutdown when done, or
// listening for OS signals and calling it from a signal handler.
func Start(ctx context.Context, cfg *config.Config, options ...Options) (*Instance, error) {
	guestSetupDisabled := strings.EqualFold(strings.TrimSpace(os.Getenv("OPENVIBELY_DISABLE_GUEST_SETUP")), "true")
	_, workspaceCredential := managedinference.WorkspaceCredential()
	allowGuest := !guestSetupDisabled && cfg.AuthMode != auth.AuthModeHostedSSO && workspaceCredential == ""
	var guestClient *http.Client
	for _, option := range options {
		if option.GuestHTTPClient != nil {
			guestClient = option.GuestHTTPClient
		}
	}
	if allowGuest && guestClient == nil {
		var err error
		guestClient, err = defaultGuestHTTPClient()
		if err != nil {
			return nil, err
		}
	}
	startupPhase := time.Now()
	logStartupPhase := func(name string) {
		applog.Infof("[startup] %s elapsed=%s", name, time.Since(startupPhase))
		startupPhase = time.Now()
	}

	go machinetype.Local()
	if cfg == nil {
		return nil, fmt.Errorf("config is nil")
	}
	stopProfiling, err := startProfiling(os.Getenv("OPENVIBELY_PPROF_PORT"))
	if err != nil {
		return nil, err
	}
	profilingStarted := false
	defer func() {
		if !profilingStarted {
			stopProfiling()
		}
	}()
	cfg.NormalizeForMode()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	gitRuntime, err := gitidentity.Prepare(filepath.Join(cfg.AppDataDir, "runtime", "git"))
	if err != nil {
		return nil, err
	}
	if cfg.AuthMode != auth.AuthModeHostedSSO {
		if err := config.ValidateAppBaseURL(os.Getenv("APP_BASE_URL")); err != nil {
			applog.Infof("warning: %v", err)
		}
	}

	authCfg := auth.Config{
		Enabled:       cfg.AuthMode == auth.AuthModeLocal,
		Username:      cfg.AuthUsername,
		Password:      cfg.AuthPassword,
		SessionSecret: cfg.AuthSessionSecret,
		SessionTTL:    cfg.AuthSessionTTL,
	}
	if err := authCfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid auth configuration: %w", err)
	}
	var hostedSSOClient *auth.HostedSSOClient
	if cfg.AuthMode == auth.AuthModeHostedSSO {
		hostedSSOClient = auth.NewHostedSSOClient(
			cfg.HostedSSOControlURL,
			cfg.HostedSSOInstanceID,
			cfg.AppBaseURL+"/auth/sso/callback",
		)
	}

	if err := migrateLegacyStorage(cfg); err != nil {
		return nil, err
	}

	uploadsPath := filepath.Join(cfg.AppDataDir, "uploads")
	handler.SetUploadsDir(uploadsPath)

	// Event broadcasters for real-time UI updates
	broadcaster := events.NewBroadcasterWithLimit(cfg.LiveLimits.LiveSubscriptions)
	chatBroadcaster := events.NewChatBroadcasterWithLimit(cfg.LiveLimits.LiveSubscriptions)
	fileChangeBroadcaster := events.NewFileChangeBroadcasterWithLimit(cfg.LiveLimits.LiveSubscriptions)
	executionStreamHub := events.NewExecutionStreamHubWithLimit(cfg.LiveLimits.ExecutionSubscriptions)

	logStartupPhase("configuration")
	// Database
	backend, err := openPersistence(cfg, broadcaster)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize database: %w", err)
	}
	closeDatabase := func() { _ = backend.Close() }
	applog.Infof("database initialized")
	databaseSchema, err := backend.SchemaVersion(ctx)
	if err != nil {
		closeDatabase()
		return nil, fmt.Errorf("reading database schema version: %w", err)
	}

	logStartupPhase("database")
	// Stores
	localStores := backend.Stores()
	alertUploads, _ := localStores.ChannelConnections.(persistence.AlertUploads)
	if alertUploads != nil {
		alertUploads.SetAlertUploads(uploadsPath)
	}
	remoteHub := &remote.Hub{OnTask: broadcaster.Publish, OnChat: chatBroadcaster.Publish}
	stores := remote.Wrap(localStores, &remote.Router{Hub: remoteHub})
	remoteExecutor := &remote.Executor{
		Stores:     localStores,
		Projects:   authz.NewProjectStore(localStores.Projects, &authz.Authorizer{Store: localStores.ProjectAccess}),
		Authorizer: &authz.Authorizer{Store: localStores.ProjectAccess},
	}
	organizationSvc := service.NewOrganizationService(stores.Organizations, authCfg.SessionSecret)
	if err := organizationSvc.ConfigureTrustedProxies(cfg.AuthTrustedProxies); err != nil {
		closeDatabase()
		return nil, err
	}
	bootstrapUsername, bootstrapPassword := "", ""
	if cfg.AuthMode == auth.AuthModeLocal {
		bootstrapUsername, bootstrapPassword = authCfg.Username, authCfg.Password
	}
	bootstrap := organizationSvc.Bootstrap
	if cfg.AuthMode == auth.AuthModeHostedSSO || cfg.UpdateMode == buildinfo.ModeHosted {
		bootstrap = organizationSvc.BootstrapAccounts
	}
	if err := bootstrap(ctx, bootstrapUsername, bootstrapPassword, authCfg.Enabled || cfg.AuthMode == auth.AuthModeHostedSSO); err != nil {
		closeDatabase()
		return nil, fmt.Errorf("initialize organization: %w", err)
	}
	projectAccessSvc := service.NewProjectAccessService(stores.ProjectAccess)
	projectRepo := authz.NewProjectStore(stores.Projects, &authz.Authorizer{Store: stores.ProjectAccess})
	taskRepo := stores.Tasks
	taskGoalRepo := stores.TaskGoals
	llmConfigRepo := stores.LLMConfigs
	maintenanceCtx := persistence.WithServerMaintenance(context.Background())
	if presence, listErr := llmConfigRepo.OAuthProviderPresence(maintenanceCtx); listErr != nil {
		applog.Infof("warning: unable to check OAuth model configuration for APP_BASE_URL validation: %v", listErr)
	} else {
		logStartupOAuthWarnings(cfg.AppBaseURL, presence, os.Getenv)
	}
	execRepo := stores.Executions
	scheduleRepo := stores.Schedules
	workerRepo := stores.Workers
	attachmentRepo := stores.Attachments
	chatAttachmentRepo := stores.ChatAttachments
	agentRepo := stores.Agents
	alertRepo := stores.Alerts
	taskCommitStatRepo := stores.TaskCommitStats
	automationRepo := stores.Automations
	upcomingRepo := stores.Upcoming

	// Services
	llmSvc := service.NewLLMService(llmConfigRepo, execRepo, taskRepo, projectRepo, scheduleRepo, attachmentRepo)
	llmSvc.ProjectComputerService().SetAttachmentDirectory(uploadsPath)
	oauthRefreshSvc := service.NewOAuthRefreshService(localStores.LLMConfigs, nil)
	oauthRefreshSvc.SetAnthropicIdentityResolver(service.ResolveAnthropicOAuthIdentity)
	llmSvc.SetTaskCommitStatRepo(taskCommitStatRepo)
	llmSvc.SetExecutionStreamHub(executionStreamHub)

	maxWorkers, _ := workerRepo.GetMaxWorkers(context.Background())
	workerSvc := service.NewWorkerService(llmSvc, maxWorkers, projectRepo)
	workerSvc.SetRunAuthorization(localStores.RunIdentities, localStores.Organizations, localStores.ProjectAccess, cfg.AuthMode == auth.AuthModeDisabled)
	workerSvc.SetTaskRepo(taskRepo)
	workerSvc.SetLLMConfigRepo(llmConfigRepo)
	workerSvc.SetExecutionRepo(execRepo)
	workerSvc.SetAutomationRepo(automationRepo)
	updateTracker := update.NewWorkTracker()
	updateDrain := newUpdateDrain(updateTracker, workerRepo)
	if err := updateDrain.SetPersistence(filepath.Join(cfg.AppDataDir, "update-drain.json")); err != nil {
		closeDatabase()
		return nil, fmt.Errorf("restoring update drain: %w", err)
	}
	workerSvc.SetUpdateWorkTracker(updateTracker)
	llmSvc.SetUpdateWorkTracker(updateTracker)
	local := &localBackend{worker: workerSvc}
	if err := local.configure(context.Background(), cfg.Mode, stores.Settings); err != nil {
		closeDatabase()
		return nil, fmt.Errorf("loading local services setting: %w", err)
	}
	workerSvc.SetAdmissionGate(func() bool { return updateDrain.Admit() && local.Enabled() })
	updateTracker.SetAdmissionGate(local.Enabled)
	local.active = func() int { return updateTracker.Active().Total() }
	updateKeys, err := update.DecodePublicKeys(buildinfo.ReleaseKeyID, buildinfo.ReleasePublicKey, cfg.UpdatePublicKeyFile)
	if err != nil {
		closeDatabase()
		return nil, fmt.Errorf("loading update trust root: %w", err)
	}
	currentBuild := buildinfo.Current(cfg.BuildArtifact)
	currentBuild.Artifact = cfg.BuildArtifact
	updateClient := update.NewClient(update.ClientConfig{
		ServiceURL: cfg.UpdateServiceURL,
		Channel:    cfg.UpdateChannel,
		StatePath:  filepath.Join(cfg.AppDataDir, "update-state.json"),
		PublicKeys: updateKeys,
	})
	current := update.CurrentBuild{Build: currentBuild, Distribution: cfg.Distribution}
	var updateInstaller update.Installer
	var binaryUpdateInstaller *update.BinaryInstaller
	shutdownRequested := make(chan struct{}, 1)
	var hostedUpdateController *update.HostedController
	switch {
	case cfg.BuildArtifact == buildinfo.ArtifactBinary && cfg.ManagedUpdateError == "":
		executable, execErr := os.Executable()
		if execErr != nil {
			closeDatabase()
			return nil, fmt.Errorf("resolving update executable: %w", execErr)
		}
		workingDirectory, workdirErr := os.Getwd()
		if workdirErr != nil {
			closeDatabase()
			return nil, fmt.Errorf("resolving update working directory: %w", workdirErr)
		}
		binaryUpdateInstaller = &update.BinaryInstaller{Client: updateClient, Current: current, Executable: executable, Arguments: append([]string(nil), os.Args...), WorkingDirectory: workingDirectory, Shutdown: func() {
			select {
			case shutdownRequested <- struct{}{}:
			default:
			}
		}}
		updateInstaller = binaryUpdateInstaller
	case cfg.UpdateMode == buildinfo.ModeDockerAgent && cfg.ManagedUpdateError == "":
		agentAPI, apiErr := update.NewAgentHTTPClient(cfg.DockerAgentURL, cfg.DockerAgentToken, nil)
		if apiErr != nil {
			closeDatabase()
			return nil, fmt.Errorf("configuring Docker update agent: %w", apiErr)
		}
		dockerInstaller := &update.DockerAgentInstaller{API: agentAPI, Client: updateClient, Current: current, Drain: updateDrain, StatePath: filepath.Join(cfg.AppDataDir, "docker-update-request.json")}
		if err := dockerInstaller.Load(); err != nil {
			closeDatabase()
			return nil, fmt.Errorf("restoring Docker update request: %w", err)
		}
		updateInstaller = dockerInstaller
	case cfg.UpdateMode == buildinfo.ModeHosted:
		agentAPI, apiErr := update.NewAgentHTTPClient(cfg.HostedSSOControlURL, cfg.HostedAgentToken, nil)
		if apiErr != nil {
			closeDatabase()
			return nil, fmt.Errorf("configuring Hosted update controller: %w", apiErr)
		}
		hostedUpdateController = update.NewHostedController(agentAPI, updateDrain, current, filepath.Join(cfg.AppDataDir, "hosted-update.json"))
		if err := hostedUpdateController.Restore(); err != nil {
			closeDatabase()
			return nil, fmt.Errorf("restoring Hosted update controller: %w", err)
		}
	}
	updateCoordinator := update.NewCoordinator(
		updateClient,
		current,
		cfg.UpdateChannel,
		updateDrain,
		updateInstaller,
		cfg.UpdateMode == buildinfo.ModeDockerManual,
		cfg.ManagedUpdateError,
		workerSvc.ResumeDispatch,
	)
	updateCoordinator.SetUpdateNotificationsEnabled(!cfg.DisableUpdateNotifications)
	protectedDataPaths, protectedPathsErr := desktopUpdateProtectedPaths(cfg)
	if protectedPathsErr != nil {
		closeDatabase()
		return nil, fmt.Errorf("resolving desktop update data boundaries: %w", protectedPathsErr)
	}
	updateCoordinator.SetProtectedDataPaths(protectedDataPaths)
	if hostedUpdateController != nil {
		updateCoordinator.SetManagedStateProvider(hostedUpdateController.Lifecycle)
	}
	if err := updateCoordinator.SetPersistence(filepath.Join(cfg.AppDataDir, "update-coordinator.json")); err != nil {
		closeDatabase()
		return nil, fmt.Errorf("restoring update coordinator: %w", err)
	}

	projectSvc := service.NewProjectService(projectRepo)
	projectSvc.RegisterProjectSelectionCacheInvalidator(projectAccessSvc)
	projectSvc.SetProjectComputerService(llmSvc.ProjectComputerService())
	taskGoalSvc := service.NewTaskGoalService(taskGoalRepo, taskRepo, broadcaster)
	taskGoalSvc.SetProjectAuthorization(projectAccessSvc, cfg.AuthMode == auth.AuthModeDisabled)
	taskSvc := service.NewTaskService(taskRepo, attachmentRepo, workerSvc)
	for _, store := range []any{localStores.Tasks, localStores.Automations, localStores.PagePlugins} {
		if owner, ok := store.(interface{ SetThumbnailCanceler(func(...string)) }); ok {
			owner.SetThumbnailCanceler(taskSvc.CancelVideoThumbnails)
		}
	}
	projectSvc.SetTaskService(taskSvc)
	taskSvc.SetDeletionUploadsDir(filepath.Join(cfg.AppDataDir, "uploads"))
	taskSvc.SetAgentRepo(agentRepo)
	taskSvc.SetTaskGoalService(taskGoalSvc)
	llmSvc.SetTaskGoalService(taskGoalSvc)
	workerSvc.SetTaskGoalService(taskGoalSvc)
	schedulerSvc := service.NewSchedulerService(scheduleRepo, taskRepo, workerSvc)
	schedulerSvc.SetUpdateWorkTracker(updateTracker)
	schedulerSvc.SetAutomationRepo(automationRepo)
	automationDispatcher := service.NewAutomationDispatcher(automationRepo, taskRepo, workerSvc)
	automationDispatcher.SetUpdateWorkTracker(updateTracker)
	automationReconciler := service.NewAutomationReconciler(automationRepo, execRepo, workerSvc)
	automationReconciler.SetUpdateWorkTracker(updateTracker)
	alertSvc := service.NewAlertService(alertRepo, broadcaster)
	automationReconciler.SetAlertService(alertSvc)
	automationRegistry := service.NewAutomationAdapterRegistry()
	automationRegistrationSvc := service.NewAutomationRegistrationService(automationRepo, automationRegistry)
	automationGraphSvc := service.NewAutomationGraphService(automationRepo)
	llmSvc.SetAutomationRegistrationService(automationRegistrationSvc)
	llmSvc.SetAutomationRepo(automationRepo)
	upcomingSvc := service.NewUpcomingService(upcomingRepo)
	upcomingSvc.SetProjectAuthorization(projectAccessSvc, cfg.AuthMode == auth.AuthModeDisabled)
	insightsRepo := stores.Insights
	insightsSvc := service.NewInsightsService(insightsRepo, taskRepo, projectRepo, llmConfigRepo)
	insightsSvc.SetProjectAuthorization(projectAccessSvc, cfg.AuthMode == auth.AuthModeDisabled)
	insightsSvc.SetLLMService(llmSvc)
	upcomingSvc.SetProjectRepo(projectRepo)
	upcomingSvc.SetTaskCommitStatRepo(taskCommitStatRepo)
	upcomingSvc.SetLLMService(llmSvc)
	upcomingSvc.SetLLMConfigRepo(llmConfigRepo)

	llmSvc.SetUpcomingService(upcomingSvc)
	llmSvc.SetAlertService(alertSvc)
	llmSvc.SetTaskService(taskSvc)
	llmSvc.SetThreadInputRepo(stores.ThreadInputs)
	llmSvc.SetOpenAIAsyncToolCallStore(stores.OpenAIAsyncToolCalls)
	usageAnalyticsSvc := service.NewUsageAnalyticsService(stores.Usage, llmConfigRepo)
	usageAnalyticsSvc.SetProjectAuthorization(projectAccessSvc, stores.Organizations, cfg.AuthMode == auth.AuthModeDisabled)
	llmSvc.SetBroadcaster(broadcaster)

	// Code review comments
	reviewCommentRepo := stores.ReviewComments

	// Telegram user authorization
	telegramAuthRepo := stores.TelegramAuth

	// Telegram user project persistence
	telegramUserProjectRepo := stores.TelegramUserProjects
	slackUserProjectRepo := stores.SlackUserProjects
	slackTaskContextRepo := stores.SlackTaskContexts
	slackAuthRepo := stores.SlackAuth
	emailAuthRepo := stores.EmailAuth
	emailTaskContextRepo := stores.EmailTaskContexts
	emailSenderProjectRepo := stores.EmailSenderProjects
	discordAuthRepo := stores.DiscordAuth
	discordTaskContextRepo := stores.DiscordTaskContexts
	discordUserProjectRepo := stores.DiscordUserProjects
	xAuthRepo := stores.XAuth
	xTaskContextRepo := stores.XTaskContexts
	channelTargetRepo := stores.ChannelTargets

	settingsRepo := stores.Settings
	// Legacy singleton integrations and the installation secret use the original settings store.
	startupSettingsCtx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	accountUsageMonitor := service.NewAccountUsageMonitor(usageAnalyticsSvc, settingsRepo, projectRepo, alertSvc)
	// Usage scheduling is independent of credential refresh.
	automationDraftSvc := service.NewAutomationDraftService(automationRepo, automationRegistry)
	automationCapabilitySvc := service.NewAutomationCapabilitySnapshotBuilder(projectRepo, agentRepo, taskRepo, settingsRepo)
	automationCapabilitySvc.SetLLMConfigRepository(llmConfigRepo)
	automationDraftSvc.SetCapabilitySnapshotBuilder(automationCapabilitySvc)
	automationSaveValidator := service.NewAutomationSaveValidator(automationRegistry, automationDraftSvc)
	automationSaveValidator.SetAgentRepository(agentRepo)
	automationCompiler := service.NewAutomationCompiler(automationRepo, taskSvc, taskRepo, scheduleRepo, automationSaveValidator)
	automationCompiler.SetAgentRepository(agentRepo)
	automationLifecycleSvc := service.NewAutomationLifecycleService(automationRepo, scheduleRepo, taskSvc)
	automationConfirmationSecret, confirmationSecretErr := loadAutomationConfirmationSecret(startupSettingsCtx, settingsRepo)
	if confirmationSecretErr != nil {
		closeDatabase()
		return nil, fmt.Errorf("initializing automation confirmation secret: %w", confirmationSecretErr)
	}
	automationConfirmationSvc := service.NewAutomationConfirmationService(automationRepo, execRepo, automationConfirmationSecret)
	taskPullRequestRepo := stores.TaskPullRequests
	githubPRFeedbackRepo := stores.GitHubPRFeedback
	githubAuthRepo := stores.GitHubAuth
	automationCapabilitySvc.SetGitHubAuthRepository(githubAuthRepo)
	automationSaveValidator.SetCapabilityDependencies(projectRepo, settingsRepo, githubAuthRepo)
	webhookRepo := stores.Webhooks

	// Seed Slack settings from env when provided (useful for bootstrapping local setup).
	if cfg.SlackClientID != "" {
		_ = settingsRepo.Set(startupSettingsCtx, service.SlackSettingClientID, cfg.SlackClientID)
	}
	if cfg.SlackClientSecret != "" {
		_ = settingsRepo.Set(startupSettingsCtx, service.SlackSettingClientSecret, cfg.SlackClientSecret)
	}
	if cfg.SlackAppToken != "" {
		_ = settingsRepo.Set(startupSettingsCtx, service.SlackSettingAppToken, cfg.SlackAppToken)
	}
	if cfg.SlackBotToken != "" {
		_ = settingsRepo.Set(startupSettingsCtx, service.SlackSettingBotTokenOverride, cfg.SlackBotToken)
		_ = settingsRepo.Set(startupSettingsCtx, service.SlackSettingBotTokenSource, service.SlackBotTokenSourceManual)
	}
	if val, _ := settingsRepo.Get(startupSettingsCtx, service.SlackSettingBotTokenSource); val == "" {
		_ = settingsRepo.Set(startupSettingsCtx, service.SlackSettingBotTokenSource, service.SlackBotTokenSourceOAuth)
	}
	if val, _ := settingsRepo.Get(startupSettingsCtx, service.SlackSettingSendResponses); val == "" {
		_ = settingsRepo.Set(startupSettingsCtx, service.SlackSettingSendResponses, "true")
	}
	if cfg.DiscordToken != "" {
		_ = settingsRepo.Set(startupSettingsCtx, service.DiscordSettingBotToken, cfg.DiscordToken)
	}
	if val, _ := settingsRepo.Get(startupSettingsCtx, service.DiscordSettingSendResponses); val == "" {
		_ = settingsRepo.Set(startupSettingsCtx, service.DiscordSettingSendResponses, "true")
	}

	githubSvc := service.NewGitHubService(
		settingsRepo,
		cfg.GitHubAppID,
		cfg.GitHubAppSlug,
		cfg.GitHubAppPrivateKey,
		cfg.ProjectRepoRoot,
	)
	githubSvc.SetGitRuntime(gitRuntime)
	githubSvc.SetCredentialAuthorization(stores.Organizations, cfg.AuthMode == auth.AuthModeDisabled)
	githubSvc.SetPersonalConnections(stores.GitHubConnections)
	agentplugins.SetGitContextResolver(githubSvc.GitContext)
	githubSvc.SetGitRunIdentities(localStores.RunIdentities)
	llmSvc.SetGitCredentials(githubSvc)
	projectSvc.SetManagedProjectRepoResolver(githubSvc)
	automationExternalStateSvc := service.NewAutomationExternalStateService(automationRepo, taskPullRequestRepo, projectRepo, githubSvc)
	automationLiveViewTracker := service.NewAutomationLiveViewTracker()
	automationReconciler.SetAutomationExternalStateService(automationExternalStateSvc)
	automationReconciler.SetAutomationLiveViewTracker(automationLiveViewTracker)
	automationSaveValidator.SetGitHubConnectionProvider(githubSvc)
	automationCapabilitySvc.SetGitHubConnectionProvider(githubSvc)
	llmSvc.SetGitHubIssueRuntimeProvider(githubSvc)
	llmSvc.SetGitHubAuthRepo(githubAuthRepo)
	llmSvc.SetTaskPullRequestRepo(taskPullRequestRepo)
	llmSvc.SetGitHubPRFeedbackRepo(githubPRFeedbackRepo)
	slackSvc := service.NewSlackService(
		settingsRepo,
		projectRepo,
		llmConfigRepo,
		taskRepo,
		execRepo,
		scheduleRepo,
		taskSvc,
		llmSvc,
		workerSvc,
		slackUserProjectRepo,
		slackTaskContextRepo,
		slackAuthRepo,
	)
	slackSvc.SetUploadsDir(uploadsPath)
	slackSvc.SetChatAttachmentRepo(chatAttachmentRepo)
	slackSvc.SetChatBroadcaster(chatBroadcaster)
	slackSvc.SetExecutionStreamHub(executionStreamHub)
	slackSvc.SetAlertService(alertSvc)
	slackSvc.SetTaskGoalService(taskGoalSvc)
	slackSvc.SetUpcomingService(upcomingSvc)
	slackSvc.SetThreadInputRepo(stores.ThreadInputs)
	slackSvc.SetUsageAnalyticsService(usageAnalyticsSvc)
	slackSvc.SetSlackInboundReceiptRepo(stores.SlackInboundReceipts)
	slackSvc.SetAgentRepo(agentRepo)
	emailSvc := service.NewEmailService(settingsRepo, projectRepo, llmConfigRepo, taskRepo, execRepo, scheduleRepo, taskSvc, llmSvc, workerSvc, emailAuthRepo, emailTaskContextRepo)
	automationDraftSvc.SetPublicationTargets(channelTargetRepo)
	channelMessageRouter := service.NewChannelMessageRouter(channelTargetRepo, settingsRepo)
	githubSvc.SetChannelMessageRouter(channelMessageRouter)
	channelManager := channel.NewManager(8, stores.ChannelConnections)
	channelMessageRouter.ConfigureConnections(stores.ChannelConnections, channelManager, stores.ChannelConnections.Authorize)
	channelMessageRouter.SetIssueAutomations(automationRepo)
	alertSvc.SetChannelMessageRouter(channelMessageRouter)
	channelMessageRouter.SetProjectAuthorization(projectAccessSvc, cfg.AuthMode == auth.AuthModeDisabled)
	inventory, inventoryErr := stores.ChannelConnections.Desired(persistence.WithServerMaintenance(ctx))
	existingMail := inventoryErr != nil
	for _, connection := range inventory {
		if connection.CredentialRef == "channel_mailboxes" {
			existingMail = true
			break
		}
	}
	mailKey, keyErr := privateGrantKey(cfg.AppDataDir, "mail-grant.key", existingMail)
	if keyErr != nil {
		applog.Infof("[Email] Cannot open mailbox key. Check or restore mail-grant.key in the app data directory.")
	}
	channelMessageRouter.OpenNative(emailSvc, githubSvc, mailKey)
	xSvc := service.NewXService(settingsRepo, projectRepo, llmConfigRepo, taskRepo, execRepo, scheduleRepo, taskSvc)
	xSvc.SetCredentialAuthorization(workerSvc)
	xSvc.SetRepositories(xAuthRepo, xTaskContextRepo, stores.ThreadInputs)
	llmSvc.SetChannelMessageRouter(channelMessageRouter)
	channelMessageRouter.SetSlackService(slackSvc)
	channelMessageRouter.SetSlackAuthStore(slackAuthRepo)
	channelMessageRouter.SetTelegramAuthStore(telegramAuthRepo)
	channelMessageRouter.SetEmailService(emailSvc)
	channelMessageRouter.SetEmailAuthStore(emailAuthRepo)
	slackSvc.SetChannelMessageRouter(channelMessageRouter)
	emailSvc.SetChannelMessageRouter(channelMessageRouter)
	emailSvc.SetUploadsDir(uploadsPath)
	emailSvc.SetChatAttachmentRepo(chatAttachmentRepo)
	emailSvc.SetChatBroadcaster(chatBroadcaster)
	emailSvc.SetExecutionStreamHub(executionStreamHub)
	emailSvc.SetThreadInputRepo(stores.ThreadInputs)
	emailSvc.SetEmailInboundReceiptRepo(stores.EmailInboundReceipts)
	emailSvc.SetAgentRepo(agentRepo)
	discordSvc := service.NewDiscordService(
		settingsRepo,
		projectRepo,
		llmConfigRepo,
		taskRepo,
		execRepo,
		scheduleRepo,
		taskSvc,
		llmSvc,
		workerSvc,
		discordAuthRepo,
		discordTaskContextRepo,
	)
	discordSvc.SetUploadsDir(uploadsPath)
	discordSvc.SetChatAttachmentRepo(chatAttachmentRepo)
	discordSvc.SetChatBroadcaster(chatBroadcaster)
	discordSvc.SetExecutionStreamHub(executionStreamHub)
	discordSvc.SetAlertService(alertSvc)
	discordSvc.SetTaskGoalService(taskGoalSvc)
	discordSvc.SetUpcomingService(upcomingSvc)
	discordSvc.SetThreadInputRepo(stores.ThreadInputs)
	discordSvc.SetUsageAnalyticsService(usageAnalyticsSvc)
	discordSvc.SetAgentRepo(agentRepo)
	discordSvc.SetChannelMessageRouter(channelMessageRouter)
	discordSvc.SetDiscordUserProjectRepo(discordUserProjectRepo)
	channelMessageRouter.SetDiscordService(discordSvc)
	channelMessageRouter.SetDiscordAuthStore(discordAuthRepo)

	// Git worktree service for task isolation
	worktreeSvc := service.NewWorktreeService(taskRepo, projectRepo, settingsRepo)
	llmSvc.SetWorktreeService(worktreeSvc)
	worktreeSvc.SetLLMService(llmSvc)
	worktreeSvc.SetSyncCredentials(githubSvc)
	worktreeSvc.SetGitWorker(workerSvc)
	worktreeSvc.SetTaskGoalService(taskGoalSvc)
	taskGoalSvc.SetGoalAchievedHandler(worktreeSvc.AutoMergeOnGoalAchieved)
	schedulerSvc.SetWorktreeService(worktreeSvc)

	// Lifecycle runner: dispatches route_task/before_run/after_complete hook
	// slots around normal task execution. Scheduled agent maintenance uses the
	// existing task scheduler, not a second lifecycle scheduler.
	lifecycleRepo := stores.Lifecycle
	mutationRepo := stores.AgentMutations

	// Installation-wide discovery must narrow to one organization before
	// reconciling system agents and binding them to a project's schedules.
	projectMaintenance := func(id string) (context.Context, bool) {
		access, err := localStores.ProjectAccess.Get(maintenanceCtx, id)
		if err != nil || access == nil || access.OrgID == "" {
			applog.Infof("[maintenance] missing organization for project %s: %v", id, err)
			return nil, false
		}
		return persistence.WithMaintenanceOrg(maintenanceCtx, access.OrgID), true
	}
	// Auto-memory subsystem. Each project stores managed memory under its configured
	// local repo path; Memory Curator lifecycle hooks select and update task-turn
	// memory, while this service owns storage setup and scheduled consolidation tasks.
	memoryResolver, mrErr := memory.NewPathResolver("", "")
	if mrErr != nil {
		applog.Infof("[memory] path resolver init failed (memory subsystem disabled): %v", mrErr)
	}
	var memorySvc *service.MemoryService
	if memoryResolver != nil {
		memoryStore := memory.NewFileStore(memoryResolver)
		memorySvc = service.NewMemoryService(taskRepo, scheduleRepo, agentRepo, projectRepo, memoryStore, memoryResolver)
		memorySvc.SetLifecycleRepo(lifecycleRepo)
		if err := memorySvc.EnsureGlobalAgents(maintenanceCtx); err != nil {
			applog.Infof("[memory] ensure global system agents: %v", err)
		}
		// Seed per-project memory state for any existing projects. The visible
		// scheduled task is reconciled even for the default project before it has a
		// local repo_path; repo-local memory files remain strict and are prepared only
		// when a project has a configured local repository.
		if existing, lerr := projectRepo.List(maintenanceCtx); lerr == nil {
			for _, p := range existing {
				projectCtx, ok := projectMaintenance(p.ID)
				if !ok {
					continue
				}
				if err := memorySvc.EnsureProjectSchedules(projectCtx, p.ID); err != nil {
					applog.Infof("[memory] ensure project schedule %s: %v", p.ID, err)
				}
				if strings.TrimSpace(p.RepoPath) == "" {
					continue
				}
				if err := memorySvc.EnsureProject(projectCtx, p.ID); err != nil {
					applog.Infof("[memory] ensure project %s: %v", p.ID, err)
				}
			}
		}
		applog.Infof("[memory] repo-local memory enabled")
	}
	globalSkillRoot := cfg.AppDataDir
	if err := syncBuiltinSkills(ctx, localStores.Organizations, globalSkillRoot); err != nil {
		applog.Infof("warning: failed to sync built-in lifecycle skills: %v", err)
	}
	if err := agentskills.EnsureAgentsRoot(globalSkillRoot); err != nil {
		applog.Infof("warning: failed to ensure agents root at %s: %v", globalSkillRoot, err)
	}
	if err := agentskills.EnsureSkillsRoot(globalSkillRoot); err != nil {
		applog.Infof("warning: failed to ensure skills root at %s: %v", globalSkillRoot, err)
	}
	llmHookInvoker := lifecycle.NewLLMHookInvoker(llmSvc, agentRepo, llmConfigRepo)
	skillResolver := service.NewCatalogSkillResolver(agentRepo, workerSvc.CurrentLifecycleCatalog, globalSkillRoot, func(ctx context.Context, projectID string) string {
		return service.ProjectSkillRootForResolver(ctx, projectRepo, projectID)
	})
	lifecycleRunner := lifecycle.NewRunner(lifecycleRepo, llmHookInvoker, skillResolver)
	lifecycleRunner.SetExecutionChangedObserver(func(_ context.Context, projectID string, exec models.LifecycleExecution) {
		if broadcaster == nil {
			return
		}
		broadcaster.Publish(events.TaskEvent{
			Type:      events.TaskLifecycleExecutionChanged,
			ProjectID: projectID,
			TaskID:    exec.TaskID,
			ExecID:    exec.ID,
			Status:    string(exec.Status),
		})
	})
	workerSvc.SetLifecycleRunner(lifecycleRunner)
	workerSvc.SetLifecycleSkillRoot(globalSkillRoot)
	// Give the LLM service the same root used for global skill catalog and
	// skill mutation writes.
	llmSvc.SetGlobalSkillRoot(globalSkillRoot)
	llmSvc.SetLifecycleRepo(lifecycleRepo)
	mutationRecorderFactory := func(t models.Task) agentlibrary.MutationRecorder {
		return agentlibrary.NewRepoRecorder(mutationRepo, agentlibrary.MutationActor{
			TaskID:    t.ID,
			TaskRunID: t.ID,
			ProjectID: t.ProjectID,
		})
	}
	llmSvc.SetLifecycleMutationRecorderFactory(mutationRecorderFactory)
	workerSvc.SetLifecycleAgentRepo(agentRepo)
	workerSvc.SetLifecycleRepo(lifecycleRepo)
	workerSvc.SetLifecycleMutationRecorderFactory(mutationRecorderFactory)
	agentLibraryMaintenanceSvc := service.NewAgentLibraryMaintenanceService(taskRepo, scheduleRepo, agentRepo)
	agentLibraryMaintenanceSvc.SetLifecycleRepo(lifecycleRepo)
	agentLibraryMaintenanceSvc.SetAgentsRootPath(globalSkillRoot)
	workerSvc.SetAgentRootSyncService(agentLibraryMaintenanceSvc)
	slackSvc.SetProjectCreationServices(projectSvc, githubSvc, memorySvc, agentLibraryMaintenanceSvc)
	emailSvc.SetProjectCreationServices(projectSvc, githubSvc, memorySvc, agentLibraryMaintenanceSvc)
	discordSvc.SetProjectCreationServices(projectSvc, githubSvc, memorySvc, agentLibraryMaintenanceSvc)
	if err := agentLibraryMaintenanceSvc.EnsureGlobalAgents(maintenanceCtx); err != nil {
		applog.Infof("[agent-library] ensure global system agents: %v", err)
	}
	if err := agentLibraryMaintenanceSvc.SyncRootDeclarations(persistence.WithMaintenanceOrg(maintenanceCtx, models.DefaultOrgID), ""); err != nil {
		applog.Infof("[agent-library] sync root declarations: %v", err)
	}
	if existing, lerr := projectRepo.List(maintenanceCtx); lerr == nil {
		for _, p := range existing {
			projectCtx, ok := projectMaintenance(p.ID)
			if !ok {
				continue
			}
			if err := agentLibraryMaintenanceSvc.EnsureProject(projectCtx, p.ID); err != nil {
				applog.Infof("[agent-library] ensure project %s: %v", p.ID, err)
			}
		}
	}
	applog.Infof("[lifecycle] runner wired with catalog/tools root=%s", globalSkillRoot)
	// Telegram Bot (optional - starts if token is configured via env or saved in DB)
	telegramToken := cfg.TelegramToken
	if telegramToken == "" {
		// Fall back to token saved via Settings page
		if dbToken, getErr := settingsRepo.Get(startupSettingsCtx, service.TelegramSettingBotToken); getErr == nil && dbToken != "" {
			telegramToken = dbToken
		}
	}
	var telegramSvc *service.TelegramService
	if telegramToken != "" {
		var tErr error
		telegramSvc, tErr = service.NewTelegramService(
			telegramToken,
			taskSvc,
			projectRepo,
			llmConfigRepo,
			taskRepo,
			execRepo,
			scheduleRepo,
			chatAttachmentRepo,
			llmSvc,
			workerSvc,
		)
		if tErr != nil {
			applog.Infof("warning: failed to initialize telegram bot: %v", tErr)
		} else {
			telegramSvc.SetTelegramAuthRepo(telegramAuthRepo)
			telegramSvc.SetTelegramUserProjectRepo(telegramUserProjectRepo)
			telegramSvc.SetSettingsRepo(settingsRepo)
			telegramSvc.SetAlertService(alertSvc)
			telegramSvc.SetTaskGoalService(taskGoalSvc)
			telegramSvc.SetUpcomingService(upcomingSvc)
			telegramSvc.SetThreadInputRepo(stores.ThreadInputs)
			telegramSvc.SetUsageAnalyticsService(usageAnalyticsSvc)
			telegramSvc.SetChannelMessageRouter(channelMessageRouter)
			telegramSvc.SetProjectCreationServices(projectSvc, githubSvc, memorySvc, agentLibraryMaintenanceSvc)
			channelMessageRouter.SetTelegramService(telegramSvc)
			applog.Infof("telegram bot initialized")
		}
	} else {
		applog.Infof("telegram bot disabled (no token configured)")
	}

	// Validate project repo paths exist on disk (catches ephemeral path loss after container restart)
	if missing := projectSvc.ValidateRepoPaths(maintenanceCtx); len(missing) > 0 {
		applog.Infof("WARNING: %d project(s) have missing repo paths — tasks using these projects will fail until repos are restored. Ensure PROJECT_REPO_ROOT is on a persistent volume (e.g. /data/repos).", len(missing))
	}

	if err := worktreeSvc.RecoverGitActions(maintenanceCtx); err != nil {
		applog.Infof("recover Git actions: %v", err)
	}
	// Reset any tasks orphaned in 'running' state from a previous crash, then
	// terminalize their pre-restart running executions. No task workers survive a
	// process restart, so any non-chat execution still marked running is stale.
	if count, resetErr := taskRepo.ResetOrphanedRunning(context.Background()); resetErr != nil {
		applog.Infof("warning: failed to reset orphaned running tasks: %v", resetErr)
	} else if count > 0 {
		applog.Infof("reset %d orphaned running tasks to pending", count)
	}
	if recovered, recoverErr := execRepo.RecoverPreRestartRunningTaskExecutions(context.Background()); recoverErr != nil {
		applog.Infof("warning: failed to recover interrupted task-thread executions: %v", recoverErr)
	} else if recovered > 0 {
		applog.Infof("recovered %d interrupted task-thread execution(s)", recovered)
	}
	if recovered, recoverErr := execRepo.RecoverStaleRunningTaskExecutions(persistence.WithServerMaintenance(context.Background())); recoverErr != nil {
		applog.Infof("warning: failed to recover stale running task executions: %v", recoverErr)
	} else if recovered > 0 {
		applog.Infof("recovered %d stale running task execution(s)", recovered)
	}

	// Clean up orphaned attachment files
	if count, cleanErr := attachmentRepo.CleanupOrphanedFiles(persistence.WithServerMaintenance(context.Background()), filepath.Join(cfg.AppDataDir, "uploads")); cleanErr != nil {
		applog.Infof("warning: failed to cleanup orphaned attachments: %v", cleanErr)
	} else if count > 0 {
		applog.Infof("cleaned up %d orphaned attachment files", count)
	}

	// Clean up orphaned chat attachment files
	if count, cleanErr := chatAttachmentRepo.CleanupOrphanedFiles(persistence.WithServerMaintenance(context.Background()), filepath.Join(cfg.AppDataDir, "uploads")); cleanErr != nil {
		applog.Infof("warning: failed to cleanup orphaned chat attachments: %v", cleanErr)
	} else if count > 0 {
		applog.Infof("cleaned up %d orphaned chat attachment files", count)
	}

	workDir, wdErr := os.Getwd()
	if wdErr != nil || workDir == "" {
		workDir = "."
	}
	logStartupPhase("services")
	mcpBootCtx, mcpBootCancel := context.WithTimeout(context.Background(), 45*time.Second)
	if mcpErr := agentplugins.EnsureInstalledPluginMCPRunning(mcpBootCtx, workDir); mcpErr != nil {
		applog.Infof("warning: persistent plugin MCP startup incomplete: %v", mcpErr)
		createMCPStartupAlert(projectRepo, alertSvc, mcpErr)
	}
	mcpBootCancel()
	logStartupPhase("installed plugin servers")

	// Start background services
	srvCtx, srvCancel := context.WithCancel(ctx)
	if alertUploads != nil {
		go func() {
			tick := time.NewTicker(15 * time.Minute)
			defer tick.Stop()
			for {
				if err := alertUploads.SweepAlertUploads(srvCtx); err != nil && srvCtx.Err() == nil {
					applog.Infof("warning: alert attachment cleanup failed: %v", err)
				}
				select {
				case <-srvCtx.Done():
					return
				case <-tick.C:
				}
			}
		}()
	}
	guestBootstrap := false
	if bootstrap, ok := localStores.LLMConfigs.(interface {
		BootstrapManagedProvider(context.Context, bool) error
	}); ok {
		if err := bootstrap.BootstrapManagedProvider(persistence.WithMaintenanceOrg(srvCtx, models.DefaultOrgID), allowGuest); err != nil {
			applog.Infof("OpenVibely provider setup: %v", err)
		} else {
			guestBootstrap = allowGuest
		}
	}

	sharedAccountUsage := usageAnalyticsSvc.EnableSharedAccountUsage(srvCtx, func(org string) {
		broadcaster.Publish(events.TaskEvent{Type: events.AccountUsageUpdated, AudienceOrgID: org})
	}, accountUsageMonitor.EvaluateSnapshot)
	var hostedPendingStore *auth.PendingStore
	if cfg.AuthMode == auth.AuthModeHostedSSO {
		hostedPendingStore = auth.NewPendingStore(srvCtx, time.Now)
	}

	backend.StartMaintenance(srvCtx)
	updateDrain.StartExpirySupervisor(srvCtx)
	workerSvc.Start(srvCtx)
	startUpdateCoordinator(srvCtx, updateCoordinator)
	if hostedUpdateController != nil {
		hostedUpdateController.Start(srvCtx)
	}

	// HTTP Server
	e := echo.New()
	e.HideBanner = true
	e.Use(middleware.RequestLoggerWithConfig(requestLoggerConfig(nil)))
	e.Use(middleware.Recover())

	// Handle PUT/PATCH/DELETE via form _method field, except on exact
	// authentication protocol routes where the original method is security-sensitive.
	configureMethodOverride(e)

	// Prevent browser from serving cached HTMX partials when a full page is needed
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.Response().Header().Set("Vary", "HX-Request")
			if c.Request().Header.Get("HX-Request") == "true" {
				c.Response().Header().Set("Cache-Control", "no-store")
			}
			return next(c)
		}
	})

	h := handler.New(
		projectSvc, taskSvc, llmSvc, workerSvc, schedulerSvc, alertSvc, upcomingSvc, insightsSvc,
		llmConfigRepo, taskRepo, scheduleRepo, execRepo, workerRepo, attachmentRepo, chatAttachmentRepo, projectRepo, settingsRepo, broadcaster, telegramSvc,
		handler.RuntimeStores{
			ThreadInputs:      stores.ThreadInputs,
			Usage:             stores.Usage,
			SkillAnalytics:    stores.SkillAnalytics,
			TaskCommitStats:   taskCommitStatRepo,
			ChatInputRequests: stores.ChatInputRequests,
		},
	)
	pagePluginRoot := os.Getenv("OPENVIBELY_PAGE_PLUGIN_ROOT")
	if pagePluginRoot == "" {
		pagePluginRoot = filepath.Join(cfg.AppDataDir, "page-plugins")
	}
	pagePluginMgr := pageplugins.NewManager(stores.PagePlugins, pagePluginRoot)
	h.SetPagePlugins(pagePluginMgr)
	for _, option := range options {
		h.SetDesktopFileSaver(option.DesktopFileSaver)
		if option.ProjectFolderPicker != nil {
			h.SetProjectFolderPicker(option.ProjectFolderPicker)
		}
	}
	h.SetUsageAnalyticsService(usageAnalyticsSvc)
	var guestFirstAttempt <-chan struct{}
	if guestBootstrap {
		guestFirstAttempt = service.StartManagedGuest(persistence.WithMaintenanceOrg(srvCtx, models.DefaultOrgID), localStores.LLMConfigs, guestClient, func() {
			usageAnalyticsSvc.SyncSharedAccountUsage()
			broadcaster.Publish(events.TaskEvent{Type: events.AccountUsageUpdated, AudienceOrgID: models.DefaultOrgID})
		})
	}
	h.SetLiveLimits(cfg.LiveLimits)
	h.SetChatBroadcaster(chatBroadcaster)
	h.SetExecutionStreamHub(executionStreamHub)
	h.SetTaskGoalService(taskGoalSvc)
	h.SetAutomationServices(automationGraphSvc, automationRegistrationSvc)
	h.SetAutomationExternalStateService(automationExternalStateSvc)
	h.SetAutomationLiveViewTracker(automationLiveViewTracker)
	h.SetAutomationBuilderServices(automationDraftSvc, automationCapabilitySvc, automationSaveValidator, automationCompiler, automationConfirmationSvc, automationLifecycleSvc)
	workerSvc.SetAfterCompleteRuntimeToolProvider(h.GoalAgentAfterCompleteRuntimeTools)
	workerSvc.SetHookToolProvider(h.CustomHookRuntimeTools)
	h.SetFileChangeBroadcaster(fileChangeBroadcaster)
	h.SetTelegramAuthRepo(telegramAuthRepo)
	h.SetTelegramUserProjectRepo(telegramUserProjectRepo)
	h.SetSlackAuthRepo(slackAuthRepo)
	h.SetEmailAuthRepo(emailAuthRepo)
	h.SetEmailTaskContextRepo(emailTaskContextRepo)
	h.SetEmailService(emailSvc)
	h.SetSlackTaskContextRepo(slackTaskContextRepo)
	h.SetDiscordAuthRepo(discordAuthRepo)
	h.SetDiscordTaskContextRepo(discordTaskContextRepo)
	h.SetXRepositories(xAuthRepo, xTaskContextRepo)
	h.SetReviewCommentRepo(reviewCommentRepo)
	h.SetWorktreeService(worktreeSvc)
	h.SetAgentRepo(agentRepo)
	h.SetLifecycleRepo(lifecycleRepo)
	h.SetAgentSkillRoot(globalSkillRoot)
	h.SetAgentLibraryMaintenanceService(agentLibraryMaintenanceSvc)
	h.SetTaskPullRequestRepo(taskPullRequestRepo)
	h.SetGitHubPRFeedbackRepo(githubPRFeedbackRepo)
	h.SetGitHubAuthRepo(githubAuthRepo)
	h.SetGitHubService(githubSvc)
	h.SetPersonalGitHubService(githubSvc)
	h.SetSlackService(slackSvc)
	h.SetDiscordService(discordSvc)
	h.SetChannelMessageRouter(channelMessageRouter)
	h.SetChannelTargetRepo(channelTargetRepo)
	slackSvc.SetQueuedTurnPromoter(h.PromoteQueuedChatInput)
	slackSvc.SetQueuedTaskThreadPromoter(h.PromoteQueuedTaskThreadInput)
	slackSvc.SetChannelChatRunner(h.StartChannelChatRun)
	slackSvc.SetChannelTaskRunner(h.StartChannelTaskRun)
	emailSvc.SetQueuedTurnPromoter(h.PromoteQueuedChatInput)
	emailSvc.SetChannelChatRunner(h.StartChannelChatRun)
	emailSvc.SetEmailSenderProjectRepo(emailSenderProjectRepo)
	discordSvc.SetQueuedTurnPromoter(h.PromoteQueuedChatInput)
	discordSvc.SetQueuedTaskThreadPromoter(h.PromoteQueuedTaskThreadInput)
	discordSvc.SetChannelChatRunner(h.StartChannelChatRun)
	discordSvc.SetChannelTaskRunner(h.StartChannelTaskRun)
	xSvc.SetRuntime(agentRepo, chatBroadcaster, executionStreamHub, h.StartChannelChatRun, h.StartChannelTaskRun, h.PromoteQueuedChatInput, h.PromoteQueuedTaskThreadInput, channelMessageRouter)

	if telegramSvc != nil {
		telegramSvc.SetChannelMessageRouter(channelMessageRouter)
		channelMessageRouter.SetTelegramService(telegramSvc)
		telegramSvc.SetQueuedTurnPromoter(h.PromoteQueuedChatInput)
		telegramSvc.SetQueuedTaskThreadPromoter(h.PromoteQueuedTaskThreadInput)
		telegramSvc.SetChannelChatRunner(h.StartChannelChatRun)
		telegramSvc.SetChannelTaskRunner(h.StartChannelTaskRun)
		telegramSvc.SetChatBroadcaster(chatBroadcaster)
		telegramSvc.SetExecutionStreamHub(executionStreamHub)
		telegramSvc.SetAgentRepo(agentRepo)
	}
	h.SetLocalServicesGate(local.Enabled)
	local.resumeWork = func() { h.RecoverQueuedInputs(srvCtx) }
	slackSvc.SetStartGate(local.Enabled)
	emailSvc.SetStartGate(local.Enabled)
	discordSvc.SetStartGate(local.Enabled)
	xSvc.SetStartGate(local.Enabled)
	// Bind listener explicitly so we know the actual port before serving.
	addr := fmt.Sprintf(":%s", cfg.Port)
	ln, listenErr := net.Listen("tcp", addr)
	if listenErr != nil {
		srvCancel()
		sharedAccountUsage.Stop()
		stopUpdateCoordinatorChecks(updateCoordinator)
		closeDatabase()
		return nil, fmt.Errorf("failed to listen on %s: %w", addr, listenErr)
	}

	boundAddr := ln.Addr().String()

	// Derive a usable base URL.
	host, port, _ := net.SplitHostPort(boundAddr)
	if host == "" || host == "::" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	baseURL := fmt.Sprintf("http://%s:%s", host, port)

	if db, ok := localStores.ChannelConnections.(persistence.XStore); ok {
		if cfg.AuthMode == auth.AuthModeDisabled {
			if err := db.XBindLocalSenders(srvCtx); err != nil {
				applog.Infof("[X] warning: could not bind existing senders to the local user: %v", err)
			}
		}
		accounts := service.OpenXAccounts(srvCtx, db, xSvc, xCallbackURL(cfg, baseURL), func(existing bool) (string, error) {
			return xGrantKey(cfg.AppDataDir, existing)
		}, nil)
		h.SetXAccounts(accounts)
		if problem := accounts.SetupProblem(); problem != "" {
			applog.Infof("[X] %s", problem)
		} else {
			accounts.SetAlertService(alertSvc)
			go accounts.RunDisabledCleanup(srvCtx)
			oauthRefreshSvc.RegisterChannel(accounts.RefreshGrants)
		}
		go func() {
			tick := time.NewTicker(15 * time.Second)
			defer tick.Stop()
			for {
				select {
				case <-srvCtx.Done():
					return
				case <-tick.C:
					if local.Enabled() {
						_ = channelMessageRouter.RunDeliveryPass(srvCtx)
					}
				}
			}
		}()
	}
	if telegramSvc != nil {
		telegramSvc.SetStartGate(local.Enabled)
	}
	local.resumeServices = func() {
		if err := channelMessageRouter.ReloadConnections(persistence.WithServerMaintenance(srvCtx)); err != nil {
			applog.Infof("warning: channel runtime reload failed")
		}

		if err := slackSvc.Start(); err != nil {
			applog.Infof("warning: failed to start Slack: %v", err)
		}
		if err := emailSvc.Start(); err != nil {
			applog.Infof("warning: failed to start Email: %v", err)
		}
		if err := discordSvc.Start(); err != nil {
			applog.Infof("warning: failed to start Discord: %v", err)
		}
		h.StartDynamicLocalChannels()
	}
	local.startServices = func() {
		automationReconciler.Start(srvCtx)
		automationDispatcher.Start(srvCtx)
		local.resumeServices()
	}
	local.stopServices = func() {
		_ = channelManager.Reload(nil)
		automationDispatcher.Stop()
		automationReconciler.Stop()
		slackSvc.Stop()
		emailSvc.Stop()
		discordSvc.Stop()
		h.StopDynamicLocalChannels()
	}

	h.SetWebhookRepo(webhookRepo)
	if memorySvc != nil {
		h.SetMemoryService(memorySvc)
	}
	h.SetLocalRepoPathEnabled(cfg.EnableLocalRepoPath)
	h.SetDesktopMode(cfg.Mode == config.ModeDesktop)
	h.SetAppBaseURL(cfg.AppBaseURL)
	h.SetAuthMode(cfg.AuthMode)
	h.SetSystemHealth(currentBuild, cfg.UpdateMode, cfg.Distribution, cfg.HostedAgentToken, cfg.DockerAgentToken, databaseSchema, updateDrain)
	h.SetManagedUpdateError(cfg.ManagedUpdateError)
	h.SetUpdateCoordinator(updateCoordinator)
	h.SetUpdateWorkTracker(updateTracker)
	h.SetAuthConfig(authCfg)
	if cfg.AuthMode == auth.AuthModeHostedSSO {
		h.SetHostedSSO(hostedSSOClient, hostedPendingStore, cfg.HostedSSOKey, cfg.HostedSSOInstanceID, cfg.AppBaseURL)
	}
	h.SetOrganizationService(organizationSvc)
	h.SetProjectAccessService(projectAccessSvc)
	h.SetRemote(remoteHub, remoteExecutor)
	h.StartRemoteRestore(srvCtx)
	h.StartManagedRemotes(srvCtx)
	h.SetRunIdentityStore(stores.RunIdentities)
	e.Use(h.AuthMiddleware())
	llmSvc.SetAgentRepo(agentRepo)
	llmSvc.SetFileChangeBroadcaster(fileChangeBroadcaster)
	llmSvc.SetSlackService(slackSvc)
	llmSvc.SetDiscordService(discordSvc)
	if telegramSvc != nil {
		llmSvc.SetTelegramService(telegramSvc)
	}
	go func() {
		for {
			select {
			case <-srvCtx.Done():
				return
			case <-updateDrain.Reopened():
				workerSvc.ResumeDispatch()
				h.RecoverQueuedInputs(srvCtx)
			}
		}
	}()
	h.RecoverExpiredInputEdits(srvCtx)
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-srvCtx.Done():
				return
			case <-ticker.C:
				h.RecoverExpiredInputEdits(srvCtx)
			}
		}
	}()
	h.RecoverQueuedInputs(context.Background())
	// Start scheduler scans only after durable queued Chat and task-thread inputs
	// have been offered for promotion. Repository admission guards remain authoritative
	// if recovery and a later scan overlap.
	local.ctx, local.scheduler = srvCtx, schedulerSvc
	h.SetLocalBackendController(local)
	local.start()
	h.RegisterRoutes(e)

	// Give the initial free connection a short splash-screen head start. Offline
	// startup remains usable and the same attempt continues in the background.
	if guestFirstAttempt != nil {
		timer := time.NewTimer(750 * time.Millisecond)
		select {
		case <-guestFirstAttempt:
		case <-timer.C:
		case <-srvCtx.Done():
		}
		timer.Stop()
	}
	// Handler initialization must finish wiring the broadcaster before maintenance.
	llmSvc.ProjectComputerService().StartIdleMaintenance(persistence.WithServerMaintenance(srvCtx))
	sharedAccountUsage.Start()
	oauthRefreshSvc.SetAfterRefresh(h.RefreshProviderCatalogs)
	oauthRefreshSvc.Start(srvCtx)
	applog.Infof("starting server on %s", boundAddr)

	h.SetComputerDesktopBackendURL(baseURL)
	if cfg.Mode == config.ModeDesktop {
		h.SetDesktopInvitationBaseURL(baseURL)
	}
	if binaryUpdateInstaller != nil {
		binaryUpdateInstaller.HealthURL = baseURL + "/api/system/health"
		updateCoordinator.StartRecovery(srvCtx)
	}

	shutdownOnce := make(chan struct{})
	shutdownDone := make(chan struct{})
	shutdownFn := func() {
		select {
		case <-shutdownOnce:
			// Already called — wait for completion.
			<-shutdownDone
			return
		default:
		}
		close(shutdownOnce)
		applog.Infof("shutting down...")
		stopProfiling()
		srvCancel()
		oauthRefreshSvc.Stop()
		sharedAccountUsage.Stop()
		accountUsageMonitor.Stop()
		stopUpdateCoordinatorChecks(updateCoordinator)
		if hostedPendingStore != nil {
			hostedPendingStore.Close()
		}
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = channelManager.Shutdown(shutdownCtx)
		shutdownCancel()
		local.shutdown()
		workerSvc.Stop()
		pagePluginMgr.StopAll()

		remoteHub.Shutdown()
		e.Close()
		agenttools.ShutdownProcesses()
		knowledgecache.CloseShared()
		closeDatabase()
		close(shutdownDone)
	}

	// Serve in background.
	logStartupPhase("HTTP listener")
	e.Listener = ln
	go func() {
		if sErr := e.Start(""); sErr != nil {
			applog.Infof("server stopped: %v", sErr)
		}
	}()

	profilingStarted = true
	return &Instance{
		BoundAddr:         boundAddr,
		BaseURL:           baseURL,
		Shutdown:          shutdownFn,
		ShutdownRequested: shutdownRequested,
		UpdateCoordinator: updateCoordinator,
	}, nil
}

func logStartupOAuthWarnings(appBaseURL string, presence persistence.OAuthProviderPresence, getenv func(string) string) {
	if appBaseURL == "" {
		if presence.AnyOAuth {
			applog.Infof("warning: APP_BASE_URL is not set while OAuth models are configured; hosted OAuth callbacks will use localhost. Set APP_BASE_URL to your public host (example: https://dubee.org).")
		}
		return
	}

	applog.Infof("app base url configured for OAuth callbacks: %s", appBaseURL)
	if presence.AnthropicOAuth && strings.TrimSpace(getenv("ANTHROPIC_OAUTH_CLIENT_ID")) == "" {
		applog.Infof("warning: ANTHROPIC_OAUTH_CLIENT_ID not set; hosted Anthropic OAuth will use built-in client and may be rejected by provider redirect policy.")
	}
	if presence.OpenAIOAuth && strings.TrimSpace(getenv("OPENAI_OAUTH_CLIENT_ID")) == "" {
		applog.Infof("warning: OPENAI_OAUTH_CLIENT_ID not set; hosted OpenAI OAuth will use built-in client and may be rejected by provider redirect policy.")
	}
}
