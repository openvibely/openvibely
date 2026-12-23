package main

/*
#cgo LDFLAGS: -framework Speech -framework AVFoundation -framework Accelerate
void ovInstallDictation(void *nativeWindow);
*/
import "C"

import (
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

func registerDictation(window *application.WebviewWindow) {
	window.OnWindowEvent(events.Mac.WebViewDidCommitNavigation, func(*application.WindowEvent) {
		application.InvokeAsync(func() { C.ovInstallDictation(window.NativeWindow()) })
	})
}
