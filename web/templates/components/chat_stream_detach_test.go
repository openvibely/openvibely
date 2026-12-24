package components

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestChatStreamDelayedRenderIgnoresDetachedTranscript(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to execute the streaming scheduler")
	}
	for _, resumed := range []bool{false, true} {
		name, render, flush, text := "new", "renderBufferedOutput", "flushBufferedOutput", "textBuffer"
		var buf bytes.Buffer
		if resumed {
			name, render, flush, text = "resumed", "renderCumulativeContent", "flushCumulativeContent", "cumulativeContent"
			err = ChatStreamingResumeInitScript().Render(context.Background(), &buf)
		} else {
			err = ChatBubbleStreaming("assistant", "exec-id", "chat-messages", "", false).Render(context.Background(), &buf)
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Run(name, func(t *testing.T) {
			source := buf.String()
			start, end := strings.Index(source, "function "+render+"("), strings.Index(source, "function "+flush+"(")
			if start < 0 || end <= start {
				t.Fatal("stream render scheduler is missing")
			}
			harness := `
const frames = [], timers = [];
global.requestAnimationFrame = fn => frames.push(fn);
global.setTimeout = fn => timers.push(fn);
global.clearTimeout = () => {};
const messages = {}, container = {isConnected:true, classList:{remove(){}}};
const messagesId = 'chat-messages', trackerKey = 'scrollTracker_chat-messages';
let tracker = {shouldAutoScroll:()=>false, intentRevision:0};
let bindings = 0, renders = 0;
function streamElement() {return messages;}
global.window = {
 resolveScrollTracker() {bindings++; return tracker;},
 renderStreamingContent() {renders++;}
};
let renderScheduled=false, renderDelayTimer=null, lastRenderFinishedAt=0, lastRenderedSourceLength=0;
const largeStreamRenderThreshold=100*1024, streamRenderInterval=50;
let ` + text + `='first';
`
			assertions := `
` + render + `(false);
frames.shift()();
if(bindings!==1||renders!==1)throw Error('live stream did not render');
` + text + `+=' next';
` + render + `(false);
if(timers.length!==1)throw Error('expected a delayed repaint');
container.isConnected=false;
timers.shift()();
frames.shift()();
if(bindings!==1||renders!==1||renderScheduled)throw Error('detached repaint rebound the live tracker or rendered stale output');
`
			if out, err := exec.Command(node, "-e", harness+source[start:end]+assertions).CombinedOutput(); err != nil {
				t.Fatalf("detached stream scheduler: %v\n%s", err, out)
			}
		})
	}
}
