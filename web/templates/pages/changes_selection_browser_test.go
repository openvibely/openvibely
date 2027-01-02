package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
)

// Exercise the shipped cascade with unsupported color functions, as on older
// desktop WebKit. Checking class names alone misses transparent active fills.
func TestBrowserComponent_ChangesSelectionLegacyColors(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	legacyCSS := strings.NewReplacer("oklch(", "unsupported-oklch(", "color-mix(", "unsupported-color-mix(")
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprint("legacy=", legacy), func(t *testing.T) {
			// Render the actual toolbar, freezing its initial state for cascade checks.
			task := &models.Task{ID: "selection", WorktreeBranch: "topic", MergeStatus: models.MergeStatusPending}
			toolbar := components.DiffViewer("diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-old\n+new\n", task.ID, []models.ReviewComment{{}}, "inline", changesSplitAction(task, nil, false))
			page := fragmentDocument(t, templ.Join(templ.Raw(`<style>.btn { transition:none !important; }</style>`), toolbar))
			html := regexp.MustCompile(`(?s)<script\b[^>]*>.*?</script>`).ReplaceAllString(string(page), "")
			if legacy {
				html = legacyCSS.Replace(html)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, ".css") {
					recorder := httptest.NewRecorder()
					if static.ServeAsset(recorder, r) {
						w.Header().Set("Content-Type", "text/css")
						css := recorder.Body.String()
						if legacy {
							css = legacyCSS.Replace(css)
						}
						fmt.Fprint(w, css)
						return
					}
				}
				if r.URL.Path != "/" {
					w.WriteHeader(204)
					return
				}
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprint(w, html)
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL, "changes-selection", func(b *composerFocusCDP) {
				b.waitFor("fixture ready", `String(document.readyState === 'complete' && !!document.querySelector('#diff-btn-inline'))`, "true")
				// Resolve the initial picker skeleton, leaving settings accessible
				// when the primary action is disabled.
				b.evaluate(`(()=>{const toggle=document.querySelector('[data-changes-settings-toggle]');toggle.disabled=false;toggle.removeAttribute('data-picker-skeleton');const primary=document.querySelector('[data-changes-primary]');primary.removeAttribute('aria-busy');primary.setAttribute('aria-disabled','false');primary.textContent='Fast-forward';return 'ready'})()`)
				for _, theme := range []string{"dark", "light", "custom"} {
					b.evaluate(fmt.Sprintf(`(function(){var root=document.documentElement;root.dataset.theme=%q;root.dataset.colorTheme='openvibely-'+%q;root.removeAttribute('data-ov-theme-layer');root.style.cssText='';if(%q==='custom'){root.dataset.ovThemeLayer='custom';root.style.cssText='--ov-button-bg:#2468ac;--ov-button-fg:#ffffff;--ov-surface-raised:#eeeeee;--ov-content-bg:#ffffff;--ov-text:#111111;--ov-border:#888888;--ov-hover-bg:#dddddd;--ov-success:#228833;--ov-success-foreground:#ffffff';}return 'ok';})()`, theme, theme, theme))
					pair := [2]string{"#diff-btn-inline", "#diff-btn-split"}
					for turn := 0; turn < 2; turn++ {
						selected, other := pair[turn], pair[1-turn]
						result := b.evaluate(fmt.Sprintf(`(function(){var selected=document.querySelector(%q),other=document.querySelector(%q);selected.classList.add('btn-active');other.classList.remove('btn-active');var a=getComputedStyle(selected),b=getComputedStyle(other);return String(a.backgroundColor!==b.backgroundColor && a.backgroundColor!=='rgba(0, 0, 0, 0)' && a.color!==a.backgroundColor);})()`, selected, other))
						if result != "true" {
							t.Fatalf("%s selected %s has no visible highlight: %s", theme, selected, result)
						}
					}
					caretMatch := b.evaluate(`(function(){var split=document.querySelector('[data-changes-split]'),primary=split.querySelector('[data-changes-primary]'),caret=split.querySelector('[data-changes-settings-toggle]'),active=document.querySelector('#diff-btn-inline');active.classList.add('btn-active');split.dataset.primaryDisabled='true';primary.disabled=true;var a=getComputedStyle(active),c=getComputedStyle(caret);var ok=a.backgroundColor===c.backgroundColor && a.color===c.color;split.dataset.primaryDisabled='false';primary.disabled=false;return String(ok);})()`)
					if caretMatch != "true" {
						t.Fatalf("%s disabled-action settings caret should match active join button color", theme)
					}
					expectedPrimary, expectedReview := "rgb(85, 155, 112)", "rgb(47, 53, 64)"
					if theme == "light" {
						expectedPrimary, expectedReview = "rgb(46, 160, 67)", "rgb(204, 204, 204)"
					} else if theme == "custom" {
						expectedPrimary, expectedReview = "rgb(34, 136, 51)", "rgb(221, 221, 221)"
					}
					ctaColorsOK := b.evaluate(fmt.Sprintf(`(function(){var primary=document.querySelector('[data-changes-primary]'),review=document.querySelector('#review-toolbar .ov-review-submit');return String(getComputedStyle(primary).backgroundColor===%q && getComputedStyle(review).backgroundColor===%q);})()`, expectedPrimary, expectedReview))
					if ctaColorsOK != "true" {
						t.Fatalf("%s CTA colors should use green merge primary (%s) and neutral Submit Review (%s)", theme, expectedPrimary, expectedReview)
					}
					if theme == "custom" {
						customHoverOK := b.evaluate(`(function(){var primary=document.querySelector('[data-changes-primary]'),review=document.querySelector('#review-toolbar .ov-review-submit');var p=getComputedStyle(primary),r=getComputedStyle(review);return String(p.getPropertyValue('--ov-btn-hover-border').trim()==='transparent' && p.getPropertyValue('--ov-btn-hover-bg').trim()==='#228833' && r.getPropertyValue('--ov-btn-hover-bg').trim()==='#dddddd');})()`)
						if customHoverOK != "true" {
							t.Fatalf("custom theme Changes hover tokens should not fall back to generic button hover")
						}
					}
				}
			})
		})
	}
}
