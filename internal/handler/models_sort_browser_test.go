package handler

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/openvibely/openvibely/web/templates/pages"
)

const modelsSortBrowserPassMarker = `id="browser-result" data-status="pass"`

func requireModelsSortBrowserProcess(t *testing.T, ctx context.Context, out []byte, err error) {
	t.Helper()
	if bytes.Contains(out, []byte(modelsSortBrowserPassMarker)) {
		return
	}
	if ctx.Err() != nil {
		t.Fatalf("chrome timed out: %v\n%s", ctx.Err(), out)
	}
	if err != nil {
		t.Fatalf("chrome failed: %v\n%s", err, out)
	}
}

func TestBrowserFunctional_ChannelsNameSortBrowserOrdersMixedCards(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping browser regression in short mode")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome/Chromium executable not found")
	}

	view := pages.ChannelsSettingsView{
		CurrentProjectID: "project-channels-browser",
		NativeAccounts:   []service.NativeAccount{{Connection: channel.Connection{ID: "mail", Provider: "email", DisplayName: "inbox"}}},
		HasGitHubChannel: true,
		HasSlackChannel:  true,
		HasXChannel:      true,
		XAccounts:        channelSortXAccounts(),
		Sort:             "name_desc",
		WebhooksHasMore:  true,
		ChannelTargets: []models.ChannelTarget{
			{ID: "outbound-target", Name: "Team destination", Platform: "slack", TargetID: "channel-1"},
		},
	}
	for i := 0; i < 20; i++ {
		webhook := models.WebhookEndpoint{
			ID: fmt.Sprintf("webhook-%02d", i), Name: fmt.Sprintf("Webhook %02d", 19-i), Enabled: true,
		}
		if i == 0 {
			webhook.ID = "alpha-github-hook"
			webhook.Name = "GitHub"
		} else if i == 1 {
			webhook.ID = "upper-accent-hook"
			webhook.Name = "Äz webhook"
		}
		view.Webhooks = append(view.Webhooks, webhook)
	}
	nextView := view
	nextView.Webhooks = []models.WebhookEndpoint{
		{ID: "zulu-github-hook", Name: "GitHub", Enabled: true},
		{ID: "mix-hook", Name: "mix webhook", Enabled: true},
		{ID: "lower-accent-hook", Name: "äa webhook", Enabled: true},
	}
	nextView.WebhooksHasMore = false
	var nextContent bytes.Buffer
	if err := pages.SettingsContent(nextView).Render(context.Background(), &nextContent); err != nil {
		t.Fatalf("render next Channels page: %v", err)
	}
	var content bytes.Buffer
	if err := pages.SettingsContent(view).Render(context.Background(), &content); err != nil {
		t.Fatalf("render Channels content: %v", err)
	}
	var base bytes.Buffer
	if err := layout.Base("Channels sort browser", nil, view.CurrentProjectID).Render(context.Background(), &base); err != nil {
		t.Fatalf("render base: %v", err)
	}
	var local []string
	for _, line := range strings.Split(base.String(), "\n") {
		local = append(local, stripExternalAssetTags(line))
	}
	page := strings.Replace(stripHeadStyles(strings.Join(local, "\n")), "</main>", content.String()+"</main>", 1)
	runner := `<script>
	(function() {
		function finish(status, message) {
			var result = document.createElement('div');
			result.id = 'browser-result';
			result.setAttribute('data-status', status);
			result.textContent = message;
			document.body.appendChild(result);
		}
		function run() {
			var root = document.getElementById('channels-container');
			if (!root || !root._openVibelyCardPaginationState) {
				setTimeout(run, 25);
				return;
			}
			var webhookCount = root.querySelectorAll('[data-webhook-id]').length;
			if (webhookCount < 21) {
				window._channelsLoadAttempts = (window._channelsLoadAttempts || 0) + 1;
				if (window._channelsLoadAttempts > 80) {
					finish('fail', 'timed out loading Channels window; webhooks=' + webhookCount);
					return;
				}
				window.scrollTo(0, document.documentElement.scrollHeight);
				window.dispatchEvent(new Event('scroll'));
				setTimeout(run, 25);
				return;
			}
			var names = Array.prototype.map.call(
				document.querySelectorAll('#channel-card-list [data-card-sort-name]'),
				function(card) { return card.getAttribute('data-card-sort-name'); }
			);
			function foldASCII(value) {
				return value.replace(/[A-Z]/g, function(char) { return String.fromCharCode(char.charCodeAt(0) + 32); });
			}
			function compareCodePoints(left, right) {
				var leftPoints = Array.from(left), rightPoints = Array.from(right);
				for (var i = 0; i < Math.min(leftPoints.length, rightPoints.length); i++) {
					var leftPoint = leftPoints[i].codePointAt(0), rightPoint = rightPoints[i].codePointAt(0);
					if (leftPoint !== rightPoint) return leftPoint < rightPoint ? -1 : 1;
				}
				return leftPoints.length < rightPoints.length ? -1 : (leftPoints.length > rightPoints.length ? 1 : 0);
			}
			var sorted = names[0] === 'Outbound Message Targets' && names.every(function(name, index) {
				if (index < 2) return true;
				return compareCodePoints(foldASCII(names[index - 1]), foldASCII(name)) >= 0;
			});
			var fixedGitHub = root.querySelector('[data-channel-type="github"]');
			var initialGitHubWebhook = root.querySelector('[data-webhook-id="alpha-github-hook"]');
			var appendedGitHubWebhook = root.querySelector('[data-webhook-id="zulu-github-hook"]');
			var equalNameOrder = !!(appendedGitHubWebhook && initialGitHubWebhook && fixedGitHub &&
				(appendedGitHubWebhook.compareDocumentPosition(initialGitHubWebhook) & Node.DOCUMENT_POSITION_FOLLOWING) &&
				(initialGitHubWebhook.compareDocumentPosition(fixedGitHub) & Node.DOCUMENT_POSITION_FOLLOWING));
			var upperAccent = root.querySelector('[data-webhook-id="upper-accent-hook"]');
			var lowerAccent = root.querySelector('[data-webhook-id="lower-accent-hook"]');
			var nonASCIIOrder = !!(upperAccent && lowerAccent &&
				(lowerAccent.compareDocumentPosition(upperAccent) & Node.DOCUMENT_POSITION_FOLLOWING));
			var complete = names.length === 29 && names.indexOf('Email inbox') !== -1 && names.indexOf('mix webhook') !== -1 && names.indexOf('X @company') !== -1 && names.indexOf('X @support') !== -1 && names.indexOf('Outbound Message Targets') !== -1;
			var xBox = root.querySelector('[data-channel-type="x"] [data-card-selection-gutter] input');
			var slackBox = root.querySelector('[data-channel-type="slack"] [data-card-selection-gutter] input');
			function bulkPrompt() {
				root.querySelector('[data-card-delete-selected]').click();
				var dialog = root.querySelector('[data-card-bulk-confirm]');
				var text = dialog.open && dialog.querySelector('#channels-bulk-description').textContent;
				dialog.querySelector('[data-card-bulk-confirm-cancel]').click();
				return text;
			}
			var warning = 'Selected X accounts will be disconnected from all assigned projects. This action cannot be undone.';
			xBox.click();
			if (bulkPrompt() !== warning) return finish('fail', 'missing X disconnect warning');
			slackBox.click();
			if (bulkPrompt() !== warning) return finish('fail', 'missing mixed selection warning');
			xBox.click();
			if (bulkPrompt() !== 'This action cannot be undone.') return finish('fail', 'stale X warning');
			finish(sorted && equalNameOrder && nonASCIIOrder && complete ? 'pass' : 'fail', names.join('|') + '; equalNameOrder=' + equalNameOrder + '; nonASCIIOrder=' + nonASCIIOrder);
		}
		setTimeout(run, 50);
	})();
	</script>`
	page = strings.Replace(page, "</body>", runner+"</body>", 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/channels" {
			w.Header().Set(cardPageHasMoreHeader, "false")
			_, _ = w.Write(nextContent.Bytes())
			return
		}
		_, _ = w.Write([]byte(page))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, chrome,

		"--headless=new", "--disable-gpu", "--no-sandbox", "--disable-dev-shm-usage",
		"--disable-background-networking", "--disable-extensions", "--no-default-browser-check", "--no-first-run",
		"--virtual-time-budget=3000", "--dump-dom", srv.URL,
	)
	out, runErr := runHandlerBrowserProcess(t, cmd)
	requireModelsSortBrowserProcess(t, ctx, out, runErr)
	dom := string(out)
	if !strings.Contains(dom, modelsSortBrowserPassMarker) {
		idx := strings.Index(dom, `id="browser-result"`)
		if idx >= 0 {
			end := min(idx+700, len(dom))
			t.Fatalf("browser regression failed: %s", html.UnescapeString(dom[idx:end]))
		}
		t.Fatalf("browser regression did not report a result; DOM length=%d", len(dom))
	}
}

func geometryToolbarFixture(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	for _, config := range []pages.CardListToolbarConfig{
		{PageKey: "channels-geometry", Sort: "name_asc", SortOptions: []pages.CardListOption{{Value: "name_asc", Label: "Name A–Z"}, {Value: "name_desc", Label: "Name Z–A"}}},
		{PageKey: "automations-geometry", Sort: "updated_asc", SortOptions: []pages.CardListOption{{Value: "name_asc", Label: "Name A–Z"}, {Value: "updated_asc", Label: "Least recently updated"}}},
	} {
		buf.WriteString(`<div data-geometry-toolbar>`)
		if err := pages.CardListToolbar(config).Render(context.Background(), &buf); err != nil {
			t.Fatalf("render geometry toolbar: %v", err)
		}
		buf.WriteString(`</div>`)
	}
	return buf.String()
}
