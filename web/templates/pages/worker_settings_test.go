package pages

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/web/static"
)

func TestWorkerSettingsContentUsesFocusedSettingsLayout(t *testing.T) {
	projectStats := makeWorkerStats(24)
	modelStats := []ModelWorkerStats{{ID: "model-1", Name: "Reference Model", Model: "gpt-example", Running: 1, MaxWorkers: 3}}

	var buf bytes.Buffer
	if err := WorkerSettingsContent(0, 0, 0, projectStats, modelStats).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render worker settings content: %v", err)
	}
	html := buf.String()

	for _, required := range []string{
		`id="worker-settings-content" class="focused-settings flex-none min-w-0"`,
		`Global capacity`, `Model worker limits`, `Reference Model`,
		`<button type="submit" class="btn btn-primary" disabled>Save changes</button>`,
		`workerCapacity`, `visibilitychange`,
		`@container (max-width:600px)`,
	} {
		if !strings.Contains(html, required) {
			t.Fatalf("worker table layout contract missing %q", required)
		}
	}

	for _, forbidden := range []string{
		`class="card `, `worker-limit-form`, `hx-trigger="every`,
		`class="table table-sm">`,
		`outline: 2px solid hsl(var(--p));`,
	} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("worker table layout retained shrinking-prone markup %q", forbidden)
		}
	}

	if got := strings.Count(html, `id="project-row-project-`); got != len(projectStats) {
		t.Fatalf("rendered %d project rows, want %d", got, len(projectStats))
	}
}

func TestWorkerSettingsContentSupportsHighLimitsAndReportsStaleProjectCaps(t *testing.T) {
	overGlobal := 50
	equalGlobal := 25
	projectStats := []ProjectWorkerStats{
		{ID: "project-over", Name: "Project Over Global", MaxWorkers: &overGlobal},
		{ID: "project-equal", Name: "Project At Global", MaxWorkers: &equalGlobal},
		{ID: "project-inherited", Name: "Project Inherited", MaxWorkers: nil},
	}

	var buf bytes.Buffer
	if err := WorkerSettingsContent(25, 2, 0, projectStats, nil).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render worker settings content: %v", err)
	}
	html := buf.String()

	for _, required := range []string{
		`id="limit-input-global"`,
		`value="25"`,
		`id="limit-input-project-over"`,
		`value="50"`,
		`max="25"`,
		"The global limit takes precedence.",
	} {
		if !strings.Contains(html, required) {
			t.Fatalf("high-limit UI contract missing %q", required)
		}
	}
	if strings.Contains(html, `max="10"`) {
		t.Fatal("worker settings UI retained the removed hard maximum of 10")
	}
}

func TestWorkerSettingsContentShowsUnlimitedForProjectRunningColumn(t *testing.T) {
	zero := 0
	projectStats := []ProjectWorkerStats{
		{ID: "project-nil", Name: "Inherited Project", Running: 3, MaxWorkers: nil},
		{ID: "project-zero", Name: "Legacy Zero Project", Running: 4, MaxWorkers: &zero},
	}

	var buf bytes.Buffer
	if err := WorkerSettingsContent(0, 0, 0, projectStats, nil).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render worker settings content: %v", err)
	}
	html := buf.String()

	for _, want := range []string{"3 / ∞", "4 / ∞"} {
		if !strings.Contains(html, want) {
			t.Fatalf("project running column missing unlimited label %q", want)
		}
	}
	for _, forbidden := range []string{"3 / 0", "4 / 0"} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("project running column rendered unlimited project as %q", forbidden)
		}
	}
}

