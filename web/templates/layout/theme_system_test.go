package layout

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/themes"
)

func TestBaseIncludesBuiltInThemeSystem(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render Base: %v", err)
	}
	html := buf.String()
	for _, fragment := range []string{
		`data-color-theme="` + themes.DefaultDarkThemeID + `"`,
		`id="ov-theme-catalog"`,
		`data-catalog=`,
		`getAttribute('data-catalog')`,
		`openvibely.colorTheme`,
		`var rawSaved = document.documentElement.getAttribute('data-ui-theme') || '';`,
		`var saved = normalizeStoredTheme(rawSaved);`,
		`persistUIPreference({ theme: saved });`,
		`data-color-theme-kind`,
		`window.openVibelyThemes.applySystemMode`,
		`[data-ov-theme-layer="custom"]{background-color:var(--ov-content-bg)}`,
		`[data-ov-theme-layer="custom"] #main-content { background-color: var(--ov-content-bg) !important; color: var(--ov-text); }`,
		`[data-ov-theme-layer="custom"] .hljs * { color: var(--ov-syntax-foreground); }`,
		`[data-ov-theme-layer="custom"] .hljs-keyword`,
		`var(--ov-syntax-keyword)`,
		`[data-ov-theme-layer="custom"] pre { background-color: var(--ov-syntax-background); }`,
		`[data-ov-theme-layer="custom"] ::selection { background-color: var(--ov-selection-bg);`,
		`border-color: var(--ov-input-border);`,
		`outline-color: var(--ov-focus);`,
		`[data-ov-theme-layer="custom"] .badge-info`,
		`color: var(--ov-info) !important;`,
		`color: var(--ov-success) !important;`,
		`color: var(--ov-warning) !important;`,
		`color: var(--ov-error) !important;`,
		`background-color: var(--ov-hover-bg) !important;`,
		`var(--ov-diff-modify-bg)`,
		`[data-ov-theme-layer="custom"] .card,`,
		`[data-ov-theme-layer="custom"] .dropdown-content:not(.ov-menu){`,
		`--ov-menu-surface: var(--ov-surface-raised);`,
		`--ov-diff-del-fg: var(--ov-diff-delete-fg);`,
		`--ov-diff-del-bg: var(--ov-diff-delete-bg);`,
		`--ov-border-subtle: var(--ov-subtle-border);`,
		`html[data-ov-theme-layer="custom"] .ov-menu { --ov-menu-active: var(--ov-hover-bg);`,
		`html[data-ov-theme-layer="custom"] #desktop-project-titlebar { background-color: var(--ov-kanban-column-bg) !important;`,
		`html[data-ov-theme-layer="custom"] #schedule-content .schedule-day-selected { background: var(--ov-schedule-selection-bg) !important; }`,
		`[data-ov-theme-layer="custom"] .schedule-datetime-popup [data-time-selected=true] { background: var(--ov-button-bg) !important;`,
		`background-color:var(--ov-surface)!important;border-color:var(--ov-subtle-border)!important`,
		`[data-ov-theme-layer="custom"] .hover\:border-primary\/40:hover`,
		`border-color:var(--ov-subtle-border)!important`,
		`[data-ov-theme-layer="custom"] .border-base-300\/80,`,
		`[data-ov-theme-layer="custom"] .divide-base-300\/70 > :not([hidden]) ~ :not([hidden])`,
		`[data-ov-theme-layer="custom"] .modal-box {`,
		`background-color: var(--ov-surface-raised) !important;`,
		`color: var(--ov-text) !important;`,
		`border: 1px solid var(--ov-border) !important;`,
		`[data-ov-theme-layer="custom"] .modal-box .modal-action`,
		`[data-ov-theme-layer="custom"] .modal-box .bg-base-200`,
		`[data-ov-theme-layer="custom"] .ov-modal-close:hover`,
		`background-color: var(--ov-hover-bg) !important;`,
		`[data-theme="light"][data-ov-theme-layer="custom"] dialog.modal::backdrop`,
		`[data-ov-theme-layer="custom"] [data-automation-yaml-panel] {`,
		`--ov-yaml-indent-dot: var(--ov-yaml-indent-rail);`,
		`--ov-yaml-indent-active: var(--ov-focus);`,
		`[data-ov-theme-layer="custom"] [data-automation-yaml-indent-rail]{background-color:var(--ov-yaml-indent-rail,var(--ov-border-strong))}`,
		`background-color: var(--ov-code-bg) !important;`,
		`font-family: ui-monospace, SFMono-Regular, "SF Mono", Menlo, Consolas, "Liberation Mono", monospace !important;`,
		`[data-ov-theme-layer="custom"] [data-automation-yaml-key] { color: var(--ov-syntax-keyword) !important; }`,
		`[data-ov-theme-layer="custom"] [data-automation-yaml-value] { color: var(--ov-syntax-string) !important; }`,
		`[data-ov-theme-layer="custom"] [data-automation-yaml-scalar] { color: var(--ov-syntax-number) !important; }`,
		`[data-ov-theme-layer="custom"] [data-automation-yaml-comment] { color: var(--ov-syntax-comment) !important; }`,
		`[data-ov-theme-layer="custom"] [data-automation-yaml-editor] { caret-color: var(--ov-syntax-foreground) !important;`,
		`--ov-link-color: var(--ov-link);`,
		`--ov-account-limit-track: var(--ov-hover-bg);`,
		`--ov-account-limit-fill: var(--ov-button-bg);`,
		`--ov-schedule-grid-border: var(--ov-border);`,
		`--ov-schedule-task-hover-bg: var(--ov-selection-bg);`,
		`--ov-schedule-task-border: var(--ov-link);`,
		`--ov-schedule-drop-valid-bg: var(--ov-selection-bg);`,
		`[data-ov-theme-layer="custom"] .drag-over { border-color: var(--ov-focus) !important; background-color: var(--ov-selection-bg) !important; }`,
		"[data-ov-theme-layer=\"custom\"] .card.task-selected {\noutline: none;\nbackground: transparent !important;\nbox-shadow: none;\nborder-color: var(--ov-text) !important;\n}",
		`[data-ov-theme-layer="custom"] .category-drop-zone,`,
		`[data-ov-theme-layer="custom"] .category-drop-zone.drag-over,`,
		`[data-ov-theme-layer="custom"] .task-drop-zone.drag-over { border-color: var(--ov-focus) !important; background-color: transparent !important; }`,
		`[data-ov-theme-layer="custom"] #schedule-timeline-container { background-color: var(--ov-surface) !important; border-color: var(--ov-border) !important; }`, `[data-ov-theme-layer="custom"] #schedule-content .bg-indigo-600 { background-color: var(--ov-schedule-task-bg) !important; }`,
		`[data-ov-theme-layer="custom"] #schedule-content .border-indigo-500 { border-color: var(--ov-schedule-task-border) !important; }`,
		`[data-ov-theme-layer="custom"] .chat-bubble-user-msg,`,
		`[data-ov-theme-layer="custom"] .chat-bubble-assistant-msg{`,
		`--chat-user-bg:var(--ov-surface-raised);`,
		`background:var(--ov-surface-raised)!important;`,
		`color:var(--ov-text)!important;`,
		`--chat-user-border:var(--ov-subtle-border);`,
		`border:1px solid var(--ov-subtle-border)!important;`,
		`[data-ov-theme-layer="custom"] .chat-input-container{background:var(--ov-surface-raised)!important;border:1px solid var(--ov-subtle-border)!important;`,
		`[data-ov-theme-layer="custom"] .chat-markdown blockquote{border-left-color:var(--ov-subtle-border)!important;`, `[data-ov-theme-layer="custom"] .stream-thinking summary{color:var(--ov-text-muted)!important`,
		`[data-ov-theme-layer="custom"] .stream-tool-body{background:var(--ov-surface)!important;`,
		`[data-ov-theme-layer="custom"] .ov-loading-dots{--ov-loading-dot-color:var(--ov-button-bg);`,
		`[data-ov-theme-layer="custom"] .ov-task-result-start-btn{color:var(--ov-link)!important`,
		`[data-ov-theme-layer="custom"] #selection-counter{background:var(--ov-button-bg)!important;`,
		`[data-ov-theme-layer="custom"] .stt-recording{background:var(--ov-diff-delete-bg)!important;animation-name:ov-stt-pulse-vscode`,
		`@keyframes ov-stt-pulse-vscode{`,
		`[data-ov-theme-layer="custom"] .tabs-bordered,`,
		`[data-ov-theme-layer="custom"] .toggle,[data-ov-theme-layer="custom"] .toggle:hover,[data-ov-theme-layer="custom"] .toggle:focus{--tglbg:var(--ov-input-bg)!important;`,
		`[data-ov-theme-layer="custom"] .btn-primary,`,
		`[data-ov-theme-layer="custom"] .ov-badge-default{--ov-btn-bg:var(--ov-button-bg);`,
		`--ov-btn-hover-bg:var(--ov-button-hover-bg);`,
		`[data-ov-theme-layer="custom"] .btn-secondary,`,
		`--ov-btn-bg:var(--ov-button-secondary-bg);`,
		`[data-ov-theme-layer="custom"] .btn-info{--ov-btn-bg:var(--ov-info);--ov-btn-fg:var(--ov-info-foreground);`,
		`[data-ov-theme-layer="custom"] .btn-success{--ov-btn-bg:var(--ov-success);--ov-btn-fg:var(--ov-success-foreground);`,
		`[data-ov-theme-layer="custom"] .btn-warning{--ov-btn-bg:var(--ov-warning);--ov-btn-fg:var(--ov-warning-foreground);`,
		`[data-ov-theme-layer="custom"] .btn-error{--ov-btn-bg:var(--ov-error);--ov-btn-fg:var(--ov-error-foreground);`,
		`[data-ov-theme-layer="custom"] .btn:not(.btn-link):not(.btn-ghost):not(.btn-outline),`,
		`background:var(--ov-btn-bg,var(--ov-surface-raised))!important;`,
		`--ov-filled-hover-bg:color-mix(in srgb,var(--ov-btn-hover-bg,var(--ov-hover-bg)) 90%,black);`,
		`background:var(--ov-filled-hover-bg)!important;`,
		`border-color:var(--ov-btn-hover-border,var(--ov-filled-hover-bg))!important;`,
		`[data-ov-theme-layer="custom"] .btn-outline:hover:not(:disabled):not(.btn-disabled){background:var(--ov-btn-hover-bg,var(--ov-button-hover-bg))!important;`,
	} {
		if !strings.Contains(html, fragment) {
			t.Fatalf("base theme system missing %q", fragment)
		}
	}
	if strings.Contains(html, `[data-ov-theme-layer="custom"] [data-automation-yaml-indent-rail]{background-color:var(--ov-yaml-indent-rail,var(--ov-border-strong))!important}`) {
		t.Fatal("imported-theme YAML rail CSS must not override the active inline rail color with !important")
	}
	if strings.Contains(html, `[data-ov-theme-layer="custom"]{--ov-subtle-border:var(--ov-surface-raised)`) {
		t.Fatal("imported-theme subtle borders must not inherit the raised-surface color")
	}
	if strings.Contains(html, `--ov-subtle-border:color-mix(`) {
		t.Fatal("imported-theme subtle borders must use precomputed palette colors for older webviews")
	}
	if !strings.Contains(html, "highlight-github-dark.min.css") {
		t.Fatal("base layout must preserve the native Highlight.js stylesheet")
	}
	if strings.Contains(html, `[data-ov-theme-layer="custom"] [data-automation-yaml-indent-rail]{background-color:var(--ov-yaml-indent-rail,var(--ov-subtle-border))`) {
		t.Fatal("imported-theme YAML rails must not fall back to the surface-raised alias")
	}
	chatUserStart := strings.Index(html, `[data-ov-theme-layer="custom"] .chat-bubble-user-msg,[data-ov-theme-layer="custom"] .chat-bubble-assistant-msg{`)
	if chatUserStart < 0 {
		t.Fatal("expected imported-theme shared chat-bubble override")
	}
	chatUserEnd := strings.Index(html[chatUserStart:], `[data-ov-theme-layer="custom"] .chat-input-container`)
	if chatUserEnd < 0 {
		t.Fatal("expected imported-theme chat input override after bubble styles")
	}
	chatUserCSS := html[chatUserStart : chatUserStart+chatUserEnd]
	if strings.Contains(chatUserCSS, `background-color: var(--ov-button-bg)`) || strings.Contains(chatUserCSS, `background:var(--ov-button-bg)`) || strings.Contains(chatUserCSS, `color: var(--ov-button-fg)`) || strings.Contains(chatUserCSS, `color:var(--ov-button-fg)`) {
		t.Fatal("imported-theme user chat bubbles should stay neutral surfaces, not primary/accent button fills")
	}
	if strings.Contains(chatUserCSS, `.chat-bubble-user-msg{`) || strings.Contains(chatUserCSS, `--ov-border-strong`) {
		t.Fatal("imported-theme user chat bubbles should not receive a separate high-contrast border")
	}
	chatInputStart := strings.Index(html, `[data-ov-theme-layer="custom"] .chat-input-container{`)
	if chatInputStart < 0 {
		t.Fatal("expected imported-theme chat input CSS block")
	}
	chatInputEnd := strings.Index(html[chatInputStart:], `[data-ov-theme-layer="custom"] .chat-bubble-user-msg code`)
	if chatInputEnd < 0 {
		t.Fatal("expected imported-theme chat input CSS block before chat code styles")
	}
	chatInputCSS := html[chatInputStart : chatInputStart+chatInputEnd]
	if strings.Contains(chatInputCSS, `border:1px solid var(--ov-border)`) {
		t.Fatal("imported-theme chat input should use the same subtle border as chat bubbles")
	}
	dropzoneBaseline := strings.Index(html, `[data-ov-theme-layer="custom"] .task-drop-zone { border-color: transparent !important; }`)
	dropzoneDragOver := strings.Index(html, `[data-ov-theme-layer="custom"] .task-drop-zone.drag-over { border-color: var(--ov-focus) !important; background-color: transparent !important; }`)
	if dropzoneBaseline < 0 || dropzoneDragOver < 0 || dropzoneDragOver < dropzoneBaseline {
		t.Fatal("imported-theme task dropzone drag-over border must override the transparent baseline while preserving dashed geometry")
	}
	for _, broadOverride := range []string{`[data-color-theme] { background-color: var(--ov-content-bg); }`,
		`[data-color-theme] .sidebar-aside { background-color: var(--ov-sidebar-bg); border-color: var(--ov-border); }`,
		`[data-color-theme] .card,`,
		`[data-color-theme] .border-base-300,`,
		`[data-color-theme] .modal-box {`,
		`[data-color-theme] .drag-over {`,
		`[data-color-theme] .task-selected {`,
		`[data-color-theme] .category-drop-zone,`,
		`[data-color-theme] #schedule-timeline-container {`,
		`[data-color-theme] [data-automation-yaml-panel] {`,
		`[data-color-theme] .chat-bubble-user-msg {`,
		`[data-color-theme] .chat-bubble-assistant-msg {`,
		`[data-color-theme] .chat-input-container {`,
		`[data-color-theme] .stream-thinking summary {`,
		`[data-color-theme] .ov-loading-dots {`,
		`[data-color-theme] .ov-task-result-start-btn {`,
		`[data-color-theme] #selection-counter {`,
		`[data-color-theme] .toggle {`,
		"[data-color-theme] {\n--ov-account-limit-track:",
		"[data-color-theme] {\n--ov-account-limit-fill:",
		`[data-color-theme] .btn-primary,`, `[data-color-theme] .btn-ghost:hover,`,
	} {
		if strings.Contains(html, broadOverride) {
			t.Fatalf("native OpenVibely defaults must not be captured by broad exact-theme override %q", broadOverride)
		}
	}
}

