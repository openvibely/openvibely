package main

/*
// Direct launches have no Contents/Info.plist. Give NSBundle the privacy keys
// in the Mach-O executable as well, including for go run and go build.
#cgo LDFLAGS: -Wl,-sectcreate,__TEXT,__info_plist,${SRCDIR}/dictation.plist
#cgo LDFLAGS: -framework Speech -framework AVFoundation -framework Accelerate
int ovHasDictationUsageDescriptions(void);
void ovInstallDictation(void *nativeWindow);
*/
import "C"

import (
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

func hasDictationUsageDescriptions() bool {
	return C.ovHasDictationUsageDescriptions() != 0
}

func registerDictation(window *application.WebviewWindow) {
	window.OnWindowEvent(events.Mac.WebViewDidCommitNavigation, func(*application.WindowEvent) {
		application.InvokeAsync(func() { C.ovInstallDictation(window.NativeWindow()) })
	})
}
