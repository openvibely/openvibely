package pages

import (
	"bytes"
	"context"
	"github.com/openvibely/openvibely/web/static"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestBrowserFunctional_ModelModalDiscoveryAndDefaults(t *testing.T) {
	var content bytes.Buffer
	if err := ModelsContent(nil, nil, false).Render(context.Background(), &content); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 window.htmx={process:function(){},ajax:function(){return Promise.resolve();}};
 var returnedModels=[{id:'qwen',context_length:262144},{id:'other',context_length:8192}];
 var discoveryFails=false;
 var discoveryRequests=[];
 window.fetch=function(url,options){discoveryRequests.push({url:new URL(url,window.location.href),headers:options.headers});return discoveryFails ? Promise.reject(Error('Server unavailable')) : Promise.resolve({ok:true,json:function(){return Promise.resolve(url.indexOf('/models/ollama/available')===0 ? [{name:'installed:latest'}] : {models:returnedModels});}});};
 </script>` + content.String() + `<script>
 (async function(){
 var result=document.getElementById('reconnect-result');
 var field=function(id){return document.getElementById(id);};
 var wait=function(){return new Promise(function(resolve){setTimeout(resolve,30);});};
 var assert=function(ok,message){if(!ok)throw Error(message);};
 var hidden=function(id){return field(id).classList.contains('hidden');};
 var selectProvider=async function(provider){field('model_provider').value=provider;toggleProviderFields();await wait();};
 var change=function(id,value){field(id).value=value;field(id).dispatchEvent(new Event('change'));};
 var input=function(id,value){field(id).value=value;field(id).dispatchEvent(new Event('input'));};
 try {
  openNewModelModal();
  assert(field('model_api_key').placeholder.indexOf('sk-ant-')===0,'Anthropic key hint');
  assert(hidden('model_refresh') && hidden('model_base_url_field'),'Anthropic hides compatible connection controls');
  assert(field('model_compaction_threshold_input').type==='number' && Number(field('model_compaction_threshold_input').value)>0,'single prefilled compaction input');
  assert(new FormData(field('model_form')).get('compaction_threshold')==='0','unedited threshold retains automatic behavior');
  assert(field('model_worker_timeout_input').value==='1800','timeout prefilled with 30 minutes');
  assert(new FormData(field('model_form')).get('worker_timeout')==='0','default timeout wire value');
  for(var provider of ['openai_compatible_vllm','openai_compatible_lm_studio','openai_compatible_openrouter']) {
   await selectProvider(provider);
   assert(!hidden('model_refresh') && !hidden('model_base_url_field') && hidden('model_manual_id_field') && hidden('custom_provider_auth_fields') && hidden('model_oauth_setup'),'discovery controls '+provider);
   assert(field('model_id').options.length===2,'only discovered models '+provider);
   assert(!Array.from(field('model_id').options).some(function(o){return o.value==='local-model';}),'no fake model');
   assert(field('model_api_key').placeholder.indexOf('sk-ant-')===-1,'no Anthropic hint '+provider);
   assert(field('model_id').value==='qwen' && field('model_id').checkValidity(),'first model selected automatically');
  }
  await selectProvider('openai_compatible_vllm');
  change('model_id','other');field('model_refresh').click();await wait();
  assert(field('model_id').value==='other','refresh preserves a selection other than the first model');
  assert(field('model_api_key_label').textContent==='API key (optional)','local key optional');
  change('model_id','qwen');
  assert(field('model_compaction_threshold_input').value==='235929','automatic threshold');
  field('model_context_window_cap').value='131072';field('model_context_window_cap').dispatchEvent(new Event('change'));
  field('model_refresh').click();await wait();
  assert(field('model_id').value==='qwen' && field('model_context_window_cap').value==='131072','refresh preserves selected model and manual context');
  discoveryFails=true;field('model_refresh').click();await wait();
  assert(field('openai_compatible_discovery_status').textContent.includes('Server unavailable'),'discovery error');
  assert(hidden('model_manual_id_field'),'failure does not expose manual workaround');
  discoveryFails=false;returnedModels=[{id:'qwen',context_length:262144}];field('model_refresh').click();await wait();
  assert(field('model_id').options.length===1,'refresh removes stale models');
  assert(!field('openai_compatible_discovery_status').classList.contains('text-error'),'retry clears error');
  input('model_base_url','http://localhost:9000/v1');
  assert(!field('model_id').checkValidity() && !new FormData(field('model_form')).get('model') && !field('model_openai_compatible_custom_model').value,'changing server immediately removes old model');
  discoveryFails=true;runAutoDiscoverOpenAICompatibleModels();await wait();
  assert(!field('model_id').checkValidity() && !field('model_id').value,'failed new server cannot retain old selection');
  discoveryFails=false;field('model_refresh').click();await wait();
  assert(field('model_id').value==='qwen','successful new server repopulates dropdown');

  returnedModels=[{id:'replacement',context_length:8192}];field('model_refresh').click();await wait();
  assert(field('model_id').value==='replacement' && field('model_id').options.length===1,'missing selected model replaced');
  assert(field('model_context_window_cap').value==='8192','replacement uses its context limit');
  returnedModels=[];field('model_refresh').click();await wait();
  assert(!field('model_id').value && !field('model_id').checkValidity() && !field('model_openai_compatible_custom_model').value,'empty refresh clears selected model and blocks save');
  returnedModels=[{id:'qwen',context_length:262144}];field('model_refresh').click();await wait();

  input('model_worker_timeout_input','120');
  input('model_max_workers_input','3');
  input('model_compaction_threshold_input','100000');
  var values=new FormData(field('model_form'));
  assert(values.get('worker_timeout')==='120' && values.get('model_max_workers')==='3' && values.get('compaction_threshold')==='100000','custom overrides submitted');
  input('model_max_workers_input','');
  assert(new FormData(field('model_form')).get('model_max_workers')==='0','clearing workers restores global pool');
  input('model_max_workers_input','0');
  assert(!field('model_max_workers_input').checkValidity(),'explicit zero workers rejected');
  input('model_max_workers_input','3');
  await selectProvider('openai');
  assert(hidden('model_refresh') && hidden('openai_compatible_fields') && hidden('model_base_url_field'),'OpenAI controls restored');
  assert(field('model_worker_timeout_input').value==='120','provider change preserves timeout');
  assert(field('model_api_key').placeholder==='API key','OpenAI key hint');
  field('model_openai_auth_type').value='oauth';toggleOpenAIAuthFields();
  assert(hidden('api_key_field'),'OpenAI OAuth hides key');
  await selectProvider('anthropic');
  assert(field('model_api_key').placeholder.indexOf('sk-ant-')===0,'Anthropic hint restored');
  field('model_anthropic_auth_type').value='oauth';toggleAnthropicAuthFields();
  assert(hidden('api_key_field'),'Anthropic OAuth hides key');
  await selectProvider('gemini');
  assert(!hidden('gemini_auth_type_field') && hidden('anthropic_auth_type_field') && hidden('openai_auth_type_field'),'Gemini shows its own sign-in choice');
  field('model_gemini_auth_type').value='api_key';toggleGeminiAuthFields();
  assert(!hidden('api_key_field') && field('model_api_key').required && hidden('gemini_subscription_info_oauth'),'Gemini API key required, project hidden');
  field('model_gemini_auth_type').value='oauth';toggleGeminiAuthFields();
  assert(hidden('api_key_field') && !field('model_api_key').required,'Gemini OAuth hides key');
  assert(!hidden('gemini_subscription_info_oauth') && !field('model_gemini_cloud_project').required,'Gemini OAuth shows optional project');
  field('model_gemini_account_type').value='business';
  assert(new FormData(field('model_form')).get('gemini_account_type')==='business','Gemini account type submitted');
  input('model_gemini_cloud_project','my-proj');
  assert(new FormData(field('model_form')).get('gemini_cloud_project')==='my-proj','Gemini project submitted');
  await selectProvider('ollama');
  assert(hidden('gemini_auth_type_field') && hidden('gemini_subscription_info_oauth'),'Gemini fields hidden after provider switch');
  assert(!hidden('model_refresh') && hidden('api_key_field') && !field('model_ollama_custom_model'),'Ollama uses one discovered dropdown');
  assert(field('model_id').value==='installed:latest','Ollama selects installed model');
  assert(!hidden('model_ollama_base_url_field') && !!(field('model_ollama_base_url').compareDocumentPosition(field('model_id')) & Node.DOCUMENT_POSITION_FOLLOWING),'Ollama URL precedes model selection');
  assert(new FormData(field('model_form')).get('ollama_base_url')==='http://localhost:11434','Ollama URL still submitted');
  await selectProvider('mixture');
  assert(hidden('model_field') && !field('model_id').required,'mixture not blocked by hidden select');
  assert(hidden('model_ollama_base_url_field'),'Ollama URL hidden after provider switch');
  await selectProvider('openai_compatible_custom');
  assert(!hidden('model_manual_id_field') && hidden('model_field'),'custom manual-only entry');
  input('model_openai_compatible_custom_model','manual-id');
  assert(new FormData(field('model_form')).get('model')==='manual-id','manual custom model submitted');
  input('model_custom_models_url','http://localhost:8000/v1/models');
  assert(!field('model_id').value && !field('model_openai_compatible_custom_model').value,'Models URL change clears prior model');
  assert(hidden('model_manual_id_field') && !hidden('model_refresh'),'custom models URL enables discovery');
  cancelOpenAICompatibleDiscovery();
  field('model_id').value='';discoverOpenAICompatibleModels();await wait();
  assert(field('model_id').value==='qwen','single discovered model selected');
  input('model_custom_models_url','');cancelOpenAICompatibleDiscovery();
  assert(!hidden('model_manual_id_field') && hidden('model_refresh'),'removing models URL restores manual');
  input('model_worker_timeout_input','1800');
  assert(new FormData(field('model_form')).get('worker_timeout')==='1800','entered timeout submitted');
  field('new_model_modal').close();
  var edit=document.createElement('button');
  Object.assign(edit.dataset,{modelId:'saved',modelName:'Saved',modelProvider:'openai_compatible',modelModel:'qwen',modelPresetSlug:'vllm',modelBaseUrl:'http://127.0.0.1:8000/v1/',modelContextWindowCap:'131072',modelWorkerTimeout:'240',modelMaxWorkers:'4',modelCompactionThreshold:'80000'});
  populateModelEditForm(edit);await wait();
  assert(field('model_worker_timeout_input').value==='240','saved timeout restored');
  assert(field('model_max_workers_input').value==='4' && field('model_compaction_threshold_input').value==='80000','saved limits restored');
  assert(new FormData(field('model_form')).get('context_window')==='131072','saved context preserved on discovery');
  field('new_model_modal').close();openNewModelModal();
  assert(field('model_worker_timeout_input').value==='1800' && field('model_max_workers_input').value==='','new form resets saved overrides');
  returnedModels=[{id:'kimi-k3',context_length:262144}];
  await selectProvider('openai_compatible_moonshot');
  assert(field('model_id').value==='kimi-k3' && !hidden('reasoning_effort_field'),'automatic selection updates reasoning controls');
  // Reproduce editing a saved NIM configuration and switching it to local vLLM.
  field('new_model_modal').close();
  returnedModels=[{id:'nvidia/model',context_length:131072}];
  Object.assign(edit.dataset,{modelId:'saved-nim',modelProvider:'openai_compatible',modelModel:'nvidia/model',modelPresetSlug:'nvidia_nim',modelBaseUrl:'https://integrate.api.nvidia.com/v1/',modelModelsUrl:'https://integrate.api.nvidia.com/v1/models',modelApiKey:'saved-nim-secret',modelAuthMethod:'api_key',modelExtraHeadersJson:'{"X-Saved-Secret":"old-secret"}'});
  populateModelEditForm(edit);await wait();
  assert(discoveryRequests.at(-1).url.searchParams.get('config_id')==='saved-nim','unchanged edit uses saved connection');
  returnedModels=[{id:'qwen',context_length:262144}];
  var beforeSwitch=discoveryRequests.length;
  await selectProvider('openai_compatible_vllm');
  assert(discoveryRequests.length>beforeSwitch && field('model_id').value==='qwen','saved NIM to vLLM auto-discovery');
  var request=discoveryRequests.at(-1);
  assert(request.url.searchParams.get('base_url')==='http://127.0.0.1:8000/v1/','new endpoint');
  assert(!request.url.searchParams.has('config_id') && !request.url.searchParams.has('models_url'),'no old connection or models endpoint');
  assert(!request.headers['X-OpenAI-Compatible-API-Key'] && !request.headers['X-OpenAI-Compatible-Extra-Headers'],'no saved secrets forwarded');
  assert(field('model_config_id').value==='saved-nim','edit still updates same saved record');
  field('model_refresh').click();await wait();
  assert(discoveryRequests.length>beforeSwitch+1 && field('model_id').value==='qwen','refresh after provider switch');
  assert(field('model_refresh').querySelector('svg') && !field('model_refresh').textContent.trim() && field('model_refresh').getAttribute('aria-label')==='Refresh models','accessible icon-only refresh');
  // Explicitly entered credentials may be used for the new server.
  input('model_api_key','new-server-key');cancelOpenAICompatibleDiscovery();field('model_refresh').click();await wait();
  assert(discoveryRequests.at(-1).headers['X-OpenAI-Compatible-API-Key']==='new-server-key','new credential used');
  // Returning to the saved provider reuses its saved endpoint only when they match.
  field('model_api_key').value='saved-nim-secret';
  await selectProvider('openai_compatible_nvidia_nim');
  field('model_custom_models_url').value='https://integrate.api.nvidia.com/v1/models';
  field('model_refresh').click();await wait();
  assert(discoveryRequests.at(-1).url.searchParams.get('config_id')==='saved-nim','saved connection restored');
  result.setAttribute('data-test-result','pass');
 }catch(e){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error',String(e.stack));}
 })();
 </script>`
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_CustomOAuthBeforeCreate(t *testing.T) {
	t.Setenv("OAUTH_REDIRECT_MODE", "localhost_manual")
	var content bytes.Buffer
	if err := ModelsContent(nil, nil, false).Render(context.Background(), &content); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 window.htmx={process:function(){}};
 var requests=[];
 var connected=false;
 window.open=function(){return {location:{href:''},close:function(){}};};
 window.fetch=function(url,options){
  options=options||{};requests.push({url:url,options:options});
  var data={};
  if(url.indexOf('/models/oauth/manual-complete')===0){connected=true;data={};}
  else if(url.indexOf('/models/oauth/setup/status')===0)data={connected:connected};
  else if(url.indexOf('/models/oauth/setup')===0)data={session_id:'temporary-sign-in',authorization_url:'https://auth.example/authorize',opened:false};
  else if(url.indexOf('/models/openai-compatible/available')===0){
   if(options.headers['X-Model-OAuth-Setup']!=='temporary-sign-in')return Promise.reject(Error('Discovery attempted without temporary authorization'));
   data={models:[{id:'authorized-model',context_length:262144}]};
  }
  return Promise.resolve({ok:true,json:function(){return Promise.resolve(data);}});
 };
 </script>` + content.String() + `<script>
 (async function(){var f=function(id){return document.getElementById(id);};
 try{
 openNewModelModal();f('model_provider').value='openai_compatible_custom';toggleProviderFields();
 f('model_name').value='Custom model';f('model_base_url').value='https://api.example/v1';
 f('model_custom_auth_method').value='oauth';toggleCustomProviderAuthFields();
 f('model_custom_models_url').value='https://api.example/models';scheduleAutoDiscoverOpenAICompatibleModels();cancelOpenAICompatibleDiscovery();
 discoverOpenAICompatibleModels();
 if(requests.length)throw Error('Discovery ran before sign-in');
 if(f('model_submit_btn').textContent!=='Create'||f('model_id').checkValidity())throw Error('Create incorrectly allows missing model');
 if(f('model_oauth_setup').classList.contains('hidden'))throw Error('Cannot sign in before creating');
 var before=function(a,b){return !!(f(a).compareDocumentPosition(f(b)) & Node.DOCUMENT_POSITION_FOLLOWING);};
 if(!before('model_provider','model_custom_auth_method') || !before('model_custom_auth_method','model_base_url') || !before('model_custom_auth_method','model_api_key') || !before('model_custom_models_url','model_id') || !before('model_custom_token_url','model_oauth_setup') || !before('model_oauth_setup','model_id'))throw Error('Connection settings must precede sign-in and model selection');
 await startCustomModelOAuth(f('model_oauth_setup').querySelector('button'));
 await new Promise(function(resolve){setTimeout(resolve,50);});
 if(f('model_id').value)throw Error('Model selected before manual completion');
 var callback=f('model_oauth_setup_callback_url');
 if(!callback || !f('new_model_modal').contains(callback))throw Error('Manual callback outside modal');
 callback.closest('details').open=true;
 callback.value='http://localhost:1455/callback?code=test-code&state=test-state';
 callback.parentElement.querySelector('button').click();
 await new Promise(function(resolve){setTimeout(resolve,50);});
 var completion=requests.find(function(r){return r.url.indexOf('/models/oauth/manual-complete')===0;});
 if(!completion || JSON.parse(completion.options.body).callback_url.indexOf('code=test-code')===-1)throw Error('Manual callback not submitted');
 if(!f('new_model_modal').open || callback.value)throw Error('Manual completion closed modal or kept callback');
 if(f('model_id').value!=='authorized-model'||f('model_config_id').value)throw Error('Expected selected model without a saved configuration');
 if(f('model_submit_btn').textContent!=='Create'||!f('model_id').checkValidity())throw Error('Cannot create completed model');
 if(requests.some(function(r){return r.url==='/models';}))throw Error('Model saved before Create');
 var data=new FormData(f('model_form'));
 if(data.get('model')!=='authorized-model'||data.get('oauth_setup_session')!=='temporary-sign-in')throw Error('Create missing selected model or sign-in session');
 f('model_custom_auth_method').value='api_key';
 f('model_custom_auth_method').dispatchEvent(new Event('change'));
 cancelOpenAICompatibleDiscovery();
 if(new FormData(f('model_form')).get('oauth_setup_session'))throw Error('API key form retains OAuth session');
 if(!requests.some(function(r){return r.options.method==='DELETE' && r.options.headers['X-Model-OAuth-Setup']==='temporary-sign-in';}))throw Error('Auth switch did not cancel OAuth');
 if(!f('model_oauth_setup').classList.contains('hidden'))throw Error('OAuth setup still visible for API key');
 f('model_provider').value='openai';toggleProviderFields();
 if(!f('custom_provider_auth_fields').classList.contains('hidden'))throw Error('Custom settings leaked after provider switch');
 closeModelModal();
 if(f('model_oauth_setup_session').value)throw Error('Cancelled form retains sign-in');
 if(!requests.some(function(r){return r.options.method==='DELETE';}))throw Error('Temporary session not discarded');
 openNewModelModal();
 if(!f('custom_provider_auth_fields').classList.contains('hidden'))throw Error('Custom settings leaked into Anthropic');
 if(f('model_oauth_setup_session').value || !f('model_oauth_setup').classList.contains('hidden'))throw Error('Sign-in leaked into another provider');
 var edit=document.createElement('button');
 Object.assign(edit.dataset,{modelId:'saved-custom',modelName:'Saved OAuth',modelProvider:'openai_compatible',modelPresetSlug:'custom',modelAuthMethod:'oauth',modelModel:'old-model',modelBaseUrl:'https://old.example/v1',modelModelsUrl:'https://old.example/models',modelOauthConnected:'true'});
 populateModelEditForm(edit);await new Promise(function(resolve){setTimeout(resolve,50);});
 if(f('model_oauth_setup').classList.contains('hidden') || !f('model_oauth_connection_action').classList.contains('hidden'))throw Error('Editing must use temporary setup, not saved-endpoint sign-in');
 f('model_base_url').value='https://new.example/v1';f('model_base_url').dispatchEvent(new Event('input'));
 f('model_custom_models_url').value='https://new.example/models';f('model_custom_models_url').dispatchEvent(new Event('input'));
 cancelOpenAICompatibleDiscovery();var requestCount=requests.length;discoverOpenAICompatibleModels();
 if(requests.length!==requestCount || f('model_id').checkValidity())throw Error('Changed OAuth endpoint used old credentials or retained model');
 await startCustomModelOAuth(f('model_oauth_setup').querySelector('button'));
 await new Promise(function(resolve){setTimeout(resolve,50);});
 var discovery=requests.filter(function(r){return r.url.indexOf('/models/openai-compatible/available')===0;}).pop();
 var discoveryURL=new URL(discovery.url,window.location.href);
 if(discoveryURL.searchParams.has('config_id') || discoveryURL.searchParams.get('base_url')!=='https://new.example/v1' || discovery.options.headers['X-Model-OAuth-Setup']!=='temporary-sign-in')throw Error('Edit discovery did not use newly authenticated settings');
 var edited=new FormData(f('model_form'));
 if(edited.get('model_config_id')!=='saved-custom' || edited.get('model')!=='authorized-model' || edited.get('oauth_setup_session')!=='temporary-sign-in' || f('model_submit_btn').textContent!=='Save')throw Error('Edited configuration cannot be saved with selected model and credentials');
 closeModelModal();

 f('reconnect-result').setAttribute('data-test-result','pass');
 }catch(e){f('reconnect-result').setAttribute('data-test-result','fail');f('reconnect-result').setAttribute('data-test-error',String(e.stack));}
 })();</script>`
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_OllamaDiscovery(t *testing.T) {
	var content bytes.Buffer
	if err := ModelsContent(nil, nil, false).Render(context.Background(), &content); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 window.htmx={process:function(){}};
 var models=[{name:'installed:a'},{model:'installed:b'}], fail=false, pending=null, requested=[];
 window.fetch=function(url,options){
  if(String(url).startsWith('/models/ollama/context?')) return Promise.resolve({ok:true,json:function(){return Promise.resolve({context_length:8192,model_context_length:131072});}});
  requested.push(url);
  if(pending)return new Promise(function(resolve){pending.resolve=resolve;});
  return Promise.resolve({ok:!fail,json:function(){return Promise.resolve(fail?{error:'Server offline'}:models);}});
 };
 </script>` + content.String() + `<script>
 (async function(){
 var f=function(id){return document.getElementById(id);};
 var wait=function(){return new Promise(function(resolve){setTimeout(resolve,40);});};
 var assert=function(ok,message){if(!ok)throw Error(message);};
 try {
 openNewModelModal();f('model_provider').value='ollama';toggleProviderFields();await wait();
 assert(f('model_id').value==='installed:a' && f('model_id').options.length===2,'installed models only, first selected');
 assert(new FormData(f('model_form')).get('model')==='installed:a','selected model submitted');
 f('model_id').value='installed:b';f('model_refresh').click();await wait();
 assert(f('model_id').value==='installed:b','refresh preserves selection');
 models=[{name:'replacement:model'}];f('model_refresh').click();await wait();
 assert(f('model_id').value==='replacement:model' && f('model_id').options.length===1,'deleted selection removed on refresh');
 models=[];f('model_refresh').click();await wait();
 assert(!f('model_id').value && !f('model_id').checkValidity(),'empty refresh removes deleted selection');

 f('model_ollama_base_url').value='http://localhost:11435';f('model_ollama_base_url').dispatchEvent(new Event('input'));
 assert(!f('model_id').value && !f('model_id').checkValidity(),'changing server clears previous model');
 models=[];runAutoDiscoverOpenAICompatibleModels();await wait();
 assert(requested[requested.length-1].includes('11435'),'discovery uses changed server');
 assert(!f('model_id').checkValidity() && f('openai_compatible_discovery_status').textContent.includes('No models installed'),'empty server blocks create');
 fail=true;f('model_refresh').click();await wait();
 assert(f('openai_compatible_discovery_status').textContent.includes('Server offline') && !f('model_id').checkValidity(),'failure shown without fallback models');
 fail=false;models=[{name:'new:model'}];f('model_refresh').click();await wait();
 assert(f('model_id').value==='new:model' && !f('openai_compatible_discovery_status').classList.contains('text-error'),'refresh recovers');
 pending={};f('model_refresh').click();
 f('model_provider').value='anthropic';toggleProviderFields();var original=f('model_id').value;
 pending.resolve({ok:true,json:function(){return Promise.resolve([{name:'stale:model'}]);}});pending=null;await wait();
 assert(f('model_id').value===original,'late discovery cannot overwrite another provider');
 var edit=document.createElement('button');
 Object.assign(edit.dataset,{modelId:'saved',modelName:'Saved',modelProvider:'ollama',modelModel:'saved:model',modelOllamaBaseUrl:'http://localhost:11436'});
 models=[{name:'saved:model'},{name:'other:model'}];populateModelEditForm(edit);await wait();
 assert(f('model_id').value==='saved:model','editing preserves saved model');
 assert(requested[requested.length-1].includes('11436'),'editing discovers saved server');
 models=[];f('model_refresh').click();await wait();
 assert(!f('model_id').value && !f('model_id').checkValidity(),'uninstalled saved model cannot be resubmitted');
 f('reconnect-result').setAttribute('data-test-result','pass');
 } catch(error){f('reconnect-result').setAttribute('data-test-result','fail');f('reconnect-result').setAttribute('data-test-error',String(error.stack));}
 })();</script>`
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_ModelDiscoveryLoading(t *testing.T) {
	var content bytes.Buffer
	if err := ModelsContent(nil, nil, false).Render(context.Background(), &content); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 window.htmx={process:function(){}};
 var pending=[];
 window.fetch=function(url,options){return new Promise(function(resolve,reject){pending.push({url:url,resolve:resolve,reject:reject});});};
 </script>` + content.String() + `<script>
 (async function(){
 var f=function(id){return document.getElementById(id);};
 var assert=function(ok,message){if(!ok)throw Error(message);};
 var wait=function(){return new Promise(function(resolve){setTimeout(resolve,30);});};
 var complete=function(request){request.resolve({ok:true,json:function(){return Promise.resolve(request.url.includes('/ollama/') ? [{name:'local:model'}] : {models:[{id:'remote:model'}]});}});};
 var busy=function(){return f('model_refresh').disabled && f('model_refresh').getAttribute('aria-busy')==='true' && !f('model_refresh').querySelector('.loading').classList.contains('hidden') && f('model_refresh').querySelector('svg').classList.contains('hidden');};
 var idle=function(){return !f('model_refresh').disabled && f('model_refresh').getAttribute('aria-busy')==='false' && f('model_refresh').querySelector('.loading').classList.contains('hidden') && !f('model_refresh').querySelector('svg').classList.contains('hidden');};
 try {
 openNewModelModal();
 for(var provider of ['ollama','openai_compatible_vllm']) {
  f('model_provider').value=provider;toggleProviderFields();
  assert(busy(),'automatic discovery shows spinner '+provider);
  var count=pending.length;f('model_refresh').click();assert(pending.length===count,'disabled button cannot restart request');
  complete(pending[pending.length-1]);await wait();assert(idle(),'success restores button');
  f('model_refresh').click();assert(busy(),'manual refresh shows spinner');
  pending[pending.length-1].reject(Error('timeout'));await wait();assert(idle(),'failure restores button');
  f('model_refresh').click();var old=pending[pending.length-1];
  if(provider==='ollama') {f('model_ollama_base_url').value='http://localhost:11435';ollamaEndpointChanged();}
  else {f('model_base_url').value='http://localhost:8001/v1';f('model_base_url').dispatchEvent(new Event('input'));}
  assert(!f('model_id').value && !f('model_id').checkValidity(),'endpoint change clears selection while pending');
  assert(idle(),'cancellation restores button');
  runAutoDiscoverOpenAICompatibleModels();var current=pending[pending.length-1];assert(busy(),'new request busy');
  complete(old);await wait();assert(busy(),'old completion cannot enable button for new request');
  assert(!f('model_id').value,'old response cannot restore models from previous server');
  complete(current);await wait();assert(idle(),'new completion restores button');
  f('model_refresh').click();old=pending[pending.length-1];closeModelModal();assert(idle(),'closing modal cancels loading');
  complete(old);await wait();openNewModelModal();
 }
 f('model_provider').value='openai_compatible_custom';toggleProviderFields();
 f('model_custom_auth_method').value='oauth';toggleCustomProviderAuthFields();
 f('model_base_url').value='https://api.example';f('model_custom_models_url').value='https://api.example/models';
 runAutoDiscoverOpenAICompatibleModels();assert(idle(),'waiting for OAuth is not a running discovery');
 f('reconnect-result').setAttribute('data-test-result','pass');
 }catch(error){f('reconnect-result').setAttribute('data-test-result','fail');f('reconnect-result').setAttribute('data-test-error',String(error.stack));}
 })();</script>`
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_ModelHelpLayout(t *testing.T) {
	var content bytes.Buffer
	if err := ModelsContent(nil, nil, false).Render(context.Background(), &content); err != nil {
		t.Fatal(err)
	}
	var css string
	for _, path := range []string{"../../static/dist/app.css", "../../static/dist/app-utilities.css"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		css += string(data)
	}
	fixture := `<style>` + css + `
    #new_model_modal .modal-box { max-width:none; transition:none; transform:none; }
    #ov-shared-tooltip { transition:none; }
    </style><main id="reconnect-result"></main><script>
    window.htmx={process:function(){}};
    })();
    </script>` + content.String() + `<script>
    (async function(){
    try {
        var modal=document.getElementById('new_model_modal');
        var box=modal.querySelector('.modal-box');
        modal.showModal();
        document.getElementById('model_output_limit_field').classList.remove('hidden');
        for (var width of [360, 896]) {
            box.style.width=width+'px';
            window.fetch=function(){return Promise.resolve({ok:true,json:function(){return Promise.resolve({models:[]});}});};
            for(var provider of ['anthropic','openai','openai_compatible_custom','openai_compatible_vllm']) {
                setModelSection('model');
                document.getElementById('model_provider').value=provider;
                toggleProviderFields();
                cancelOpenAICompatibleDiscovery();
                var row=document.getElementById('model_provider_auth_row').getBoundingClientRect();
                var providerRect=document.getElementById('model_provider').getBoundingClientRect();
                var authID={anthropic:'model_anthropic_auth_type',openai:'model_openai_auth_type',openai_compatible_custom:'model_custom_auth_method'}[provider];
                if(authID) {
                    var authRect=document.getElementById(authID).getBoundingClientRect();
                    if(Math.abs(providerRect.top-authRect.top)>1 || providerRect.right>=authRect.left)
                        throw Error('Provider and authentication are not side by side: '+provider);
                } else if(Math.abs(providerRect.width-row.width)>1) throw Error('Provider leaves an empty slot without authentication');
                var height=box.getBoundingClientRect().height;
                for(var section of ['generation','execution','model']) {
                    setModelSection(section);
                    if(Math.abs(box.getBoundingClientRect().height-height)>1) throw Error('Modal resizes on tab switch');
                }
            }
            document.getElementById('model_provider').value='anthropic';
            toggleProviderFields();
            document.getElementById('model_output_limit_field').classList.remove('hidden');
            for (var button of modal.querySelectorAll('.model-setting-help')) {
                setModelSection(button.closest('[data-model-panel]').dataset.modelPanel);
                if (!button.getClientRects().length) continue; // Provider-specific fields may be hidden.
                var body=document.getElementById('model_section_body');
                var footer=modal.querySelector('.modal-action');
                var footerTop=footer.getBoundingClientRect().top;
                body.scrollTop=body.scrollHeight;
                if(Math.abs(footer.getBoundingClientRect().top-footerTop)>1 || footer.getBoundingClientRect().bottom>box.getBoundingClientRect().bottom)
                    throw Error('Footer scrolls out of view');
                button.scrollIntoView({block:'nearest'});
                await new Promise(resolve=>setTimeout(resolve,100));
                document.dispatchEvent(new KeyboardEvent('keydown',{key:'Tab',bubbles:true}));
                button.focus({preventScroll:true});
                if(!document.hasFocus()) button.dispatchEvent(new FocusEvent('focusin',{bubbles:true}));
                await new Promise(resolve=>setTimeout(resolve,450));
                var row=button.parentElement;
                var label=row.querySelector('label');
                var iconRect=button.getBoundingClientRect();
                var labelRect=label.getBoundingClientRect();
                var rowRect=row.getBoundingClientRect();
                var boxRect=box.getBoundingClientRect();
                var tip=document.getElementById('ov-shared-tooltip');
                var tipRect=tip.getBoundingClientRect();
                var style=getComputedStyle(tip);
                if(iconRect.left-labelRect.right < 0 || iconRect.left-labelRect.right > 8)
                    throw Error('Help icon separated from label at '+width+': '+button.id);
                if(tipRect.left < 0 || tipRect.right > innerWidth || tipRect.top < 0 || tipRect.bottom > innerHeight)
                    throw Error('Tooltip escapes viewport at '+width+': '+button.id);
                if(!tip.matches(':popover-open') || style.opacity!=='1') throw Error('Focused tooltip is hidden: '+button.id+' open='+tip.matches(':popover-open')+' opacity='+style.opacity+' active='+document.activeElement.id+' expanded='+button.getAttribute('aria-expanded'));
                if(style.backgroundColor==='transparent' || style.backgroundColor==='rgba(0, 0, 0, 0)') throw Error('Tooltip has no solid background');
                if(tip.textContent!==button.dataset.modelSettingHelp) throw Error('Wrong help text');
                button.blur();
                if(!document.hasFocus()) button.dispatchEvent(new FocusEvent('focusout',{bubbles:true}));
                if(tip.matches(':popover-open')) throw Error('Tooltip stays open after blur');
                button.click();
                if(!tip.matches(':popover-open')) throw Error('Click did not open help');
                button.click();
                if(tip.matches(':popover-open')) throw Error('Second click did not close help');
            }
        }
        modal.close();
        document.getElementById('reconnect-result').setAttribute('data-test-result','pass');
    } catch(e) {
        document.getElementById('reconnect-result').setAttribute('data-test-result','fail');
        document.getElementById('reconnect-result').setAttribute('data-test-error',String(e.stack));
    }
    })();
    </script>`
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<!doctype html><html><body>" + fixture + "</body></html>"))
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "model-help-layout", func(b *composerFocusCDP) {
		b.waitFor("model help layout", `(function(){var result=document.getElementById('reconnect-result');if(!result)return 'loading';return result.getAttribute('data-test-error')||result.getAttribute('data-test-result')||'pending'})()`, "pass")
	})
}

func TestBrowserFunctional_ModelModalSections(t *testing.T) {
	var content bytes.Buffer
	if err := ModelsContent(nil, nil, false).Render(context.Background(), &content); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
    window.htmx={process:function(){},ajax:function(){return Promise.resolve();}};
    window.fetch=function(){return Promise.resolve({ok:true,json:function(){return Promise.resolve({models:[{id:'qwen',context_length:262144}]});}});};
    </script>` + content.String() + `<script>
    (async function() {
      var f=function(id){return document.getElementById(id);};
      var expect=function(value,message){if(!value)throw Error(message);};
      var wait=function(){return new Promise(function(resolve){setTimeout(resolve,30);});};
      try {
        openNewModelModal();
        expect(!f('model-panel-model').hidden && f('model-panel-generation').hidden && f('model-panel-execution').hidden,'start on Model');
        expect(f('model_temperature').closest('[data-model-panel]').dataset.modelPanel==='generation','temperature in Generation');
        expect(f('model_auto_start_tasks').closest('[data-model-panel]').dataset.modelPanel==='execution','task defaults in Task execution');
        expect(f('model_worker_timeout_input').closest('[data-model-panel]').dataset.modelPanel==='execution','workers in Task execution');
        f('model-tab-generation').click();
        expect(!f('model-panel-generation').hidden && f('model-panel-model').hidden,'tab click switches content');
        f('model-tab-generation').dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowRight',bubbles:true}));
        expect(!f('model-panel-execution').hidden && document.activeElement===f('model-tab-execution'),'keyboard switches tab');
        f('model_worker_timeout_input').value='120';
        f('model_worker_timeout_input').dispatchEvent(new Event('input'));
        setModelSection('model');
        expect(new FormData(f('model_form')).get('worker_timeout')==='120','hidden tab values submitted');
        f('model_name').value='Example';f('model_api_key').value='test';
        f('model_compaction_threshold_input').value='';
        expect(!f('model_form').reportValidity(),'invalid generation value blocks save');
        expect(!f('model-panel-generation').hidden,'invalid field reveals Generation');
        await wait();
        f('model_compaction_threshold_input').value='100000';
        f('model_compaction_threshold_input').dispatchEvent(new Event('input'));
        f('model_worker_timeout_input').value='';
        expect(!f('model_form').reportValidity(),'invalid timeout blocks save');
        expect(!f('model-panel-execution').hidden,'invalid field reveals Task execution');
        await wait();
        f('new_model_modal').close();openNewModelModal();
        expect(!f('model-panel-model').hidden,'reopening resets tab');
        f('model_provider').value='openai_compatible_custom';toggleProviderFields();
        f('model_custom_auth_method').value='oauth';toggleCustomProviderAuthFields();
        expect(f('model_custom_authorize_url').closest('[data-model-panel]').dataset.modelPanel==='model','custom OAuth stays in Model');
        expect(f('model_oauth_setup').closest('[data-model-panel]').dataset.modelPanel==='model','OAuth connect stays in Model');
        f('new_model_modal').close();
        f('reconnect-result').setAttribute('data-test-result','pass');
      } catch(e) { f('reconnect-result').setAttribute('data-test-result','fail'); f('reconnect-result').setAttribute('data-test-error',String(e.stack)); }
    })();
    </script>`
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_BuiltInOAuthInsideModelModal(t *testing.T) {
	t.Setenv("OAUTH_REDIRECT_MODE", "localhost_manual")
	var content bytes.Buffer
	if err := ModelsContent(nil, nil, false).Render(context.Background(), &content); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 window.htmx={process:function(){}};
 var requests=[], connected=false, geminiSetup='';
 window.open=function(){return {location:{href:''},close:function(){}};};
 window.fetch=function(url,options){
  options=options||{};requests.push({url:url,options:options});var data={};
  if(url==='/models/oauth/setup' && options.method==='DELETE') return Promise.resolve({ok:true});
  if(url==='/models/oauth/setup'){connected=false;data={session_id:'draft',authorization_url:'https://auth.example/authorize'};}
  else if(url.includes('/setup/status')){
   if(geminiSetup==='failed')return Promise.resolve({ok:false,json:function(){return Promise.resolve({message:'Google account setup failed: not eligible'});}});
   data={connected:connected,progress:geminiSetup==='running'?'Finishing Google account setup. This can take a minute.':''};
  }
  else if(url.includes('/manual-complete'))connected=true;
  else return Promise.reject(Error('Unexpected persistence request '+url));
  return Promise.resolve({ok:true,json:function(){return Promise.resolve(data);}});
 };
 </script>` + content.String() + `<script>
 (async function(){var f=function(id){return document.getElementById(id);};
 var assert=function(ok,msg){if(!ok)throw Error(msg);};
 var wait=function(ms){return new Promise(function(resolve){setTimeout(resolve,ms);});};
 try {
  openNewModelModal();f('model_name').value='Modal model';
  f('model_anthropic_auth_type').value='oauth';toggleAnthropicAuthFields();
  assert(!f('model_oauth_connection_action').classList.contains('hidden'),'new model has connect action');
  assert(f('model_oauth_connection_badge').textContent==='Not connected','initial account badge');
  var flow=connectModelOAuth(f('model_oauth_connect_action'));await wait(50);
  assert(f('model_oauth_connection_badge').textContent==='Connecting','sign-in badge');
  assert(f('new_model_modal').open && !f('model_config_id').value,'connection must not save model');
  assert(f('model_submit_btn').disabled && !f('model_oauth_callback_url').disabled,'callback remains usable');
  f('model_oauth_callback_url').value='http://localhost:1455/auth/callback?code=test&state=test';
  submitOAuthManualComplete('model_oauth_callback_url');await flow;
  assert(f('model_oauth_connection_status').textContent.startsWith('Connected.'),'connected in modal');
  assert(f('model_oauth_connection_badge').textContent==='Connected' && f('model_oauth_connection_badge').classList.contains('badge-success'),'connected badge matches model card');
  assert(f('model_submit_btn').textContent==='Create' && !f('model_submit_btn').disabled,'Create remains explicit');
  assert(new FormData(f('model_form')).get('oauth_setup_session')==='draft','Create attaches draft credentials');
  assert(!requests.some(function(r){return r.url==='/models';}),'sign-in never persists model');
  closeModelModal();
  assert(!f('model_oauth_setup_session').value,'closing discards credentials');
  openNewModelModal();f('model_provider').value='openai';toggleProviderFields();
  f('model_openai_auth_type').value='oauth';toggleOpenAIAuthFields();
  assert(!f('model_oauth_connection_action').classList.contains('hidden'),'OpenAI offers same modal connection flow');
  var cancelled=connectModelOAuth(f('model_oauth_connect_action'));await wait(50);
  var setup=requests.filter(function(r){return r.url==='/models/oauth/setup' && r.options.method==='POST';}).pop();
  assert(setup.options.body.get('provider')==='openai','OpenAI setup sends correct provider');
  f('model_oauth_stop_waiting').click();await cancelled;
  assert(!f('model_oauth_setup_session').value && !f('model_submit_btn').disabled,'cancel discards authorization and unlocks draft');
  assert(f('model_oauth_connection_badge').textContent==='Not connected','cancel resets badge');
  closeModelModal();
  openNewModelModal();f('model_provider').value='gemini';toggleProviderFields();
  f('model_gemini_auth_type').value='oauth';toggleGeminiAuthFields();
  f('model_gemini_cloud_project').value='my-proj';
  assert(!f('model_oauth_connection_action').classList.contains('hidden'),'Gemini offers same modal connection flow');
  geminiSetup='running';
  var gemini=connectModelOAuth(f('model_oauth_connect_action'));await wait(50);
  setup=requests.filter(function(r){return r.url==='/models/oauth/setup' && r.options.method==='POST';}).pop();
  assert(setup.options.body.get('provider')==='gemini' && setup.options.body.get('gemini_cloud_project')==='my-proj','Gemini setup sends provider and project');
  await wait(1100);
  assert(f('model_oauth_connection_status').textContent==='Finishing Google account setup. This can take a minute.','Gemini setup progress shown');
  assert(f('model_oauth_connection_badge').textContent==='Connecting','still connecting during account setup');
  geminiSetup='failed';await gemini;
  assert(f('model_oauth_connection_status').textContent==='Google account setup failed: not eligible','Gemini setup error shown');
  assert(f('model_oauth_connection_badge').textContent==='Not connected','failed setup resets badge');
  geminiSetup='';
  gemini=connectModelOAuth(f('model_oauth_connect_action'));await wait(50);
  connected=true;await gemini;
  assert(f('model_oauth_connection_status').textContent.startsWith('Connected.'),'Gemini connected in modal');
  f('reconnect-result').setAttribute('data-test-result','pass');
 }catch(e){f('reconnect-result').setAttribute('data-test-result','fail');f('reconnect-result').setAttribute('data-test-error',String(e.stack));}
 })();</script>`
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_ZAICodingPlanConfiguration(t *testing.T) {
	var content bytes.Buffer
	if err := ModelsContent(nil, nil, false).Render(context.Background(), &content); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
window.htmx={process:function(){}};
window.fetch=function(){return new Promise(function(){});};
</script>` + content.String() + `<script>
try {
 var f=function(id){return document.getElementById(id);};
 var assert=function(ok,msg){if(!ok)throw Error(msg);};
 openNewModelModal();
 f('model_provider').value='openai_compatible_zai_coding_plan';toggleProviderFields();
 assert(f('model_base_url').value==='https://api.z.ai/api/coding/paas/v4','coding endpoint');
 assert(!isDiscoverableOpenAICompatiblePreset(),'manual model must not depend on discovery');
 assert(!f('model_manual_id_field').classList.contains('hidden'),'manual ID visible');
 assert(f('model_openai_compatible_custom_model').value==='glm-5.4','exact default model ID');
 assert(f('model_api_key').required && !f('model_api_key').checkValidity(),'new model requires key');
 assert(f('model_api_key_help').textContent.includes('eligible Coding Plan API key'),'key eligibility help');
 f('model_api_key').value='coding-plan-test-key';
 assert(normalizeModelFormBeforeSubmit(),'normalize form');
 var data=new FormData(f('model_form'));
 assert(data.get('provider')==='openai_compatible','canonical provider');
 assert(data.get('preset_slug')==='zai_coding_plan','preset');
 assert(data.get('api_key')==='coding-plan-test-key','key submission');
 assert(data.get('base_url')==='https://api.z.ai/api/coding/paas/v4','URL submission');
 assert(data.get('model')==='glm-5.4','model submission');
 assert(modelOptionsForProvider('openai_compatible_zai_coding_plan')[0].efforts.length===0,'no effort choices');
 f('model_openai_compatible_custom_model').value='glm-5.4';syncOpenAICompatibleModel();
 assert(new FormData(f('model_form')).get('model')==='glm-5.4','manual ID submission');
 f('model_form').dataset.mode='edit';f('model_api_key').value='';updateModelConnectionControls();
 assert(!f('model_api_key').required,'edit keeps existing key');
 f('model_base_url').value='https://api.z.ai/api/coding/paas/v4/';toggleProviderFields('glm-5.4','');
 assert(f('model_base_url').value.endsWith('/v4/'),'edit preserves URL');
 f('model_form').dataset.mode='create';
 f('model_provider').value='openai_compatible_zai_glm';toggleProviderFields();
 assert(f('model_base_url').value==='https://api.z.ai/api/paas/v4/','standard URL unchanged');
 assert(isDiscoverableOpenAICompatiblePreset(),'standard discovery unchanged');
 assert(modelOptionsForProvider('openai_compatible_zai_glm')[0].value==='glm-5.2','standard default unchanged');
 f('reconnect-result').setAttribute('data-test-result','pass');
} catch(error) {
 document.getElementById('reconnect-result').setAttribute('data-test-result','fail');
 document.getElementById('reconnect-result').setAttribute('data-test-error',String(error.stack));
}
</script>`
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_OpenVibelySharedAccountPicker(t *testing.T) {
	var content bytes.Buffer
	if err := ModelsContent(nil, nil, false).Render(context.Background(), &content); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 window.htmx={process:function(){}};
 var requested=[];
 window.fetch=async function(url,options){requested.push(String(url));return {ok:true,json:async function(){
 if(String(url).includes('/openvibely/account'))return {hosted:false,connected:true,balance:{included_micro_usd:1234567}};
 return {models:[]};
 }}};
 </script>` + content.String() + `<script>
 (async function(){const f=id=>document.getElementById(id);const assert=(ok,msg)=>{if(!ok)throw Error(msg)};
 try {
 openNewModelModal();f('model_provider').value='openai_compatible_openvibely';toggleProviderFields();
 await new Promise(r=>setTimeout(r,50));
 assert(!f('oauth_connection_field').classList.contains('hidden'),'OpenVibely account picker visible');
 assert(!f('model_oauth_connection_action').classList.contains('hidden'),'shared connect action visible');
 assert(f('model_oauth_setup').classList.contains('hidden'),'only one connect action');
 const option=new Option('My OV account','shared-ov');option.dataset.provider='openai_compatible';option.dataset.status='Connected';
 f('model_oauth_connection_id').append(option);f('model_oauth_connection_id').value='shared-ov';
 f('model_oauth_connection_id').dispatchEvent(new Event('change'));
 await new Promise(r=>setTimeout(r,50));
 assert(new FormData(f('model_form')).get('oauth_connection_id')==='shared-ov','selected account submitted');
 assert(!requested.some(u=>u.includes('/openvibely/account')),'model dialog must not fetch balances');
 assert(!f('managed_inference_account'),'model dialog has no balance controls');
 assert(requested.some(u=>u.includes('oauth_connection_id=shared-ov')&&!u.includes('/openvibely/account')),'discovery uses selected account');
 assert(f('model_oauth_connection_badge').textContent==='Connected','selected account status');
 f('new_model_modal').dataset.managedWorkspaceBaseUrl='https://workspace.example/inference/v1';
 toggleCustomProviderAuthFields();
 assert(managedWorkspace,'hosted workspace detected without balance request');
 assert(f('oauth_connection_field').classList.contains('hidden'),'hosted workspace credentials do not expose OAuth picker');
 assert(f('model_base_url').value==='https://workspace.example/inference/v1','hosted endpoint preserved');
 await discoverOpenAICompatibleModels();
 assert(requested.some(u=>u.includes('workspace.example')&&u.includes('preset=openvibely')),'hosted discovery works without a balance request');
 assert(!requested.some(u=>u.includes('/openvibely/account')),'hosted dialog must not fetch balances');
 f('model_provider').value='openai_compatible_custom';toggleCustomProviderAuthFields();
 assert(!managedWorkspace,'workspace auth does not apply to custom providers');
 f('reconnect-result').dataset.testResult='pass';
 }catch(e){f('reconnect-result').dataset.testResult='fail';f('reconnect-result').dataset.testError=String(e.stack);}
 })();</script>`
	runReconnectChromeFixture(t, fixture)
}
