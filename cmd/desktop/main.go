// Command desktop launches OpenVibely as a Wails desktop application.
// It starts the shared Go backend on port 3001 by default (overridable with PORT) and loads
// the UI in a native WebView window.
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/buildinfo"
	"github.com/openvibely/openvibely/internal/config"
	"github.com/openvibely/openvibely/internal/server"
	"github.com/openvibely/openvibely/internal/update"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	desktopicons "github.com/openvibely/openvibely/assets/desktop/icons"
)

// desktopAppID is the freedesktop application id shared by the Linux
// .desktop entry (com.openvibely.desktop.desktop), its hicolor icon name
// (com.openvibely.desktop), and the GTK application id. All three must match
// exactly or GNOME/Ubuntu Dock cannot associate the running window with the
// desktop entry and falls back to a generic icon.
const desktopAppID = "com.openvibely.desktop"

type desktopBackend struct {
	BaseURL           string
	Shutdown          func()
	UpdateCoordinator *update.Coordinator
}

type desktopStarter func(context.Context, *config.Config) (*desktopBackend, error)
type desktopLauncher func(baseURL string, onShutdown func(), coordinator *update.Coordinator) error

func main() {
	log.SetOutput(os.Stderr)
	runtime.KeepAlive(desktopIconBuildMarker)
	if handled, err := handleDesktopIntegrationCommand(os.Args); handled {
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	if handled, err := runPackagedUpdateHelperCommand(context.Background(), os.Args, os.Stdin); handled {
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	// Best-effort: register the Linux .desktop entry and icons if they are
	// missing so the dock/taskbar can show the OpenVibely icon for
	// the running window. Failure here is cosmetic and must never block launch.
	if err := ensureDesktopIntegration(); err != nil {
		applog.Infof("[desktop] Linux desktop integration unavailable: %v", err)
	}
	configureDesktopAppName()
	setDesktopOAuthDefaults()
	loadDesktopConfigFile()

	// GUI launches often inherit a minimal desktop-session PATH instead of the
	// user's shell-initialized PATH. Merge the user's real shell PATH once here
	// so every subprocess (task shells, plugin MCP servers, etc.) inherits it.
	config.EnsureDesktopPATH()
	applog.Infof("[desktop] initialized task PATH from user shell")

	cfg := config.LoadWithMode(config.ModeDesktop)

	applog.Infof("[desktop] starting OpenVibely desktop app...")

	if err := runDesktop(cfg, startDesktopBackend, launchNativeWindow); err != nil {
		log.Fatalf("[desktop] failed: %v", err)
	}
}

// desktopLinuxOptions pins both the GTK program name (Wayland app_id source)
// and the GtkApplication application id to desktopAppID. Setting only
// ProgramName leaves the application id at Wails' derived
// "org.wails.openvibely", which matches no .desktop file, so Ubuntu/GNOME
// Dock shows a generic gear instead of the app icon when pinned.
func desktopLinuxOptions() application.LinuxOptions {
	return application.LinuxOptions{
		ProgramName:   desktopAppID,
		ApplicationID: desktopAppID,
	}
}

func runPackagedUpdateHelperCommand(ctx context.Context, args []string, stdin io.Reader) (bool, error) {
	if len(args) < 2 {
		return false, nil
	}
	return update.RunPackagedUpdateHelperCommand(ctx, args[1], args[2:], stdin, update.PackagedUpdateHelperOptions{AppBundle: true})
}

func ensureDesktopPluginRoot(cfg *config.Config) error {
	if strings.TrimSpace(os.Getenv("OPENVIBELY_PLUGIN_ROOT")) != "" {
		return nil
	}
	root := filepath.Join(cfg.AppDataDir, ".openvibely", "plugins")
	if err := os.Setenv("OPENVIBELY_PLUGIN_ROOT", root); err != nil {
		return fmt.Errorf("configure desktop plugin data root: %w", err)
	}
	return nil
}

func setDesktopOAuthDefaults() {
	if strings.TrimSpace(os.Getenv("OAUTH_REDIRECT_MODE")) == "" {
		_ = os.Setenv("OAUTH_REDIRECT_MODE", "auto")
	}
	if strings.TrimSpace(os.Getenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS")) == "" {
		_ = os.Setenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS", "true")
	}
}

func loadDesktopConfigFile() {
	path := config.DesktopConfigFilePath()
	if strings.TrimSpace(path) == "" {
		return
	}
	if err := config.LoadEnvFile(path); err != nil {
		if os.IsNotExist(err) {
			applog.Infof("[desktop] config file not found at %s; using defaults", path)
			return
		}
		applog.Infof("[desktop] error loading config file %s: %v", path, err)
		return
	}
	applog.Infof("[desktop] loaded config file %s", path)
}

func runDesktop(cfg *config.Config, start desktopStarter, launch desktopLauncher) error {
	if cfg == nil {
		return fmt.Errorf("desktop config is nil")
	}

	if err := ensureDesktopPluginRoot(cfg); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())

	backend, err := start(ctx, cfg)
	if err != nil {
		cancel()
		return fmt.Errorf("failed to start backend: %w", err)
	}

	applog.Infof("[desktop] backend listening at %s", backend.BaseURL)

	var shutdownOnce sync.Once
	shutdown := func() {
		shutdownOnce.Do(func() {
			cancel()
			if backend.Shutdown != nil {
				backend.Shutdown()
			}
		})
	}

	if os.Getenv("OPENVIBELY_UPDATE_E2E_HEADLESS_DESKTOP") == "1" && runtime.GOOS != "darwin" {
		if backend.UpdateCoordinator == nil {
			shutdown()
			return fmt.Errorf("desktop update coordinator is unavailable")
		}
		workingDirectory, err := os.Getwd()
		if err != nil {
			shutdown()
			return fmt.Errorf("resolve desktop working directory: %w", err)
		}
		backend.UpdateCoordinator.SetDesktopRelaunchContext(backend.BaseURL+"/api/system/health", os.Args, workingDirectory, shutdown)
		if err := backend.UpdateCoordinator.BindWailsUpdater(nil); err != nil {
			shutdown()
			return fmt.Errorf("configure desktop updater: %w", err)
		}
		<-ctx.Done()
		applog.Infof("[desktop] shutdown complete")
		return nil
	}

	if err := launch(backend.BaseURL, shutdown, backend.UpdateCoordinator); err != nil {
		if ctx.Err() != nil {
			applog.Infof("[desktop] native window stopped during shutdown: %v", err)
			return nil
		}
		shutdown()
		return fmt.Errorf("failed to launch native desktop window: %w", err)
	}

	shutdown()
	applog.Infof("[desktop] shutdown complete")
	return nil
}

func startDesktopBackend(ctx context.Context, cfg *config.Config) (*desktopBackend, error) {
	inst, err := server.Start(ctx, cfg, server.Options{ProjectFolderPicker: desktopProjectFolderPicker(), DesktopFileSaver: desktopFileSaver()})
	if err != nil {
		return nil, err
	}
	return &desktopBackend{
		BaseURL:           inst.BaseURL,
		Shutdown:          inst.Shutdown,
		UpdateCoordinator: inst.UpdateCoordinator,
	}, nil
}

func installDesktopMenu(app *application.App) {
	if runtime.GOOS == "darwin" {
		menu := app.Menu.New()
		menu.AddRole(application.AppMenu)
		// Keep native editing/window shortcuts without visible top-level menus.
		commands := menu.FindByRole(application.AppMenu).GetSubmenu()
		for _, role := range []application.Role{
			application.Undo, application.Redo, application.Cut, application.Copy,
			application.Paste, application.PasteAndMatchStyle, application.Delete,
			application.SelectAll, application.CloseWindow, application.Minimise,
			application.Reload, application.ForceReload, application.ResetZoom,
			application.ZoomIn, application.ZoomOut, application.ToggleFullscreen,
		} {
			commands.AddRole(role)
			commands.FindByRole(role).SetHidden(true)
		}
		commands.FindByRole(application.ZoomOut).SetRole(application.NoRole).OnClick(func(*application.Context) {
			application.InvokeAsync(zoomOutDesktopWindow)
		})
		// The native About role reads bundle metadata, which is absent when
		// running the executable directly. Use our explicit app identity instead.
		if about := menu.FindByRole(application.About); about != nil {
			about.SetRole(application.NoRole).SetLabel("About OpenVibely").OnClick(func(*application.Context) {
				app.Menu.ShowAbout()
			})
		}
		app.Menu.Set(menu)
		app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
			application.InvokeAsync(enableHiddenMenuShortcuts)
		})
	}
}

