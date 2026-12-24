package main

/*
#cgo CFLAGS: -x objective-c -fblocks
#cgo LDFLAGS: -framework WebKit
#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>
#import <objc/runtime.h>

// Wails creates the configuration internally. WebKit copies it during init,
// so changing the view's configuration after launch would have no effect.
#if __MAC_OS_X_VERSION_MAX_ALLOWED >= 150000
// WebKit hides this declaration for deployment targets below macOS 15.
// The runtime availability check below still guards the call on older Macs.
#if __MAC_OS_X_VERSION_MIN_REQUIRED < 150000
@interface WKWebViewConfiguration (OVWritingTools)
@property (nonatomic) NSWritingToolsBehavior writingToolsBehavior API_AVAILABLE(macos(15.0));
@end
#endif

typedef id (*OVWebViewInit)(id, SEL, NSRect, WKWebViewConfiguration *);
static OVWebViewInit ovOriginalWebViewInit;

static id ovInitWithoutWritingTools(id view, SEL selector, NSRect frame, WKWebViewConfiguration *config) {
    if (@available(macOS 15.0, *)) {
        config.writingToolsBehavior = NSWritingToolsBehaviorNone;
    }
    return ovOriginalWebViewInit(view, selector, frame, config);
}
#endif

static void ovInstallWritingToolsHook(void) {
#if __MAC_OS_X_VERSION_MAX_ALLOWED >= 150000
    if (@available(macOS 15.0, *)) {
        static dispatch_once_t once;
        dispatch_once(&once, ^{
            Method method = class_getInstanceMethod(WKWebView.class, @selector(initWithFrame:configuration:));
            if (!method) return;
            ovOriginalWebViewInit = (OVWebViewInit)method_getImplementation(method);
            method_setImplementation(method, (IMP)ovInitWithoutWritingTools);
        });
    }
#endif
}
*/
import "C"

func installWritingToolsHook() {
	C.ovInstallWritingToolsHook()
}
