//go:build darwin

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

func TestNativeTrafficLightsHoverFollowsPointer(t *testing.T) {
	source, err := os.ReadFile("traffic_lights_darwin.go")
	if err != nil {
		t.Fatal(err)
	}
	// Exercise the production Objective-C view in a separate AppKit process.
	// No window is displayed and no system pointer events are synthesized.
	text := string(source)
	start := strings.Index(text, "#import <Cocoa/Cocoa.h>")
	end := strings.Index(text, "*/")
	if start < 0 || end < start {
		t.Fatal("missing native implementation")
	}
	harness := text[start:end] + `
@interface OVHoverTestWindow : NSWindow
@property NSPoint testPointer;
@property BOOL testKey;
@property BOOL testFullscreen;
@end
@implementation OVHoverTestWindow
- (BOOL)isKeyWindow { return self.testKey; }
- (NSWindowStyleMask)styleMask { return [super styleMask] | (self.testFullscreen ? NSWindowStyleMaskFullScreen : 0); }
- (BOOL)isMainWindow { return self.testKey; }
- (BOOL)canBecomeKeyWindow { return YES; }
- (BOOL)canBecomeMainWindow { return YES; }
- (NSPoint)mouseLocationOutsideOfEventStream { return self.testPointer; }
@end
@interface WebviewWindow : OVHoverTestWindow
@end
@implementation WebviewWindow
@end
static NSData *pixels(NSView *view) {
 NSBitmapImageRep *rep = [view bitmapImageRepForCachingDisplayInRect:view.bounds];
 [view cacheDisplayInRect:view.bounds toBitmapImageRep:rep];
 return [NSData dataWithBytes:rep.bitmapData length:rep.bytesPerRow * rep.pixelsHigh];
}
int main(void) {
 @autoreleasepool {
  [NSApplication sharedApplication];
  OVHoverTestWindow *window = [[WebviewWindow alloc] initWithContentRect:NSMakeRect(0,0,400,200) styleMask:NSWindowStyleMaskMiniaturizable | NSWindowStyleMaskResizable backing:NSBackingStoreBuffered defer:NO];
  ovAttachTrafficLights(window);
  OVTrafficLights *controls = objc_getAssociatedObject(window, &ovTrafficLightsKey);
  if (!controls || controls.superview != window.contentView) return 19;
  CGFloat expectedY = window.contentView.isFlipped ? (54.0 - NSHeight(controls.frame)) / 2.0 : NSHeight(window.contentView.bounds) - (54.0 + NSHeight(controls.frame)) / 2.0;
  if (NSMinX(controls.frame) != 16.0 || fabs(NSMinY(controls.frame) - expectedY) > 0.01) return 20;
  NSButton *button = controls.subviews[0];
  window.testKey = YES;
  window.testPointer = [controls convertPoint:NSMakePoint(7,7) toView:nil];
  if (![controls _mouseInGroup:button]) return 1;
  [controls mouseEntered:nil];
  // Moving away without an exit event must still clear the hover artwork.
  window.testPointer = NSMakePoint(300,50);
  if ([controls _mouseInGroup:button]) return 2;
  [controls updateTrackingAreas];
  if ([controls _mouseInGroup:button]) return 3;
  window.testPointer = [controls convertPoint:NSMakePoint(7,7) toView:nil];
  if (![controls _mouseInGroup:button]) return 4;
  window.testKey = NO;
  if ([controls _mouseInGroup:button]) return 5;
  window.testKey = YES;
  controls.hidden = YES;
  if ([controls _mouseInGroup:button]) return 6;
  controls.hidden = NO;
  window.testPointer = NSMakePoint(300,50);
  [controls mouseExited:nil];
  NSMutableArray *idle = [NSMutableArray array];
  for (NSButton *sibling in controls.subviews) [idle addObject:pixels(sibling)];
  // Hover each button, including movement between siblings without a group
  // exit: every enabled button must render its hover symbol together.
  for (NSButton *hovered in controls.subviews) {
   window.testPointer = [hovered convertPoint:NSMakePoint(7,7) toView:nil];
   [controls mouseMoved:nil];
   for (NSUInteger i=0; i<controls.subviews.count; i++) {
    if ([idle[i] isEqualToData:pixels(controls.subviews[i])]) return 7;
   }
  }
  window.testPointer = NSMakePoint(300,50);
  [controls mouseExited:nil];
  for (NSUInteger i=0; i<controls.subviews.count; i++) {
   if (![idle[i] isEqualToData:pixels(controls.subviews[i])]) return 8;
  }
  // Fullscreen must leave Minimize disabled with identical idle/hover artwork.
  window.testFullscreen = YES;
  [controls refresh];
  if ([(NSButton *)controls.subviews[1] isEnabled]) return 9;
  NSData *disabled = pixels(controls.subviews[1]);
  window.testPointer = [controls convertPoint:NSMakePoint(7,7) toView:nil];
  [controls mouseEntered:nil];
  if (![disabled isEqualToData:pixels(controls.subviews[1])]) return 10;
  // App theme must override the OS appearance without enabling Minimize.
  ovSetTrafficLightsDark(0);
  if (![controls.effectiveAppearance.name isEqualToString:NSAppearanceNameAqua]) return 12;
  NSData *lightDisabled = pixels(controls.subviews[1]);
  ovSetTrafficLightsDark(1);
  if (![controls.effectiveAppearance.name isEqualToString:NSAppearanceNameDarkAqua]) return 13;
  if ([lightDisabled isEqualToData:pixels(controls.subviews[1])]) return 14;
  if ([(NSButton *)controls.subviews[1] isEnabled]) return 15;
  window.testFullscreen = NO;
  [controls refresh];
  if (![(NSButton *)controls.subviews[1] isEnabled]) return 11;
  ovSetTrafficLightsHidden(1);
  if (!controls.hidden || [controls _mouseInGroup:button]) return 16;
  [controls refresh];
  if (!controls.hidden) return 17;
  ovSetTrafficLightsHidden(0);
  if (controls.hidden) return 18;
  ovSetTitlebarHeight(48.0);
  ovAttachTrafficLights(window);
  CGFloat expected48Y = window.contentView.isFlipped ? (48.0 - NSHeight(controls.frame)) / 2.0 : NSHeight(window.contentView.bounds) - (48.0 + NSHeight(controls.frame)) / 2.0;
  if (fabs(NSMinY(controls.frame) - expected48Y) > 0.01) return 21;
  ovSetTitlebarHeight(54.0);
  ovAttachTrafficLights(window);
  if (fabs(NSMinY(controls.frame) - expectedY) > 0.01) return 22;
  [window release];
 }
 return 0;
}
`
	dir := t.TempDir()
	file := filepath.Join(dir, "hover.m")
	binary := filepath.Join(dir, "hover")
	if err := os.WriteFile(file, []byte(harness), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, "clang", "-fblocks", "-framework", "Cocoa", file, "-o", binary).CombinedOutput(); err != nil {
		t.Fatalf("compile native hover test: %v\n%s", err, output)
	}
	if output, err := exec.CommandContext(ctx, binary).CombinedOutput(); err != nil {
		t.Fatalf("native hover behavior: %v\n%s", err, output)
	}
}
