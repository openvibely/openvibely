//go:build darwin && openvibely_native_ui

package main

/*
#cgo CFLAGS: -x objective-c
#import <Cocoa/Cocoa.h>

// Dispatch locally through AppKit, without sending keystrokes to other apps.
static int ovTestCommandMinus(void) {
    NSWindow *window = NSApp.keyWindow;
    if (!window) return -1;
    NSEvent *event = [NSEvent keyEventWithType:NSEventTypeKeyDown
        location:NSZeroPoint modifierFlags:NSEventModifierFlagCommand
        timestamp:0 windowNumber:window.windowNumber context:nil
        characters:@"-" charactersIgnoringModifiers:@"-" isARepeat:NO keyCode:27];
    return [NSApp.mainMenu performKeyEquivalent:event];
}
*/
import "C"

func dispatchCommandMinus() int { return int(C.ovTestCommandMinus()) }
