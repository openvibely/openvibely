package pages

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func channelSettingsFragment(t *testing.T, view ChannelsSettingsView) templ.Component {
	t.Helper()
	loader, err := conversationLoader()
	require.NoError(t, err)
	return templ.Join(templ.Raw(loader), SettingsContent(view))
}

func channelFixtureData() ([]models.Project, ChannelsSettingsView, channel.Snapshot) {
	projects := []models.Project{models.AllProjectsOption(), {ID: "first", Name: "Studio"}, {ID: "second", Name: "Remote"}}
	view := defaultChannelsSettingsView("first")
	view.ManagedBots, view.NativeAvailable, view.ManageInbound = true, true, true
	view.CurrentProjectName = "Studio"
	view.Inbound = []channel.InboundSummary{{ID: "retryable", Provider: "slack", Project: "Studio", Connection: "One", Status: "pending", Attempts: 2, Retryable: true, Version: 4}, {ID: "blocked", Provider: "telegram", Project: "Studio", Connection: "Two", Status: "failed", Version: 2}}
	for _, id := range []string{"one", "two"} {
		name := id + strings.Repeat("workspace", 8)
		view.NativeAccounts = append(view.NativeAccounts, service.NativeAccount{Connection: channel.Connection{ID: id, Provider: "slack", DisplayName: name, Account: "B200", Enabled: true, Revision: 5}, Assignment: channel.Assignment{Active: id == "one", Revision: 3}, Bot: &service.BotFields{Name: name, Mode: "manual", HasToken: true}})
	}
	mail := channel.Snapshot{Provider: "email", RequireRunAs: true, CanEditDefaults: true, Fields: channel.Fields("email")}
	values := func(id string) map[string]channel.Effective {
		v := map[string]channel.Effective{}
		for k, field := range mail.Fields {
			v[k] = channel.Document{}.Resolve(id, k, field)
		}
		return v
	}
	mail.Defaults = values("")
	for _, id := range []string{"one", "two"} {
		mail.Accounts = append(mail.Accounts, channel.AccountPolicy{ID: id, Name: id + "@example.org", Values: values(id)})
	}
	mail.Index()
	return projects, view, mail
}

func serveChannelSettingsFixture(t *testing.T, handle ...http.HandlerFunc) string {
	t.Helper()
	projects, view, mail := channelFixtureData()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		id := r.URL.Query().Get("project_id")
		var content templ.Component
		switch r.URL.Path {
		case "/channels":
			current := view
			current.CurrentProjectID = id
			if id == models.AllProjectsID {
				current.NativeAvailable = false
				current.NativeAccounts = append([]service.NativeAccount(nil), view.NativeAccounts...)
				for _, provider := range []string{"discord", "telegram", "email"} {
					current.NativeAccounts = append(current.NativeAccounts, service.NativeAccount{Connection: channel.Connection{ID: provider, Provider: provider, DisplayName: provider, Revision: 4}})
				}
				current.XAccounts = []XAccountCard{{Selection: XAccountSelection("social", 2, "scope"), Status: service.XConnectionStatus{Username: "studio", Configured: true}}}
				current.Webhooks = []models.WebhookEndpoint{{ID: "hook", Name: "hook", ProjectID: "first"}}
				for _, name := range []string{"work", "personal"} {
					current.NativeAccounts = append(current.NativeAccounts, service.NativeAccount{
						Connection: channel.Connection{ID: name, Provider: "github", DisplayName: name, Enabled: true, Revision: 3},
						GitHub:     &service.GitHubChannel{ID: name, Name: name, Mode: "pat", Enabled: true, Revision: 3},
					})
				}
			}
			content = SettingsContent(current)
		case "/channels/inbound", "/channels/account", "/channels/bulk", "/channels/github/bulk":
			if len(handle) == 0 {
				http.NotFound(w, r)
				return
			}
			handle[0](w, r)
			return
		case "/channels/permissions":
			if r.URL.Query().Has("provider") {
				assert.Contains(t, []string{"first", "second"}, id)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode([]channel.Snapshot{mail})
				return
			}
			content = ChannelPermissionsContent(projects, id)
		case "/channels/routing":
			content = ChannelPermissionsContent(projects, id, "Routing")
		case "/channels/access":
			assert.Contains(t, []string{"first", "second"}, id)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accounts":[{"ID":"one","Name":"Studio","Provider":"slack","Enabled":true,"Active":true}]}`))
			return
		default:
			w.WriteHeader(http.StatusNoContent)
			return
		}
		ctx := models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID, IsServerAdmin: true})
		if r.Header.Get("HX-Request") != "true" {
			ctx = templ.WithChildren(ctx, content)
			content = layout.Base("Channels", projects, id)
		}
		if err := content.Render(ctx, w); err != nil && r.Context().Err() == nil {
			t.Error(err)
		}
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func setChannelSettingsViewport(b *composerFocusCDP, width int) {
	b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 760, "deviceScaleFactor": 1, "mobile": width < 500}, nil)
}

