package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDesktopZoomOutBelowDefault(t *testing.T) {
	source, err := os.ReadFile("menu_shortcuts_darwin.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	start, end := strings.Index(text, "#import"), strings.Index(text, "*/")
	if start < 0 || end < start {
		t.Fatal("missing native menu implementation")
	}
	harness := text[start:end] + `
@interface OVZoomWindow : NSWindow <OVZoomHost>
@property (retain) WKWebView *webView;
@end
@implementation OVZoomWindow
@end
int main(void) {
 @autoreleasepool {
  [NSApplication sharedApplication];
  OVZoomWindow *window = [[OVZoomWindow alloc] initWithContentRect:NSMakeRect(0,0,800,600) styleMask:NSWindowStyleMaskBorderless backing:NSBackingStoreBuffered defer:NO];
  window.webView = [[WKWebView alloc] initWithFrame:window.contentView.bounds];
  [window.contentView addSubview:window.webView];
  window.webView.pageZoom = 1.05;
  for (int percent = 100; percent >= 45; percent -= 5) {
   ovZoomOut(window);
   if (fabs(window.webView.pageZoom * 100 - MAX(percent, 50)) > .01) return percent;
  }
 }
 return 0;
}`
	dir := t.TempDir()
	file, binary := filepath.Join(dir, "zoom.m"), filepath.Join(dir, "zoom")
	if err := os.WriteFile(file, []byte(harness), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, "clang", "-framework", "Cocoa", "-framework", "WebKit", file, "-o", binary).CombinedOutput(); err != nil {
		t.Fatalf("compile zoom test: %v\n%s", err, output)
	}
	if output, err := exec.CommandContext(ctx, binary).CombinedOutput(); err != nil {
		t.Fatalf("native zoom regression: %v\n%s", err, output)
	}
}