func TestImportedThemeSubtleBordersBlendWithCardSurface(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render Base: %v", err)
	}
	html := buf.String()
	for _, fragment := range []string{
		`[data-ov-theme-layer="custom"]{background-color:var(--ov-content-bg)}`,
		`[data-ov-theme-layer="custom"] .card,`,
		`[data-ov-theme-layer="custom"] .dropdown-content:not(.ov-menu){background-color:var(--ov-surface)!important;border-color:var(--ov-subtle-border)!important}`,
		`[data-ov-theme-layer="custom"] .hljs * { color: var(--ov-syntax-foreground); }`,
	} {
		if !strings.Contains(html, fragment) {
			t.Fatalf("imported-theme styling missing %q", fragment)
		}
	}
	if strings.Contains(html, `--ov-subtle-border:color-mix(`) {
		t.Fatal("imported-theme subtle borders must use precomputed palette colors for older webviews")
	}
	if !strings.Contains(html, "highlight-github-dark.min.css") {
		t.Fatal("base layout must preserve the native Highlight.js stylesheet")
	}
	if strings.Contains(html, `[data-ov-theme-layer="custom"]{--ov-subtle-border:var(--ov-surface-raised)`) {
		t.Fatal("imported-theme subtle borders must not inherit the raised-surface color")
	}
}

