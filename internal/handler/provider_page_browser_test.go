package handler

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/templates/pages"
	"github.com/stretchr/testify/require"
)

// Replaces the retired individual-model editor/browser contracts with the
// provider account form: authentication and endpoint controls are provider owned.
func TestProvidersBrowserAccountForm(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	var page bytes.Buffer
	require.NoError(t, pages.ProvidersContent([]models.ProviderConnection{
		{ID: "personal", ConfigID: "a", Name: "Personal", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth},
		{ID: "work", ConfigID: "b", Name: "Work", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey},
		{ID: "legacy", ConfigID: "c", Name: "Existing hosted account", Provider: models.ProviderOpenAICompatible, PresetSlug: "openrouter", AuthMethod: models.AuthMethodAPIKey},
	}).Render(t.Context(), &page))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><html><body>`+page.String()+`<div id="result"></div><script>
try {
const assert=(ok,msg)=>{if(!ok)throw Error(msg)},form=document.querySelector('#provider-connect form');
assert(document.querySelectorAll('#providers-container .card').length===3,'one card per connection');
assert(document.body.textContent.includes('Existing hosted account'),'legacy account retained');
assert(![...form.elements.provider.options].some(o=>o.value==='openrouter'),'hosted preset offered');
assert(!form.elements.model,'manual model entry returned');
for(const p of ['openai','anthropic','gemini']){
 form.elements.provider.value=p;window.ovProviderForm(form);
 form.elements.auth_method.value='api_key';window.ovProviderForm(form);
 assert(!form.querySelector('[data-provider-key]').classList.contains('hidden'),'API key hidden');
 form.elements.auth_method.value='oauth';window.ovProviderForm(form);
 assert(form.querySelector('[data-provider-key]').classList.contains('hidden'),'key required for OAuth');
}
for(const p of ['ollama','lmstudio','vllm','sglang','litellm','local']){
 form.elements.provider.value=p;window.ovProviderForm(form);
 assert(!form.querySelector('[data-provider-endpoint]').classList.contains('hidden'),'local endpoint hidden');
}
document.querySelector('[aria-label="Add provider"]').click();
assert(document.getElementById('provider-connect').open,'dialog did not open');
assert(form.elements.provider.options[0].value==='openvibely','OpenVibely must be first');
const trigger=form.querySelector('[data-provider-trigger]');trigger.click();
const popup=document.getElementById('provider-kind-dialog');assert(popup.open,'standard selector did not open');
const search=popup.querySelector('[data-searchable-selector-search]');search.value='LiteLLM';search.dispatchEvent(new Event('input',{bubbles:true}));
const visible=[...popup.querySelectorAll('[data-searchable-selector-option]')].filter(b=>!b.hidden);
assert(visible.length===1&&visible[0].dataset.searchableSelectorId==='litellm','search did not filter');
visible[0].click();assert(!popup.open&&form.elements.provider.value==='litellm','selection not saved');
assert(form.elements.auth_method.value==='api_key','proxy authentication');
trigger.click();window.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));
assert(!popup.open&&document.getElementById('provider-connect').open,'Escape should close picker only');
document.getElementById('result').textContent='provider-form-pass';
}catch(e){document.getElementById('result').textContent='FAIL: '+e.stack;}
</script></body></html>`)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--dump-dom", "--user-data-dir="+t.TempDir(), srv.URL).CombinedOutput()
	// Chrome on macOS can exit nonzero during teardown after dumping a
	// successful DOM; assert the executed fixture result, as other browser tests do.
	if strings.Contains(string(out), `<div id="result">provider-form-pass</div>`) {
		return
	}
	require.NoError(t, err, string(out))
	t.Fatalf("provider form assertions did not pass: %s", out)
}
