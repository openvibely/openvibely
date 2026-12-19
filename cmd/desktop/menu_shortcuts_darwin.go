//go:build darwin

package main

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework Cocoa
#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>

@protocol OVZoomHost
- (WKWebView *)webView;
@end

// Wails clamps both ZoomOut and SetZoom to 100% on frameless windows.
// Use the same WKWebView pageZoom property as its ZoomIn and ResetZoom.
static void ovZoomOut(NSWindow<OVZoomHost> *window) {
    if (![window respondsToSelector:@selector(webView)]) return;
    if (@available(macOS 11.0, *)) {
        WKWebView *view = window.webView;
        view.pageZoom = fmax(0.5, (round(view.pageZoom * 100) - 5) / 100);
    }
}
static void ovZoomOutKeyWindow(void) {
    ovZoomOut((NSWindow<OVZoomHost> *)NSApp.keyWindow);
}

// Wails exposes hidden items but not AppKit's opt-in to their shortcuts.
// Called on the main thread after Wails has installed the application menu.
static void ovEnableHiddenMenuShortcuts(NSMenu *menu) {
    for (NSMenuItem *item in menu.itemArray) {
        if (item.hidden) item.allowsKeyEquivalentWhenHidden = YES;
        if (item.submenu) ovEnableHiddenMenuShortcuts(item.submenu);
    }
}
static void ovConfigureMenuShortcuts(void) {
    ovEnableHiddenMenuShortcuts(NSApp.mainMenu);
}
*/
import "C"

func enableHiddenMenuShortcuts() {
	C.ovConfigureMenuShortcuts()
}

func zoomOutDesktopWindow() {
	C.ovZoomOutKeyWindow()
}
