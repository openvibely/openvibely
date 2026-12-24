#import <WebKit/WebKit.h>
#import <Speech/Speech.h>
#import <AVFoundation/AVFoundation.h>
#import <Accelerate/Accelerate.h>
#import <objc/runtime.h>

@protocol OVDictationHost
- (WKWebView *)webView;
@end

int ovHasDictationUsageDescriptions(void) {
    @autoreleasepool {
        NSDictionary *info = NSBundle.mainBundle.infoDictionary;
        return [info[@"NSMicrophoneUsageDescription"] length] > 0 &&
               [info[@"NSSpeechRecognitionUsageDescription"] length] > 0;
    }
}

// One session per window. All session state is confined to the main queue.
@interface OVDictation : NSObject <WKScriptMessageHandler> {
    WKWebView *view;
    NSString *session;
    AVAudioEngine *engine;
    SFSpeechRecognizer *recognizer;
    SFSpeechAudioBufferRecognitionRequest *request;
    SFSpeechRecognitionTask *task;
}
- (void)stop;
@end

@implementation OVDictation
- (void)finishAudio {
    if (!engine) return;
    [engine stop];
    [engine.inputNode removeTapOnBus:0];
    [engine release]; engine = nil;
    [request endAudio];
}

- (void)stop {
    [session release]; session = nil;
    [self finishAudio];
    [task cancel];
    [task release]; task = nil;
    [request release]; request = nil;
    [recognizer release]; recognizer = nil;
    [view release]; view = nil;
}

- (void)send:(NSString *)kind value:(NSString *)value {
    [view callAsyncJavaScript:@"window.dispatchEvent(new CustomEvent('ov-dictation', {detail: payload}))"
                    arguments:@{@"payload": @{@"id": session, @"kind": kind, @"value": value}}
                      inFrame:nil inContentWorld:WKContentWorld.pageWorld completionHandler:nil];
}

- (void)fail:(NSString *)code {
    [self send:@"error" value:code];
    [self stop];
}

- (void)listen:(NSString *)token language:(NSString *)language {
    recognizer = [[SFSpeechRecognizer alloc] initWithLocale:[NSLocale localeWithLocaleIdentifier:language]];
    if (!recognizer.available) { [self fail:@"speech-unavailable"]; return; }
    engine = [[AVAudioEngine alloc] init];
    AVAudioInputNode *input = engine.inputNode;
    AVAudioFormat *format = [input outputFormatForBus:0];
    if (!format.channelCount || !format.sampleRate) {
        [engine release]; engine = nil;
        [self fail:@"audio-capture"]; return;
    }
    request = [[SFSpeechAudioBufferRecognitionRequest alloc] init];
    request.shouldReportPartialResults = YES;
    // Capture this request, never a subsequent session's, on the audio thread.
    SFSpeechAudioBufferRecognitionRequest *sink = request;
    __block double lastActivity = 0;
    AVAudioNodeTapBlock tap = ^(AVAudioPCMBuffer *buffer, AVAudioTime *when) {
        [sink appendAudioPCMBuffer:buffer];
        // Keep the composer's silence timer alive without opening a second microphone stream.
        double now = NSProcessInfo.processInfo.systemUptime;
        if (!buffer.floatChannelData || !buffer.frameLength || now - lastActivity < 0.25) return;
        float rms = 0;
        vDSP_rmsqv(buffer.floatChannelData[0], buffer.stride, &rms, buffer.frameLength);
        if (rms < 0.01f) return;
        lastActivity = now;
        dispatch_async(dispatch_get_main_queue(), ^{
            if (session == token && engine) [self send:@"activity" value:@""];
        });
    };
#if __MAC_OS_X_VERSION_MAX_ALLOWED >= 270000
    if (@available(macOS 27.0, *)) {
        if (![input installTapOnBus:0 bufferSize:1024 format:format error:NULL block:tap]) {
            [engine release]; engine = nil;
            [self fail:@"audio-capture"]; return;
        }
    } else
#endif
    {
        [input installTapOnBus:0 bufferSize:1024 format:format block:tap];
    }
    __block BOOL receivedSpeech = NO;
    task = [[recognizer recognitionTaskWithRequest:request resultHandler:^(SFSpeechRecognitionResult *result, NSError *error) {
        dispatch_async(dispatch_get_main_queue(), ^{
            if (session != token) return;
            if (result) {
                NSString *text = result.bestTranscription.formattedString;
                if (text.length) receivedSpeech = YES;
                [self send:result.isFinal ? @"final" : @"partial" value:text];
            }
            if (result.isFinal) [self stop];
            else if (error) [self fail:error.code == 1110 ? @"no-speech" : @"speech-unavailable"];
        });
    }] retain];
    if (!task || ![engine startAndReturnError:NULL]) { [self fail:@"audio-capture"]; return; }
    dispatch_after(dispatch_time(DISPATCH_TIME_NOW, 15 * NSEC_PER_SEC), dispatch_get_main_queue(), ^{
        if (session == token && !receivedSpeech) [self fail:@"no-speech"];
    });
}