func TestBuiltInThemeRuntimeMigratesPersistsAndToggles(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render Base: %v", err)
	}
	html := buf.String()
	marker := "var exactKey = 'openvibely.colorTheme';"
	idx := strings.Index(html, marker)
	if idx < 0 {
		t.Fatal("theme init script not rendered")
	}
	start := strings.LastIndex(html[:idx], "<script>")
	if start < 0 {
		t.Fatal("theme init script start not found")
	}
	start += len("<script>")
	endRel := strings.Index(html[start:], "</script>")
	if endRel < 0 {
		t.Fatal("theme init script end not found")
	}
	themeScript := html[start : start+endRel]
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to execute the rendered built-in theme script")
	}
	js := `
	const themeScript = ` + strconv.Quote(themeScript) + `;
	const catalogJSON = ` + strconv.Quote(themes.RuntimeCatalogJSON()) + `;
	function run(initialStore, systemLight) {
	  const store = Object.assign({}, initialStore || {});
	  const attrs = {};
	  const styleVars = {};
	  const listeners = {};
	  global.localStorage = {
	    getItem(k) { return Object.prototype.hasOwnProperty.call(store, k) ? store[k] : null; },
	    setItem(k, v) { store[k] = String(v); },
	    removeItem(k) { delete store[k]; }
	  };
	  global.window = { location: { protocol: 'http:' }, matchMedia() { return { matches: !!systemLight }; } };
	  global.document = {
	    readyState: 'loading',
	    addEventListener(name, fn) { listeners[name] = fn; },
	    documentElement: {
	      setAttribute(k, v) { attrs[k] = String(v); },
	      getAttribute(k) { return attrs[k] || ''; },
	      removeAttribute(k) { delete attrs[k]; },
	      style: { removeProperty(k) { delete styleVars[k]; }, setProperty(k, v) { if (!/^--ov-[a-z0-9-]+$/.test(k)) throw new Error('unsafe css var ' + k); styleVars[k] = String(v); } }
	    },
	    getElementById(id) { return id === 'ov-theme-catalog' ? { getAttribute() { return catalogJSON; } } : null; },
	    querySelectorAll() { return []; }
	  };
	  eval(themeScript);
	  return { store, attrs, styleVars, listeners, api: window.openVibelyThemes };
	}let legacy = run({ theme: 'light' }, false);
if (legacy.attrs['data-theme'] !== 'light') throw new Error('legacy light mode did not migrate to light mode');
if (legacy.attrs['data-color-theme'] !== 'openvibely-light') throw new Error('legacy light mode did not choose OpenVibely light theme');
if (legacy.attrs['data-ov-theme-layer'] !== 'native') throw new Error('OpenVibely light should use the native theme layer');
if (Object.prototype.hasOwnProperty.call(legacy.store, 'openvibely.colorTheme')) throw new Error('legacy migration should not create an exact theme preference');
if (Object.keys(legacy.styleVars).some(k => !k.startsWith('--ov-surface-'))) throw new Error('native theme must not override accent or syntax variables');
legacy.api.apply('github-light');
if (!legacy.styleVars['--ov-bg']) throw new Error('custom palette not applied');
legacy.api.apply('openvibely-dark');
if (Object.keys(legacy.styleVars).some(k => !k.startsWith('--ov-surface-'))) throw new Error('custom variables survived switch to native');
if (legacy.styleVars['--ov-surface-default-page'] !== '#15191E') throw new Error('Dark surface definition was not applied');
legacy.api.apply('openvibely-light');
if (legacy.styleVars['--ov-surface-default-page'] !== '#FFFFFF' || legacy.styleVars['--ov-surface-layered-frame'] !== '#F0F0F0') throw new Error('Light did not replace Dark surface colors');
let invalid = run({ 'openvibely.colorTheme': 'missing-theme-id' }, false);
if (Object.prototype.hasOwnProperty.call(invalid.store, 'openvibely.colorTheme')) throw new Error('invalid exact theme id was not removed');
if (invalid.attrs['data-color-theme'] !== 'openvibely-indigo') throw new Error('invalid exact theme did not fall back to Indigo');
for (const systemLight of [false, true]) {
  const fresh = run({}, systemLight);
  if (fresh.attrs['data-color-theme'] !== 'openvibely-indigo' || fresh.attrs['data-ov-theme-layer'] !== 'custom' || !fresh.styleVars['--ov-bg']) throw new Error('fresh install must apply the Indigo palette');
}
for (const saved of [{theme:'dark'}, {'openvibely.colorTheme':'openvibely-dark'}]) {
  const existing = run(saved, false);
  if (existing.attrs['data-color-theme'] !== 'openvibely-dark' || existing.attrs['data-ov-theme-layer'] !== 'native') throw new Error('saved Classic theme changed');
}
let selected = run({}, false);
selected.api.applySystemMode('dark');
if (selected.attrs['data-color-theme'] !== 'openvibely-indigo') throw new Error('system dark must use Indigo');
selected.api.applySystemMode('light');
if (selected.attrs['data-color-theme'] !== 'openvibely-light') throw new Error('system light changed');
selected.api.apply('vscode-default-high-contrast');
if (selected.attrs['data-theme'] !== 'dark') throw new Error('high-contrast dark did not retain dark mode');
if (selected.attrs['data-color-theme-kind'] !== 'high-contrast-dark') throw new Error('high-contrast dark kind was lost');
if (selected.attrs['data-ov-theme-layer'] !== 'custom') throw new Error('imported theme did not enable the custom theme layer');
selected.api.apply('catppuccin-mocha');
if (selected.attrs['data-ov-theme-layer'] !== 'custom' || selected.attrs['data-color-theme'] !== 'catppuccin-mocha') throw new Error('palette theme did not enable the custom theme layer');
selected.api.apply('openvibely-dark');
if (selected.attrs['data-ov-theme-layer'] !== 'native') throw new Error('OpenVibely default did not restore the native theme layer');
selected.api.apply('vscode-default-high-contrast');
if (selected.store['openvibely.colorTheme'] !== 'vscode-default-high-contrast') throw new Error('selection did not persist exact high-contrast theme');
`
	if output, err := exec.Command(node, "-e", js).CombinedOutput(); err != nil {
		t.Fatalf("rendered built-in theme runtime failed: %v\n%s", err, output)
	}
}

