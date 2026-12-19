//go:build darwin && openvibely_native_ui

package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

func TestDesktopCommandMinusInNativeWebView(t *testing.T) {
	if os.Getenv("OPENVIBELY_RUN_NATIVE_UI") != "1" {
		t.Skip("requires OPENVIBELY_RUN_NATIVE_UI=1 and a graphical macOS session")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "OPENVIBELY_ZOOM_NATIVE_HELPER=1")
	testutil.ConfigureNativeBrowserStorage(t, cmd)
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "COMMAND MINUS PASS") {
		t.Fatalf("native Command-minus failed: %v\n%s", err, output)
	}
}

func runDesktopZoomNativeHelper() error {
	app := application.New(application.Options{Name: "OpenVibely zoom test"})
	installDesktopMenu(app)
	window := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name: "main", HTML: "<p>Zoom test</p>", Frameless: true, Mac: application.MacWindow{CornerRadius: 20},
	})
	window.SetMenu(nil)
	window.OnWindowEvent(events.Mac.WebViewDidFinishNavigation, func(*application.WindowEvent) {
		defer app.Quit()
		if zoom := window.GetZoom(); zoom != 1 {
			fmt.Printf("initial zoom = %v, want 1\n", zoom)
			return
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			switch application.InvokeSyncWithResult(dispatchCommandMinus) {
			case -1: // Window has not become key yet.
				time.Sleep(20 * time.Millisecond)
				continue
			case 0:
				fmt.Println("menu did not handle Command-minus")
				return
			}
			// The menu callback changes pageZoom asynchronously.
			for time.Now().Before(deadline) {
				if math.Abs(window.GetZoom()-0.95) < 0.0001 {
					fmt.Println("COMMAND MINUS PASS")
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			fmt.Printf("zoom after Command-minus = %v, want 0.95\n", window.GetZoom())
			return
		}
		fmt.Println("no key window")
	})
	return app.Run()
}
