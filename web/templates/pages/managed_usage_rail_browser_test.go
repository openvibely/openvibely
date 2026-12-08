package pages

import (
	"bytes"
	"encoding/json"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestBrowserFunctional_ManagedUsageRail(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var mu sync.Mutex
	free, failed, guest := false, false, false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			var b bytes.Buffer
			if err := Chat([]models.Project{{ID: "project", Name: "Project"}}, "project", nil, nil, nil, nil, nil, false, false, 50).Render(r.Context(), &b); err != nil {
				t.Error(err)
			}
			w.Write(b.Bytes())
		case "/api/analytics/usage":
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("projection") == "accounts" {
				json.NewEncoder(w).Encode(map[string]any{"accounts": []map[string]string{{"key": "ov", "provider": "openvibely", "identity": "Test account"}}})
				return
			}
			mu.Lock()
			isFree, isFailed, isGuest := free, failed, guest
			mu.Unlock()
			daily, weekly, monthly := 25.0, 50.0, 75.0
			if isFree {
				daily, weekly, monthly = 100, 100, 100
			}
			errText := ""
			if isFailed {
				errText = "offline"
			}
			account := map[string]any{"provider": "openvibely", "plan_type": "Test plan", "limits": []map[string]any{
				{"limit_key": "daily", "label": "Daily limit", "window_minutes": 1440, "used_percent": daily},
				{"limit_key": "weekly", "label": "Weekly limit", "window_minutes": 10080, "used_percent": weekly},
				{"limit_key": "monthly", "label": "Monthly limit", "used_percent": monthly},
			}, "managed_credit": map[string]any{"included_micro_usd": 0, "purchased_micro_usd": 1234567, "use_extra_credit": true, "billing_url": "https://openvibely.ai/billing/inference"}}
			if isGuest {
				account = map[string]any{"provider": "openvibely", "guest": true, "guest_provider_id": "guest-provider", "guest_status": "Free guest access", "plan_type": "Free guest"}
				errText = ""
			}
			json.NewEncoder(w).Encode(map[string]any{"snapshots": map[string]any{"ov": map[string]any{"account_limits": []any{account}, "error": errText, "resets": map[string]any{"available_count": 0}}}})
		default:
			w.WriteHeader(204)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "managed-usage-rail", func(b *composerFocusCDP) {
		b.waitFor("managed meter", `String(!!document.querySelector('.rail-account[data-key="ov"]'))`, "true")
		// This scenario exercises the two-ring logo style, not the default dots.
		b.evaluate(`openVibelyDisplay.set('meters','logos'); 'ring style'`)
		b.waitFor("two rings and existing theme icon", `String(document.querySelectorAll('[data-key="ov"] svg circle').length===2 && !!document.querySelector('[data-key="ov"] .ov-provider-icon-light') && !!document.querySelector('[data-key="ov"] .ov-provider-icon-dark'))`, "true")
		b.click(`[data-key="ov"]`)
		b.waitFor("three popup meters", `String(document.querySelectorAll('#rail-account-popup [role="meter"]').length)`, "3")
		b.waitFor("credit and management link", `String(document.getElementById('rail-account-popup').textContent.includes('$1.234567') && document.getElementById('rail-account-popup').textContent.includes('Use extra credit: On') && document.querySelector('#rail-account-popup a').href==='https://openvibely.ai/billing/inference')`, "true")
		mu.Lock()
		free = true
		mu.Unlock()
		b.evaluate(`document.querySelector('#rail-account-popup [data-action="refresh"]').click(); 'refresh'`)
		b.waitFor("zero quota stays visible at zero", `String([...document.querySelectorAll('#rail-account-popup [role="meter"]')].every(m=>m.getAttribute('aria-valuenow')==='0') && document.querySelectorAll('[data-key="ov"] svg circle').length===2)`, "true")
		mu.Lock()
		failed = true
		mu.Unlock()
		b.evaluate(`document.querySelector('#rail-account-popup [data-action="refresh"]').click(); 'refresh'`)
		b.waitFor("stale warning retains credit", `String(document.getElementById('rail-account-popup').textContent.includes('Usage is stale') && document.getElementById('rail-account-popup').textContent.includes('$1.234567'))`, "true")
		b.evaluate(`window.open = () => ({opener:null, close(){}}); window.htmx.ajax=async(method,url,options)=>{window.reconnectURL=url; window.reconnectTarget=options.target; options.target.innerHTML='<dialog id="provider-edit-ov-connection" class="provider-settings-modal"></dialog>'}; window.ovProviderEdit=async(id,reconnect,browser)=>{window.reconnectArgs=[id,reconnect,!!browser]; document.getElementById('provider-edit-'+id).showModal()}; const a=window.openVibelyAccountRail.accounts[0]; a.needsReauth=true; a.provider_connection_id='ov-connection'; document.querySelector('[data-key="ov"]').click(); document.querySelector('[data-key="ov"]').click(); 'ready'`)
		b.click(`#rail-account-popup [data-action="reconnect"]`)
		b.waitFor("reconnect preserves project", `window.reconnectURL`, `/providers/ov-connection/reconnect?project_id=project`)
		b.waitFor("reconnect opens correct account", `JSON.stringify(window.reconnectArgs)`, `["ov-connection",true,true]`)
		b.waitFor("reconnect leaves current page intact", `String(window.reconnectTarget!==document.getElementById('main-content') && !!document.querySelector('[data-chat-transcript]'))`, "true")
		b.evaluate(`document.getElementById('provider-edit-ov-connection').close(); 'close editor'`)
		b.click(`[data-key="ov"]`)
		b.evaluate(`window.openVibelyAccountRail.accounts[0].needsReauth=false; document.querySelector('[data-key="ov"]').click(); document.querySelector('[data-key="ov"]').click(); 'reset'`)
		mu.Lock()
		guest = true
		mu.Unlock()
		b.evaluate(`document.querySelector('#rail-account-popup [data-action="refresh"]').click(); 'refresh'`)
		b.waitFor("guest popup without credit", `String(JSON.stringify([...document.getElementById('rail-account-popup').children].map(n=>n.textContent)) === JSON.stringify(['OpenVibely', 'Free guest', 'Sign in']) && !document.getElementById('rail-account-popup').textContent.includes('$') && !document.querySelector('#rail-account-popup [role="meter"]') && !!document.querySelector('#rail-account-popup [data-action="sign-in"]'))`, "true")
		b.waitFor("guest rail uses OV icon without allowance", `String(document.querySelectorAll('[data-key="ov"] svg circle').length===0 && !!document.querySelector('[data-key="ov"] .ov-provider-icon-light'))`, "true")
		b.evaluate(`window.open = () => ({opener:null, close(){}}); window.htmx.ajax=async(method,url,options)=>{options.target.innerHTML='<dialog id="provider-edit-guest-provider" class="provider-settings-modal"></dialog>'}; window.ovProviderEdit=async(id,reconnect,browser)=>{window.guestSignIn=[id,reconnect,!!browser]}; document.querySelector('#rail-account-popup [data-action="sign-in"]').click(); 'sign-in'`)
		b.waitFor("guest sign in reserves browser during click", `JSON.stringify(window.guestSignIn)`, `["guest-provider",true,true]`)
	})
}