func TestBuiltInThemeRuntimeSerializesPreferenceSaves(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render Base: %v", err)
	}
	html := buf.String()
	marker := "var exactKey = 'openvibely.colorTheme';"
	idx := strings.Index(html, marker)
	if idx < 0 {
		t.Fatal("theme init script not rendered")
	}
	start := strings.LastIndex(html[:idx], "<script>")
	if start < 0 {
		t.Fatal("theme init script start not found")
	}
	start += len("<script>")
	endRel := strings.Index(html[start:], "</script>")
	if endRel < 0 {
		t.Fatal("theme init script end not found")
	}
	themeScript := html[start : start+endRel]
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to execute the rendered built-in theme script")
	}
	js := `
	const themeScript = ` + strconv.Quote(themeScript) + `;
	const catalogJSON = ` + strconv.Quote(themes.RuntimeCatalogJSON()) + `;
	const flush = () => new Promise(r => setTimeout(r, 0));
	// Each page holds /ui/preferences requests in flight until the test settles them,
	// so the test controls delivery order the way a slow network would.
	function page() {
	  const store = {};
	  const attrs = {};
	  const styleVars = {};
	  const inflight = [];
	  const server = { theme: '' };
	  global.localStorage = {
	    getItem(k) { return Object.prototype.hasOwnProperty.call(store, k) ? store[k] : null; },
	    setItem(k, v) { store[k] = String(v); },
	    removeItem(k) { delete store[k]; }
	  };
	  global.window = { location: { protocol: 'http:' }, matchMedia() { return { matches: false }; } };
	  global.fetch = function(url, opts) {
	    const body = JSON.parse(opts.body);
	    return new Promise((resolve, reject) => inflight.push({ theme: body.theme, resolve, reject }));
	  };
	  global.document = {
	    readyState: 'loading',
	    addEventListener() {},
	    documentElement: {
	      setAttribute(k, v) { attrs[k] = String(v); },
	      getAttribute(k) { return attrs[k] || ''; },
	      removeAttribute(k) { delete attrs[k]; },
	      style: { removeProperty(k) { delete styleVars[k]; }, setProperty(k, v) { styleVars[k] = String(v); } }
	    },
	    getElementById(id) { return id === 'ov-theme-catalog' ? { getAttribute() { return catalogJSON; } } : null; },
	    querySelectorAll() { return []; }
	  };
	  const p = { attrs, inflight, server };
	  p.load = function() { eval(themeScript); p.api = window.openVibelyThemes; };
	  // settle resolves the oldest in-flight save; ok=true means the server stored it.
	  p.settle = async function(ok) {
	    const req = inflight.shift();
	    if (!req) throw new Error('no preference save is in flight');
	    if (ok) { server.theme = req.theme; req.resolve({ ok: true }); } else { req.reject(new Error('network down')); }
	    await flush();
	  };
	  return p;
	}
	// reload simulates a full page load: the server renders the stored preference into data-ui-theme.
	function reload(p) {
	  Object.keys(p.attrs).forEach(k => delete p.attrs[k]);
	  p.attrs['data-ui-theme'] = p.server.theme;
	  p.load();
	  return p.attrs['data-color-theme'];
	}
	(async () => {
	  let p = page();
	  p.load();
	  p.api.apply('openvibely-light');
	  p.api.apply('openvibely-dark');
	  if (p.attrs['data-color-theme'] !== 'openvibely-dark') throw new Error('UI did not switch to the second theme immediately');
	  if (p.inflight.length !== 1) throw new Error('second theme save was sent before the first finished (in flight: ' + p.inflight.length + ')');
	  await p.settle(true);
	  if (p.inflight.length !== 1) throw new Error('queued theme save was not sent after the first finished');
	  await p.settle(true);
	  if (p.server.theme !== 'openvibely-dark') throw new Error('stored preference is ' + p.server.theme + ', want openvibely-dark');
	  if (reload(p) !== 'openvibely-dark') throw new Error('reloaded theme did not match the second choice');

	  p = page();
	  p.load();
	  p.api.apply('openvibely-light');
	  p.api.apply('openvibely-dark');
	  p.api.apply('openvibely-indigo');
	  if (p.inflight.length !== 1) throw new Error('three rapid theme choices sent more than one save at a time (in flight: ' + p.inflight.length + ')');
	  while (p.inflight.length) await p.settle(true);
	  if (p.server.theme !== 'openvibely-indigo') throw new Error('three rapid choices stored ' + p.server.theme + ', want openvibely-indigo');
	  if (reload(p) !== 'openvibely-indigo') throw new Error('reloaded theme did not match the final of three choices');

	  p = page();
	  p.load();
	  p.api.apply('openvibely-light');
	  p.api.apply('openvibely-dark');
	  if (p.inflight.length !== 1) throw new Error('rejected-save case sent a second save too early (in flight: ' + p.inflight.length + ')');
	  await p.settle(false);
	  if (p.inflight.length !== 1) throw new Error('rejected theme save blocked the later choice');
	  await p.settle(true);
	  if (p.server.theme !== 'openvibely-dark') throw new Error('final choice was not stored after a rejected save, stored ' + p.server.theme);
	  if (reload(p) !== 'openvibely-dark') throw new Error('reloaded theme did not match the final choice after a rejected save');
	})().catch(e => { console.error(e.message); process.exitCode = 1; });
`
	if output, err := exec.Command(node, "-e", js).CombinedOutput(); err != nil {
		t.Fatalf("theme preference saves were not serialized: %v\n%s", err, output)
	}
}