// The shell switches navigation modes on resize. Wait for that layout before
// measuring the Permissions toolbar or opening a sender popover.
func setPermissionsViewport(b *composerFocusCDP, width int) {
	setChannelSettingsViewport(b, width)
	b.evaluateAwait(`new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve('resized'))))`)
}

func TestBrowserComponent_ChannelPermissionsBulkLayout(t *testing.T) {
	projects, _, mail := channelFixtureData()
	server := fragmentFixture(t, templ.Join(templ.Raw(`<main class="h-full overflow-auto p-4">`), ChannelPermissionsContent(projects, "first"), templ.Raw(`</main>`)), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/channels/permissions" || r.URL.Query().Get("project_id") != "first" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]channel.Snapshot{mail})
	}))
	defer server.Close()
	runFragmentCDP(t, chatNavigationChromePath(t), server.URL, "bulk-layout", func(b *composerFocusCDP) {
		b.waitFor("permissions", `String(!!document.querySelector('.cp-field'))`, "true")
		b.evaluate(`document.querySelector('.cp-tabs button:nth-child(3)').click(); 'inbound'`)
		for _, width := range []int{1280, 768, 375, 320} {
			setPermissionsViewport(b, width)
			assert.Equal(t, "ok", b.evaluate(`(()=>{
				const q=s=>document.querySelector('[data-permissions] '+s),box=()=>q('.cp-check').getBoundingClientRect(),initial=box();
				q('.cp-check').click();
				const bulk=q('[data-bulk]'),bounds=bulk.getBoundingClientRect(),issues=[];
				if(initial.top!==box().top||initial.left!==box().left)issues.push('checkbox moved');
				if(!bulk.querySelector('[aria-label="Run as for Allow all"]'))issues.push('missing Run as');
				for(const el of bulk.querySelectorAll('button,select')){
					const r=el.getBoundingClientRect();
					if(r.top<bounds.top-1||r.bottom>bounds.bottom+1||r.right>bounds.right+1||r.left<bounds.left-1||!r.width)
						issues.push([el.ariaLabel||el.textContent,r.left,r.top,r.width,r.height]);
				}
				q('.cp-check').click();
                const row=()=>q('.cp-check[aria-label$="(one)"]');
                row().scrollIntoView({block:'center',behavior:'instant'});
                const r=row().getBoundingClientRect();
                if(document.elementFromPoint(r.left+r.width/2,r.top+r.height/2)!==row())return 'covered account';
                row().click();
                if(!row().checked||q('.cp-check[aria-label$="(two)"]').checked||bulk.hidden)return 'incorrect selection';
                row().click();
                return issues.length?JSON.stringify([bounds,issues]):'ok';
			})()`), "width %d", width)
		}
	})
}