- (void)userContentController:(WKUserContentController *)controller didReceiveScriptMessage:(WKScriptMessage *)message {
    NSURL *url = message.webView.URL;
    if (!message.frameInfo.mainFrame || ![url.scheme isEqual:@"wails"] || ![url.host isEqual:@"localhost"] || url.port) return;
    NSDictionary *body = message.body;
    if (![body isKindOfClass:NSDictionary.class] || ![body[@"id"] isKindOfClass:NSString.class]) return;
    if ([body[@"action"] isEqual:@"finish"]) {
        if ([session isEqual:body[@"id"]]) {
            // Stop during permission prompts must prevent a later microphone start.
            if (engine) [self finishAudio];
            else if (!task) [self fail:@"aborted"];
        }
        return;
    }
    if ([body[@"action"] isEqual:@"stop"]) {
        if ([session isEqual:body[@"id"]]) [self stop];
        return;
    }
    NSString *language = body[@"language"];
    if (![body[@"action"] isEqual:@"start"] || ![language isKindOfClass:NSString.class]) return;
    if (session) [self fail:@"aborted"];
    view = [message.webView retain];
    NSString *token = session = [body[@"id"] copy];
    // macOS can terminate a process that requests access without privacy descriptions.
    if (!ovHasDictationUsageDescriptions()) {
        [self fail:@"missing-bundle"]; return;
    }
    [AVCaptureDevice requestAccessForMediaType:AVMediaTypeAudio completionHandler:^(BOOL granted) {
        dispatch_async(dispatch_get_main_queue(), ^{
            if (session != token) return;
            if (!granted) { [self fail:@"microphone-denied"]; return; }
            [SFSpeechRecognizer requestAuthorization:^(SFSpeechRecognizerAuthorizationStatus status) {
                dispatch_async(dispatch_get_main_queue(), ^{
                    if (session != token) return;
                    if (status != SFSpeechRecognizerAuthorizationStatusAuthorized) { [self fail:@"speech-denied"]; return; }
                    [self listen:token language:language];
                });
            }];
        });
    }];
}
@end

void ovInstallDictation(void *nativeWindow) {
    NSWindow<OVDictationHost> *window = (NSWindow<OVDictationHost> *)nativeWindow;
    if (![window respondsToSelector:@selector(webView)]) return;
    WKUserContentController *controller = window.webView.configuration.userContentController;
    static char key;
    OVDictation *handler = objc_getAssociatedObject(controller, &key);
    if (handler) { [handler stop]; return; }
    handler = [[[OVDictation alloc] init] autorelease];
    [controller addScriptMessageHandler:handler name:@"ovDictation"];
    objc_setAssociatedObject(controller, &key, handler, OBJC_ASSOCIATION_RETAIN_NONATOMIC);
}
