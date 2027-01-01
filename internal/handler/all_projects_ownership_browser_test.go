package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

func TestBrowserFunctional_AllProjectsOwnershipInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.SetAgentRepo(stores.Agents)
	h.SetLifecycleRepo(stores.Lifecycle)
	h.SetWebhookRepo(stores.Webhooks)
	h.SetAgentSkillRoot(t.TempDir())
	a, b := createProject(t, h, "Owner Alpha"), createProject(t, h, "Owner Beta")
	for _, p := range []*models.Project{a, b} {
		p.RepoPath = t.TempDir()
		require.NoError(t, h.projectRepo.Update(testOrgContext(t), p))
		require.NoError(t, stores.Agents.Create(testOrgContext(t), &models.Agent{Name: p.Name + " agent", Scope: models.AgentScopeProject, ProjectID: p.ID, Key: p.ID + "-review", Model: "inherit", Enabled: true, SelectableAsPrimary: true, SystemPrompt: p.Name + " prompt"}))
		writeAgentOwnedSkillForTest(t, filepath.Join(p.RepoPath, ".openvibely"), p.ID+"-review", "owned-review", p.Name+" owned skill", p.Name+" skill body")
		writeStandaloneSkillWithBody(t, filepath.Join(p.RepoPath, ".openvibely"), "same-skill", "Same skill", "Same description", "project", p.Name+" body")
		hook := &models.WebhookEndpoint{ProjectID: p.ID, Name: p.Name + " webhook", Enabled: true, DefaultPriority: 2, SystemInstructions: "Preserve this instruction"}
		if p == a {
			old := "https://github.com/team/old"
			hook.GitAutoAction, hook.MergeTargetBranch = models.GitCreatePR, "develop"
			hook.TaskDefaults.AutoPRTargetURL = &old
		}
		require.NoError(t, stores.Webhooks.Create(testOrgContext(t), hook))
	}
	require.NoError(t, stores.Agents.Create(testOrgContext(t), &models.Agent{Name: "Shared webhook agent", Scope: models.AgentScopeGlobal, Key: "shared-webhook-agent", Model: "inherit", Enabled: true, SelectableAsPrimary: true, SystemPrompt: "Shared"}))
	runner := `<script>(async function(){
 const wait=p=>new Promise((resolve,reject)=>{const end=Date.now()+15000;(function poll(){if(p()&&!document.querySelector('.htmx-request,.htmx-settling,.htmx-swapping'))return resolve();if(Date.now()>end)return reject(Error('timeout '+p));setTimeout(poll,30)})();});
 const assert=(ok,msg)=>{if(!ok)throw Error(msg)};
 try {
 await wait(()=>window.editSkillFromData&&window.openVibelyNavigate);
 const cards=()=>Array.from(document.querySelectorAll('[data-skill-handle="same-skill"][data-skill-project]'));
 assert(cards().length===2,'missing project skills');
 assert(cards().every(c=>c.querySelector('[data-project-label]')),'missing project badges');
 for(const owner of ['` + a.ID + `','` + b.ID + `']){
  const card=cards().find(c=>c.dataset.skillProject===owner);
  editSkillFromData(card);
  await wait(()=>document.getElementById('skill_body').disabled===false);
  const label=card.querySelector('[data-project-label]').textContent;
  assert(document.getElementById('skill_body').value.includes(label+' body'),'wrong skill body');
  assert(document.getElementById('skill_project_owner').value===owner,'wrong skill owner');
  document.getElementById('skill_modal').close();
 }
 window.openVibelyNavigate('/channels?project_id=__all_projects__');
 await wait(()=>document.querySelectorAll('[data-webhook-project]').length===2);
 for(const owner of ['` + a.ID + `','` + b.ID + `']){
  const card=document.querySelector('[data-webhook-project="'+owner+'"]');
  assert(card.querySelector('[data-project-label]'),'missing webhook project badge');
  const loading=openWebhookEditModal(card.dataset.webhookId);
  const name=document.getElementById('webhook_name');
  const enabled=document.getElementById('webhook_enabled');
  name.focus();
  assert(document.activeElement!==name && enabled.disabled,'webhook editable before details loaded');
  await loading;
  name.focus();
  assert(document.activeElement===name && !enabled.disabled && name.value===card.dataset.webhookName,'loaded webhook not ready for editing');
  assert(document.querySelector('#webhook_form [name=project_id]').value===owner,'wrong webhook owner');
  assert(document.getElementById('webhook_project_owner').value===owner,'wrong webhook owner label');
  await wait(()=>document.getElementById('webhook_agent_list').textContent.includes(card.dataset.webhookName.replace(' webhook',' agent')));
  assert(!document.getElementById('webhook_agent_list').textContent.includes(owner==='` + a.ID + `'?'Owner Beta agent':'Owner Alpha agent'),'foreign Agent offered in editor');
  closeWebhookModal();
 }
 openWebhookCreateModal();
 const ownerChoice=document.getElementById('webhook_project_owner');
 assert(document.getElementById('webhook_auto_pr_target').value==='inherit','new webhook must inherit project PR target');
 assert(!document.getElementById('webhook_agent_list').textContent.includes('Owner Alpha agent')&&!document.getElementById('webhook_agent_list').textContent.includes('Owner Beta agent'),'unassigned webhook offers project Agents');
 const switchProject=id=>{
  ownerChoice.value=id;ownerChoice.dispatchEvent(new Event('change',{bubbles:true}));
 };
 const changeProject=async(id,name)=>{
  switchProject(id);
  await wait(()=>document.getElementById('webhook_agent_list').textContent.includes(name));
 };
 const selectAgent=name=>{
  const button=Array.from(document.querySelectorAll('#webhook_agent_list button')).find(el=>el.textContent.includes(name));
  document.querySelector('[data-webhook-section-tab=task]').click();
  document.querySelector('#webhook_form [data-detail-property=agent_definition_id]').click();
  assert(button.getClientRects().length,'Agent picker did not open');
  button.click();
  assert(document.getElementById('webhook_agent_definition_id').value===button.dataset.value,'wrong agent selected');
  document.querySelector('[data-webhook-section-tab=config]').click();
  return button.dataset.value;
 };
 await changeProject('` + a.ID + `','Owner Alpha agent');
 const shared=selectAgent('Shared webhook agent');
 // Switch again synchronously, before the first catalog request can finish.
 switchProject('` + b.ID + `');
 await changeProject('` + a.ID + `','Owner Alpha agent');
 assert(document.getElementById('webhook_agent_definition_id').value===shared,'rapid project switches cleared global Agent');
 await changeProject('` + b.ID + `','Owner Beta agent');
 assert(document.getElementById('webhook_agent_definition_id').value===shared,'project switch must preserve global Agent');
 selectAgent('Owner Beta agent');
 await changeProject('` + a.ID + `','Owner Alpha agent');
 assert(!document.getElementById('webhook_agent_definition_id').value,'project switch must clear foreign Agent');
 assert(!document.getElementById('webhook_agent_list').textContent.includes('Owner Beta agent'),'previous owner Agent remains');
 closeWebhookModal();
 const editID=document.querySelector('[data-webhook-project="` + a.ID + `"]').dataset.webhookId;
 const editWebhook=async()=>{
  await openWebhookEditModal(editID);
  assert(document.querySelector('[data-webhook-section-tab=config]').getAttribute('aria-selected')==='true','wrong initial tab');
  assert(document.getElementById('webhook_secret_display').type==='password','unmasked webhook secret');
  return document.getElementById('webhook_form');
 };
 const originalGitFetch=window.fetch;
 window.fetch=(url,...args)=>String(url).startsWith('/api/tasks/git-targets?')?Promise.resolve(Response.json({repositories:[{url:'https://github.com/me/fork',name:'me/fork'},{url:'https://github.com/team/repo',name:'team/repo',upstream:true}],project_default:'https://github.com/me/fork',default_branch:'main'})):originalGitFetch(url,...args);
 const webhook=await editWebhook();
 await wait(()=>document.getElementById('webhook_agent_list').textContent.includes('Owner Alpha agent'));
 const selectedAgent=selectAgent('Owner Alpha agent');
 const box=webhook.closest('.modal-box');
 const size=[box.offsetWidth,box.offsetHeight].join();
 const tab=key=>{
  webhook.querySelector('[data-webhook-section-tab='+key+']').click();
  assert([box.offsetWidth,box.offsetHeight].join()===size,'tab changed webhook modal dimensions');
 };
 const pick=(key,value)=>{
  const trigger=webhook.querySelector('[data-detail-property='+key+']');
  trigger.click();
  const picker=document.getElementById('webhook-picker');
  assert(Math.abs(picker.offsetWidth-trigger.offsetWidth)<=1,'picker width for '+key+' '+[picker.offsetWidth,trigger.offsetWidth,trigger.getBoundingClientRect().width,box.offsetWidth,innerWidth,picker.style.width]);
  const choice=picker.querySelector('[data-options='+key+'] button[data-value="'+value+'"]');
  assert(choice.getClientRects().length,'missing '+key+' choice');choice.click();
 };
 tab('task');pick('category','backlog');
 const selectedModel=document.querySelector('#webhook-picker [data-options=agent_id] button:not([data-value=default]):not([data-value=auto])')?.dataset.value;
 assert(selectedModel,'missing model option');
 pick('agent_id',selectedModel);
 webhook.querySelector('[data-detail-property=tag]').click();
 const searchTag=document.querySelector('#webhook-picker input');
 searchTag.value='Incident';searchTag.dispatchEvent(new Event('input'));
 const addTag=document.querySelector('#webhook-picker [data-custom-tag]');
 if(addTag.getClientRects().length){addTag.click()}else{document.querySelector('#webhook-picker [data-options=tag] button[data-value=Incident]').click()}
 assert(webhook.elements.tag.value==='Incident','custom tag was not selected');
 webhook.elements.goal.value='Verify incident';
 webhook.querySelector('details').open=true;
 const mode=webhook.elements.swarm_mode;
 if(!mode.checked)mode.click();
 tab('git');
 if(webhook.elements.git_auto_action.value==='create_pr'){
  const repoLabel=()=>webhook.querySelector('[data-detail-property=auto_pr_target] [data-property-label]').textContent;
  if(webhook.elements.auto_pr_target.value==='upstream'){
   await wait(()=>repoLabel()==='team/old' && document.querySelector('#webhook-picker [data-value=upstream]').textContent==='team/repo');
   assert(new FormData(webhook).get('auto_pr_target')==='upstream','lookup changed saved upstream');
   pick('auto_pr_target','upstream');
   assert(repoLabel()==='team/repo' && new FormData(webhook).get('auto_pr_target')==='upstream:team/repo','failed to reselect renamed upstream');
  }else await wait(()=>repoLabel()==='me/fork');
  assert(webhook.querySelector('[data-detail-property=merge_target_branch] [data-property-label]').textContent==='develop','saved branch missing');
  pick('git_auto_action','off');
 }
 pick('git_auto_action','create_pr');pick('git_auto_trigger','goal_achieved');
 const repository=webhook.querySelector('[data-detail-property=auto_pr_target]');
 assert(!repository.hidden,'Create PR must show repository picker');
 await wait(()=>repository.querySelector('[data-property-label]').textContent==='me/fork');
 assert(webhook.querySelector('[data-detail-property=merge_target_branch] [data-property-label]').textContent==='main','missing default PR branch');
 pick('auto_pr_target','upstream');
 assert(repository.querySelector('[data-property-label]').textContent==='team/repo','missing upstream repository');
 assert(new FormData(webhook).get('auto_pr_target')==='upstream:team/repo','initial upstream selection must identify the parent');
 window.fetch=originalGitFetch;
 pick('git_auto_action','merge');
 assert(repository.hidden && webhook.elements.auto_pr_target.value==='inherit','local merge kept webhook PR target');
 pick('git_auto_action','create_pr');
 const target=webhook.querySelector('[data-detail-property=merge_target_branch]');
 const branchPicker=document.getElementById('webhook-picker');
 const enterPicker=()=>document.getElementById('webhook-picker').querySelector('input').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));
 const branchFetch=window.fetch;
 let respond;
 window.fetch=(url,...args)=>String(url).startsWith('/api/tasks/git-branches?')?new Promise(resolve=>{respond=resolve}):branchFetch(url,...args);
 try {
  target.click();
  respond(new Response(JSON.stringify(['develop'])));
  const branch=()=>branchPicker.querySelector('[data-options=merge_target_branch] button[data-value=develop]');
  await wait(branch);
  branch().click();
  pick('git_auto_action','off');
  assert(target.hidden && webhook.elements.merge_target_branch.value==='','Auto Off kept hidden target');
  pick('git_auto_action','create_pr');
  assert(!target.hidden && target.dataset.value==='','Auto restored old target');
  pick('auto_pr_target','project');
  target.click();respond(new Response(JSON.stringify(['develop'])));
  await wait(branch);branch().click();
  target.click();
  const unchanged=()=>target.getAttribute('aria-expanded')==='true' && webhook.elements.merge_target_branch.value==='develop';
  assert(!enterPicker() && unchanged(),'Enter reset target during loading');
  respond(new Response(null,{status:500}));
  await wait(()=>branchPicker.querySelector('[data-property-error]').textContent);
  assert(!enterPicker() && unchanged(),'Enter reset target after load failure');
  target.click();target.click();
  respond(new Response(JSON.stringify(['main'])));
  await wait(()=>Array.from(document.querySelectorAll('#toast-container .alert-error')).some(el=>el.textContent.includes('Saved branch “develop” no longer exists.')));
  assert(!branchPicker.querySelector('[data-active]') && !enterPicker() && unchanged(),'missing target implicitly replaced');
  target.click();target.click();
  respond(new Response(JSON.stringify(['develop'])));
  await wait(branch);
  enterPicker();
  assert(target.getAttribute('aria-expanded')==='false' && webhook.elements.merge_target_branch.value==='develop','Enter lost saved branch after loading');
 } finally {window.fetch=branchFetch;}
 webhook.requestSubmit();
 await wait(()=>!document.getElementById('webhook_modal').open);
 const saved=(await editWebhook()).elements;
 assert(saved.agent_definition_id.value===selectedAgent,'lost webhook agent');
 assert(saved.prompt_template.value==='Preserve this instruction','lost or duplicated webhook instructions');
 assert(saved.category.value==='backlog'&&saved.tag.value==='Incident'&&saved.goal.value==='Verify incident'&&saved.swarm_mode.checked,'lost webhook task settings');
 assert(saved.merge_target_branch.value==='develop'&&saved.git_auto_action.value==='create_pr'&&saved.git_auto_trigger.value==='goal_achieved','lost Git settings');
 assert(saved.auto_pr_target.value==='project','lost webhook PR repository');
 assert(saved.agent_id.value===selectedModel,'lost webhook model');
 closeWebhookModal();
 const catalogFetch=window.fetch;
 for(const outcome of ['ready','failed','missing']) {
  let release;
  const gate=new Promise(resolve=>{release=resolve});
  window.fetch=async(url,...args)=>{
   if(String(url).startsWith('/tasks/new?')) {
    await gate;
    if(outcome==='failed')return new Response(null,{status:503});
    if(outcome==='missing')return new Response(String(url).includes('agent_options')?'[]':'');
   }
   return catalogFetch(url,...args);
  };
  try {
   const form=await editWebhook();
   const picker=document.getElementById('webhook-picker');
   form.querySelector('[data-webhook-section-tab=task]').click();
   const keys=['agent_definition_id','agent_id'];
   const trigger=key=>form.querySelector('[data-detail-property='+key+']');
   const check=key=>{
    const expected=key==='agent_id'?selectedModel:selectedAgent;
    assert(!enterPicker() && trigger(key).getAttribute('aria-expanded')==='true' && form.elements[key].value===expected,'Enter reset '+key+' during '+outcome);
   };
   for(const key of keys){trigger(key).click();check(key);trigger(key).click()}
   trigger('agent_id').click();release();
   if(outcome==='ready'){
    await wait(()=>picker.querySelector('[data-active]')?.dataset.value===selectedModel);
    enterPicker();
    assert(form.elements.agent_id.value===selectedModel && trigger('agent_id').getAttribute('aria-expanded')==='false','saved model not restored');
   }else{
    if(outcome==='failed')await wait(()=>document.querySelector('#toast-container')?.textContent.includes('Could not load models and agents.'));
    else await wait(()=>!picker.querySelector('[data-active]'));
    check('agent_id');trigger('agent_id').click();
    trigger('agent_definition_id').click();check('agent_definition_id');
    picker.querySelector('[data-options=agent_definition_id] button').click();
    assert(!form.elements.agent_definition_id.value,'explicit clear failed');
   }
  }finally{window.fetch=catalogFetch;closeWebhookModal()}
 }
 const preview=()=>({url:document.getElementById('webhook_url_display').value,secret:document.getElementById('webhook_secret_display').value});
 openWebhookCreateModal();
 const urlCopy=document.querySelector('[data-copy-field="url"]');
 const projectChoice=document.getElementById('webhook_project_owner');
 const chooseOwner=id=>{projectChoice.value=id;projectChoice.dispatchEvent(new Event('change',{bubbles:true}))};
 assert(!preview().url && urlCopy.disabled && preview().secret,'URL available before selecting a project');
 chooseOwner('` + a.ID + `');
 const cancelled=preview();
 assert(document.getElementById('webhook_url_display').getClientRects().length && document.getElementById('webhook_secret_display').getClientRects().length,'missing credential preview');
 assert(document.getElementById('webhook_secret_display').type==='password','unmasked preview');
 closeWebhookModal();
 openWebhookCreateModal();
 assert(!preview().url && urlCopy.disabled,'reopening retained the last URL');
 chooseOwner('` + a.ID + `');
 const draft=preview();
 assert(!urlCopy.disabled,'local URL copy disabled');
 assert(draft.url!==cancelled.url && draft.secret!==cancelled.secret,'reused cancelled credentials');
 assert(draft.url.startsWith(location.origin+'/webhooks/inbound/') && /^[0-9a-f]{32}$/.test(draft.url.split('/').pop()) && /^[0-9a-f]{64}$/.test(draft.secret),'invalid preview');
 const remoteOption=projectChoice.querySelector('option[value="` + b.ID + `"]');
 remoteOption.dataset.webhookBase='https://remote.example/';
 const curl=document.getElementById('webhook-curl');
 await wait(()=>curl.querySelector('.code-copy-btn'));
 const example=()=>curl.querySelector('code').textContent;
 assert(!curl.hidden && example().includes(draft.url) && example().includes('X-Webhook-Secret') && !example().includes(draft.secret),'invalid direct example');
 document.querySelector('[data-webhook-section-tab=task]').click();
 const tips=document.querySelectorAll('#webhook-task [data-model-help]');
 assert(tips.length===2,'missing template help');
 for(const help of tips){
  help.click();
  const tip=document.getElementById('ov-shared-tooltip');
  assert(!tip.hidden && Array.from(tip.querySelectorAll('kbd'),k=>k.textContent).join(' ')==='{{name}} {{event_type}} {{summary}}','missing placeholder badges');
  assert(tip.textContent.startsWith('The full JSON payload')===(help===tips[1]),'wrong payload note');
  help.click();
 }
 document.querySelector('[data-webhook-section-tab=config]').click();
 const originalCodeCopy=window.copyCodeText;
 let copied;
 try {
  window.copyCodeText=text=>{copied=text};
  chooseOwner(remoteOption.value);
  urlCopy.click();
  assert(copied===draft.url.replace(location.origin,'https://remote.example') && preview().url===copied,'incorrect remote preview or clipboard URL');
  curl.querySelector('[data-auth=hmac]').click();
  curl.querySelector('.code-copy-btn').click();
  assert(copied===example() && copied.includes(preview().url) && copied.includes('X-Hub-Signature-256') && !copied.includes(draft.secret),'incorrect signed command');
  document.querySelector('[data-copy-field=secret]').click();
  assert(copied===draft.secret && document.getElementById('webhook_secret_display').type==='password','copy exposed secret');
  remoteOption.dataset.webhookBase='';
  remoteOption.setAttribute('data-url-unavailable','');
  chooseOwner(remoteOption.value);
  assert(!preview().url && urlCopy.disabled && preview().secret===draft.secret,'missing remote address fell back to local URL');
  assert(curl.hidden && !example(),'stale curl command');
 } finally {window.copyCodeText=originalCodeCopy; delete remoteOption.dataset.webhookBase; remoteOption.removeAttribute('data-url-unavailable')}
 chooseOwner('');
 assert(urlCopy.disabled && !preview().url,'clearing project left URL available');
 chooseOwner('` + a.ID + `');
 assert(preview().url===draft.url && preview().secret===draft.secret,'project selection regenerated credentials');
 document.getElementById('webhook_name').value='Credential preview';
 document.getElementById('webhook_form').requestSubmit();
 const createdCard=()=>document.querySelector('[data-webhook-name="Credential preview"]');
 await wait(()=>createdCard());
 const createdID=createdCard().dataset.webhookId;
 await openWebhookEditModal(createdID);
 assert(preview().url===draft.url && preview().secret===draft.secret,'saved credentials differ from preview');
 closeWebhookModal();
 const removed=await fetch('/channels/webhooks/'+createdID+'?project_id=` + a.ID + `',{method:'DELETE'});
 assert(removed.ok,'could not remove preview test webhook');
 window.openVibelyNavigate('/agents?project_id=__all_projects__');
 await wait(()=>document.querySelectorAll('[data-agent-scope="project"]').length===2);
 for(const ownerName of ['Owner Alpha','Owner Beta']) {
  const card=Array.from(document.querySelectorAll('[data-agent-id]')).find(c=>c.dataset.agentName===ownerName+' agent');
  assert(card,'missing Agent');
  editAgentFromData(card);
  await wait(()=>!document.getElementById('agent_save_btn').disabled);
  assert(document.getElementById('agent_system_prompt').value===ownerName+' prompt','wrong Agent details');
 await wait(()=>document.getElementById('agent_skills_list').textContent.includes(ownerName+' owned skill'));
 assert(!document.getElementById('agent_skill_new_btn').disabled,'cannot manage Agent skills');
  await new Promise(resolve=>{const modal=document.getElementById('agent_modal');modal.addEventListener('close',resolve,{once:true});modal.close();});
 }

 openNewAgentModal();
 const scope=document.getElementById('advanced_scope');
 const ownerSelect=document.getElementById('agent-project-owner');
 assert(ownerSelect && ownerSelect.disabled,'global Agent must not submit an owner');
 scope.value='project'; scope.dispatchEvent(new Event('change',{bubbles:true}));
 assert(!ownerSelect.disabled && ownerSelect.required,'project selector not enabled');
 assert(!document.getElementById('agent-project-choice').classList.contains('hidden'),'project selector hidden');
 ownerSelect.value='` + b.ID + `';
 assert(new FormData(document.getElementById('agent_form')).get('agent_project_id')===ownerSelect.value,'owner missing from form');
 const originalFetch=window.fetch;
 const generatedURLs=[];
 window.fetch=function(url,options){if(String(url).startsWith('/agents/generate')) generatedURLs.push(String(url));return originalFetch.apply(this,arguments);};
 document.getElementById('agent_description').value='Browser audit';
 await generateAgentFromPrompt();
 assert(new URL(generatedURLs[0],location.href).searchParams.get('project_id')===ownerSelect.value,'generation ignored chosen owner');

 scope.value='global'; scope.dispatchEvent(new Event('change',{bubbles:true}));
 assert(!new FormData(document.getElementById('agent_form')).has('agent_project_id'),'global submits stale owner');
 await generateAgentFromPrompt();
 assert(new URL(generatedURLs[1],location.href).searchParams.get('project_id')==='__all_projects__','global generation reused stale owner');
 window.fetch=originalFetch;

 await new Promise(resolve=>{const modal=document.getElementById('agent_modal');modal.addEventListener('close',resolve,{once:true});modal.close();});
 assert(document.getElementById('project-selector').value==='__all_projects__','left All projects');
 await fetch('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)})}
})();</script>`
	results := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/browser-result" {
			body, _ := io.ReadAll(io.LimitReader(r.Body, 8000))
			select {
			case results <- string(body):
			default:
			}
			w.WriteHeader(204)
			return
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, r)
		for k, values := range rec.Header() {
			for _, v := range values {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = io.WriteString(w, strings.Replace(rec.Body.String(), "</body>", runner+"</body>", 1))
	}))
	defer server.Close()
	for _, size := range []string{"1280,900", "390,844"} {
		t.Run(size, func(t *testing.T) {
			cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--no-first-run", "--no-default-browser-check", "--window-size="+size, server.URL+"/skills?project_id=__all_projects__")
			require.NoError(t, startHandlerBrowserProcess(t, cmd))
			defer stopHandlerBrowserProcess(t, cmd)
			select {
			case outcome := <-results:
				require.Equal(t, "pass", outcome)
			case <-time.After(50 * time.Second):
				t.Fatal("browser timed out")
			}
		})
	}
}
