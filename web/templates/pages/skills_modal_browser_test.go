package pages

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_SkillEditModalCloseDoesNotLeaveCardFocusOutline(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	projectID := "project-skill-modal-focus"
	skill := SkillCard{
		Handle:      "focus_skill",
		Name:        "Focus Skill",
		Description: "A skill opened from its card.",
		Scope:       "project",
		Source:      "project",
		Content:     "Skill body",
		Enabled:     true,
	}

	var base bytes.Buffer
	if err := layout.Base("Skill modal focus", nil, projectID).Render(context.Background(), &base); err != nil {
		t.Fatalf("render skill modal base: %v", err)
	}
	var fragment bytes.Buffer
	if err := SkillsContentForProjectPage([]SkillCard{skill}, true, projectID, false).Render(context.Background(), &fragment); err != nil {
		t.Fatalf("render skill modal fragment: %v", err)
	}
	page := strings.Replace(base.String(), "</body>", fragment.String()+"</body>", 1)
	for _, external := range []string{
		static.URL("app.css"),
		static.URL("app-utilities.css"),
		static.URL("vendor/htmx.min.js"),
		static.URL("vendor/idiomorph-ext.min.js"),
		static.URL("vendor/marked.min.js"),
		static.URL("vendor/highlight.min.js"),
		"wails://wails/runtime.js",
	} {
		replacement := "/empty.js"
		if strings.HasSuffix(external, ".css") {
			replacement = "/empty.css"
		}
		page = strings.ReplaceAll(page, external, replacement)
	}
	page = strings.Replace(page, "</head>", `<style>
		.dropdown:not(.dropdown-open):not(:focus-within) > .dropdown-content { display: none; }
		.card { display: block; width: 460px; min-height: 96px; margin: 24px; border: 1px solid rgb(61, 66, 77); border-radius: 12px; background: white; }
		.card-body { padding: 16px; }
		.hidden { display: none !important; }
		dialog:not([open]) { display: none; }
		.card:focus { outline: 2px solid transparent; outline-offset: 2px; }
		.card:focus-visible { outline: 2px solid currentColor; outline-offset: 2px; }
		.modal-box { background: white; padding: 24px; }
	</style></head>`, 1)

	detail, err := json.Marshal(map[string]any{
		"handle":      skill.Handle,
		"scope":       skill.Scope,
		"name":        skill.Name,
		"description": skill.Description,
		"content":     skill.Content,
		"enabled":     skill.Enabled,
		"always_use":  skill.AlwaysUse,
		"files":       []string{},
	})
	if err != nil {
		t.Fatalf("marshal skill detail: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == fmt.Sprintf("/skills/%s/details", skill.Handle) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(detail)
			return
		}
		if r.URL.Path == "/empty.css" {
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			return
		}
		if r.URL.Path == "/empty.js" {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(page))
	}))
	defer server.Close()

	runComposerFocusCDP(t, chrome, server.URL, "skill-modal-focus", func(browser *composerFocusCDP) {
		cardSelector := `[data-skill-handle="focus_skill"]`
		// Layout scripts reflow the shell on load; measuring earlier misses the card.
		browser.waitFor("skill card", fmt.Sprintf(`document.readyState === 'complete' && document.querySelector(%q) ? 'ready' : 'waiting'`, cardSelector), "ready")
		browser.click(cardSelector + ` .card-body > .pr-12`)
		browser.waitFor("skill edit modal", `document.getElementById('skill_modal') && document.getElementById('skill_modal').open ? 'open' : 'closed'`, "open")
		browser.click(`#skill_modal .ov-modal-close`)
		browser.waitFor("skill edit modal close", `document.getElementById('skill_modal') && !document.getElementById('skill_modal').open ? 'closed' : 'open'`, "closed")
		browser.waitFor("skill card focus release", fmt.Sprintf(`document.activeElement !== document.querySelector(%q) ? 'released' : 'focused'`, cardSelector), "released")

		state := browser.evaluate(fmt.Sprintf(`(function(){
			var card = document.querySelector(%q);
			var style = getComputedStyle(card);
			return [document.activeElement === card, card.matches(':focus-visible'), style.outlineStyle, style.outlineWidth].join('|');
		})()`, cardSelector))
		parts := strings.Split(state, "|")
		if len(parts) != 4 || parts[0] != "false" || parts[2] != "none" {
			t.Fatalf("skill card retained modal-close focus outline: %q", state)
		}
	})
}

func TestBrowserFunctional_SkillSearchRestoresCompletePage(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var grew atomic.Bool
	skills := []SkillCard{{Handle: "first", Name: "First"}, {Handle: "second", Name: "Second"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/skills" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Query().Get("card_page") == "1" {
			items := skills
			if r.URL.Query().Get("search") == "first" {
				items = items[:1]
			}
			w.Header().Set("X-OpenVibely-Card-Page-Has-More", "false")
			if grew.Load() {
				if r.URL.Query().Get("search") == "third" {
					items = []SkillCard{{Handle: "third", Name: "Third"}}
				} else {
					w.Header().Set("X-OpenVibely-Card-Page-Has-More", "true")
				}
			}
			_ = SkillsContentForProjectPage(items, true, "default", false).Render(r.Context(), w)
			return
		}
		_ = SkillsPage(nil, "default", skills, true, false).Render(r.Context(), w)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/skills", "skill-search", func(b *composerFocusCDP) {
		b.waitFor("skills visible", `String(document.readyState==="complete" && !!document.querySelector('[data-skill-handle="second"]')?.offsetHeight)`, "true")
		b.evaluate(`window.querySkill = value => {
		  const input=document.querySelector('[data-card-search]');
		  input.value=value; input.dispatchEvent(new Event('input',{bubbles:true}));
		}; window.firstCard=document.querySelector('[data-skill-handle="first"]'); querySkill('first'); 'filtered'`)
		b.waitFor("filtered list refreshed", `String(!firstCard.isConnected && location.search.includes('search=first'))`, "true")
		if got := b.evaluate(`(() => {
		 const second=document.querySelector('[data-skill-handle="second"]');
		 if (!second || second.offsetHeight) return 'other skill should be hidden in place';
		 querySkill('');
		 return second.offsetHeight?'restored':'missing';
		})()`); got != "restored" {
			t.Fatal(got)
		}
		grew.Store(true)
		b.evaluate(`querySkill('third'); 'search after growth'`)
		b.waitFor("server filter after collection grows past one page", `String(!!document.querySelector('[data-skill-handle="third"]')?.offsetHeight)`, "true")
	})
}
