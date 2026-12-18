package components

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestTaskChangeActivity_PreservesComposerHeightCSS(t *testing.T) {
	var buf bytes.Buffer
	if err := TaskChangeActivity("task-1").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render TaskChangeActivity: %v", err)
	}
	markup := buf.String()
	for _, fragment := range []string{
		`class="flex min-h-8 items-center gap-3 rounded-lg px-3 py-1 text-sm text-base-content/80"`,
		`:is(#task-change-activity,[data-task-change-activity]) { min-width:0; max-width:100%; margin-bottom:0.375rem; }`,
		`.chat-input-container:has(:is(#task-change-activity,[data-task-change-activity])) > div > textarea[name="message"] { min-height:4.265625rem; height:4.265625rem; }`,
		`.chat-input-container:has(:is(#task-change-activity,[data-task-change-activity]):not([hidden])) > div > textarea[name="message"] { min-height:1.890625rem; height:1.890625rem; }`,
	} {
		if !strings.Contains(markup, fragment) {
			t.Fatalf("expected TaskChangeActivity markup to contain %q", fragment)
		}
	}
}

func TestBrowserTaskChangeActivity_DoesNotExpandComposerHeight(t *testing.T) {
	if os.Getenv("OPENVIBELY_SKIP_BROWSER_TESTS") == "1" {
		t.Skip("browser tests run in an isolated CI step")
	}
	chrome := "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	if _, err := os.Stat(chrome); err != nil {
		for _, candidate := range []string{"google-chrome", "chromium", "chromium-browser"} {
			if resolved, lookupErr := exec.LookPath(candidate); lookupErr == nil {
				chrome = resolved
				break
			}
		}
		if _, err := os.Stat(chrome); err != nil {
			t.Skip("Chrome or Chromium is required for composer height layout validation")
		}
	}

	var baseHTML bytes.Buffer
	if err := layout.Base("Task composer height fixture", nil, "").Render(context.Background(), &baseHTML); err != nil {
		t.Fatalf("render base layout: %v", err)
	}
	var composerHTML bytes.Buffer
	err := ChatInputForm(ChatInputFormConfig{
		FormID:             "task-thread-form",
		InputID:            "task-message-input",
		PostEndpoint:       "/tasks/task-1/thread",
		TargetID:           "task-thread-messages",
		TaskID:             "task-1",
		ProjectID:          "project-1",
		ShowModelSelector:  true,
		ShowChangesSummary: true,
		PendingInputs: []models.ThreadInput{
			{
				ID:          "steer-1",
				TaskID:      "task-1",
				InputMode:   models.ThreadInputModeSteering,
				InputStatus: models.ThreadInputPending,
				Content:     "Also keep scroll position stable when switching tasks.",
			},
			{
				ID:          "queue-1",
				TaskID:      "task-1",
				InputMode:   models.ThreadInputModeQueued,
				InputStatus: models.ThreadInputPending,
				Content:     "Run the browser tests once the fix is ready.",
			},
		},
		QueuedSteerEndpointFor: func(input models.ThreadInput) string {
			return "/tasks/task-1/thread/queued/" + input.ID + "/steer"
		},
	}).Render(context.Background(), &composerHTML)
	if err != nil {
		t.Fatalf("render ChatInputForm: %v", err)
	}

	styles := strings.Join(regexp.MustCompile(`(?s)<style>.*?</style>`).FindAllString(baseHTML.String(), -1), "")
	html := `<!DOCTYPE html><html lang="en" data-theme="dark"><head><meta charset="UTF-8"><meta name="viewport" content="width=device-width, initial-scale=1.0">` +
		`<link rel="stylesheet" href="/static/app.css">` + styles +
		`<link rel="stylesheet" href="/static/app-utilities.css"></head><body>` +
		`<main id="fixture-root" style="width:760px;height:600px;padding:16px;display:flex;flex-direction:column;">` +
		`<div id="task-thread-messages" style="flex:1 1 0%;min-height:0;overflow-y:auto;"><div style="height:1800px;"></div></div>` +
		composerHTML.String() + `</main><script src="/static/task-mentions.js"></script>` +
		`<script>
window.addEventListener('load', function() {
  var root = document.getElementById('fixture-root');
  function fail(message) {
    root.setAttribute('data-test-result', 'fail');
    root.setAttribute('data-test-error', message);
  }
  try {
    var form = document.getElementById('task-thread-form');
    var bar = document.getElementById('task-change-activity');
    var pending = document.getElementById('pending-thread-inputs');
    var ta = document.getElementById('task-message-input');
    if (!form || !bar || !pending || !ta) {
      fail('missing expected composer elements');
      return;
    }

    bar.querySelector('[data-change-files]').textContent = '4 files';
    bar.querySelector('[data-change-additions]').textContent = '+142';
    bar.querySelector('[data-change-deletions]').textContent = '−38';

    // 1. With queued and steered pending rows present, toggling changes bar adds +0px.
    var hPendingHidden = form.getBoundingClientRect().height;
    bar.hidden = false;
    var hPendingVisible = form.getBoundingClientRect().height;
    if (Math.abs(hPendingVisible - hPendingHidden) > 1) {
      fail('changes bar expanded composer with pending rows: hidden=' + hPendingHidden + ' visible=' + hPendingVisible);
      return;
    }

    // 2. Clear pending rows: composer shrinks (confirming pending rows expand composer).
    bar.hidden = true;
    pending.innerHTML = '';
    var hNoPendingHidden = form.getBoundingClientRect().height;
    if (hPendingHidden - hNoPendingHidden < 40) {
      fail('pending rows did not expand composer height: withPending=' + hPendingHidden + ' withoutPending=' + hNoPendingHidden);
      return;
    }

    // 3. Without pending rows, showing changes bar still adds +0px and keeps >= 1 line in textarea.
    bar.hidden = false;
    var hNoPendingVisible = form.getBoundingClientRect().height;
    if (Math.abs(hNoPendingVisible - hNoPendingHidden) > 1) {
      fail('changes bar expanded composer without pending rows: hidden=' + hNoPendingHidden + ' visible=' + hNoPendingVisible);
      return;
    }
    var lineHeight = parseFloat(getComputedStyle(ta).lineHeight);
    var taHeightVisible = ta.getBoundingClientRect().height;
    if (taHeightVisible + 0.5 < lineHeight) {
      fail('textarea shrank below one full line: height=' + taHeightVisible + ' lineHeight=' + lineHeight);
      return;
    }

    // 4. Loaded split-action button keeps composer height and transcript scroll unchanged.
    var messages = document.getElementById('task-thread-messages');
    messages.scrollTop = messages.scrollHeight;
    var scrollBefore = messages.scrollTop;
    var scrollEvents = 0;
    messages.addEventListener('scroll', function() { scrollEvents++; });
    var actionHost = document.getElementById('composer-changes-action');
    actionHost.innerHTML = '<div data-changes-split data-composer-action="true"><div class="join ov-changes-split" style="display:flex">' +
      '<button type="button" class="btn join-item btn-ghost btn-xs h-6 min-h-0 text-xs font-normal px-2" data-changes-primary>Create PR</button>' +
      '<button type="button" class="btn join-item btn-ghost btn-xs h-6 min-h-0 text-xs font-normal px-2" data-changes-settings-toggle aria-label="Action settings" aria-expanded="false">▾</button>' +
      '</div></div>';
    window.syncChatComposerHeight(ta);
    ta.value = 'single line draft';
    window.syncChatComposerHeight(ta);
    ta.value = '';
    window.syncChatComposerHeight(ta);
    var hLoadedSplit = form.getBoundingClientRect().height;
    if (Math.abs(hLoadedSplit - hNoPendingHidden) > 1) {
      fail('loaded split action changed composer height: baseline=' + hNoPendingHidden + ' loaded=' + hLoadedSplit);
      return;
    }
    if (Math.abs(messages.scrollTop - scrollBefore) > 1 || scrollEvents > 0) {
      fail('composer height sync disturbed transcript scroll: before=' + scrollBefore + ' after=' + messages.scrollTop + ' events=' + scrollEvents);
      return;
    }

    // 5. Multiline typing expands up to 8 lines, then scrolls, and resets when cleared.
    ta.value = 'line 1\nline 2\nline 3\nline 4';
    ta.dispatchEvent(new Event('input', { bubbles: true }));
    var taHeight4 = ta.getBoundingClientRect().height;
    if (taHeight4 <= taHeightVisible + 40) {
      fail('textarea did not expand for 4 lines: before=' + taHeightVisible + ' after4=' + taHeight4);
      return;
    }
    if (getComputedStyle(ta).overflowY !== 'hidden') {
      fail('expanded 4-line textarea should not scroll yet: overflowY=' + getComputedStyle(ta).overflowY);
      return;
    }

    ta.value = Array.from({ length: 12 }, function(_, i) { return 'line ' + (i + 1); }).join('\n');
    ta.setSelectionRange(ta.value.length, ta.value.length);
    ta.dispatchEvent(new Event('input', { bubbles: true }));
    var taHeight12 = ta.getBoundingClientRect().height;
    var maxExpected = parseFloat(getComputedStyle(ta).maxHeight);
    if (Math.abs(taHeight12 - maxExpected) > 2) {
      fail('textarea did not cap at max-height: height=' + taHeight12 + ' maxHeight=' + maxExpected);
      return;
    }
    if (ta.scrollHeight <= ta.clientHeight || getComputedStyle(ta).overflowY !== 'auto') {
      fail('capped textarea did not enable scrolling: scrollHeight=' + ta.scrollHeight + ' clientHeight=' + ta.clientHeight + ' overflowY=' + getComputedStyle(ta).overflowY);
      return;
    }
    if (ta.scrollTop <= 0) {
      fail('typing past max-height did not keep scroll at bottom: scrollTop=' + ta.scrollTop);
      return;
    }

    ta.value = '';
    ta.dispatchEvent(new Event('input', { bubbles: true }));
    var hAfterClear = form.getBoundingClientRect().height;
    if (Math.abs(hAfterClear - hNoPendingHidden) > 1) {
      fail('clearing input did not reset composer height: expected=' + hNoPendingHidden + ' got=' + hAfterClear);
      return;
    }

    // A badge should retain the compact height and still grow with the text.
    ta.value = 'Review [Tab expansion](ov://task/t1) ';
    ta.dispatchEvent(new Event('input', { bubbles: true }));
    if (!ta.mentionEditor || Math.abs(form.getBoundingClientRect().height - hAfterClear) > 1) {
      fail('single-line mention changed composer height from ' + hAfterClear + ' to ' + form.getBoundingClientRect().height);
      return;
    }
    ta.value += '\nsecond line\nthird line';
    ta.dispatchEvent(new Event('input', { bubbles: true }));
    if (form.getBoundingClientRect().height <= hAfterClear + lineHeight) {
      fail('multiline mention failed to expand composer');
      return;
    }
    ta.value = '';
    ta.dispatchEvent(new Event('input', { bubbles: true }));

    // 6. Narrow viewport wrapping keeps textarea >= 1 full line.
    root.style.width = '280px';
    var comments = bar.querySelector('[data-change-comments]');
    comments.textContent = '12 comments';
    comments.hidden = false;
    var taHeightNarrow = ta.getBoundingClientRect().height;
    if (taHeightNarrow + 0.5 < lineHeight) {
      fail('textarea shrank below one full line on narrow viewport: height=' + taHeightNarrow + ' lineHeight=' + lineHeight);
      return;
    }

    root.setAttribute('data-test-result', 'pass');
  } catch (err) {
    fail(String(err && err.stack || err));
  }
});
</script></body></html>`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if static.ServeAsset(w, req) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(html))
	}))
	defer server.Close()

	stdoutPath := filepath.Join(t.TempDir(), "chrome-composer-height.html")
	stderrPath := filepath.Join(t.TempDir(), "chrome-composer-height.log")
	stdoutFile, err := os.Create(stdoutPath)
	if err != nil {
		t.Fatalf("create Chrome stdout: %v", err)
	}
	defer stdoutFile.Close()
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatalf("create Chrome stderr: %v", err)
	}
	defer stderrFile.Close()

	cmd := exec.Command(chrome,
		"--headless=new",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-software-rasterizer",
		"--disable-dev-shm-usage",
		"--disable-background-networking",
		"--no-first-run",
		"--no-default-browser-check",
		"--window-size=1280,900",
		"--virtual-time-budget=5000",
		"--dump-dom",
		server.URL,
	)
	cmd.Stdout = stdoutFile
	cmd.Stderr = stderrFile
	configureTestBrowserProcess(cmd)
	if err := startTestBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome composer fixture: %v", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	var result string
	for time.Now().Before(deadline) {
		if output, readErr := os.ReadFile(stdoutPath); readErr == nil {
			result = string(output)
			if strings.Contains(result, `data-test-result="pass"`) || strings.Contains(result, `data-test-result="fail"`) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	stopTestBrowserProcess(cmd)
	if !strings.Contains(result, `data-test-result="pass"`) {
		state := regexp.MustCompile(`<main id="fixture-root"[^>]*>`).FindString(result)
		stderr, _ := os.ReadFile(stderrPath)
		if len(result) > 4000 {
			result = result[len(result)-4000:]
		}
		t.Fatalf("composer height browser fixture failed: %s\nDOM tail:\n%s\nChrome stderr: %s", state, result, stderr)
	}
}
