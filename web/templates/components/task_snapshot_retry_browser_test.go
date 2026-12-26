package components

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/openvibely/openvibely/web/static"
)

func TestBrowserFunctional_TaskSnapshotRetries(t *testing.T) {
	chrome := testChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		fmt.Fprint(w, `<!doctype html><body data-test-result="pending"><div id="view" data-task-id="t" data-project-id="p"></div>
<script>
const delays = [], sends = [], schedule = window.setTimeout.bind(window);
let responses = [];
// Record retry intervals and accelerate the request deadline and backoff.
window.setTimeout = (fn, ms) => {
    if (ms !== 35000) delays.push(ms);
    return schedule(fn, 0);
};
window.WebSocket = class {
    static OPEN = 1;
    readyState = 1;
    constructor() { queueMicrotask(() => this.frame('ready')); }
    frame(event,id,data) { this.onmessage({data:JSON.stringify({event,id,data})}); }
    send(text) {
        const {op,id} = JSON.parse(text);
        if (op === 'execution' || op === 'execution_discovery') {
            sends.push(id);
            queueMicrotask(() => sends.length === 1 ? this.frame('error',id,'subscription limit reached') : this.frame('subscribed',id));
            return;
        }
        if (op !== 'task_snapshot') return;
        sends.push(id);
        const response = responses.shift();
        if (response === 'timeout') return;
        queueMicrotask(() => this.frame(response === 'done' || response === 'retry' ? response : 'error',id,
            response === 'done' ? {html:'ok'} : response));
    }
};
</script><script src="/static/retry.js"></script><script src="/static/live-transport.js"></script><script>
window.addEventListener('live-transport-connected', async () => {
    try {
        async function check(mode, replies, expected, waits) {
            sends.length = delays.length = 0;
            responses = replies;
            const result = await openVibelyLive.taskSnapshot(document.getElementById('view'),mode)
                .then(data => data.html, () => 'failed');
            if (result !== expected || delays.join() !== waits.join() || sends.length !== waits.length+1 || new Set(sends).size !== sends.length)
                throw Error(JSON.stringify({mode,result,delays,sends}));
        }
        await check('thread',['timeout','retry','task snapshot unavailable','done'],'ok',[1000,2000,4000]);
        await check('queue',Array(4).fill('retry'),'failed',[1000,2000,4000]);
        await check('execution',['access blocked'],'failed',[]);
        await check('composer',['task snapshot unavailable','done'],'ok',[1000]);
        sends.length = 0;
        responses = ['retry','done'];
        const ctrl = new AbortController();
        const pending = openVibelyLive.taskSnapshot(document.getElementById('view'),'thread',{},ctrl.signal).catch(e=>e.name);
        await new Promise(resolve=>schedule(resolve,0));
        ctrl.abort();
        if (await pending !== 'AbortError') throw Error('Abort ignored');
        await new Promise(resolve=>schedule(resolve,10));
        if (sends.length !== 1) throw Error('Retried after cancellation');
        // Capacity errors are retried by the shared transport without a new discovery event.
        for (const subscribe of [() => openVibelyLive.execution('e',0,'p'), () => openVibelyLive.runningExecutions()]) {
            sends.length = delays.length = 0;
            const stream = subscribe();
            await new Promise((resolve,reject) => {
                stream.onopen = resolve;
                stream.addEventListener('error',e => reject(Error(e.data)));
            });
            stream.close();
            if (sends.length !== 2 || sends[0] !== sends[1] || delays.join() !== '1000')
                throw Error(JSON.stringify({sends,delays}));
        }
        document.body.dataset.testResult='pass';
    } catch(error) { document.body.dataset.testError=error.stack; document.body.dataset.testResult='fail'; }
});
</script>`)
	}))
	defer server.Close()
	runHeadlessChromeCDPFixture(t, chrome, server.URL, "task snapshot retry", 1000, 800, 10*time.Second)
}

func TestBrowserFunctional_LocalLiveDropRetry(t *testing.T) {
	chrome := testChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		fmt.Fprint(w, `<!doctype html><body data-test-result="pending"><script>
const waits = [], sockets = [];
window.setTimeout = (fn, ms) => {
    waits.push({fn,ms});
    return waits.length;
};
window.WebSocket = class {
    constructor() { sockets.push(this); }
    ready() { this.onmessage({data:JSON.stringify({event:'ready'})}); }
    drop(code=1006) { this.onclose({code}); }
};
</script><script src="/static/retry.js"></script><script src="/static/live-transport.js"></script><script>
document.addEventListener('DOMContentLoaded', () => {
    try {
        function checkRetry(count, minimum) {
            if (sockets.length !== count || waits.length !== 1 ||
                waits[0].ms < minimum || waits[0].ms >= minimum+250) throw Error(JSON.stringify({count,minimum,waits,actual:sockets.length}));
            waits.shift().fn();
        }
        sockets[0].drop();
        checkRetry(1,250); // No handshake yet.
        sockets[1].ready();
        sockets[1].drop(1000);
        checkRetry(2,250); // Respect an intentional server close.
        sockets[2].ready();
        sockets[2].drop();
        if (sockets.length !== 4 || waits.length) throw Error('Dropped local connection did not retry immediately');
        sockets[3].drop();
        checkRetry(4,250);
        sockets[4].drop();
        checkRetry(5,500);
        sockets[5].ready();
        sockets[5].drop();
        checkRetry(6,250); // A second rapid disconnect still waits after a successful handshake.
        document.body.dataset.testResult='pass';
    } catch(error) { document.body.dataset.testError=error.stack; document.body.dataset.testResult='fail'; }
});
</script>`)
	}))
	defer server.Close()
	runHeadlessChromeCDPFixture(t, chrome, server.URL, "local live drop", 1000, 800, 10*time.Second)
}
