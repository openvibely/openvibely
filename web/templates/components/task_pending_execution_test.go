package components

import (
	"bytes"
	"context"
	"os/exec"
	"regexp"
	"strconv"
	"testing"
	"time"
)

func TestTaskThreadLiveEventsScript_PreservesStartBeforeTranscriptMount(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required")
	}
	var rendered bytes.Buffer
	if err := TaskThreadLiveEventsScript("task-1").Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	matches := regexp.MustCompile(`(?s)<script[^>]*>(.*?)</script>`).FindAllStringSubmatch(rendered.String(), -1)
	if len(matches) == 0 {
		t.Fatal("missing live events script")
	}
	var source bytes.Buffer
	for _, match := range matches {
		source.WriteString(match[1])
		source.WriteByte('\n')
	}
	script := `
const assert = require('node:assert/strict');
const source = ` + strconv.Quote(source.String()) + `;
const listeners = () => ({addEventListener(){},removeEventListener(){}});
global.window = listeners();
const view = {isConnected:true,closest(){return null},getAttribute(name){return name==='data-task-id'?'task-1':''},setAttribute(){},querySelector(selector){return selector==='#task-thread-messages'?transcript:mounted && selector==='[data-exec-id="exec-1"]'?{}:null}};
global.CSS = {escape(value){return value}};
let transcript = null, mounted = false;
global.document = {
  body:listeners(),
  querySelectorAll(){return []},
  getElementById(id){return id==='task-thread-view'?view:id==='task-thread-messages'?transcript:null},
  querySelector(selector){return mounted && selector==='[data-exec-id="exec-1"]'?{}:null}
};
const requests = [];
global.htmx = {
  ajax(method,url,options){requests.push({url,options});mounted=true;return Promise.resolve()},
  process(){}
};
(0,eval)(source);
const started = {type:'task_thread_execution_started',task_id:'task-1',exec_id:'exec-1'};
window._taskThreadLiveHandlers['task-1']({detail:{...started,task_id:'other-task'}});
assert.equal(window._pendingTaskThreadLiveEvents['task-1'],undefined);
window._taskThreadLiveHandlers['task-1']({detail:started});
assert.equal(window._pendingTaskThreadLiveEvents['task-1'],started,'save the event while transcript is absent');
assert.equal(requests.length,0,'do not request a fragment without its target');
transcript={isConnected:true,hasAttribute(){return false}};
(0,eval)(source);
assert.equal(window._pendingTaskThreadLiveEvents['task-1'],undefined,'consume the saved event after mount');
assert.equal(requests.length,1);
assert.equal(requests[0].url,'/tasks/task-1/thread/executions/exec-1/fragment');
assert.equal(requests[0].options.target,transcript);
assert.equal(requests[0].options.source,transcript);
window._taskThreadLiveHandlers['task-1']({detail:started});
assert.equal(requests.length,1,'duplicate start must not append another fragment');
`
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("pending execution regression: %v\n%s", err, output)
	}
}
