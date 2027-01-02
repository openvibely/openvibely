package handler

import (
	"bytes"
	"context"
	"fmt"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/templates/pages"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestBrowserComponent_ProviderModalBrowserLayout(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	var content bytes.Buffer
	require.NoError(t, pages.ProvidersContent([]models.ProviderConnection{
		{ID: "local", Name: "MacBook", Provider: models.ProviderOpenAICompatible, PresetSlug: "vllm", AuthMethod: models.AuthMethodAPIKey},
		{ID: "ov", Name: "OV", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely"},
		{ID: "ollama", Name: "Ollama", Provider: models.ProviderOllama},
		{ID: "lm", Name: "LM Studio", Provider: models.ProviderOpenAICompatible, PresetSlug: "lm_studio"},
		{ID: "sg", Name: "SGLang", Provider: models.ProviderOpenAICompatible, PresetSlug: "sglang"},
		{ID: "lite", Name: "LiteLLM", Provider: models.ProviderOpenAICompatible, PresetSlug: "litellm"},
		{ID: "custom", Name: "Custom", Provider: models.ProviderOpenAICompatible, PresetSlug: "custom"},
	}).Render(t.Context(), &content))
	css, err := os.ReadFile("../../web/static/dist/app.css")
	require.NoError(t, err)
	utilities, err := os.ReadFile("../../web/static/dist/app-utilities.css")
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/model-provider-icons.js") {
			w.Header().Set("Content-Type", "application/javascript")
			http.ServeFile(w, r, "../../web/assets/model-provider-icons.js")
			return
		}
		fmt.Fprint(w, `<!doctype html><html data-theme="dark"><head><style>`+string(css)+string(utilities)+`</style><style>body{padding:24px}.ov-modal-close{position:absolute;top:1.625rem;right:1.5rem;z-index:1210}</style></head><body>`+content.String()+`<div id="result"></div><script>
 (async()=>{try{
 const assert=(v,m)=>{if(!v)throw Error(m)};
 for(const key of ['OpenVibely','Ollama','LM Studio','Local vLLM','SGLang','LiteLLM']) {
 const node=[...document.querySelectorAll('[data-provider-icon]')].find(n=>n.dataset.providerIcon===key);
 const holder=document.createElement('div');holder.innerHTML=window._ovModelProviderIcons[key];const expected=holder.firstElementChild;
 assert(node?.querySelector('svg')?.innerHTML===expected.innerHTML,'shared icon missing: '+key);
 }
 assert(document.querySelector('[data-provider-card="custom"] [data-provider-icon] svg'),'custom endpoint lost fallback');
 for (const expected of [
 ['GPT-6.10-Astra','GPT-6.2-Astra','GPT-6.2-Sol','GPT-6.1-Sol','GPT-6-Astra','GPT-5.6-Luna'],
 ['Claude Haiku 5.5','Claude Opus 5.5','Claude Sonnet 5.5','Claude Fable 5.2','Claude Fable 5.1','Claude Fable 5','Claude Opus 5','Claude Opus 4.8','Claude Haiku 4.5'],
 ['claude-sonnet-4-6','claude-opus-4-5-20251101','claude-haiku-3-5-20241022'],
 ['Claude Opus 4.6','claude-3-7-sonnet-20250219','Claude Haiku 3.5','claude-3-5-sonnet-20241022','claude-3-opus-20240229'],
 ['Claude Sonnet 3.7','claude-3-5-haiku-20241022','Claude Opus 3','claude-2-1'],
 ['Qwen 3.5','Qwen 3','Qwen 2.5'],
 ['Local 1.10.2','Local 1.10.1','Local 1.2','Local 1'],
 ['Local ６．１０','Local 6.2'],
 ['Local 9007199254740993','Local 9007199254740992'],
 ['6 Local','５ Local','4 Local'],
 ['6 Local','4 Local','⑤ Local']
 ]) {
 const models=[...expected].reverse().map((label,i)=>({id:'sort-'+i,label,is_default:i===0,efforts:[],effective:{},defaults:{}}));
 window.fetch=async()=>({ok:true,json:async()=>({name:'Sorting',api_key:'fixture-key',models})});
 await window.ovProviderEdit('local');
 const form=document.querySelector('#provider-edit-local [data-provider-edit]');
 assert(JSON.stringify([...form.querySelector('[data-provider-model]').options].map(o=>o.textContent))===JSON.stringify(expected),'model version sort: '+expected.join(','));
 assert(form._originalDefault==='sort-0','sorting changed default identity');
 document.getElementById('provider-edit-local').close();
 }

 window.fetch=async()=>({ok:true,json:async()=>({name:'MacBook',api_key:'fixture-key',base_url:'http://localhost:8000/v1',models:[{id:'local-model',label:'Qwen',is_default:true,temperature:0.7,context_window:32768,default_max_tokens:8192,compaction_threshold:24000,max_workers:0,effective:{max_workers:25,worker_timeout:1800},worker_timeout:0,auto_start_tasks:false,reasoning_effort:'',service_tier:'',supports_temperature:true,supports_output_limit:true,efforts:[]}]})});
 await window.ovProviderEdit('local');
 const dialog=document.getElementById('provider-edit-local'),form=dialog.querySelector('[data-provider-edit]');
 form.querySelectorAll('[role="tab"]')[1].click();
 await new Promise(resolve=>setTimeout(resolve,100));
 const box=dialog.querySelector('.modal-box').getBoundingClientRect(),footer=form.querySelector('.provider-footer').getBoundingClientRect(),body=form.querySelector('.provider-section-body');
 assert(footer.bottom<=box.bottom&&footer.top>=box.top,'footer outside modal');
 assert(box.height<=window.innerHeight-24,'modal exceeds viewport');
 assert(getComputedStyle(body).overflowY==='auto','body is not scrollable');
 assert(form.querySelectorAll('button[type="submit"]').length===1,'more than one save');
 assert(form.querySelector('[data-provider-section="connection"]').hidden,'inactive panel visible');
 const selector=form.querySelector('[data-provider-model]').closest('[data-searchable-selector]'),trigger=selector.querySelector('[data-searchable-selector-trigger]');
 selector.style.width='300px';
 const label=trigger.querySelector('[data-searchable-selector-current-label]'),tr=trigger.getBoundingClientRect(),lr=label.getBoundingClientRect();
 assert(Math.abs((tr.top+tr.bottom-lr.top-lr.bottom)/2)<1,'selector text is not vertically centered');
 trigger.click();
 assert(Math.abs(selector.querySelector('dialog').getBoundingClientRect().width-tr.width)<2,'popup width differs from control');
 const selected=selector.querySelector('[aria-selected="true"]');
 assert(selected&&!selected.querySelector('[data-searchable-selector-current]')&&!selected.textContent.includes('✓'),'selection uses a checkmark');
 const selectedBackground=getComputedStyle(selected).backgroundColor;
 assert(selectedBackground!=='rgba(0, 0, 0, 0)'&&selectedBackground!=='transparent','selected row lacks shared highlight');
 const other=selected.cloneNode(true);other.setAttribute('aria-selected','false');other.removeAttribute('data-selector-active');other.textContent='Other model';selected.parentElement.append(other);
 other.setAttribute('data-selector-active','');
 const hoverBackground=getComputedStyle(other).backgroundColor;
 assert(hoverBackground!=='rgba(0, 0, 0, 0)'&&hoverBackground!=='transparent','navigation row lacks shared highlight');
 assert(hoverBackground!==selectedBackground,'selected and navigation highlights are not distinct');
 other.remove();
 if(!location.search.includes('menu')) selector.querySelector('dialog').close();
 document.getElementById('result').textContent='layout-pass';
 }catch(e){document.getElementById('result').textContent='FAIL: '+e.stack}})();
 </script></body></html>`)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	args := []string{"--headless=new", "--no-sandbox", "--disable-gpu", "--dump-dom", "--virtual-time-budget=3000", "--window-size=1200,900", "--user-data-dir=" + t.TempDir()}
	if path := os.Getenv("PROVIDER_MODAL_SCREENSHOT"); path != "" {
		args = append(args, "--screenshot="+path)
	}
	pageURL := srv.URL
	if os.Getenv("PROVIDER_MODAL_MENU_SCREENSHOT") != "" {
		pageURL += "?menu"
	}
	args = append(args, pageURL)
	cmd := exec.CommandContext(ctx, chrome, args...)
	var out []byte
	if os.Getenv("PROVIDER_MODAL_SCREENSHOT") != "" {
		// Allow Chrome to finish writing a requested screenshot after dumping the DOM.
		out, err = cmd.CombinedOutput()
	} else {
		out, err = runHandlerBrowserProcess(t, cmd)
	}
	if strings.Contains(string(out), `<div id="result">layout-pass</div>`) {
		return
	}
	require.NoError(t, err, string(out))
	t.Fatalf("layout assertions did not pass: %s", out)
}