func TestBrowserComponent_ChannelConnectionLayout(t *testing.T) {
	_, view, _ := channelFixtureData()
	server := fragmentFixture(t, templ.Join(templ.Raw(`<main id="main-content" class="h-full overflow-auto p-4">`), channelSettingsFragment(t, view), templ.Raw(`</main>`)), http.NotFoundHandler())
	defer server.Close()
	runFragmentCDP(t, chatNavigationChromePath(t), server.URL, "connection-layout", func(b *composerFocusCDP) {
		b.waitFor("render", `document.readyState`, "complete")
		require.Equal(t, "0", b.evaluate(`String(document.querySelectorAll('[data-channel-type="outbound-targets"],#outbound_targets_modal').length)`))
		for _, width := range []int{1280, 768, 375, 320} {
			setChannelSettingsViewport(b, width)
			assert.Equal(t, "ok", b.evaluate(`(()=>{
				const container=document.querySelector('#channels-container'),issues=[];
				const cards=container.querySelectorAll('[data-channel-type=slack]');
                if(cards.length!==2)return 'expected both Slack cards';
                for(const card of cards) {
					if(card.getBoundingClientRect().right>container.getBoundingClientRect().right+1||card.scrollWidth>card.clientWidth+1) issues.push([card.dataset.modal,card.clientWidth,card.scrollWidth,container.clientWidth]);
					card.click();
					const d=document.querySelector('dialog[open]'),f=d.querySelector('form'),box=d.querySelector('.modal-box');
					if(d.id!==card.dataset.modal||d.id!=='account-'+f.elements.connection.value)return 'wrong account';
					if(box.scrollWidth>box.clientWidth+1)issues.push(['modal',box.clientWidth,box.scrollWidth]);
					for(const operation of ['save','disconnect']){
                      const el=f.querySelector('[name=operation][value='+operation+']');
                      el.scrollIntoView({block:'center',behavior:'instant'});
                      const r=el.getBoundingClientRect();
                      if(!el.textContent.trim()||el.disabled||!el.contains(document.elementFromPoint(r.left+r.width/2,r.top+r.height/2)))issues.push(operation);
                    }
                    d.close();
				}
				return issues.length?JSON.stringify(issues):'ok';
			})()`), "width %d", width)
		}
	})
}

func TestBrowserFunctional_ChannelAssignmentAndQueue(t *testing.T) {
	url := serveChannelSettingsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "first", r.URL.Query().Get("project_id"))
		if r.URL.Path == "/channels/account" {
			assert.Equal(t, "POST", r.Method)
			for name, want := range map[string]string{"operation": "save", "provider": "slack", "connection": "two", "revision": "5"} {
				assert.Equal(t, want, r.PostFormValue(name), name)
			}
			http.Error(w, "internal conflict", http.StatusConflict)
			return
		}
		if r.Method == "GET" {
			_ = InboundMessages("first", []channel.InboundSummary{{ID: "blocked", Provider: "telegram", Project: "Studio", Connection: "Two", Status: "failed", Version: 3}}).Render(r.Context(), w)
			return
		}
		assert.Equal(t, "POST", r.Method)
		switch r.PostFormValue("action") {
		case "retry":
			assert.Equal(t, "retryable", r.PostFormValue("id"))
			assert.Equal(t, "4", r.PostFormValue("version"))
			http.Error(w, "internal conflict", http.StatusConflict)
		case "dismiss":
			assert.Equal(t, "blocked", r.PostFormValue("id"))
			assert.Equal(t, "3", r.PostFormValue("version"))
			_ = InboundMessages("first", nil).Render(r.Context(), w)
		default:
			t.Error("unexpected queue action")
		}
	})
	runComposerFocusCDP(t, chatNavigationChromePath(t), url+"/channels?project_id=first", "queue-assignment", func(b *composerFocusCDP) {
		b.waitFor("render", `document.readyState`, "complete")
		require.Equal(t, "ok", b.evaluate(`(()=>{
			const q=s=>document.querySelector('#channels-container '+s);
			const ids=Array.from(document.querySelectorAll('#channels-container [id]'),el=>el.id);
			if(ids.length!==new Set(ids).size)return 'duplicate IDs '+ids.filter((id,i)=>ids.indexOf(id)!==i);
			q('[data-modal=account-two]').click();
			const form=q('#account-two form');
			if(!q('#account-two').open||form.elements.assigned||form.elements.default)return 'assignment';
   form.querySelector('[value=save]').click();return 'ok';
		})()`))
		b.waitFor("account conflict", `document.querySelector('#account-two output').textContent`, "Connection changed. Refresh and try again.")
		require.Equal(t, "true", b.evaluate(`String(document.querySelector('#account-two').open)`))
		b.evaluate(`document.querySelector('#account-two').close();'closed'`)
		setChannelSettingsViewport(b, 375)
		b.evaluate(`window.queueErrors=[];window.addEventListener('error',e=>queueErrors.push(e.message));'watch'`)
		b.click(`#channel-inbound [value=retry]`)
		b.waitFor("stale retry", `document.querySelector('#channel-inbound output').textContent`, "Message or access changed. Refresh to check the latest status.")
		require.Equal(t, "2", b.evaluate(`String(document.querySelectorAll('#channel-inbound [value=dismiss]:enabled').length)`))
		b.click(`#channel-inbound [hx-get]`)
		b.waitFor("updated failure", `String(!!document.querySelector('#channel-inbound input[name=version][value="3"]')&&!document.querySelector('#channel-inbound [value=retry],.htmx-settling,.htmx-swapping'))`, "true")
		b.click(`#channel-inbound [value=dismiss]`)
		b.waitFor("dismissed", `document.querySelector('#channel-inbound h3').textContent`, "Failed Messages (0)")
		require.Empty(t, b.evaluate(`queueErrors.join('; ')`))
	})
}