func TestVSCodeThemeAttributionDocumentsFallbackRules(t *testing.T) {
	data, err := os.ReadFile("../../../docs/licenses/vscode-built-in-themes.md")
	if err != nil {
		t.Fatalf("read attribution doc: %v", err)
	}
	doc := string(data)
	for _, fragment := range []string{
		"## Semantic Color Mapping",
		"Missing, transparent, or invalid upstream colors are not emitted directly",
		"Muted text and borders are derived by mixing validated foreground and background colors",
		"Button foregrounds, button hover foregrounds, secondary button colors, and status button foregrounds fall back",
		"Selection, hover, and diff backgrounds fall back to generated `rgba(...)` colors",
		"Code-block and syntax colors prefer VS Code editor and token scopes",
	} {
		if !strings.Contains(doc, fragment) {
			t.Fatalf("attribution doc missing fallback/derivation fragment %q", fragment)
		}
	}
}

func TestSidebarSettingsLinkIsInUserMenu(t *testing.T) {
	var buf bytes.Buffer
	if err := Sidebar([]models.Project{}, "project-1").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render Sidebar: %v", err)
	}
	html := buf.String()
	navStart := strings.Index(html, `aria-label="Main navigation"`)
	footerStart := strings.Index(html, `class="sidebar-footer`)
	if navStart == -1 || footerStart == -1 {
		t.Fatal("sidebar main navigation or footer not rendered")
	}
	if strings.Count(html, `data-settings-entry data-nav-base="/settings"`) != 1 {
		t.Fatal("sidebar must render exactly one Settings link")
	}
	if strings.Contains(html[navStart:footerStart], `data-settings-entry data-nav-base="/settings"`) {
		t.Fatal("Settings link must not be rendered in the main navigation list")
	}
	footer := html[footerStart:]
	_, menu, ok := strings.Cut(footer, `id="sidebar-user-menu"`)
	if !ok {
		t.Fatal("missing user menu")
	}
	menu, _, _ = strings.Cut(menu, "</ul>")
	for _, item := range []string{`id="account-menu-avatar"`, `id="account-menu-membership"`, `Personal account`, `data-settings-entry data-nav-base="/settings"`, `Settings</a>`, `Create organization`, `Manage organization`, `id="sidebar-logout-label"`} {
		_, menu, ok = strings.Cut(menu, item)
		if !ok {
			t.Fatalf("missing or misplaced user menu item %s", item)
		}
	}
}
