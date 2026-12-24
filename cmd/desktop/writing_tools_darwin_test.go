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

func TestNativeWritingToolsDisabledWithTextSelection(t *testing.T) {
	source, err := os.ReadFile("writing_tools_darwin.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	start, end := strings.Index(text, "#import <Cocoa/Cocoa.h>"), strings.Index(text, "*/")
	if start < 0 || end < start {
		t.Fatal("missing native implementation")
	}
	harness := text[start:end] + `
int main(void) {
 @autoreleasepool {
  [NSApplication sharedApplication];
  ovInstallWritingToolsHook();
  ovInstallWritingToolsHook();
  WKWebViewConfiguration *config = [[WKWebViewConfiguration alloc] init];
  WKWebView *view = [[WKWebView alloc] initWithFrame:NSMakeRect(0,0,400,250) configuration:config];
#if __MAC_OS_X_VERSION_MAX_ALLOWED >= 150000
  if (@available(macOS 15.0, *)) {
   if (view.configuration.writingToolsBehavior != NSWritingToolsBehaviorNone) return 1;
  }
#endif
  [view loadHTMLString:@"<p>Selected reply</p>" baseURL:nil];
  NSDate *deadline = [NSDate dateWithTimeIntervalSinceNow:10];
  while (view.loading && deadline.timeIntervalSinceNow > 0)
   [[NSRunLoop currentRunLoop] runUntilDate:[NSDate dateWithTimeIntervalSinceNow:.01]];
  __block BOOL selected = NO;
  [view evaluateJavaScript:@"getSelection().selectAllChildren(document.querySelector('p')); getSelection().toString()" completionHandler:^(id value, NSError *error) {
   selected = !error && [value isEqualToString:@"Selected reply"];
  }];
  while (!selected && deadline.timeIntervalSinceNow > 0)
   [[NSRunLoop currentRunLoop] runUntilDate:[NSDate dateWithTimeIntervalSinceNow:.01]];
  return selected ? 0 : 2;
 }
}
`
	dir := t.TempDir()
	file, binary := filepath.Join(dir, "writing.m"), filepath.Join(dir, "writing")
	if err := os.WriteFile(file, []byte(harness), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, "clang", "-mmacosx-version-min=12.0", "-fblocks", "-framework", "Cocoa", "-framework", "WebKit", file, "-o", binary).CombinedOutput(); err != nil {
		t.Fatalf("compile WebKit test: %v\n%s", err, output)
	}
	if output, err := exec.CommandContext(ctx, binary).CombinedOutput(); err != nil {
		t.Fatalf("WebKit Writing Tools or selection check: %v\n%s", err, output)
	}
}