func TestBrowserFunctional_ChannelSettingsNavigationAndKeyboard(t *testing.T) {
	url := serveChannelSettingsFixture(t)
	runComposerFocusCDP(t, chatNavigationChromePath(t), url+"/channels?project_id=first", "permission-nav", func(b *composerFocusCDP) {
		b.waitFor("connections active", `String(!!document.querySelector('#appearance-settings-nav [data-nav-base="/channels"][aria-current=page]'))`, "true")
		b.click(`#appearance-settings-nav [data-nav-base="/channels/permissions"]`)
		ready := `String(location.pathname==='/channels/permissions'&&new URLSearchParams(location.search).get('project_id')==='first'&&!!document.querySelector('.cp-field')&&!document.querySelector('.htmx-settling,.htmx-swapping'))`
		b.waitFor("permissions", ready, "true")
		b.navigateHistory(-1)
		b.waitFor("back to connections", `String(location.pathname==='/channels'&&!!document.querySelector('#channel-card-list')&&!document.querySelector('.htmx-settling,.htmx-swapping'))`, "true")
		b.navigateHistory(1)
		b.waitFor("forward to permissions", ready, "true")
		key := func(key string, code int, text string) {
			for _, event := range []string{"keyDown", "keyUp"} {
				b.call("Input.dispatchKeyEvent", map[string]any{"type": event, "key": key, "code": key, "windowsVirtualKeyCode": code, "text": text}, nil)
			}
		}
		b.evaluate(`document.querySelector('.cp-tabs button:nth-child(3)').click();'inbound'`)
		for _, width := range []int{1280, 768, 375, 320} {
			setChannelSettingsViewport(b, width)
			b.evaluate(`document.querySelector('.cp-row:nth-child(2) .cp-check').focus();'focus'`)
			key("Tab", 9, "")
			require.Equal(t, "true", b.evaluate(`String(document.activeElement.matches('.cp-field[data-source-focus]')&&document.activeElement.getAttribute('aria-description').includes('Default list'))`))
			key("Enter", 13, "\r")
			b.waitFor("focused popup", `String(!!document.activeElement.closest('.cp-popup:popover-open'))`, "true")
			assert.Equal(t, "ok", b.evaluate(`(()=>{const p=document.querySelector('.cp-popup'),r=p.getBoundingClientRect();return r.left>=0&&r.right<=innerWidth&&r.top>=0&&r.bottom<=innerHeight&&p.scrollWidth<=p.clientWidth+1?'ok':JSON.stringify([r,p.clientWidth,p.scrollWidth])})()`), "width %d", width)
			key("Escape", 27, "")
			b.waitFor("escape restores field", `String(!document.querySelector('.cp-popup:popover-open')&&document.activeElement===document.querySelector('.cp-field'))`, "true")
		}
		require.Equal(t, "true", b.evaluate(`String(Array.from(document.querySelectorAll('.settings-mobile-nav [aria-current=page]')).some(el=>el.dataset.navBase==='/channels/permissions'&&el.offsetWidth))`))
		loads := b.loads
		b.evaluate(`const p=document.querySelector('[data-permissions] [data-project]');p.value='second';p.dispatchEvent(new Event('change'));'change'`)
		b.waitForPageLoad(loads)
		b.waitFor("second project", `String(new URLSearchParams(location.search).get('project_id')==='second'&&document.querySelector('[data-permissions] [data-project]')?.value==='second'&&!!document.querySelector('.cp-field'))`, "true")
		b.click(`.settings-mobile-nav [data-nav-base="/channels"]`)
		b.waitFor("mobile connections", `String(location.pathname==='/channels'&&new URLSearchParams(location.search).get('project_id')==='second'&&!!document.querySelector('#channel-card-list'))`, "true")
	})
	for _, page := range []string{"permissions", "routing"} {
		path := "/channels/" + page
		runComposerFocusCDP(t, chatNavigationChromePath(t), url+path+"?project_id="+models.AllProjectsID, page+"-all", func(b *composerFocusCDP) {
			b.waitFor("render", `document.readyState`, "complete")
			require.Equal(t, "Select a project to configure channel "+page+".", b.evaluate(`document.querySelector('[data-permissions] > p').innerText`))
			require.Equal(t, ",first,second", b.evaluate(`Array.from(document.querySelector('[data-permissions] [data-project]').options,o=>o.value).join(',')`))
			for _, width := range []int{1600, 320} {
				setPermissionsViewport(b, width)
				require.Equal(t, "ok", b.evaluate(`(()=>{
					const root=document.querySelector('[data-permissions]'), project=root.querySelector('[data-project]');
					if(!project.labels.length||project.selectedOptions[0].textContent!=='Select a project')return 'project selector';
					if(Array.from(root.querySelectorAll('.cp-tabs,.cp-tools,[data-table]')).some(el=>el.offsetWidth))return 'visible controls';
					if(root.scrollWidth>root.clientWidth+1||root.clientWidth>760||project.getBoundingClientRect().top<root.querySelector('h1').getBoundingClientRect().bottom)return 'layout';
					return 'ok';
				})()`), "%s width %d", page, width)
			}
			loads := b.loads
			b.evaluate(`const p=document.querySelector('[data-permissions] [data-project]');p.value='first';p.dispatchEvent(new Event('change'));'change'`)
			b.waitForPageLoad(loads)
			b.waitFor("project controls", `String(!!document.querySelector('[data-permissions] .cp-field')?.offsetWidth)`, "true")
			require.Equal(t, path, b.evaluate(`location.pathname`))
		})
	}
}

