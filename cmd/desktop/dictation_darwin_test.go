package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Like ./bin/openvibely-desktop, the Go test executable runs outside an app bundle.
func TestStandaloneDictationPrivacyDescriptions(t *testing.T) {
	if !hasDictationUsageDescriptions() {
		t.Fatal("macOS cannot find microphone and speech recognition usage descriptions in the standalone executable")
	}
}

// The deliberately metadata-free harness exercises the real WKWebView round trip without
// requesting microphone access or changing the user's privacy settings.
func TestNativeDictationBridge(t *testing.T) {
	const harness = `
#import "dictation_darwin.m"
@interface OVHost : NSObject <OVDictationHost, WKURLSchemeHandler>
@property (retain) WKWebView *webView;
@end
@implementation OVHost
- (void)webView:(WKWebView *)webView startURLSchemeTask:(id<WKURLSchemeTask>)task {
 [task didReceiveResponse:[[[NSURLResponse alloc] initWithURL:task.request.URL MIMEType:@"text/html" expectedContentLength:-1 textEncodingName:@"utf-8"] autorelease]];
 [task didReceiveData:[@"<body></body>" dataUsingEncoding:NSUTF8StringEncoding]];
 [task didFinish];
}
- (void)webView:(WKWebView *)webView stopURLSchemeTask:(id<WKURLSchemeTask>)task {}
@end
int main(void) {
 @autoreleasepool {
  [NSApplication sharedApplication];
  OVHost *host = [OVHost new];
  WKWebViewConfiguration *config = [WKWebViewConfiguration new];
  [config setURLSchemeHandler:host forURLScheme:@"wails"];
  WKWebView *web = host.webView = [[WKWebView alloc] initWithFrame:NSMakeRect(0,0,400,250) configuration:config];
  [web loadRequest:[NSURLRequest requestWithURL:[NSURL URLWithString:@"wails://localhost/tasks/new"]]];
  NSDate *deadline = [NSDate dateWithTimeIntervalSinceNow:8];
  while (web.loading && deadline.timeIntervalSinceNow > 0)
   [[NSRunLoop currentRunLoop] runUntilDate:[NSDate dateWithTimeIntervalSinceNow:.01]];
  ovInstallDictation(host);
  ovInstallDictation(host);
  __block int result = 1;
  [web callAsyncJavaScript:@"return new Promise(resolve => { window.addEventListener('ov-dictation', e=>resolve(e.detail)); window.webkit.messageHandlers.ovDictation.postMessage({id:'sample', action:'start', language:'en-US'}); })"
    arguments:@{} inFrame:nil inContentWorld:WKContentWorld.pageWorld completionHandler:^(id value, NSError *error) {
      if (error || ![value isEqual:@{@"id":@"sample", @"kind":@"error", @"value":@"missing-bundle"}]) {
       NSLog(@"unexpected reply %@ %@", value, error);
       result = 2;
      } else result = 0;
    }];
  while (result == 1 && deadline.timeIntervalSinceNow > 0)
   [[NSRunLoop currentRunLoop] runUntilDate:[NSDate dateWithTimeIntervalSinceNow:.01]];
  return result;
 }
}`
	dir := t.TempDir()
	file, binary := filepath.Join(dir, "bridge.m"), filepath.Join(dir, "bridge")
	if err := os.WriteFile(file, []byte(harness), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, "clang", "-I.", "-mmacosx-version-min=12.0", "-fblocks", "-framework", "Cocoa", "-framework", "WebKit", "-framework", "Speech", "-framework", "AVFoundation", "-framework", "Accelerate", file, "-o", binary).CombinedOutput(); err != nil {
		t.Fatalf("compile dictation harness: %v\n%s", err, output)
	}
	if output, err := exec.CommandContext(ctx, binary).CombinedOutput(); err != nil {
		t.Fatalf("dictation bridge: %v\n%s", err, output)
	}
}