func TestBrowserFunctional_WorkerSettingsManyRowsScrollInMainContentAfterLiveRefreshInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	htmxJS, err := os.ReadFile(filepath.Join("..", "components", "testdata", "htmx-2.0.11.min.js"))
	if err != nil {
		t.Fatalf("read pinned HTMX fixture: %v", err)
	}

	var mu sync.Mutex

	renderContent := func() string {
		stats := makeWorkerStats(28)
		var buf bytes.Buffer
		if err := WorkerSettingsContent(25, 0, 0, stats, nil).Render(context.Background(), &buf); err != nil {
			t.Fatalf("render worker settings content: %v", err)
		}
		return buf.String()
	}
	runner := `<script>
let workerListener, workerRetry, nextSnapshot, closed = 0;
window.openVibelyLive = {workerCapacity({listeners}) {
    workerListener = listeners.worker_capacity;
    workerRetry = listeners.retry;
    if(nextSnapshot) {
        workerListener({data:nextSnapshot});
        nextSnapshot=null;
    }
    return {close(){closed++;workerListener=null;}};
}};
window.addEventListener('DOMContentLoaded', function() {
  function report(status, message) { return fetch('/browser-result?status=' + encodeURIComponent(status) + '&message=' + encodeURIComponent(message || ''), {method:'POST'}); }
  function fail(message) { throw new Error(message); }
  function waitFor(check, label) {
    var started = performance.now();
    return new Promise(function(resolve, reject) {
      function poll() {
        try { if (check()) return resolve(); } catch (error) { return reject(error); }
        if (performance.now() - started > 6000) return reject(new Error('timed out waiting for ' + label));
        setTimeout(poll, 20);
      }
      poll();
    });
  }
  function assertWorkerTableLayout(label, previousRowHeight) {
    var main = document.getElementById('main-content');
    var root = document.getElementById('worker-settings-content');
    var wrapper = document.getElementById('project-stats-tbody');
    var table = wrapper.querySelector('table');
    var row = document.querySelector('#project-stats-tbody tr[id^="project-row-"]');
    if (!main || !root || !wrapper || !table || !row) fail(label + ': missing worker layout elements');
    var rowHeight = row.getBoundingClientRect().height;
    if (rowHeight < 40) fail(label + ': project row compressed to ' + rowHeight + 'px');
    if (previousRowHeight && rowHeight < previousRowHeight - 1) fail(label + ': row height shrank from ' + previousRowHeight + 'px to ' + rowHeight + 'px');
    if (main.scrollHeight <= main.clientHeight + 80) fail(label + ': main content did not become vertically scrollable');
    if (wrapper.scrollHeight > wrapper.clientHeight + 2) fail(label + ': table wrapper became a vertical scroll region instead of growing page content');
    if (main.scrollWidth > main.clientWidth + 2) fail(label + ': page-level horizontal overflow escaped main content');
    if (getComputedStyle(root).flexShrink !== '0') fail(label + ': worker root is allowed to flex-shrink');
    if (table.scrollWidth > wrapper.clientWidth + 2) fail(label + ': table too wide');
    return rowHeight;
  }
  window.addEventListener('error', function(event) { report('fail', String(event.error && event.error.stack || event.message)); });
  (async function() {
    await waitFor(function() { return window.htmx && document.getElementById('project-stats-tbody'); }, 'Workers hydration');
    htmx.process(document.body);
    var globalInput = document.getElementById('limit-input-global');
    var firstProjectInput = document.getElementById('limit-input-project-00');
    if (!globalInput || globalInput.value !== '25' || globalInput.getAttribute('max') !== null) fail('global high worker limit input contract is incorrect');
    if (!firstProjectInput || firstProjectInput.value !== '25' || firstProjectInput.getAttribute('max') !== '25') fail('project worker limit input did not inherit the finite global ceiling');
    const save = document.querySelector('#worker-settings-content button[type=submit]');
    function edit(field,value) { field.value=value; field.dispatchEvent(new Event('input',{bubbles:true})); }
    if (!save.disabled) fail('clean form can save');
    const other=document.getElementById('limit-input-project-01');
    firstProjectInput.defaultValue=firstProjectInput.value='40';
    edit(other,3);
    if(save.disabled || !other.form.checkValidity()) fail('stale cap blocks unrelated save');
    firstProjectInput.defaultValue=firstProjectInput.value='25';
    edit(other,other.defaultValue);
    edit(globalInput,'');
    if (getComputedStyle(globalInput.nextElementSibling).display==='none' || firstProjectInput.hasAttribute('max')) fail('unlimited global limit');
    globalInput.stepUp(); edit(globalInput,globalInput.value);
    const status = document.querySelector('.settings-footer [role=status]');
    if (globalInput.value!=='1' || save.disabled || !status.textContent.includes('takes precedence')) fail('existing limits blocked lower global cap');
    edit(firstProjectInput,2);
    if (!save.disabled || !firstProjectInput.validity.rangeOverflow) fail('invalid edited project limit can save');
    edit(firstProjectInput,25);
    edit(globalInput,'');
    if (save.disabled || status.textContent.includes('takes precedence')) fail('unlimited cap still warns');
    edit(globalInput,25);
    if (!save.disabled) fail('reverted form can save');
    edit(globalInput,30); edit(firstProjectInput,29);
    if (save.disabled) fail('valid draft cannot save');
    var initialHeight = assertWorkerTableLayout('initial many-row render', 0);
    var beforeScrollHeight = document.getElementById('main-content').scrollHeight;
    firstProjectInput.focus();
    workerRetry();
    if(!firstProjectInput.isConnected || save.disabled || !document.querySelector('[data-worker-warning]').textContent) fail('outage removed pending limits');
    if (document.querySelector('#model-stats-tbody h2')) fail('empty models section visible');
    Object.defineProperty(document,'hidden',{configurable:true,value:true});
    document.dispatchEvent(new Event('visibilitychange'));
    if(workerListener || closed!==1) fail('hidden page did not unsubscribe');
    Object.defineProperty(document,'hidden',{configurable:true,value:false});
    document.dispatchEvent(new Event('visibilitychange'));
    workerListener({data:await (await fetch('/fixture/snapshot')).text()});
    if (document.activeElement!==firstProjectInput || document.querySelector('[data-worker-warning]').textContent) fail('refresh interrupted editing');
    if (!document.querySelector('#global-row').textContent.includes('3 / 25 running · 2 queued')) fail('global counts not updated');
    await waitFor(()=>document.querySelector('#model-stats-tbody td')?.textContent.includes('Reference Model'), 'live model limits');
    if(document.querySelector('#model-stats-tbody input')) fail('model limits must be read-only');
    // The final two projects are the ones inserted during the two save attempts.
    await waitFor(()=>document.getElementById('project-row-project-55') && document.getElementById('project-row-project-54'), 'expanded worker rows');
    globalInput=document.getElementById('limit-input-global');
    firstProjectInput=document.getElementById('limit-input-project-00');
    if(globalInput.value!=='30' || firstProjectInput.value!=='29' || firstProjectInput.max!=='30' || save.disabled) fail('refresh overwrote pending limits');
    const snapshot = document.getElementById('project-stats-tbody').cloneNode(true);
    snapshot.querySelector('#limit-input-project-01').defaultValue='8';
    snapshot.querySelector('#project-row-project-01 [data-unit=running]').textContent='1 / 8';
    // Hold back the final two projects until live updates arrive during each save.
    const lastRow=snapshot.querySelector('#project-row-project-55');
    lastRow.remove();
    document.getElementById('project-row-project-55').remove();
    document.getElementById('project-row-project-54').remove();
    save.click();
    // Deliver another admin's edit before the first save response can run.
    const currentSnapshot=()=>snapshot.outerHTML+document.getElementById('model-stats-tbody').outerHTML;
    workerListener({data:currentSnapshot()});
    const added=document.getElementById('limit-input-project-54');
    if(!added.disabled) fail('new limit editable during save');
    if(other.value!=='8' || other.defaultValue!=='8' || !other.disabled) fail('untouched limit stale during save');
    if(firstProjectInput.value!=='29' || globalInput.value!=='30') fail('pending limits replaced during save');
    await waitFor(()=>!save.disabled && globalInput.defaultValue==='30','partial save');
    if(firstProjectInput.value!=='29' || firstProjectInput.defaultValue!=='25') fail('failed save lost draft');
    if(added.disabled) fail('new limit locked after failed save');
    snapshot.querySelector('tbody').append(lastRow);
    // Another admin writes 24 after our 29, before our HTTP response arrives.
    snapshot.querySelector('#limit-input-global').defaultValue='30';
    snapshot.querySelector('#limit-input-project-00').defaultValue='24';
    snapshot.querySelector('#project-row-project-00 [data-unit=running]').textContent='0 / 24';
    nextSnapshot=currentSnapshot();
    save.click();
    workerListener({data:nextSnapshot});
    const addedOnRetry=document.getElementById('limit-input-project-55');
    if(!addedOnRetry.disabled) fail('new limit editable during retry');
    if(firstProjectInput.value!=='29') fail('in-flight value overwritten');
    await waitFor(()=>!globalInput.disabled,'retry');
    if(addedOnRetry.disabled) fail('new limit locked after successful save');
    if(!save.disabled || firstProjectInput.value!=='24' || firstProjectInput.defaultValue!=='24') fail('late save response hid newer limit');
    var refreshedHeight = assertWorkerTableLayout('after live row expansion', initialHeight);
    var afterScrollHeight = document.getElementById('main-content').scrollHeight;
    if (afterScrollHeight <= beforeScrollHeight + refreshedHeight * 20) fail('main scroll height did not grow with added rows');
    document.getElementById('main-content').scrollTop = afterScrollHeight;
    await new Promise(function(resolve) { requestAnimationFrame(resolve); });
    if (document.getElementById('main-content').scrollTop <= 0) fail('main content cannot scroll to later worker rows');
    edit(firstProjectInput,'');
    if(save.disabled || firstProjectInput.dataset.unlimited!=='true') fail('clearing project cap');
    save.click();
    await waitFor(()=>firstProjectInput.defaultValue==='0' && save.disabled,'cleared cap saved');
    // A later update following a successful response must also win.
    workerListener({data:snapshot.outerHTML+document.getElementById('model-stats-tbody').outerHTML});
    if(firstProjectInput.value!=='24' || !save.disabled) fail('post-save live limit ignored');
    edit(globalInput,1);
    save.click();
    await waitFor(()=>globalInput.defaultValue==='1' && !globalInput.disabled,'lowered global limit');
    if(firstProjectInput.value!=='24' || !save.disabled) fail('global save changed project limit');
    const beforeLeave=closed;
    htmx.swap('#main-content', '<div>Other settings</div>', {swapStyle:'innerHTML'});
    if(workerListener || closed!==beforeLeave+1) fail('leaving page did not unsubscribe');
    await report('pass', '');
  })().catch(function(error) { report('fail', String(error && error.stack || error)); });
});
</script>`

	css, err := os.ReadFile("../../static/dist/app.css")
	if err != nil {
		t.Fatal(err)
	}
	utilities, err := os.ReadFile("../../static/dist/app-utilities.css")
	if err != nil {
		t.Fatal(err)
	}
	page := `<!doctype html><html><head><meta name="viewport" content="width=device-width, initial-scale=1.0"><style>` + string(css) + string(utilities) + `</style><script src="/htmx-2.0.11.min.js"></script>` + runner + `</head><body class="h-screen bg-base-200 overflow-hidden"><div class="h-full"><div class="flex flex-col h-full overflow-hidden"><main id="main-content" class="p-6 flex-1 overflow-y-auto overflow-x-hidden">` + renderContent() + `</main></div></div></body></html>`

	browserResult := make(chan string, 8)
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch {
		case r.URL.Path == "/htmx-2.0.11.min.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write(htmxJS)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/workers"):
			mu.Lock()
			defer mu.Unlock()
			requests = append(requests, r.URL.Path+"="+r.FormValue("max_workers"))
			if len(requests) == 2 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"saved":true}`))
		case r.URL.Path == "/fixture/snapshot":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			models := []ModelWorkerStats{{Name: "Reference Model", Running: 1, MaxWorkers: 3}}
			if err := ProjectStatsTableBody(25, 3, 2, makeWorkerStats(56)).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			if err := ModelStatsTableBody(models).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
		case r.URL.Path == "/browser-result":
			browserResult <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(page))
		}
	}))
	defer server.Close()
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		if got := strings.Join(requests, ","); got != "/workers=30,/workers/projects/project-00/limit=29,/workers/projects/project-00/limit=29,/workers/projects/project-00/limit=0,/workers=1" {
			t.Errorf("unexpected requests %s", got)
		}
	}()

	stderrPath := filepath.Join(t.TempDir(), "workers-layout-browser.stderr")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stderrFile.Close()
	cmd := exec.Command(chrome,
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-software-rasterizer",
		"--disable-dev-shm-usage", "--disable-background-networking", "--disable-background-timer-throttling",
		"--no-first-run", "--no-default-browser-check", "--window-size=390,520",

		server.URL,
	)
	cmd.Stderr = stderrFile
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome: %v", err)
	}
	var outcome string
	select {
	case outcome = <-browserResult:
	case <-time.After(20 * time.Second):
		outcome = "fail:timed out waiting for browser result"
	}
	stopBrowserProcess(cmd)
	if !strings.HasPrefix(outcome, "pass:") {
		stderr, _ := os.ReadFile(stderrPath)
		t.Fatalf("Workers layout browser regression failed: %s\nChrome:\n%s", outcome, strings.TrimSpace(string(stderr)))
	}
}

func makeWorkerStats(count int) []ProjectWorkerStats {
	stats := make([]ProjectWorkerStats, count)
	for i := range stats {
		limit := (i % 5) + 1
		if i == 0 {
			limit = 25
		}
		stats[i] = ProjectWorkerStats{
			ID:         fmt.Sprintf("project-%02d", i),
			Name:       fmt.Sprintf("Project %02d With A Descriptive Name", i),
			Running:    i % 3,
			QueueSize:  i % 7,
			MaxWorkers: &limit,
		}
	}
	return stats
}