func TestBrowserFunctional_ChannelBulkDelete(t *testing.T) {
	calls := make(chan []string, 2)
	var attempts atomic.Int32
	url := serveChannelSettingsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/channels/bulk", r.URL.Path)
		assert.Equal(t, "DELETE", r.Method)
		assert.Equal(t, "first", r.URL.Query().Get("project_id"))
		var req struct {
			IDs []string `json:"ids"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		calls <- req.IDs
		w.Header().Set("Content-Type", "application/json")
		if attempts.Add(1) > 1 {
			_, _ = w.Write([]byte(`{"deleted":2}`))
			return
		}
		w.WriteHeader(409)
		_, _ = w.Write([]byte(`{"message":"Selection changed"}`))
	})
	runComposerFocusCDP(t, chatNavigationChromePath(t), url+"/channels?project_id=first", "bulk-connections", func(b *composerFocusCDP) {
		b.waitFor("selection", `String(document.querySelectorAll('[data-channel-type=slack] [data-card-selection-gutter] input:not(:disabled)').length)`, "2")
		require.Equal(t, "ok", b.evaluate(`(()=>{const q=s=>document.querySelector('#channels-container '+s);
 for (const id of ['one','two']) q('[data-modal=account-'+id+'] [data-card-selection-gutter] input').click();
 if(document.querySelector('dialog[open]'))return 'checkbox opened editor';
 q('[data-card-delete-selected]').click();const confirm=q('[data-card-bulk-confirm]');
 if(!confirm.open||!confirm.textContent.includes('all assigned projects'))return 'missing warning';
 q('[data-card-bulk-confirm-cancel]').click();return confirm.open?'cancel failed':'ok';})()`))
		require.Empty(t, calls)
		require.Equal(t, "ok", b.evaluate(`(()=>{
    const q=s=>document.querySelector('#channels-container '+s);
    q('[data-card-delete-selected]').click();
    q('[data-card-bulk-confirm-delete]').click();
    if(q('[data-card-bulk-confirm]').open)return 'confirmation stayed open';
    q('[data-card-delete-selected]').click();
    return q('[data-card-bulk-confirm]').open?'duplicate confirmation':'ok';
  })()`))
		b.waitFor("conflict toast", `document.querySelector('.toast-notification.alert-error .toast-message-container .text-sm')?.textContent || ''`, "Selection changed")
		require.Equal(t, "2 selected", b.evaluate(`document.querySelector('[data-card-selected-count]').textContent`))
		require.Len(t, calls, 1)
		want := []string{"channel:account:5:one", "channel:account:5:two"}
		require.ElementsMatch(t, want, <-calls)
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 375, "height": 800, "deviceScaleFactor": 1, "mobile": true}, nil)
		require.Equal(t, "ok", b.evaluate(`(()=>{
    const q=s=>document.querySelector('#channels-container '+s);
    if(q('[data-card-bulk-confirm]').open)return 'conflict reopened confirmation';
    q('[data-card-select-loaded]').click();
    q('[data-card-select-mode]').click();
    for(const id of ['one','two']){
      const box=q('[data-modal=account-'+id+'] [data-card-selection-gutter] input');
      if(!box.getClientRects().length || box.checked)return 'mobile selection unavailable';
      box.click();
    }
    q('[data-card-mobile-delete]').click();
    if(!q('[data-card-bulk-confirm]').open)return 'missing mobile confirmation';
    q('[data-card-bulk-confirm-delete]').click();return 'ok';
  })()`))
		b.waitFor("success", `String(!document.querySelector('[data-card-bulk-confirm]').open && document.querySelector('[data-card-selected-count]').textContent==='0 selected')`, "true")
		require.Len(t, calls, 1)
		require.ElementsMatch(t, want, <-calls)
	})
}

func TestBrowserFunctional_GitHubConnectionDelete(t *testing.T) {
	calls := make(chan []string, 3)
	url := serveChannelSettingsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/channels/github/bulk", r.URL.Path)
		assert.Equal(t, "DELETE", r.Method)
		var req struct {
			IDs []string `json:"ids"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		calls <- req.IDs
		w.Header().Set("Content-Type", "application/json")
		if len(req.IDs) == 1 {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"Refresh Channels"}`))
			return
		}
		_, _ = w.Write([]byte(`{"deleted":2}`))
	})
	runComposerFocusCDP(t, chatNavigationChromePath(t), url+"/channels?project_id="+models.AllProjectsID, "github-delete", func(b *composerFocusCDP) {
		b.waitFor("personal selection", `String(document.querySelectorAll('[data-github] [data-card-selection-gutter] input:not(:disabled)').length)`, "2")
		require.Equal(t, "ok", b.evaluate(`(()=>{
 const q=s=>document.querySelector('#channels-container '+s);
 q('[data-modal=account-personal] [data-card-selection-gutter] input').click();
 const menu=q('[data-modal=account-work] [data-menu-dropdown]');
 menu.querySelector('button').click();
 const remove=menu.querySelector('[data-github-delete]');
 if(!remove.getClientRects().length)return 'missing menu action';
 remove.click();
 const dialog=q('[data-card-bulk-confirm]');
 if(!dialog.open||!dialog.textContent.includes('all assigned projects'))return 'missing confirmation';
 if(q('[data-card-bulk-confirm-title]').textContent!=='Delete GitHub work?')return 'wrong target';
 q('[data-card-bulk-confirm-delete]').click();
 if(dialog.open)return 'dialog stayed open';
 remove.click();return dialog.open?'duplicate confirmation':'ok';})()`))
		b.waitFor("conflict toast", `document.querySelector('.toast-notification.alert-error .toast-message-container .text-sm')?.textContent || ''`, "Refresh Channels")
		require.Len(t, calls, 1)
		require.Equal(t, []string{"channel:account:3:work"}, <-calls)
		require.Equal(t, "ok", b.evaluate(`(()=>{
 const q=s=>document.querySelector('#channels-container '+s);
 if(!q('[data-modal=account-personal] [data-card-selection-gutter] input').checked)return 'lost previous selection';
 q('[data-modal=account-work] [data-card-selection-gutter] input').click();
 q('[data-card-delete-selected]').click();
 if(!q('[data-card-bulk-confirm-title]').textContent.includes('2 selected'))return 'wrong bulk count';
 q('[data-card-bulk-confirm-delete]').click();return 'ok';})()`))
		b.waitFor("success", `document.querySelector('[data-card-selected-count]').textContent`, "0 selected")
		require.Len(t, calls, 1)
		require.ElementsMatch(t, []string{"channel:account:3:work", "channel:account:3:personal"}, <-calls)
	})
}

func TestBrowserFunctional_AllProjectsChannelBulkDelete(t *testing.T) {
	calls := make(chan []string, 2)
	url := serveChannelSettingsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/channels/bulk", r.URL.Path)
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, models.AllProjectsID, r.URL.Query().Get("project_id"))
		var req struct {
			IDs []string `json:"ids"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		calls <- req.IDs
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"deleted":9}`))
	})
	runComposerFocusCDP(t, chatNavigationChromePath(t), url+"/channels?project_id="+models.AllProjectsID, "all-channels", func(b *composerFocusCDP) {
		b.waitFor("mixed selection", `String(document.querySelectorAll('#channels-container [data-card-selection-gutter] input:not(:disabled)').length)`, "9")
		require.Equal(t, "ok", b.evaluate(`(()=>{
			const q=s=>document.querySelector('#channels-container '+s);
			q('[data-card-select-loaded]').click();
			q('[data-card-delete-selected]').click();
			const dialog=q('[data-card-bulk-confirm]');
			if(!dialog.open||!dialog.textContent.includes('9 selected')||!dialog.textContent.includes('all assigned projects')||!dialog.textContent.includes('X accounts'))return 'incomplete confirmation';
			q('[data-card-bulk-confirm-delete]').click();return dialog.open?'still open':'ok';
		})()`))
		b.waitFor("selection cleared", `document.querySelector('[data-card-selected-count]').textContent`, "0 selected")
		require.Len(t, calls, 1)
		require.ElementsMatch(t, []string{"channel:account:5:one", "channel:account:5:two", "channel:account:4:discord", "channel:account:4:telegram", "channel:account:4:email", "channel:account:3:work", "channel:account:3:personal", "channel:x:2:social:scope", "hook"}, <-calls)
	})
}

func TestBrowserFunctional_ChannelBulkCleanupWarning(t *testing.T) {
	url := serveChannelSettingsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/channels/bulk", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"local_deleted":true,"message":"Local deletion completed. Verify access on X."}`))
	})
	runComposerFocusCDP(t, chatNavigationChromePath(t), url+"/channels?project_id="+models.AllProjectsID, "cleanup-warning", func(b *composerFocusCDP) {
		b.waitFor("selection", `String(!!document.querySelector('#channels-container [data-card-selection-gutter] input'))`, "true")
		b.evaluate(`(()=>{
			const list=document.querySelector('#channels-container');
			window.oldXCard=list.querySelector('[data-channel-type=x][data-card-select-id]');
			list.querySelector('[data-card-select-loaded]').click();
			list.querySelector('[data-card-delete-selected]').click();
			list.querySelector('[data-card-bulk-confirm-delete]').click();return 'confirmed';
		})()`)
		b.waitFor("cleanup warning", `document.querySelector('.toast-notification.alert-error .toast-message-container .text-sm')?.textContent || ''`, "Local deletion completed. Verify access on X.")
		b.waitFor("list refreshed", `String(window.oldXCard && !window.oldXCard.isConnected && document.querySelector('[data-card-selected-count]')?.textContent==='0 selected')`, "true")
	})
}

