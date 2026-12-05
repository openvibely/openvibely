package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

func providerTaskDraftFixture(t *testing.T) (*Handler, *echo.Echo, persistence.LLMConfigStore, string, string, string) {
	t.Helper()
	h, e, repo := setupTestHandler(t)
	ctx := context.Background()
	personal := &models.LLMConfig{Name: "Personal", Provider: models.ProviderOpenAI, Model: "gpt-5.6-luna", AuthMethod: models.AuthMethodAPIKey, APIKey: "personal-key", IsDefault: true}
	require.NoError(t, repo.Create(ctx, personal))
	_, err := repo.AttachProviderConnection(ctx, personal.ID, "Personal")
	require.NoError(t, err)
	work := &models.LLMConfig{Name: "Work", Provider: models.ProviderOpenAI, Model: personal.Model, AuthMethod: models.AuthMethodAPIKey, APIKey: "work-key"}
	require.NoError(t, repo.Create(ctx, work))
	p, err := repo.AttachProviderConnection(ctx, work.ID, "Work")
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: work.Model, Visible: true}, {ID: "work-project-default", Visible: true}}, "live"))
	options, err := repo.ListPickerOptions(ctx)
	require.NoError(t, err)
	var projectDefault string
	for _, cfg := range options {
		if cfg.ProviderConnectionID == p.ID && cfg.Model == "work-project-default" {
			projectDefault = cfg.ID
		}
	}
	require.NotEmpty(t, projectDefault)
	project, err := h.projectRepo.GetByID(ctx, "default")
	require.NoError(t, err)
	project.DefaultAgentConfigID = &projectDefault
	require.NoError(t, h.projectRepo.Update(ctx, project))
	// Both Work models disappear; Personal still offers the same model as the draft.
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "replacement", Visible: true}}, "live"))
	return h, e, repo, work.ID, projectDefault, personal.ID
}

func TestTaskDraftOptionsRetainHiddenAccountAndProjectDefault(t *testing.T) {
	_, e, _, work, projectDefault, personal := providerTaskDraftFixture(t)
	for _, path := range []string{"/tasks/new?project_id=default", "/tasks/new?model_options=1&project_id=default&current_id=" + work} {
		response := htmxGet(e, path)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		require.Contains(t, response.Body.String(), `data-picker-effective-id="`+projectDefault+`"`)
		require.Contains(t, response.Body.String(), `data-value="`+personal+`"`)
		if strings.Contains(path, "model_options") {
			require.Contains(t, response.Body.String(), `data-value="`+work+`"`)
		}
	}
	response := htmxGet(e, "/tasks/new?model_options=1&project_id=default&current_id="+remoteid.ID("0123456789abcdef", work))
	require.Equal(t, http.StatusBadRequest, response.Code)
}

func TestTaskDraftRetiredAccountInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	_, e, _, work, projectDefault, personal := providerTaskDraftFixture(t)
	result := make(chan string, 1)
	runner := `<script>(async()=>{
 const wait=fn=>new Promise((resolve,reject)=>{const end=Date.now()+15000;(function poll(){if(fn())return resolve();if(Date.now()>end)return reject(Error('timeout '+fn));setTimeout(poll,25)})();});
 const assert=(ok,msg)=>{if(!ok)throw Error(msg)};
 try {
 if(!sessionStorage.getItem('provider-draft-seeded')){
  sessionStorage.setItem('provider-draft-seeded','1');
  sessionStorage.setItem('openvibely.new-task-composer.default',JSON.stringify({message:'Keep my Work draft',model:'` + work + `'}));
  location.reload();return;
 }
 await wait(()=>document.getElementById('task-thread-form-agent-id')?.value==='` + work + `' && document.getElementById('task-thread-form').dataset.destinationModelsPending==='false');
 const form=document.getElementById('task-thread-form'),picker=document.getElementById('task-thread-form-agent-select'),input=document.getElementById('task-thread-form-agent-id');
 assert(document.getElementById('task-message-input').value==='Keep my Work draft','lost draft text');
 assert(picker.parentElement.querySelector('li[data-value="default"]').dataset.pickerEffectiveId==='` + projectDefault + `','hidden project default replaced by global default');
 assert(input.value!=='` + personal + `','selected Personal');
 let refreshed=0;const original=window.fetch;window.fetch=async(...args)=>{const response=await original(...args);if(String(args[0]).includes('model_options=1'))refreshed++;return response;};
 form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 await wait(()=>refreshed>0 && form.dataset.destinationModelsPending==='false');
 assert(input.value==='` + work + `','background refresh changed account');
 assert(picker.dataset.currentValue==='` + work + `','picker lost Work identity');
 // Same-server reconnect reloads lock both pickers and Send, then recover
 // the original account on failure without throwing away the cached options.
 let finishLookup;
 window.fetch=async(...args)=>String(args[0]).includes('model_options=1')?await new Promise(resolve=>finishLookup=resolve):original(...args);
 form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 await wait(()=>!!finishLookup);
 assert(picker.disabled,'model picker not disabled during reload');
 assert(form.querySelector('[id$="-primary-action"] button[type="submit"]').disabled,'Send not disabled during reload');
 assert(document.querySelector('[data-detail-property="agent_id"]').disabled,'Details picker not disabled during reload');
 finishLookup(new Response('unavailable',{status:503}));
 await wait(()=>form.dataset.destinationModelsPending==='false');
 assert(!picker.disabled && input.value==='` + work + `','failed lookup lost Work selection');
 // If the saved ID cannot be resolved at all, sending must await an explicit choice.
 window.fetch=async(...args)=>{if(String(args[0]).includes('model_options=1')){const url=new URL(args[0],location.href);url.searchParams.delete('current_id');return original(url.pathname+url.search);}return original(...args);};
 form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 await wait(()=>form.dataset.destinationModelChoiceRequired==='true');
 assert(input.value==='` + work + `','missing model silently replaced');
 assert(form.dataset.destinationModelsPending==='true','send not blocked');
 await original('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)});}
 })();</script>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/browser-result" {
			body, _ := io.ReadAll(io.LimitReader(r.Body, 8000))
			select {
			case result <- string(body):
			default:
			}
			w.WriteHeader(204)
			return
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, signedIn(r))
		for key, values := range rec.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = io.WriteString(w, strings.Replace(rec.Body.String(), "</body>", runner+"</body>", 1))
	}))
	defer srv.Close()
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--no-first-run", "--user-data-dir="+t.TempDir(), srv.URL+"/tasks/new?project_id=default")
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	defer stopHandlerBrowserProcess(t, cmd)
	select {
	case outcome := <-result:
		require.Equal(t, "pass", outcome)
	case <-time.After(45 * time.Second):
		t.Fatal("browser timed out")
	}
}