func launchNativeWindow(baseURL string, onShutdown func(), coordinator *update.Coordinator) error {
	backendURL, err := url.Parse(baseURL)
	if err != nil {
		return fmt.Errorf("parse desktop backend URL: %w", err)
	}
	// Keep the document and native runtime on Wails' origin. Application routes
	// still use the shared backend; live updates use a ticketed loopback WebSocket.
	proxy := desktopAssetProxy(backendURL)
	build := buildinfo.Current(buildinfo.ArtifactDesktop)
	installWritingToolsHook()
	app := application.New(application.Options{
		Assets:      application.AssetOptions{Handler: proxy},
		Name:        "OpenVibely",
		Description: fmt.Sprintf("OpenVibely desktop application\nVersion: %s\nCommit: %s", build.Version, build.Commit),
		Icon:        desktopicons.OpenVibelyPNG,
		OnShutdown:  onShutdown,
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
		Linux: desktopLinuxOptions(),
	})
	installDesktopMenu(app)
	if coordinator == nil {
		return fmt.Errorf("desktop update coordinator is unavailable")
	}
	workingDirectory, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve desktop working directory: %w", err)
	}
	var updaterErr error
	var updaterErrMu sync.Mutex
	var bindUpdaterOnce sync.Once
	bindUpdater := func() {
		bindUpdaterOnce.Do(func() {
			coordinator.SetDesktopRelaunchContext(baseURL+"/api/system/health", os.Args, workingDirectory, app.Quit)
			if err := coordinator.BindWailsUpdater(app.Updater); err != nil {
				updaterErrMu.Lock()
				updaterErr = err
				updaterErrMu.Unlock()
				app.Quit()
			}
		})
	}
	backgroundType := application.BackgroundTypeSolid
	if runtime.GOOS == "linux" {
		// GTK3 needs an RGBA visual before the window is realized so native
		// corner clipping can expose the desktop instead of black pixels.
		backgroundType = application.BackgroundTypeTransparent
	}
	window := app.Window.NewWithOptions(application.WebviewWindowOptions{
		BackgroundType: backgroundType,
		Name:           "main",
		Title:          "OpenVibely",
		// Open the workspace directly instead of taking an extra redirect through root.
		URL:       "/tasks/new",
		Width:     1280,
		Height:    820,
		MinWidth:  desktopMinWidth,
		MinHeight: desktopMinHeight,
		// The app draws native-looking controls alongside the project tabs.
		// Do not reserve a second native titlebar above this shared row.
		Frameless: true,
		// A nonzero radius selects Wails' genuinely borderless AppKit window,
		// rather than retaining a native titlebar that can reappear in fullscreen.
		Mac: application.MacWindow{CornerRadius: 20},
		// Composition hosting lets Windows hit-test the caption buttons for Snap Layouts.
		Windows: application.WindowsWindow{WebView2CompositionHosting: true},
	})
	window.SetMenu(nil) // Windows/Linux: explicitly disable the window menu bar.
	registerPlatformWindowControls(app, window)
	registerLoginTransition(app, window)
	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		application.InvokeAsync(func() {
			installFullscreenPresentation()
		})
	})
	registerDesktopUpdaterBinding(runtime.GOOS, app.Event.OnApplicationEvent, window.OnWindowEvent, application.InvokeAsync, bindUpdater)

	if err := app.Run(); err != nil {
		return err
	}
	updaterErrMu.Lock()
	defer updaterErrMu.Unlock()
	if updaterErr != nil {
		return fmt.Errorf("configure Wails updater: %w", updaterErr)
	}
	return nil
}

func registerDesktopUpdaterBinding(
	goos string,
	onApplicationEvent func(events.ApplicationEventType, func(*application.ApplicationEvent)) func(),
	onWindowEvent func(events.WindowEventType, func(*application.WindowEvent)) func(),
	invokeAfterNativeEvent func(func()),
	bind func(),
) {
	if goos == "windows" {
		onWindowEvent(events.Windows.WebViewNavigationCompleted, func(*application.WindowEvent) {
			invokeAfterNativeEvent(bind)
		})
		return
	}
	onApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		bind()
	})
}