func TestBrowserFunctional_XConnectionDelete(t *testing.T) {
	var requests atomic.Int32
	url := serveChannelSettingsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/channels/bulk", r.URL.Path)
		assert.Equal(t, models.AllProjectsID, r.URL.Query().Get("project_id"))
		var body struct{ IDs []string }
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, []string{"channel:x:2:social:scope"}, body.IDs)
		w.Header().Set("Content-Type", "application/json")
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"X account changed or unavailable. Refresh Channels."}`))
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"local_deleted":true,"message":"Local deletion completed. Verify subscription removal and revoke app access on X."}`))
	})
	runComposerFocusCDP(t, chatNavigationChromePath(t), url+"/channels?project_id="+models.AllProjectsID, "x-delete", func(b *composerFocusCDP) {
		b.waitFor("X menu", `String(!!document.querySelector('[data-channel-type=x] [data-card-selection-gutter]'))`, "true")
		b.evaluate(`window.oldXCard=document.querySelector('[data-channel-type=x][data-card-select-id]');
			window.checkedCard=document.querySelector('[data-modal=account-personal] [data-card-selection-gutter] input');
			checkedCard.click(); 'ready'`)
		remove := `(()=>{
			const menu=oldXCard.querySelector('[data-menu-dropdown]');
			menu.querySelector('button').click();
			menu.querySelector('button.text-error').click();
			const dialog=document.querySelector('#channels-container [data-card-bulk-confirm]');
			if(!dialog.open)return 'missing shared confirmation';
			if(!dialog.querySelector('[data-card-bulk-confirm-title]').textContent.includes('@studio'))return 'missing account';
			if(!dialog.textContent.includes('disconnected from all assigned projects')||dialog.textContent.includes('Edit Project'))return 'incorrect scope';
			dialog.querySelector('[data-card-bulk-confirm-delete]').click();
			return dialog.open?'still open':'ok';
		})()`
		require.Equal(t, "ok", b.evaluate(remove))
		b.waitFor("stale selection", `String(document.querySelector('.toast-notification.alert-error')?.textContent.includes('Refresh Channels'))`, "true")
		require.Equal(t, "true", b.evaluate(`String(oldXCard.isConnected && checkedCard.isConnected && checkedCard.checked)`))
		require.Equal(t, "ok", b.evaluate(remove))
		b.waitFor("revocation warning", `String(Array.from(document.querySelectorAll('.toast-notification.alert-error')).some(t=>t.textContent.includes('revoke app access on X')))`, "true")
		b.waitFor("list refresh", `String(!oldXCard.isConnected && document.querySelector('[data-card-selected-count]')?.textContent==='0 selected')`, "true")
		require.Equal(t, int32(2), requests.Load())
	})
}
