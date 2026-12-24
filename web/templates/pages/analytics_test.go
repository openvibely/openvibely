package pages

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestAnalyticsContent_OmitsSubtitle(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rendered.String(), "Understand usage and evaluate models on real work.</p>") {
		t.Fatal("analytics header must omit its subtitle")
	}
}

func TestAnalyticsContent_RemovesExactSkillOutcomeValues(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	for _, removed := range []string{"Exact skill outcome values", "skillOutcomeTable", "agentSkillOutcomeTable"} {
		if strings.Contains(rendered.String(), removed) {
			t.Errorf("removed skill outcome section still contains %q", removed)
		}
	}
}

func TestBrowserFunctional_AnalyticsTokenBreakdownConfigurations(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<!doctype html><html><body><main id="reconnect-result"></main><script>
history.replaceState({},'',location.pathname+'?project_id=p&view=usage');
var configs={};window.Chart=function(ctx,c){configs[ctx.canvas.id]=c;this.destroy=function(){};};
const rows=[{model_config_id:'b',config_name:'Codex Sol',provider:'openai',model:'sol',reasoning_effort:'high',total_tokens:200},{model_config_id:'a',config_name:'BackupSol',provider:'openai',model:'sol',reasoning_effort:'medium',total_tokens:100}];
window.fetch=async function(url){let data={};if(String(url).includes('/usage'))data={totals:{total_tokens:300,call_count:2},accounts:[],configuration_breakdown:rows,model_breakdown:[{provider:'openai',model:'sol',total_tokens:300}],usage_rate:[],usage_rate_by_model:[]};else if(String(url).includes('/task-run-activity'))data={models:[]};return {ok:true,json:async()=>data};};
window.addEventListener('load',async()=>{
 const result=document.getElementById('reconnect-result');
 try{
  for(let i=0;i<100&&!configs.modelTokenBreakdownChart;i++)await new Promise(r=>setTimeout(r,20));
  const c=configs.modelTokenBreakdownChart;
  if(!c||c.data.labels.join('|')!=='BackupSol|Codex Sol')throw new Error('aliases must have separate sorted bars');
  if(c.data.datasets[0].data.join('|')!=='100|200')throw new Error('configuration totals must not be merged');
  if(new Set(c.data.datasets[0].backgroundColor).size!==2)throw new Error('aliases need distinct colors');
  const title=c.options.plugins.tooltip.callbacks.title([{dataIndex:0}]);
  if(title!=='BackupSol · openai · sol · medium reasoning')throw new Error('configuration tooltip incomplete');
  const labels=Array.from(document.querySelectorAll('#usageBreakdownTable [data-usage-model] th strong'),n=>n.textContent);
  if(labels.join('|')!==c.data.labels.join('|'))throw new Error('chart and table identities differ');
  result.dataset.testResult='pass';
 }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}
});</script>` + rendered.String() + `</body></html>`
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsDistinctConfigurationColors(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	content := rendered.String()
	start, end := strings.Index(content, "const modelBarPalette="), strings.Index(content, "function compareChartModels")
	if start < 0 || end <= start {
		t.Fatal("shared model color helper missing")
	}
	fixture := `<!doctype html><html><body><main id="reconnect-result"></main><script>
function usageModelKey(r){return JSON.stringify([r.provider||'unknown',r.model||'unknown']);}
` + content[start:end] + `
try {
 const rows=Array.from({length:30},(_,i)=>({model_config_id:'config-'+i,provider:'openai',model:'same-model'}));
 const colors=rows.map(modelChartColor);
 if(new Set(colors).size!==rows.length)throw new Error('configuration colors repeat');
 for(const row of rows.slice().reverse())if(modelChartColor(row)!==colors[rows.indexOf(row)])throw new Error('colors changed with ordering');
 const raw={provider:'openai',model:'same-model'};
 if(modelChartColor(raw)!==modelChartColor(usageModelKey(raw)))throw new Error('aggregate line/bar colors differ');
 document.getElementById('reconnect-result').dataset.testResult='pass';
}catch(e){const r=document.getElementById('reconnect-result');r.dataset.testResult='fail';r.dataset.testError=e.message;}
</script></body></html>`
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsUsageCardsIdentifyOAuthAccounts(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	content := rendered.String()
	start := strings.Index(content, "function renderAccountUsageCards(")
	end := -1
	if start >= 0 {
		if offset := strings.Index(content[start:], "function renderRunReliability()"); offset >= 0 {
			end = start + offset
		}
	}
	if start < 0 || end <= start {
		t.Fatal("account usage card renderer not found")
	}
	if strings.Contains(content, "escapeHTML(account.identity)") {
		t.Fatal("loading cards should not show an account identity before usage is available")
	}
	fixture := `<!doctype html><html><body><main id="result"></main><div id="cards"></div><script>
function escapeHTML(value){return String(value).replace(/[&<>\"']/g,function(ch){return {'&':'&amp;','<':'&lt;','>':'&gt;','\"':'&quot;',"'":'&#39;'}[ch];});}
function formatResetCountdown(){return '';}
` + content[start:end] + `
try {
 const target=document.getElementById('cards');
 renderAccountUsageCards([
  {provider:'openai',account_identity:'owner@example.com',limits:[]},
  {provider:'openvibely',limits:[],managed_credit:{included_micro_usd:1234567,purchased_micro_usd:5000000,use_extra_credit:true}},
  {provider:'anthropic',account_identity:'sibling@example.com',error:'usage unavailable',limits:[{label:'stale weekly limit',used_percent:85}],plan_type:'Stale plan',extra_usage_label:'stale credits',extra_usage_monthly_usd:200,extra_usage_used_usd:80}
 ],target);
 const cards=Array.from(target.querySelectorAll('.card-body'));
 if(cards.length!==3)throw new Error('expected all provider account cards');
 if(!cards[0].textContent.includes('Account: owner@example.com'))throw new Error('successful usage account email not shown');
 if(!cards[1].textContent.includes('OpenVibely'))throw new Error('managed provider name missing');
 if(!cards[1].textContent.includes('Included credit: $1.234567')||!cards[1].textContent.includes('Purchased/granted credit: $5.000000')||!cards[1].textContent.includes('Use extra credit: On')||!cards[1].querySelector('a[href="https://openvibely.ai/billing/inference"]'))throw new Error('managed credit details missing');
 if(cards[1].textContent.includes('Account:'))throw new Error('missing account identity should not show a generic label');
 if(cards[2].textContent.includes('Account:'))throw new Error('failed usage should not show a sibling account identity');
 if(cards[2].textContent.includes('stale weekly limit')||cards[2].textContent.includes('85.0%')||cards[2].textContent.includes('Stale plan')||cards[2].textContent.includes('stale credits')||cards[2].textContent.includes('$200.00')||cards[2].textContent.includes('$80.00'))throw new Error('failed usage should not display cached values');
 if(!cards[2].textContent.includes('usage unavailable'))throw new Error('failed usage should still show its error');
 const unsafe=document.createElement('div');
 renderAccountUsageCards([{provider:'openai',account_identity:'<img src=x onerror=alert(1)>',limits:[]}],unsafe);
 if(unsafe.querySelector('img')||!unsafe.textContent.includes('<img src=x onerror=alert(1)>'))throw new Error('account identity must be escaped as text');
 document.getElementById('result').dataset.testResult='pass';
}catch(e){const result=document.getElementById('result');result.dataset.testResult='fail';result.dataset.testError=e.message;}
</script></body></html>`
	runReconnectChromeFixture(t, fixture)
}

func TestAnalyticsContent_CompactModelChartTitles(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"Total Run Time", "Total Run Time by Model", "Task Runs", "Task Runs by Model", "Total Tokens", "Total Tokens by Model", "Follow-up Runs", "Follow-up Runs by Model", "Task outcomes", "Run reliability"} {
		if !strings.Contains(rendered.String(), ">"+title+"</h4>") {
			t.Errorf("missing compact chart title %q", title)
		}
		if strings.Contains(rendered.String(), ">"+title+" by model</h4>") {
			t.Errorf("redundant model suffix on chart %q", title)
		}
	}
}

func TestBrowserFunctional_AnalyticsContent_ProjectSwapKeepsSelectedTabInChrome(t *testing.T) {
	htmx, err := os.ReadFile("../components/testdata/htmx-2.0.11.min.js")
	if err != nil {
		t.Fatal(err)
	}
	var first, second bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "first", Name: "First"}).Render(context.Background(), &first); err != nil {
		t.Fatal(err)
	}
	if err := AnalyticsContent(&models.Project{ID: "second", Name: "Second"}).Render(context.Background(), &second); err != nil {
		t.Fatal(err)
	}
	next, err := json.Marshal(second.String())
	if err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>` + string(htmx) + `</script><script>
history.replaceState({},'',location.pathname+'?project_id=first&view=models');
window.Chart=function(){this.destroy=function(){};this.resize=function(){};};
var requests=[];
window.fetch=function(url){requests.push(String(url));return Promise.resolve({ok:true,json:function(){return Promise.resolve({models:[],skill_outcomes:[],agent_skill_outcomes:[],agents:[],recent_outcomes:[],usage_rate:[],usage_rate_by_model:[],totals:{},model_breakdown:[],account_limits:[]});}});};
</script><div id="main-content">` + first.String() + `</div><script>
window.addEventListener('load',function(){setTimeout(function(){
  var result=document.getElementById('reconnect-result'),views=['models','usage','learning','agents'],index=0;
  function fail(message){result.dataset.testResult='fail';result.dataset.testError=message;}
  function nextView(){
    if(index===views.length){result.dataset.testResult='pass';return;}
    var view=views[index++];
    history.replaceState({},'',location.pathname+'?project_id=second&view='+view);
    htmx.swap('#main-content',` + string(next) + `,{swapStyle:'innerHTML',settleDelay:50});
    setTimeout(function(){
      var visible=Array.from(document.querySelectorAll('[data-analytics-section]')).filter(el=>!el.classList.contains('hidden'));
      if(visible.length!==1||visible[0].dataset.analyticsSection!==view){fail('project swap lost '+view+' after settle');return;}
      if(!requests.some(url=>url.includes('project_id=second')&&(view==='usage'?url.includes('/usage?'):url.includes('view='+view)))){fail('new project data not requested for '+view);return;}
      nextView();
    },150);
  }nextView();
},50);});
</script>`
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_LocalUsageDoesNotWaitForProviders(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
history.replaceState({},'',location.pathname+'?project_id=p&view=usage');
window.Chart=function(){this.destroy=function(){};};
var rejectAccounts,localCalls=0;
window.fetch=function(url){
 if(String(url).includes('/task-run-activity'))return Promise.resolve({ok:true,json:async function(){return {hours:[],models:[]};}});
 var params=new URL(url,location.href).searchParams;
 if(params.get('projection')==='accounts')return Promise.resolve({ok:true,json:async function(){return {accounts:[{key:'a',provider:'openai'}]};}});
 if(params.get('projection')==='snapshots')return new Promise(function(resolve,reject){rejectAccounts=reject;});
 if(params.get('projection')!=='local')throw new Error('usage must request local projection');
 localCalls++;return Promise.resolve({ok:true,json:function(){return Promise.resolve({totals:{total_tokens:1234},usage_rate:[],usage_rate_by_model:[],model_breakdown:[],evidence:[]});}});
};
window.addEventListener('load',function(){
 var result=document.getElementById('reconnect-result'),attempts=0;
 function fail(message){result.dataset.testResult='fail';result.dataset.testError=message;}
 function check(){
  if(!document.getElementById('usageSummary').textContent.includes('1,234')||!rejectAccounts){if(++attempts>100){fail('local results blocked by provider requests');return;}setTimeout(check,20);return;}
  if(!document.getElementById('accountUsageCards').hasAttribute('aria-busy')){fail('local response cleared provider loading state');return;}
  rejectAccounts(new Error('provider unavailable'));
  setTimeout(function(){
   if(!document.getElementById('usageSummary').textContent.includes('1,234')){fail('provider failure erased local results');return;}
   if(!document.getElementById('accountUsageCards').textContent.includes('Account usage unavailable')||localCalls!==1){fail('provider failure was not isolated');return;}
   result.dataset.testResult='pass';
  },30);
 }check();
});
</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_AccountsRenderIndependently(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
history.replaceState({},'',location.pathname+'?project_id=p&view=usage');
window.Chart=function(){this.destroy=function(){};};
var snapshots={a:{refreshing:true},b:{refreshing:true},c:{refreshing:true}},refreshes=0;
function response(data){return {ok:true,json:async function(){return data;}};}
window.fetch=function(url){
 var p=new URL(url,location.href).searchParams;
 if(p.get('projection')==='accounts')return Promise.resolve(response({accounts:[{key:'a',provider:'openai'},{key:'b',provider:'openai'},{key:'c',provider:'anthropic'}]}));
 if(p.get('projection')==='snapshots'){if(p.get('refresh')==='true')refreshes++;return Promise.resolve(response({snapshots:structuredClone(snapshots)}));}
 return Promise.resolve(response({totals:{total_tokens:1234},usage_rate:[],usage_rate_by_model:[],model_breakdown:[]}));
};
window.addEventListener('load',async function(){
 var result=document.getElementById('reconnect-result');
 function wait(){return new Promise(function(resolve){setTimeout(resolve,20);});}
 function assert(ok,message){if(!ok)throw new Error(message);}
 async function update(key,value,text){snapshots[key]=value;document.body.dispatchEvent(new CustomEvent('accountUsageUpdated'));for(let i=0;i<100&&!document.getElementById('usage-account-'+key).textContent.includes(text);i++)await wait();}
 try {
  for(var i=0;i<100&&!document.getElementById('usage-account-c');i++)await wait();
  assert(refreshes===1,'opening Usage must request one fresh shared round');
  var cards=document.querySelectorAll('#accountUsageCards > .card');
  assert(cards.length===3,'account shells missing');
  await update('c',{account_limits:[{provider:'anthropic',plan_type:'Claude Max',limits:[]}]},'Claude Max');
  assert(cards[2].textContent.includes('Claude Max'),'Anthropic must render before OpenAI');
  assert(cards[0].textContent.includes('Loading usage')&&cards[1].textContent.includes('Loading usage'),'OpenAI loading state lost');
  await update('a',{account_limits:[{provider:'openai',plan_type:'ChatGPT Pro',limits:[]}]},'ChatGPT Pro');
  assert(cards[0].textContent.includes('ChatGPT Pro')&&cards[1].getAttribute('aria-busy')==='true','OpenAI accounts must render independently');
  await update('b',{error:'unavailable'},'Usage unavailable');
  assert(cards[0].textContent.includes('ChatGPT Pro')&&cards[2].textContent.includes('Claude Max'),'failure erased sibling results');
  await update('b',{needs_reauth:true,error:'unavailable'},'Reconnect required');
  assert(cards[1].querySelector('a[href="/models"]')&&cards[1].textContent.includes('Reconnect required'),'missing reconnect action without cached usage');
  await update('a',{needs_reauth:true,account_limits:[{provider:'openai',plan_type:'ChatGPT Pro',limits:[]}]},'Last known usage');
  assert(cards[0].textContent.includes('Last known usage')&&cards[0].querySelector('a[href="/models"]'),'cached usage not labeled historical');
  await update('a',{account_limits:[{provider:'openai',plan_type:'Fresh plan',limits:[]}]},'Fresh plan');
  assert(!cards[0].textContent.includes('Reconnect required'),'reconnect warning did not clear');
  assert(refreshes===1,'notifications must read snapshots without fetching providers');
  assert(document.getElementById('usageSummary').textContent.includes('1,234'),'local usage disappeared');
  result.dataset.testResult='pass';
 }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}
});
</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_TaskSummaryCards(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
history.replaceState({},'',location.pathname+'?project_id=p&view=models');
window.Chart=function(){this.destroy=function(){};};
window.fetch=function(){return Promise.resolve({ok:true,json:function(){return Promise.resolve({task_summary:{tasks_worked_on:42,goal_achievement:{numerator:24,denominator:30,percent:80},merge_completion:{numerator:18,denominator:24,percent:75}},models:[],agents:[],recent_outcomes:[]});}});};
window.addEventListener('load',function(){
 var result=document.getElementById('reconnect-result'),view='models',attempts=0;
 async function check(){
  var box=document.querySelector('[data-task-summary="'+view+'"]');
  if(box.textContent.includes('Loading')){if(++attempts>100){result.dataset.testResult='fail';result.dataset.testError='KPI loading stuck';return;}setTimeout(check,20);return;}
  if(Array.from(box.querySelectorAll('[data-task-summary-value]')).map(el=>el.textContent).join('|')!=='42|80.0%|75.0%'||!box.textContent.includes('24 / 30 evaluated')||!box.textContent.includes('18 / 24 eligible')){result.dataset.testResult='fail';result.dataset.testError='KPI values missing on '+view;return;}
  var help=box.querySelectorAll('[data-model-help]')[1],tip=document.getElementById('ov-shared-tooltip');
  if(tip.getClientRects().length){result.dataset.testResult='fail';result.dataset.testError='empty tooltip must start hidden';return;}
  help.dispatchEvent(new PointerEvent('pointerover',{bubbles:true}));await new Promise(resolve=>setTimeout(resolve,450));
  if(!tip.matches(':popover-open')||!tip.textContent.includes('24 / 30 evaluated')||!tip.textContent.includes('goal was met')||!help.querySelector('[data-task-summary-sample]').hidden){result.dataset.testResult='fail';result.dataset.testError='sample must be hidden in card and visible in delayed tooltip';return;}
  help.click();
  if(!tip.matches(':popover-open')){result.dataset.testResult='fail';result.dataset.testError='click must pin tooltip';return;}
  document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));
  if(view==='models'){view='agents';document.querySelector('[data-analytics-view="agents"]').click();setTimeout(check,20);return;}
  for(var name of ['usage','learning']){
   document.querySelector('[data-analytics-view="'+name+'"]').click();
   var button=document.querySelector('#analytics-'+name+' [data-analytics-kpi] [data-model-help]');button.click();
   if(!tip.matches(':popover-open')||tip.textContent!==button.dataset.modelHelp){result.dataset.testResult='fail';result.dataset.testError='KPI tooltip missing on '+name;return;}
   document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));
   if(tip.getClientRects().length){result.dataset.testResult='fail';result.dataset.testError='Escape must hide tooltip';return;}
   button.click();
   document.dispatchEvent(new Event('scroll'));
   if(tip.getClientRects().length){result.dataset.testResult='fail';result.dataset.testError='scroll must hide tooltip';return;}
  }
  result.dataset.testResult='pass';
 }check();
});
</script>` + rendered.String()
	t.Run("native", func(t *testing.T) { runReconnectChromeFixture(t, fixture) })
	t.Run("without-popover", func(t *testing.T) {
		legacy := strings.ReplaceAll(fixture, "tip.matches(':popover-open')", "(tip.getClientRects().length > 0)")
		legacy = strings.ReplaceAll(legacy, ":popover-open", ":unsupported-popover-open")
		legacy = `<script>delete HTMLElement.prototype.showPopover; delete HTMLElement.prototype.hidePopover;</script>` + legacy
		runReconnectChromeFixture(t, legacy)
	})
}

func TestBrowserFunctional_AnalyticsContent_AgentOutcomeMetricSelector(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
history.replaceState({},'',location.pathname+'?project_id=p&view=agents');
var configs={},requests=0;
window.Chart=function(ctx,config){configs[ctx.canvas.id]=config;this.destroy=function(){};};
var agents=Array.from({length:15},(_,i)=>({agent_id:'a'+i,agent_name:'Agent '+i,tasks_evaluated:20,median_duration_ms:60000,duration_sample_size:20,average_follow_ups:1.5,merge_completion:{percent:50,numerator:10,denominator:20},goal_achievement:{percent:i*5,numerator:i,denominator:20},first_pass:{percent:(20-i)*5,numerator:20-i,denominator:20},follow_up:{percent:(i%10)*10,numerator:i%10,denominator:10}}));
window.fetch=async function(){requests++;return {ok:true,json:async function(){return {agents:agents,recent_outcomes:[]};}};};
window.addEventListener('load',function(){
 var result=document.getElementById('reconnect-result'),attempts=0;
 function check(){
  var c=configs.agentComparisonChart;
  if(!c){if(++attempts>100){result.dataset.testResult='fail';result.dataset.testError='chart missing';return;}setTimeout(check,20);return;}
  try{
   function assert(ok,message){if(!ok)throw new Error(message);}
   assert(c.data.datasets.length===1&&c.data.labels.length===12,'must show one series and at most 12 agents');
   assert(c.data.labels[0]==='Agent 14'&&c.options.indexAxis==='y','must rank horizontal bars by selected rate');
   assert(document.getElementById('agentOutcomeCount').textContent.includes('Showing 12 of 15 agents'),'cap must be visible');
   assert(c.options.plugins.tooltip.callbacks.label({dataIndex:0}).includes('n=20'),'goal tooltip missing metric sample');
   var runTime=configs.agentRunTimeChart,followups=configs.agentFollowupsChart;
   assert(runTime.type==='bar'&&runTime.data.datasets[0].data[0]===60000,'run time chart missing');
   assert(followups.type==='bar'&&followups.data.datasets[0].data[0]===1.5,'follow-up average chart missing');
   assert(!document.getElementById('agentEfficiencyChart')&&!document.getElementById('agentCategoryChart')&&!document.getElementById('agentFindings'),'removed clutter remains');
   var before=requests,select=document.getElementById('agentOutcomeMetric');select.value='first_pass';select.dispatchEvent(new Event('change'));
   c=configs.agentComparisonChart;assert(c.data.labels[0]==='Agent 0'&&c.data.datasets[0].data[0]===100,'metric switch must update values and ranking');
   select.value='follow_up';select.dispatchEvent(new Event('change'));c=configs.agentComparisonChart;
   assert(c.options.plugins.tooltip.callbacks.label({dataIndex:0}).includes('n=10'),'follow-up tooltip must use its own denominator');
   assert(document.getElementById('agentOutcomeHelp').dataset.modelHelp.includes('changed goals'),'follow-up explanation missing');
   assert(requests===before,'selector should use loaded data');
   select.value='merge_completion';select.dispatchEvent(new Event('change'));c=configs.agentComparisonChart;
   assert(c.data.datasets[0].data.every(v=>v===50),'merge outcome missing');
   assert(configs.agentRunTimeChart===runTime&&configs.agentFollowupsChart===followups,'outcome dropdown refreshed other charts');
   select.value='follow_up';
   agents.forEach(r=>r.follow_up={denominator:0});select.dispatchEvent(new Event('change'));c=configs.agentComparisonChart;
   assert(c.data.datasets[0].data.every(v=>v===null),'missing evidence must not become zero');
   result.dataset.testResult='pass';
  }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}
 }check();
});
</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_RestoredRunCharts(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
history.replaceState({},'',location.pathname+'?project_id=p&view=models');
var configs={},calls=0;
window.Chart=function(ctx,config){configs[ctx.canvas.id]=config;this.destroy=function(){};};
var model={effort_trend:[{period:'2026-09-01',tasks:2,follow_ups:0,tokens:100,token_samples:2,total_duration_ms:240000,median_duration_ms:120000,duration_samples:2}],model_config_id:'m',config_name:'Model',model:'model',tasks_used:2,total_duration_ms:240000,median_duration_ms:120000,duration_sample_size:2,total_tokens:100,token_covered_tasks:2,goal_achievement:{},merge_completion:{}};
window.fetch=async function(url){calls++;var data={};if(String(url).includes('/task-run-activity'))data={hours:[0,6],models:[{model_config_id:'m',config_name:'Model',model:'model',runs:6,average_run_ms:60000,duration_samples:3,trend:[{period:'2026-09-01',duration_samples:2,average_run_ms:60000,runs:3,completed:1,failed:1,cancelled:1},{period:'2026-09-02',duration_samples:1,average_run_ms:60000,runs:3,completed:2,failed:0,cancelled:1}]},{model_config_id:'run-only',config_name:'Run only',model:'other',runs:0,average_run_ms:30000,duration_samples:1,trend:[]}]};else if(String(url).includes('/dashboard'))data={models:[model,{model_config_id:'unmeasured',config_name:'Unmeasured',model:'other',tasks_used:0}],agents:[],recent_outcomes:[]};else data={accounts:[],totals:{},usage_rate:[{period:"2026-09-01",total_tokens:100}],usage_rate_by_model:[],model_breakdown:[{provider:"openai",model:"model",input_tokens:1000000,cached_input_tokens:900000,total_tokens:1010000,cost_usd:0},{provider:"openai",model:"moderate",input_tokens:100,cached_input_tokens:60},{provider:"openai",model:"low",input_tokens:100,cached_input_tokens:10},{provider:"openai",model:"missing",input_tokens:0}]};data.average_tokens_per_day=2400000;if(data.model_breakdown)data.configuration_breakdown=data.model_breakdown.map((r,i)=>({...r,config_name:i===0?"Primary":"",reasoning_effort:i===0?"high":""}));return {ok:true,json:async()=>data};};
window.addEventListener('load',async function(){
 var result=document.getElementById('reconnect-result');
 const wait=()=>new Promise(r=>setTimeout(r,20));
 function assert(ok,msg){if(!ok)throw new Error(msg);}
 try{
  for(var i=0;i<100&&(!configs.modelReliabilityChart||!configs.modelTimeChart);i++)await wait();
  assert(document.querySelector('[data-analytics-view="agents"]').hidden,'Agents tab must be hidden');
  var rel=configs.modelReliabilityChart;
  assert(rel.type==='bar'&&rel.data.labels.join('|')==='Model'&&rel.data.datasets[0].data[0]===75&&rel.data.datasets[1].data[0]===25,'reliability must aggregate counts across dates, excluding cancellations');
  assert(rel.options.indexAxis==='y'&&rel.options.scales.x.stacked&&rel.options.scales.y.stacked&&rel.options.scales.x.max===100,'success and failure must stack horizontally to 100%');
  assert(rel.data.datasets[0].backgroundColor==='rgba(34, 197, 94, 0.5)'&&rel.data.datasets[0].borderWidth===1,'reliability bars should match skill follow-through styling');
  assert(rel.options.plugins.tooltip.callbacks.label({dataIndex:0,datasetIndex:0,raw:75,dataset:{label:'Successful'}}).includes('3/4 runs'),'tooltip must show eligible run counts');
  assert(rel.data.datasets.every(dataset=>dataset.maxBarThickness===undefined&&dataset.categoryPercentage===1&&dataset.barPercentage===0.95),'horizontal reliability bars must use compact spacing even in expanded previews');
  assert(!document.getElementById('modelReliabilityMetric'),'redundant reliability dropdown remains');
  var tokenChart=configs.modelTokensChart;
  for(var id of ['modelTimeChart','modelRunTimeChart','modelTokensChart','modelFollowupsChart']){
   var bars=configs[id].data.datasets[0];
   assert(bars.barThickness===undefined&&bars.categoryPercentage===1&&bars.barPercentage===0.95,'vertical bars must share proportional sizing');
   assert(configs[id].data.labels.join('|')===configs.modelOutcomesChart.data.labels.join('|'),'model slots must match across metrics');
   assert(document.getElementById(id).parentElement.style.minWidth===Math.max(320,configs[id].data.labels.length*40+64)+'px','model chart spacing should be compact');
  }
  var taskCard=document.getElementById('modelTimeChart').closest('.card'),runCard=document.getElementById('modelRunTimeChart').closest('.card');
  for(var pair of [['modelTaskTimeTrend','modelTime'],['modelRunTimeTrend','modelRunTime'],['modelTokenTrend','modelTokens'],['modelFollowupTrend','modelFollowups']]){
   assert(document.getElementById(pair[0]+'Chart').closest('.card').nextElementSibling===document.getElementById(pair[1]+'Chart').closest('.card'),'each trend should sit beside its comparison');
  }
  assert(taskCard.querySelector('[data-model-help]').dataset.modelHelp.includes('Sum of recorded')&&runCard.querySelector('[data-model-help]').dataset.modelHelp.includes('Number of task runs'),'time help missing');
  assert(!document.getElementById('modelTimeBasis'),'time dropdown should be removed');
  assert(document.getElementById('modelOutcomesChart').closest('.card').nextElementSibling===document.getElementById('modelReliabilityChart').closest('.card'),'outcomes should precede reliability');
  assert(document.body.textContent.includes('Successful means the run was marked completed'),'run success explanation missing');
  assert(/^rgba\(/.test(tokenChart.data.datasets[0].backgroundColor[0]),'model bars should use the shared palette');
  assert(configs.modelTimeChart.data.datasets[0].backgroundColor[0]===tokenChart.data.datasets[0].backgroundColor[0],'model colors must match across charts');
  assert(configs.modelRunTimeChart.data.datasets[0].data[0]===6,'run count incorrect');
  assert(configs.modelTimeChart.data.datasets[0].data[0]===240000,'runtime total incorrect');
  for(var [key,expected] of [['modelTaskTimeTrend',240000],['modelRunTimeTrend',3],['modelTokenTrend',100],['modelFollowupTrend',0]]){
   var select=document.getElementById(key+'Select');
   assert(select.value==='combined'&&select.options[0].text==='All models combined','combined default missing');
   if(key==='modelRunTimeTrend')assert(configs[key+'Chart'].data.datasets.length===1&&configs[key+'Chart'].data.datasets[0].data[0]===3,'combined run count incorrect');
   select.value='all';select.dispatchEvent(new Event('change'));
   var trend=configs[key+'Chart'];assert(trend.type==='line'&&trend.data.datasets[0].data[0]===expected,'trend metric incorrect: '+key);
   var before={...configs},requestsBefore=calls,select=document.getElementById(key+'Select');
   select.value='m';select.dispatchEvent(new Event('change'));
   assert(configs[key+'Chart'].data.datasets.length===1&&calls===requestsBefore,'trend selector should filter locally');
   for(var other in before)if(other!==key+'Chart')assert(configs[other]===before[other],'selector redrew unrelated chart: '+other);
   select.value='all';select.dispatchEvent(new Event('change'));
  }
  assert(configs.modelTimeChart.data.labels.join('|')==='Model|Run only|Unmeasured','shared roster must include models from both data sources');
  assert(configs.modelTimeChart.data.datasets[0].data[1]===null&&configs.modelTokensChart.data.datasets[0].data[1]===null,'run-only models must not fabricate task measurements');
  assert(configs.modelRunTimeChart.data.datasets[0].data[1]===0&&configs.modelRunTimeChart.data.datasets[0].data[2]===null,'run time must retain missing model slots');
  for(const key of ['modelTimeChart','modelTokensChart','modelOutcomesChart']){
   const config=configs[key],texts=[],dashes=[];
   const chart={ctx:{save(){},restore(){},fillText(t){texts.push(t);},fillRect(...args){dashes.push(args);}},scales:{x:{getPixelForValue:i=>i*50},y:{getPixelForValue:()=>200}},getDatasetMeta:()=>({data:config.data.labels.map((_,i)=>({x:i*50,y:100}))})};
   config.plugins.find(p=>p.id==='modelValues'||p.id==='modelOutcomeValues').afterDatasetsDraw(chart);
   assert(!texts.includes('Unavailable')&&dashes.length>0,'missing bars should use baseline dashes, not text');
   assert(dashes.every(d=>d[1]===198&&d[2]===16&&d[3]===2),'missing marker should be a flat baseline line');
  }
  document.querySelector('[data-analytics-view="usage"]').click();
  for(i=0;i<100&&(!configs.usageRunHoursChart||!configs.usageRunModelsChart);i++)await wait();
  assert(configs.usageRunHoursChart.data.labels.join('|')==='2026-09-01|2026-09-02'&&configs.usageRunHoursChart.data.datasets[0].data.join('|')==='3|3','task runs should use date buckets rather than hours of day');
  assert(configs.usageRunHoursChart.type==='line'&&configs.usageRunHoursChart.data.datasets[0].cubicInterpolationMode==='monotone','task run trend should retain smooth curves');
  assert(document.getElementById('usageRunHoursChart').closest('.card').textContent.includes('Task runs over time'),'run trend title should describe date-based activity');
  var runSelect=document.getElementById('usageRunModelSelect'),runBars=configs.usageRunModelsChart,tokenBreakdown=configs.modelTokenBreakdownChart,requestCount=calls;
  runSelect.value='all';runSelect.dispatchEvent(new Event('change'));
  assert(configs.usageRunHoursChart.data.datasets.length===2,'each model should have its own line');
  for (const config of Object.values(configs)) {
   const tooltip=config.options?.plugins?.tooltip||{};
   assert(tooltip.enabled!==false&&!tooltip.external,'charts must retain native tooltips without the shared hover controller');
   assert(tooltip.displayColors!==false,'chart tooltips must retain series color keys');
  }
  var trend=configs.usageRunHoursChart,hoverPlugin=trend.plugins.find(p=>p.id==='analyticsActivePointOnTop');
  var tokenTrend=configs.usageRateChart;
  assert(tokenTrend.plugins.includes(hoverPlugin),'similar line charts should share the same hover plugin');
  for(var option of ['tension','cubicInterpolationMode','borderWidth','pointRadius','pointHoverRadius','fill'])assert(trend.data.datasets[0][option]===tokenTrend.data.datasets[0][option],'line style drift: '+option);
  assert(trend.options.plugins.tooltip.position===tokenTrend.options.plugins.tooltip.position&&trend.options.interaction.mode===tokenTrend.options.interaction.mode,'line interaction defaults should match');
  assert(hoverPlugin,'task run trend must use the shared hover plugin');
  var hoverChart={getElementsAtEventForMode:()=>[{datasetIndex:1,index:0}]};
  hoverPlugin.beforeEvent(hoverChart,{event:{type:'mousemove'},inChartArea:true});
  var tooltipRows=[{datasetIndex:0,chart:hoverChart},{datasetIndex:1,chart:hoverChart}];
  tooltipRows.sort(trend.options.plugins.tooltip.itemSort);
  assert(tooltipRows[0].datasetIndex===1,'hovered model should appear first in the tooltip');
  hoverChart.getElementsAtEventForMode=()=>[{datasetIndex:0,index:0}];
  hoverPlugin.beforeEvent(hoverChart,{event:{type:'mousemove'},inChartArea:true});
  tooltipRows.sort(trend.options.plugins.tooltip.itemSort);
  assert(tooltipRows[0].datasetIndex===0,'tooltip ordering must follow the hovered model');
  var modelKey=JSON.stringify(['unknown','model']);
  runSelect.value=modelKey;runSelect.dispatchEvent(new Event('change'));
  assert(configs.usageRunHoursChart.data.datasets.length===1&&configs.usageRunHoursChart.data.datasets[0].data.join('|')==='3|3','selected model counts incorrect');
  runSelect.value=JSON.stringify(['unknown','other']);runSelect.dispatchEvent(new Event('change'));
  assert(configs.usageRunHoursChart.data.datasets[0].data.join('|')==='0|0','selected model should retain date buckets with zero runs');
  runSelect.value='combined';runSelect.dispatchEvent(new Event('change'));
  assert(configs.usageRunHoursChart.data.datasets[0].data.join('|')==='3|3','combined totals lost');
  assert(calls===requestCount&&configs.usageRunModelsChart===runBars&&configs.modelTokenBreakdownChart===tokenBreakdown,'run selector should redraw only its chart without refetching');
  assert(configs.usageRunModelsChart.data.datasets[0].data[0]===6,'model run counts incorrect');
  for(var id of ['usageRunModelsChart','modelTokenBreakdownChart'])assert(configs[id].data.datasets[0].barThickness===undefined&&configs[id].data.datasets[0].categoryPercentage===1&&configs[id].data.datasets[0].barPercentage===0.95,'usage bars must share the model chart style');
  assert(configs.modelTokenBreakdownChart.options.plugins.legend.display===false,'redundant token legend should be hidden');
  assert(configs.modelTokenBreakdownChart.data.datasets[0].label==='Recorded tokens','token dataset needs a label');
  var usageTable=document.getElementById('usageBreakdownTable'),usageRows=usageTable.querySelectorAll('[data-usage-model]');
  assert(Array.from(usageRows,r=>JSON.parse(r.dataset.usageModel)[1]).join('|')==='low|missing|model|moderate','usage table must use provider/model order, not token volume');
  assert(usageTable.lastElementChild.textContent.includes('Total'),'total must remain last');
  for(var tab of ['usage','learning']){
   var sectionTitle=document.querySelector('#analytics-'+tab+' h3'),sectionHelp=sectionTitle.nextElementSibling;
   assert(sectionHelp.matches('button[data-model-help]')&&sectionHelp.querySelector('svg'),'tab subtitle should use the same help-icon style as Models');
   assert(!sectionTitle.parentElement.parentElement.querySelector('p.text-sm'),'tab subtitle must not remain visible');
   sectionHelp.click();
   assert(document.getElementById('ov-shared-tooltip').matches(':popover-open')&&document.getElementById('ov-shared-tooltip').textContent===sectionHelp.dataset.modelHelp,'tab help must open on click');
   document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));
  }
  assert(document.querySelectorAll('[data-usage-summary-value]').length===4&&document.querySelectorAll('[data-usage-summary-value]')[3].textContent==='2.4M','daily token KPI should show a compact backend average');
  assert(usageRows[2].cells.length===7&&usageRows[2].cells[0].querySelector('strong').textContent==='Primary'&&usageRows[2].cells[0].querySelector('.text-xs').textContent==='openai · model · high reasoning','model and provider should share one identity column');
  assert(usageTable.closest('table').querySelectorAll('thead th').length===7,'usage columns need clear headings');
  var usageHeaders=usageTable.closest('table').querySelectorAll('thead th');
  for(var header of usageHeaders)assert(header.querySelector('button.btn.btn-ghost.btn-circle.btn-xs[data-model-help]'),'every usage column should use Model comparison help styling');
  assert(!usageTable.closest('.card-body').querySelector('.flex button[data-model-help]'),'usage title must not have a floating help icon');
  assert(usageHeaders[3].querySelector('button').dataset.modelHelp.includes('green 80%'),'cache highlight explanation belongs on its column');
  var headerHelp=usageHeaders[3].querySelector('button');headerHelp.click();
  assert(document.getElementById('ov-shared-tooltip').matches(':popover-open')&&document.getElementById('ov-shared-tooltip').textContent===headerHelp.dataset.modelHelp,'usage column help should open immediately on click');
  document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));
  assert(usageRows[2].cells[1].textContent.includes('1M'),'compact values should remain');
  assert(!usageTable.querySelector('button,[data-model-help],[title]'),'usage values must not have tooltip triggers');
  assert(!document.getElementById('usageLastUpdated'),'usage timestamp should be removed');
  assert(usageRows[2].cells[3].classList.contains('bg-success/10')&&usageRows[2].cells[3].textContent.includes('90.0% reuse'),'high cache reuse should be green');
  assert(usageRows[3].cells[3].classList.contains('bg-warning/10'),'moderate cache reuse should match Model comparison caution styling');
  assert(usageRows[0].cells[3].classList.contains('bg-error/10'),'low cache reuse should be red');
  assert(usageRows[1].cells[3].classList.contains('bg-base-200/40')&&usageRows[1].cells[6].textContent.includes('Unavailable'),'missing evidence should remain neutral');
  assert(usageRows[2].cells[6].textContent.includes('$0.00'),'recorded zero cost must not be treated as missing');
  assert(configs.usageRunModelsChart.data.datasets[0].backgroundColor[0]===configs.modelTimeChart.data.datasets[0].backgroundColor[0],'configuration color must remain consistent across tabs');
  for(const [key,id] of [['modelTokenBreakdownChart','usageTokenValues'],['usageRunModelsChart','usageRunValues']]){
   const config=configs[key],labels=[];
   config.plugins.find(p=>p.id===id).afterDatasetsDraw({ctx:{save(){},restore(){},fillText(text){labels.push(text);}},getDatasetMeta:()=>({data:config.data.labels.map(()=>({x:50,y:100}))})});
   assert(labels.length===config.data.labels.length,'every usage bar needs a value label');
   assert(config.options.layout.padding.top===24&&config.options.scales.y.grace==='15%','usage bar labels need headroom');
   assert(config.options.scales.y.ticks.callback(17132)==='17.1K'&&config.options.scales.y.ticks.callback(2400000000)==='2.4B','large usage numbers must be compact');
   if(id==='usageTokenValues')assert(labels.includes('1M'),'token bar labels must be compact');
  }
  result.dataset.testResult='pass';
 }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}
});</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestAnalyticsContent_KPICardsShareLayout(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	content := rendered.String()
	// Four visible tabs, three compact cards each, without reserved sample rows.
	if got := strings.Count(content, `data-analytics-kpi`); got != 13 {
		t.Fatalf("KPI cards = %d, want 13", got)
	}
	if strings.Contains(content, `grid-template-rows:2.5rem 1.75rem 1rem`) {
		t.Fatal("KPI cards must not reserve empty rows")
	}
	for _, kind := range []string{"usage", "skill", "task"} {
		var card bytes.Buffer
		if err := analyticsKPICard("Goals achieved", kind).Render(context.Background(), &card); err != nil {
			t.Fatal(err)
		}
		for _, expected := range []string{"data-" + kind + "-summary-value", "data-" + kind + "-summary-sample", `aria-live="polite"`, "Loading analytics…", "data-model-help", "goal was met", `hidden aria-hidden="true"`} {
			if !strings.Contains(card.String(), expected) {
				t.Errorf("%s card missing %s", kind, expected)
			}
		}
	}
	if !strings.Contains(content, "usageContext.querySelectorAll('[data-usage-summary-value]').forEach((node,index)=>{node.textContent=values[index];node.className='text-lg tabular-nums';})") {
		t.Fatal("Usage KPI value styling must match Models, Agents, and Learning")
	}
}

func TestAnalyticsContent_LearningKPIsPrecedeCharts(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	content := rendered.String()
	summary := strings.Index(content, `id="skillSummary"`)
	chart := strings.Index(content, `id="skillUsageTrendChart"`)
	if summary < 0 || chart < 0 || summary > chart {
		t.Fatal("Learning KPI cards must precede the activity charts")
	}
}

func TestAnalyticsContent_LineChartHoverMarkerPaintsAfterTooltip(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}

	var buf bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}

	content := buf.String()
	for _, expected := range []string{
		`id: 'analyticsActivePointOnTop'`,
		`beforeEvent: function(chart, args)`,
		`chart.getElementsAtEventForMode(event, 'nearest', { intersect: false }, false)`,
		`afterDraw: function(chart)`,
		`data-analytics-hover-marker`,
		`pointerEvents = 'none'`,
		`zIndex = '2'`,
		`beforeDestroy: function(chart)`,
		`analyticsLineTooltipOptions()`,
		`itemSort: function(a, b)`,
		`position: 'nearest'`, `caretPadding: 6`,
	} {
		if !strings.Contains(content, expected) {
			t.Fatalf("Analytics line-chart hover marker should paint after the tooltip; missing %q", expected)
		}
	}
	if got := strings.Count(content, `new Chart(`); got != 1 {
		t.Fatalf("all charts must go through the shared chart factory, got %d constructors", got)
	}
	if !strings.Contains(content, `config.plugins=[...(config.plugins||[]),analyticsActivePointOnTop]`) {
		t.Fatal("shared line chart defaults must install hover behavior")
	}
	for canvasID, height := range map[string]string{"usageRateChart": "h-64", "successFailureChart": "h-72", "skillUsageTrendChart": "h-64"} {
		expected := `<div class="relative ` + height + `"><canvas id="` + canvasID + `"` // templ generation compacts adjacent markup.
		if !strings.Contains(content, expected) {
			t.Fatalf("expected %s to have a positioned overlay container", canvasID)
		}
	}
}

func TestBrowserFunctional_AnalyticsContent_SkillOutcomeMetricSelectorInChrome(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "project-1", Name: "Project One"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
(function(){
  var result=document.getElementById('reconnect-result');
  function fail(message){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error',message);throw new Error(message);}
  history.replaceState({},'',location.pathname+'?project_id=project-1&view=learning');
  var skillChartConfig;
  window.Chart=function(ctx,config){if(ctx.canvas.id==='skillOutcomeChart')skillChartConfig=config;this.destroy=function(){};};
  var rows=[
    {skill_handle:'alpha',skill_scope:'project',tasks_evaluated:10,goal_achievement:{percent:50,numerator:5,denominator:10},technical_completion:{percent:100,numerator:10,denominator:10},follow_up:{percent:0,numerator:0,denominator:10}},
    {skill_handle:'beta',skill_scope:'project',tasks_evaluated:5,goal_achievement:{percent:100,numerator:5,denominator:5},technical_completion:{percent:80,numerator:4,denominator:5},follow_up:{percent:20,numerator:1,denominator:5}},
    {skill_handle:'unknown',skill_scope:'project',tasks_evaluated:1,goal_achievement:{denominator:0},technical_completion:{denominator:0},follow_up:{denominator:0}}
  ];
  window.fetch=function(url){return Promise.resolve({ok:true,json:function(){return Promise.resolve(String(url).includes('/dashboard')?{skill_outcomes:rows,agent_skill_outcomes:[],skill_summary:{skills_used:3,tasks_using_skills:10,tasks_with_goal_evidence:7}}:{usage_over_time:[],top_skills:[],follow_through:[],agent_usage:{agents:[],cells:[]},underused:[],evidence:[]});}});};
  window.addEventListener('load',function(){
    var attempts=0;
    function check(){
      var bars=document.getElementById('skillOutcomeChart'),selector=document.getElementById('skillOutcomeMetric');
      if(!bars.getAttribute('aria-label')?.includes('beta:')){if(++attempts>100)fail('skill bars did not load');setTimeout(check,20);return;}
      if(selector.value!=='goal_achievement')fail('default metric');
      if(Array.from(document.querySelectorAll('[data-skill-summary-value]')).map(el=>el.textContent).join('|')!=='3|10|7 of 10')fail('skill KPI values must use distinct backend totals');
      if(document.querySelectorAll('#skillSummary [data-skill-summary-value]').length!==3||document.getElementById('skillRecommendations'))fail('skill KPI cards must replace recommendations');
      if(!bars.parentElement.classList.contains('h-64')||bars.parentElement.style.height)fail('skill outcomes must use the same fixed chart height as Agent/Skill Pairs');
      if(skillChartConfig.data.datasets[0].maxBarThickness!==undefined||skillChartConfig.data.datasets[0].barThickness!==undefined)fail('skill outcomes must use standard bar spacing');
      if(skillChartConfig.data.datasets.some(dataset=>dataset.categoryPercentage!==1||dataset.barPercentage!==0.95))fail('horizontal skill bars must use compact spacing');
      if(!bars.getAttribute('aria-label').startsWith('beta:')||!bars.getAttribute('aria-label').includes('100.0% · 5/5'))fail('goal order or visible values');
      if(!bars.getAttribute('aria-label').includes('Unavailable'))fail('missing evidence must not be zero');
      selector.value='technical_completion';selector.dispatchEvent(new Event('change'));
      if(!bars.getAttribute('aria-label').startsWith('alpha:')||!bars.getAttribute('aria-label').includes('100.0% · 10/10'))fail('run metric did not replace bars');
      selector.value='follow_up';selector.dispatchEvent(new Event('change'));
      if(!bars.getAttribute('aria-label').startsWith('beta:')||!bars.getAttribute('aria-label').includes('0.0% · 0/10'))fail('follow-up metric or zero evidence');
      if(bars.getAttribute('aria-label').split('; ').length!==3)fail('expected one bar per skill');
      result.setAttribute('data-test-result','pass');
    }check();
  });
})();
</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_LineChartHoverMarkerBehaviorInChrome(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var rendered bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}

	fixture := `<main id="reconnect-result"></main><script>
(function() {
  history.replaceState({}, '', location.pathname + '?project_id=project-1&view=outcomes');
  function fail(message) {
    var result = document.getElementById('reconnect-result');
    result.setAttribute('data-test-result', 'fail');
    result.setAttribute('data-test-error', message);
    throw new Error(message);
  }
  window.fetch = function(url) {
    var value = String(url);
    var payload = [];
    if (value.indexOf('/api/analytics/skills') >= 0) payload = {usage_over_time: [{period: 'today', selected_count: 1}], top_skills: [], follow_through: [], agent_usage: {}, underused: []};
    if (value.indexOf('/api/analytics/usage') >= 0) payload = {usage_rate: [{period: 'today', total_tokens: 1}], usage_rate_by_model: [], totals: {}, model_breakdown: [], account_limits: []};
    if (value.indexOf('/api/analytics/success-failure-rates') >= 0) payload = [{Period: 'today', SuccessRate: 50, TotalCount: 2}];
    return Promise.resolve({ok: true, json: function() { return Promise.resolve(payload); }});
  };
  window.Chart = function(_canvasContext, config) {
    if (!config.plugins || config.plugins.length === 0) return;
    var plugin = config.plugins[0];
    var points = [
      {datasetIndex: 0, index: 0, element: {x: 40, y: 80, options: {backgroundColor: 'rgba(34, 197, 94, 0.12)'}}},
      {datasetIndex: 1, index: 0, element: {x: 40, y: 2, options: {backgroundColor: 'rgba(59, 130, 246, 0.12)'}}}
    ];
    var canvas = _canvasContext.canvas;
    canvas.getBoundingClientRect = function() { return {left: 10, top: 20, width: 200, height: 200, right: 210, bottom: 220}; };
    canvas.parentElement.getBoundingClientRect = function() { return {left: 10, top: 20, width: 200, height: 200, right: 210, bottom: 220}; };
    var chart = {
      canvas: canvas,
      width: 100,
      height: 100,
      data: {datasets: [
        {borderColor: 'rgb(34, 197, 94)'},
        {borderColor: 'rgb(59, 130, 246)'}
      ]},
      $analyticsHoveredPoint: null,
      chartArea: {left: 0, top: 0, right: 100, bottom: 100},
      tooltip: {opacity: 1},
      getElementsAtEventForMode: function(event, mode, options, useFinalPosition) {
        if (mode !== 'nearest' || options.intersect !== false || useFinalPosition !== false) fail('plugin did not request one pointer-nearest point');
        return event.y < 50 ? [points[1]] : [points[0]];
      }
    };
    var hoverArgs = {event: {type: 'mousemove', x: 40, y: 2}, inChartArea: true, changed: false};
    if (typeof plugin.beforeEvent !== 'function') fail('plugin does not track the pointer-nearest point before tooltip layout');
    plugin.beforeEvent(chart, hoverArgs);
    if (chart.$analyticsHoveredPoint !== points[1]) fail('plugin selected the wrong series point under index interaction');
    if (!hoverArgs.changed) fail('plugin did not schedule a redraw when the nearest series point changed');
    var tooltipOptions = config.options.plugins.tooltip;
    if (typeof tooltipOptions.itemSort !== 'function') fail('line tooltip does not promote the pointer-nearest series');
    var tooltipRows = [
      {datasetIndex: 0, chart: chart},
      {datasetIndex: 1, chart: chart},
      {datasetIndex: 2, chart: chart}
    ];
    tooltipRows.sort(tooltipOptions.itemSort);
    if (tooltipRows.map(function(item) { return item.datasetIndex; }).join(',') !== '1,0,2') fail('hovered series is not first while remaining tooltip rows preserve dataset order');
    plugin.afterDraw(chart);
    var marker = chart.canvas.parentElement.querySelector('[data-analytics-hover-marker]');
    if (!marker) fail('plugin did not create a DOM marker above the canvas tooltip');
    if (marker.style.pointerEvents !== 'none' || marker.style.zIndex !== '2') fail('DOM marker does not preserve pointer tracking or layer above the canvas');
    if (marker.style.left !== '80px' || marker.style.top !== '4px') fail('DOM marker is not responsively positioned over the selected point');
    // Endpoint halos must remain whole, including with a responsively scaled canvas.
    [chart.chartArea.left, chart.chartArea.right].forEach(function(x) {
      points[1].element.x = x;
      plugin.afterDraw(chart);
      if (marker.style.left !== (x * 2) + 'px') fail('endpoint marker moved away from its data point');
      if (getComputedStyle(marker).clipPath !== 'none') fail('endpoint hover halo is clipped at x=' + x);
      if (marker.style.display !== 'block') fail('endpoint hover halo is hidden');
    });
    if (marker.style.backgroundColor !== 'rgb(59, 130, 246)' || marker.style.borderColor !== 'rgba(255, 255, 255, 0.96)') fail('DOM marker lacks an opaque dataset-colored center and contrasting halo');
    var outArgs = {event: {type: 'mouseout'}, inChartArea: false, changed: false};
    plugin.beforeEvent(chart, outArgs);
    plugin.afterDraw(chart);
    if (chart.$analyticsHoveredPoint !== null || !outArgs.changed || marker.style.display !== 'none') fail('plugin did not clear and hide the marker on mouseout');
    plugin.beforeDestroy(chart);
    if (chart.$analyticsHoverMarker !== null || marker.isConnected) fail('plugin did not remove the overlay marker when the chart was destroyed');
    window.__analyticsPluginChecks = (window.__analyticsPluginChecks || 0) + 1;
    if (window.__analyticsPluginChecks === 1) document.getElementById('reconnect-result').setAttribute('data-test-result', 'pass');
  };
})();
</script>` + rendered.String()

	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_KPIsFunnelsAndChartsAreDisplayOnlyInChrome(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var rendered bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}
	fixture := `<main id="reconnect-result"></main><script>
(function(){
  history.replaceState({},'',location.pathname+'?project_id=project-1&view=overview');
  var result=document.getElementById('reconnect-result'),charts={},destroyed=0,scrollCalls=0,dashboardRequests=0;
  function fail(message){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error',message);throw new Error(message);}
  window.openVibelyScrollIntoPanel=function(){scrollCalls++;};
  window.Chart=function(ctx,config){var id=ctx&&ctx.canvas?ctx.canvas.id:'';this.config=config;this.destroy=function(){destroyed++;};if(id)charts[id]=this;};
  function dashboard(){return {definitions:[],current:{technical_completion:{numerator:1,denominator:1,percent:100},goal_achievement:{numerator:1,denominator:1,percent:100},first_pass:{numerator:1,denominator:1,percent:100},follow_up:{numerator:0,denominator:1,percent:0},tasks_evaluated:1},outcome_trend:[{period:'2026-01-10',technical_completion:{percent:100,denominator:1},goal_achievement:{percent:100,denominator:1},first_pass:{percent:100,denominator:1},follow_up:{percent:0,denominator:1}}],funnel:[{key:'created',label:'Created',count:1,denominator:1}],cycle_distribution:[],follow_up_distribution:[],agents:[],agent_skill_outcomes:[],skill_outcomes:[],model_categories:[],workflows:[],evidence_total:1,evidence_limit:20,evidence_offset:0,recent_outcomes:[{task_id:'task-1',task_title:'Task One',technical_result:'completed',goal_result:'achieved',merge_state:'',agent_name:'Agent',model:'Model',model_config_ids:[],terminal_period_statuses:['2026-01-10|completed'],category:'completed',created_in_period:true,started_in_period:true,first_pass_eligible:true,first_pass_completed:true,goal_achievement_eligible:true,goal_achieved_in_period:true,cycle_eligible:true,cycle_time_ms:1000,execution_count:1,period_completed_count:1,period_failed_count:0,period_cancelled_count:0,follow_up_count:0}],insights:[]};}
  window.fetch=function(url){var value=String(url),payload=[];if(value.indexOf('/api/analytics/dashboard')>=0){dashboardRequests++;payload=dashboard();}if(value.indexOf('/api/analytics/usage')>=0)payload={usage_rate:[],usage_rate_by_model:[],totals:{},model_breakdown:[],account_limits:[]};if(value.indexOf('/api/analytics/execution-trends-by-hour')>=0)payload=[{Hour:10,Count:1}];return Promise.resolve({ok:true,json:function(){return Promise.resolve(payload);}});};
  function waitFor(check,next,attempt){if(check()){next();return;}if((attempt||0)>100)fail('timed out');setTimeout(function(){waitFor(check,next,(attempt||0)+1);},20);}
  window.addEventListener('load',function(){waitFor(function(){return document.querySelector('#analyticsKpis .card')&&charts.projectOutcomeTrendChart;},function(){
    if(document.querySelector('#analyticsKpis a,[data-analytics-evidence-link]'))fail('KPI or funnel rendered as a link');
    if(typeof charts.projectOutcomeTrendChart.config.options.onClick==='function')fail('overview chart is clickable');
    history.pushState({},'',location.pathname+'?project_id=project-1&view=outcomes');window.dispatchEvent(new PopStateEvent('popstate'));
    waitFor(function(){return charts.hourlyTrendsChart&&document.querySelector('#outcomeSummaryCards .card');},function(){
      if(document.querySelector('#outcomeSummaryCards a,#outcomeFunnel a'))fail('outcome KPI or funnel rendered as a link');
      Object.keys(charts).forEach(function(id){if(charts[id].config.options&&typeof charts[id].config.options.onClick==='function')fail(id+' chart is clickable');});
      var url=location.href,requests=dashboardRequests,destroyedBefore=destroyed;
      document.querySelector('#outcomeSummaryCards .card').click();
      document.getElementById('hourlyTrendsChart').dispatchEvent(new MouseEvent('click',{bubbles:true}));
      setTimeout(function(){
        if(location.href!==url)fail('display-only visualization changed the URL');
        if(dashboardRequests!==requests)fail('display-only visualization reloaded dashboard data');
        if(destroyed!==destroyedBefore)fail('display-only visualization destroyed active charts');
        if(scrollCalls!==0)fail('display-only visualization forced a page scroll');
        result.setAttribute('data-test-result','pass');
      },40);
    });
  });});
})();</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_FiltersHistoryAndFailuresBehaviorInChrome(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var rendered bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}
	fixture := `<main id="reconnect-result"></main><script>
(function(){
  history.replaceState({},'',location.pathname+'?project_id=project-1&view=agents');
  var result=document.getElementById('reconnect-result'),urls=[],failDashboard=false,destroyed=0;
  function fail(message){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error',message);throw new Error(message);}
  function dashboard(){return {definitions:[],current:{technical_completion:{},goal_achievement:{},first_pass:{},follow_up:{}},agents:[{agent_id:'agent-1',agent_name:'Agent One',tasks_evaluated:3,technical_completion:{percent:100},goal_achievement:{percent:100},first_pass:{percent:100},follow_up:{percent:0},duration_sample_size:3,median_duration_ms:1000}],agent_detail:null,workflows:[{workflow_id:'automation-1',workflow_name:'Automation One',invocation_count:1,completed_count:1,completion_rate:100}],recent_outcomes:[],insights:[]};}
  window.fetch=function(url){var value=String(url);urls.push(value);if(value.indexOf('/api/analytics/dashboard')>=0){if(failDashboard)return Promise.resolve({ok:false,status:500,json:function(){return Promise.resolve({});}});return Promise.resolve({ok:true,json:function(){return Promise.resolve(dashboard());}});}return Promise.resolve({ok:true,json:function(){return Promise.resolve([]);}});};
  window.Chart=function(){this.destroy=function(){destroyed++;};};
  function waitFor(check,next,attempt){if(check()){next();return;}if((attempt||0)>100)fail('timed out: '+urls.join('|'));setTimeout(function(){waitFor(check,next,(attempt||0)+1);},20);}
  window.addEventListener('load',function(){
    waitFor(function(){return document.querySelector('#analyticsAgentFilter option[value="agent-1"]');},function(){
      var agent=document.getElementById('analyticsAgentFilter');agent.value='agent-1';agent.dispatchEvent(new Event('change'));
      waitFor(function(){return urls.some(function(url){return url.indexOf('/api/analytics/dashboard')>=0&&url.indexOf('agent=agent-1')>=0;});},function(){
        history.pushState({},'',location.pathname+'?project_id=project-1&view=automations&agent=agent-1');window.dispatchEvent(new PopStateEvent('popstate'));
        waitFor(function(){return document.querySelector('#analyticsWorkflowFilter option[value="automation-1"]');},function(){
          var automation=document.getElementById('analyticsWorkflowFilter');automation.value='automation-1';automation.dispatchEvent(new Event('change'));
          waitFor(function(){return urls.some(function(url){return url.indexOf('/api/analytics/dashboard')>=0&&url.indexOf('workflow=automation-1')>=0&&url.indexOf('view=automations')>=0;});},function(){
            history.back();
            waitFor(function(){return document.getElementById('analyticsWorkflowFilter').value===''&&document.getElementById('analyticsAgentFilter').value==='agent-1';},function(){
              failDashboard=true;document.getElementById('refreshBtn').click();
              waitFor(function(){return !document.getElementById('analyticsError').classList.contains('hidden');},function(){if(destroyed<1)fail('active charts were not destroyed on failure');result.setAttribute('data-test-result','pass');});
            });
          });
        });
      });
    });
  });
})();</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_RejectsStaleDashboardAndEvidenceResponsesInChrome(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var rendered bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}
	fixture := `<main id="reconnect-result"></main><script>
	(function(){
	  history.replaceState({},'',location.pathname+'?project_id=project-1&view=outcomes');
		  var result=document.getElementById('reconnect-result'),staleResolve=null,staleSignal=null,agentBaseResolve=null,agentPageResolve=null,prematureAgentPageCalls=0;  function fail(message){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error',message);throw new Error(message);}  function dashboard(agent,title,total){return {definitions:[],current:{technical_completion:{},goal_achievement:{},first_pass:{},follow_up:{},tasks_evaluated:agent?2:1},funnel:[],cycle_distribution:[],follow_up_distribution:[],agents:[{agent_id:'agent-2',agent_name:'Agent Two',technical_completion:{},goal_achievement:{},first_pass:{},follow_up:{}}],agent_skill_outcomes:[],skill_outcomes:[],model_categories:[],workflows:[],evidence_total:total,evidence_limit:20,evidence_offset:0,recent_outcomes:[{task_id:title,task_title:title,technical_result:'running',goal_result:'',merge_state:'',agent_id:agent,agent_name:agent?'Agent Two':'Unassigned',model:'Model',model_config_ids:[],terminal_period_statuses:[],category:'active',started_in_period:true,cycle_eligible:false,execution_count:1,period_completed_count:0,period_failed_count:0,period_cancelled_count:0,follow_up_count:0}],insights:[]};}
  window.Chart=function(){this.destroy=function(){};};
  window.fetch=function(url,options){var value=String(url),q=new URL(value,location.href).searchParams,payload=[];
    if(value.indexOf('/api/analytics/dashboard')>=0){
	      if(q.get('evidence_offset')==='1'&&!q.get('agent')){staleSignal=options&&options.signal;return new Promise(function(resolve){staleResolve=function(){resolve({ok:true,json:function(){return Promise.resolve(dashboard('','Stale evidence',2));}});};});}
	      if(q.get('agent')==='agent-2'&&q.get('evidence_offset')==='0'){return new Promise(function(resolve){agentBaseResolve=function(){resolve({ok:true,json:function(){return Promise.resolve(dashboard('agent-2','Agent Two evidence',2));}});};});}
	      if(q.get('agent')==='agent-2'&&q.get('evidence_offset')==='1'){prematureAgentPageCalls++;return new Promise(function(resolve){agentPageResolve=function(){resolve({ok:true,json:function(){return Promise.resolve(dashboard('agent-2','Agent Two page two',2));}});};});}
	      payload=dashboard('','Initial evidence',2);    }
    if(value.indexOf('/api/analytics/usage')>=0)payload={usage_rate:[],usage_rate_by_model:[],totals:{},model_breakdown:[],account_limits:[]};
    if(value.indexOf('/api/analytics/skills')>=0)payload={usage_over_time:[],top_skills:[],follow_through:[],agent_usage:{cells:[],agents:[]},underused:[]};
    return Promise.resolve({ok:true,json:function(){return Promise.resolve(payload);}});
  };
  function waitFor(check,next,attempt){if(check()){next();return;}if((attempt||0)>100)fail('timed out');setTimeout(function(){waitFor(check,next,(attempt||0)+1);},20);}
  window.addEventListener('load',function(){
    waitFor(function(){return document.getElementById('outcomeEvidenceTable').textContent.indexOf('Initial evidence')>=0;},function(){
      document.getElementById('loadMoreEvidence').click();
      waitFor(function(){return staleResolve!==null;},function(){
	        var agent=document.getElementById('analyticsAgentFilter');agent.value='agent-2';agent.dispatchEvent(new Event('change'));
	        document.getElementById('loadMoreEvidence').click();
	        setTimeout(function(){
	          if(prematureAgentPageCalls!==0)fail('stale evidence control requested a new-filter page before its base dashboard');
	          agentBaseResolve();
	          waitFor(function(){return document.getElementById('outcomeEvidenceTable').textContent.indexOf('Agent Two evidence')>=0;},function(){
	            var more=document.getElementById('loadMoreEvidence');more.click();
	            waitFor(function(){return agentPageResolve!==null;},function(){
	              staleResolve();
	              setTimeout(function(){
	                if(!more.disabled)fail('stale evidence finalizer re-enabled a current-generation page request');
	                agentPageResolve();
	                waitFor(function(){return document.getElementById('outcomeEvidenceTable').textContent.indexOf('Agent Two page two')>=0;},function(){
	                  var text=document.getElementById('outcomeEvidenceTable').textContent;
	                  if(text.indexOf('Stale evidence')>=0||text.indexOf('Agent Two evidence')<0)fail('stale evidence contaminated the selected Agent dashboard');
	                  if(!staleSignal||!staleSignal.aborted)fail('previous Analytics request generation was not aborted');
	                  if(!document.getElementById('analyticsError').classList.contains('hidden'))fail('aborted stale request surfaced as an Analytics error');
	                  result.setAttribute('data-test-result','pass');
	                });
	              },40);
	            });
	          });
	        },40);      });
    });
  });
})();
</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_ClearsChartsOnDimensionFilterChangeInChrome(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var rendered bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}
	fixture := `<main id="reconnect-result"></main><script>
(function(){
  history.replaceState({},'',location.pathname+'?project_id=project-1&view=outcomes');
  var result=document.getElementById('reconnect-result'),destroyed=[],urls=[];
  function fail(message){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error',message);throw new Error(message);}
  function dashboard(){return {definitions:[],current:{technical_completion:{},goal_achievement:{},first_pass:{},follow_up:{}},funnel:[],cycle_distribution:[{label:'< 1m',count:1}],follow_up_distribution:[],agents:[{agent_id:'agent-1',agent_name:'Agent One',technical_completion:{},goal_achievement:{},first_pass:{},follow_up:{}}],agent_skill_outcomes:[],skill_outcomes:[],model_categories:[],workflows:[],evidence_total:0,evidence_limit:20,evidence_offset:0,recent_outcomes:[],insights:[]};}
  window.Chart=function(ctx){var id=ctx&&ctx.canvas?ctx.canvas.id:'';this.destroy=function(){destroyed.push(id);};};
  window.fetch=function(url){var value=String(url),payload=[];urls.push(value);if(value.indexOf('/api/analytics/dashboard')>=0)payload=dashboard();return Promise.resolve({ok:true,json:function(){return Promise.resolve(payload);}});};
  function waitFor(check,next,attempt){if(check()){next();return;}if((attempt||0)>100)fail('timed out; urls='+urls.join('|'));setTimeout(function(){waitFor(check,next,(attempt||0)+1);},20);}
  window.addEventListener('load',function(){waitFor(function(){return window._analyticsCharts.cycleDistribution&&document.querySelector('#analyticsAgentFilter option[value="agent-1"]');},function(){
    var agent=document.getElementById('analyticsAgentFilter');agent.value='agent-1';agent.dispatchEvent(new Event('change'));
    waitFor(function(){return urls.some(function(url){return url.indexOf('/api/analytics/dashboard')>=0&&new URL(url,location.href).searchParams.get('agent')==='agent-1';});},function(){
      if(destroyed.indexOf('cycleDistributionChart')<0)fail('dimension filter change left the old chart active');
      result.setAttribute('data-test-result','pass');
    });
  });});
})();</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_ExplicitSupportingLinksPreserveExactSubsetInChrome(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var rendered bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}
	fixture := `<main id="reconnect-result"></main><script>
(function(){
  history.replaceState({},'',location.pathname+'?project_id=project-1&view=learning&agent=agent-1');
  var result=document.getElementById('reconnect-result'),urls=[],longHandle='shared:review-skill-with-a-very-long-identical-handle';
  function fail(message){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error',message);throw new Error(message);}
  window.Chart=function(){this.destroy=function(){};};
  window.fetch=function(url){var value=String(url),query=new URL(value,location.href).searchParams,payload=[];urls.push(value);
    if(value.indexOf('/api/analytics/dashboard')>=0)payload={definitions:[],current:{technical_completion:{},goal_achievement:{},first_pass:{},follow_up:{}},funnel:[],cycle_distribution:[],follow_up_distribution:[],agents:[{agent_id:'agent-1',agent_name:'Agent One',technical_completion:{},goal_achievement:{},first_pass:{},follow_up:{}}],agent_detail:{agent_id:'agent-1',outcome_trend:[],categories:[],model_mix:[],failures:[],skills:[{skill_handle:longHandle,skill_scope:'agent_owned',tasks_evaluated:1,technical_completion:{},goal_achievement:{},follow_up:{}}],recent_tasks:[]},agent_skill_outcomes:[{agent_id:'agent-1',agent_name:'Agent One',skill_handle:longHandle,skill_scope:'project',tasks_evaluated:1,technical_completion:{},goal_achievement:{},follow_up:{}}],skill_outcomes:[{skill_handle:longHandle,skill_scope:'global',tasks_evaluated:1,technical_completion:{},goal_achievement:{},follow_up:{}}],model_categories:[],workflows:[],evidence_total:1,evidence_limit:20,evidence_offset:0,recent_outcomes:[],insights:[]};
    if(value.indexOf('/api/analytics/dashboard')>=0&&query.get('evidence_skill_handle'))payload.recent_outcomes=[{task_id:'skill-outcome-task',task_title:'Scoped skill outcome retry',technical_result:'failed',goal_result:'achieved',merge_state:'merged',agent_id:'agent-1',agent_name:'Agent One',model:'Model',model_config_ids:[],execution_hours:[10],terminal_period_statuses:[],category:'completed',started_in_period:true,goal_achievement_eligible:false,goal_achieved_in_period:false,cycle_eligible:false,execution_count:2,period_completed_count:1,period_failed_count:1,period_cancelled_count:0,follow_up_count:1}];
    if(value.indexOf('/api/analytics/skills')>=0)payload={usage_over_time:[],top_skills:[],follow_through:[],agent_usage:{agents:[],cells:[]},underused:[],evidence:[]};
    return Promise.resolve({ok:true,json:function(){return Promise.resolve(payload);}});
  };
  function waitFor(check,next,attempt){if(check()){next();return;}if((attempt||0)>100)fail('timed out; urls='+urls.join('|'));setTimeout(function(){waitFor(check,next,(attempt||0)+1);},20);}
  window.addEventListener('load',function(){
    waitFor(function(){return urls.some(url=>url.includes('/api/analytics/skills'));},function(){
      document.querySelector('[data-analytics-view="agents"]').click();
      waitFor(function(){return document.querySelector('#agentSkillTable a[data-skill-outcome-evidence]');},function(){
        var agentLink=document.querySelector('#agentSkillTable a[data-skill-outcome-evidence]');
        var agentParams=new URL(agentLink.href).searchParams;
        if(agentParams.get('evidence_skill_scope')!=='agent_owned'||agentParams.get('evidence_skill_agent')!=='agent-1')fail('selected Agent skill link lost scoped identity');
        agentLink.click();
        waitFor(function(){return urls.some(function(url){return url.indexOf('/api/analytics/dashboard')>=0&&url.indexOf('evidence_skill_handle='+encodeURIComponent(longHandle))>=0&&url.indexOf('evidence_skill_scope=agent_owned')>=0&&url.indexOf('evidence_skill_agent=agent-1')>=0;})&&document.getElementById('outcomeEvidenceTable').textContent.indexOf('Scoped skill outcome retry')>=0;},function(){
          var evidence=document.getElementById('outcomeEvidenceTable').textContent,params=new URLSearchParams(location.search);
          if(params.get('view')!=='outcomes'||params.get('evidence')!=='skill_outcomes'||evidence.indexOf('Completed (numerator; 1 completed, 1 failed, 0 cancelled)')<0||evidence.indexOf('Excluded from goal denominator')<0)fail('explicit scoped link did not render exact evidence');
          result.setAttribute('data-test-result','pass');
        });
      });
    });
  });
})();</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_LoadsOnlyVisibleViewDataInChrome(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var rendered bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}

	fixture := `<main id="reconnect-result"></main><script>
(function() {
  var result = document.getElementById('reconnect-result'), urls = [], renderedCharts = [];
  function fail(message) { result.setAttribute('data-test-result', 'fail'); result.setAttribute('data-test-error', message); throw new Error(message); }
  history.replaceState({}, '', location.pathname + '?project_id=project-1&view=overview');
  window.Chart = function(ctx) { if (ctx && ctx.canvas) renderedCharts.push(ctx.canvas.id); this.destroy = function() {}; };
  window.fetch = function(url) {
    var value = String(url); urls.push(value);
    var payload = [];
    if (value.indexOf('/api/analytics/dashboard') >= 0) payload = {definitions:[],current:{technical_completion:{},goal_achievement:{},first_pass:{},follow_up:{}},funnel:[],cycle_distribution:[],follow_up_distribution:[],agents:[],skill_outcomes:[{skill_handle:'project:visible-on-learning',skill_scope:'project',tasks_evaluated:1,technical_completion:{},goal_achievement:{},follow_up:{}}],agent_skill_outcomes:[],model_categories:[],workflows:[],recent_outcomes:[],insights:[]};
    if (value.indexOf('/api/analytics/usage') >= 0) payload = {usage_rate:[],usage_rate_by_model:[],totals:{input_tokens:200,cached_input_tokens:150},model_breakdown:[],account_limits:[{provider:'openai',subscription_label:'ChatGPT Pro',limits:[]},{provider:'openai',subscription_label:'Prolite',limits:[]},{provider:'anthropic',subscription_label:'Claude Max',limits:[]}]};
    if(value.indexOf('/api/analytics/usage')>=0){var params=new URL(value,location.href).searchParams;if(params.get('projection')==='accounts')payload={accounts:[{key:'0',provider:'openai'},{key:'1',provider:'openai'},{key:'2',provider:'anthropic'}]};else if(params.get('projection')==='snapshots')payload={snapshots:Object.fromEntries(payload.account_limits.map((a,i)=>[String(i),{account_limits:[a]}]))};else if(params.get('projection')==='account_limits')payload={account_limits:[payload.account_limits[Number(params.get('account_key'))]]};}
    if (value.indexOf('/api/analytics/skills') >= 0) payload = {usage_over_time:[],top_skills:[],follow_through:[],agent_usage:{agents:[],cells:[]},underused:[],evidence:[]};
    return Promise.resolve({ok:true,json:function(){return Promise.resolve(payload);}});
  };
  function waitFor(check, next, attempt) { if (check()) { next(); return; } if ((attempt || 0) > 100) fail('timed out; urls=' + urls.join('|')); setTimeout(function(){waitFor(check,next,(attempt||0)+1);},20); }
  window.addEventListener('load', function() {
    waitFor(function(){return urls.some(function(url){return url.indexOf('/api/analytics/dashboard') >= 0;});}, function() {
      setTimeout(function() {
        var dashboardURL = urls.find(function(url){return url.indexOf('/api/analytics/dashboard') >= 0;});
        if (!dashboardURL || new URL(dashboardURL, location.href).searchParams.get('view') !== 'overview') fail('dashboard request did not preserve the visible view: ' + urls.join('|'));
        if (urls.some(function(url){return url.indexOf('/api/analytics/usage') >= 0 || url.indexOf('/api/analytics/skills') >= 0 || url.indexOf('/api/analytics/success-failure-rates') >= 0;})) fail('overview eagerly loaded unrelated hidden-view analytics: ' + urls.join('|'));
        if (renderedCharts.length || document.getElementById('agentPerformanceTable').innerHTML || document.getElementById('workflowPerformanceTable').innerHTML || document.getElementById('modelScorecard').innerHTML) fail('overview synchronously rendered hidden-view analytics');
        document.querySelector('[data-analytics-view="usage"]').click();
        var usageShells=Array.from(document.querySelectorAll('#usageSummary > .card'));
        if(usageShells.length!==4||!usageShells.every(function(card){return card.textContent.indexOf('Loading analytics')>=0;}))fail('Usage must reserve summary cards while loading');
        document.querySelectorAll('#usageSummary [data-usage-summary-value], #accountUsageCards p').forEach(function(node){if(!node.classList.contains('text-center')||!node.classList.contains('opacity-50'))fail('Usage loading text must match Learning alignment and color');});
        if(document.getElementById('accountUsageCards').getAttribute('aria-busy')!=='true')fail('Usage must mark provider inventory loading');
        waitFor(function(){return urls.some(function(url){return url.indexOf('/api/analytics/usage') >= 0;}) && document.getElementById('accountUsageCards').textContent.indexOf('OpenAI') >= 0 && document.getElementById('accountUsageCards').textContent.indexOf('Anthropic') >= 0;}, function() {
          if(!usageShells.every(function(card,index){return card===document.querySelectorAll('#usageSummary > .card')[index];}))fail('summary card shells were replaced when data arrived');
          if(document.getElementById('accountUsageCards').hasAttribute('aria-busy'))fail('provider cards still marked loading');
          if(urls.some(function(url){return url.indexOf('/api/analytics/dashboard')>=0 && new URL(url,location.href).searchParams.get('view')==='usage';}))fail('Usage fetched unused outcome analytics');
          var accountCards = document.querySelectorAll('#accountUsageCards > .card');
          if (accountCards.length !== 3 || accountCards[0].classList.contains('lg:col-span-2') || accountCards[1].classList.contains('lg:col-span-2') || !accountCards[2].classList.contains('lg:col-span-2')) fail('odd final provider account card did not span both desktop columns');
	          var usageContext = document.getElementById('usageSummary').textContent;
          if (document.querySelectorAll('#usageSummary [data-usage-summary-value]')[2].textContent !== '75.0%' || usageContext.indexOf('150 / 200 input tokens') >= 0) fail('cache utilization did not render as a percentage only');
          if (document.querySelectorAll('#usageSummary > .card').length !== 4 || usageContext.indexOf('Known total cost') < 0 || usageContext.indexOf('Total tokens') < 0 || usageContext.indexOf('Avg. tokens / day') < 0) fail('consumption summary cards missing');
          var usageText=document.getElementById('analytics-usage').textContent;
          if (document.getElementById('costOutcomeTrendChart') || /achieved goal|failed-run cost|Outcome context|Cost and outcomes/.test(usageText)) fail('Usage still mixes consumption with outcomes');
          if (localStorage.getItem('openvibely.analytics.lastView.project-1') !== 'usage') fail('selected analytics tab was not remembered');
          document.querySelector('[data-analytics-view="learning"]').click();
          waitFor(function(){return urls.some(function(url){return url.indexOf('/api/analytics/skills') >= 0;}) && !document.getElementById('skillSummary').textContent.includes('Loading analytics');}, function() {
            if (urls.some(function(url){return url.indexOf('/api/analytics/success-failure-rates') >= 0;})) fail('learning loaded unrelated analytics: ' + urls.join('|'));
            if (!document.getElementById('analytics-usage').classList.contains('hidden')) fail('usage remained visible outside the Usage tab');
            result.setAttribute('data-test-result', 'pass');
          });
        });
      }, 50);
    });
  });
})();
</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_RestoresLastViewInChrome(t *testing.T) {
	project := &models.Project{ID: "project-remember-view", Name: "Project One"}
	var rendered bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}

	fixture := `<main id="reconnect-result"></main><script>
(function() {
  var result = document.getElementById('reconnect-result'), urls = [];
  function fail(message) { result.setAttribute('data-test-result', 'fail'); result.setAttribute('data-test-error', message); throw new Error(message); }
  history.replaceState({}, '', location.pathname + '?project_id=project-remember-view');
  localStorage.setItem('openvibely.analytics.lastView.project-remember-view', 'usage');
  window.Chart = function() { this.destroy = function() {}; };
  window.fetch = function(url) {
    var value = String(url); urls.push(value);
    var payload = [];
    if (value.indexOf('/api/analytics/dashboard') >= 0) payload = {definitions:[],current:{technical_completion:{},goal_achievement:{},first_pass:{},follow_up:{}},model_categories:[],recent_outcomes:[],insights:[]};
    if (value.indexOf('/api/analytics/usage') >= 0) payload = {usage_rate:[],usage_rate_by_model:[],totals:{},model_breakdown:[],account_limits:[]};
    return Promise.resolve({ok:true,json:function(){return Promise.resolve(payload);}});
  };
  function wait(attempt) {
    var usageButton = document.querySelector('[data-analytics-view="usage"]');
    var dashboardURL = urls.find(function(url){return url.indexOf('/api/analytics/dashboard') >= 0;});
    if (usageButton && usageButton.classList.contains('btn-primary') && urls.some(function(url){return url.indexOf('/api/analytics/usage') >= 0;})) {
      if (dashboardURL) fail('Usage fetched unused dashboard data: ' + dashboardURL);
      if (!document.querySelector('[data-compare-filter]').classList.contains('hidden')) fail('previous-period comparison is visible on Usage');
      if (document.getElementById('analytics-usage').classList.contains('hidden')) fail('remembered Usage view was not shown');
      result.setAttribute('data-test-result', 'pass');
      return;
    }
    if ((attempt || 0) > 100) fail('remembered Usage view did not load; urls=' + urls.join('|'));
    setTimeout(function(){wait((attempt || 0) + 1);}, 20);
  }
  window.addEventListener('load', function(){wait(0);});
})();
</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_WorkflowPerformanceRendersInvocationStatusCountsInChrome(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var rendered bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}

	fixture := `<main id="reconnect-result"></main><script>
(function() {
  var result = document.getElementById('reconnect-result');
  function fail(message) { result.setAttribute('data-test-result', 'fail'); result.setAttribute('data-test-error', message); throw new Error(message); }
  history.replaceState({}, '', location.pathname + '?project_id=project-1&view=automations');
  window.Chart = function() { this.destroy = function() {}; };
  window.fetch = function(url) {
    var value = String(url);
    var payload = [];
    if (value.indexOf('/api/analytics/dashboard') >= 0) payload = {definitions:[],current:{technical_completion:{},goal_achievement:{},first_pass:{},follow_up:{}},workflows:[{workflow_id:'workflow-1',workflow_name:'Workflow One',invocation_count:2,completed_count:1,failed_count:0,cancelled_count:1,skipped_count:0,open_count:0,completion_rate:50,average_duration_ms:60000,duration_sample_size:2,waiting_count:3,blocked_count:4,health:'degraded'}],recent_outcomes:[],insights:[]};
    return Promise.resolve({ok:true,json:function(){return Promise.resolve(payload);}});
  };
  function wait(attempt) {
    var text = document.getElementById('workflowPerformanceTable').textContent;
    if (text.indexOf('Workflow One') >= 0) {
      if (text.indexOf('1 / 2 (50.0%)') < 0) fail('workflow completion did not use invocation denominator: ' + text);
      if (text.indexOf('1 / 1 (100.0%)') >= 0) fail('workflow completion regressed to successful-terminal denominator: ' + text);
      var cells = Array.prototype.map.call(document.querySelectorAll('#workflowPerformanceTable td'), function(cell) { return cell.textContent.trim(); });
      if (cells.join('|') !== 'Workflow One|2|1 / 2 (50.0%)|0|1|0|0|1m 0s · n=2|3 / 4|degraded') fail('workflow status cells missing cancelled/skipped/open accounting: ' + cells.join('|'));
      result.setAttribute('data-test-result', 'pass');
      return;
    }
    if ((attempt || 0) > 100) fail('workflow row did not render');
    setTimeout(function() { wait((attempt || 0) + 1); }, 20);
  }
  window.addEventListener('load', function() { wait(0); });
})();
</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_ImmediateNavigationAwayAbortsWorkInChrome(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var rendered bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}

	fixture := `<main id="reconnect-result"></main><a id="other-nav" href="/tasks" data-nav-base="/tasks">Tasks</a><script>
(function() {
  var result = document.getElementById('reconnect-result'), requests = 0, requestSignals = [];
  function fail(message) { result.setAttribute('data-test-result', 'fail'); result.setAttribute('data-test-error', message); throw new Error(message); }
  history.replaceState({}, '', '/analytics?project_id=project-1&view=overview');
  window.Chart = function() { this.destroy = function() {}; };
  window.fetch = function(url, options) {
    requests++;
    requestSignals.push(options && options.signal);
    return new Promise(function() {});
  };
  function waitForRequest(attempt) {
	if (requestSignals.length === 1 && requestSignals.every(Boolean)) {
      var nav = document.getElementById('other-nav');
      nav.dispatchEvent(new PointerEvent('pointerdown', {bubbles:true, cancelable:true}));
      if (requestSignals.some(function(signal) { return signal.aborted; })) fail('Pointer-down aborted work before navigation');
      document.body.dispatchEvent(new CustomEvent('htmx:beforeRequest', {bubbles:true, detail:{target:{id:'main-content'},pathInfo:{requestPath:'/tasks'}}}));
      if (requestSignals.some(function(signal) { return !signal.aborted; })) fail('Analytics requests were not aborted when navigation started');
      if (window._analyticsAbortController.signal.aborted) fail('Navigation request disposed the visible Analytics page');
      setTimeout(function() {
		if (requests !== 1) fail('Analytics started more work after navigation: ' + requests + ' requests');
        // If navigation fails without swapping the page, controls must still work.
        document.getElementById('refreshBtn').click();
        if (requests !== 2 || requestSignals[1].aborted) fail('Visible Analytics page could not refresh after cancelled navigation');
        result.setAttribute('data-test-result', 'pass');
      }, 50);
      return;
    }
    if ((attempt || 0) > 100) fail('dashboard request did not start');
    setTimeout(function() { waitForRequest((attempt || 0) + 1); }, 20);
  }
  window.addEventListener('load', function() { waitForRequest(0); });
})();
</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsUsageGroupingClearsIncompatiblePeriod(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "Project"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
const initial='?project_id=p&view=usage&range=all&group_by=day&usage_period=2025-04-09&usage_model=combined';
history.replaceState({},'',location.pathname+initial);
window.Chart=function(){this.destroy=function(){};};
const usageRequests=[];
window.fetch=async function(url){
  const request=new URL(url,location.href);
  const params=request.searchParams;
  if(request.pathname==='/api/analytics/usage'&&params.get('projection')==='local')usageRequests.push(params);
  return {ok:true,json:async()=>({totals:{total_tokens:100},accounts:[],account_limits:[],configuration_breakdown:[],model_breakdown:[],usage_rate:[],usage_rate_by_model:[],evidence:[],models:[]})};
};
const wait=ms=>new Promise(resolve=>setTimeout(resolve,ms));
async function waitFor(check,message){
  for(let i=0;i<100;i++){if(check())return;await wait(20);}
  throw new Error(message);
}
window.addEventListener('load',async function(){
  const result=document.getElementById('reconnect-result');
  const group=document.getElementById('groupBy');
  const label=document.getElementById('usageEvidenceSelection');
  const card=document.getElementById('usageEventEvidenceCard');
  const last=()=>usageRequests.at(-1);
  const change=async function(next){
    const before=usageRequests.length;
    group.value=next;
    group.dispatchEvent(new Event('change'));
    await waitFor(()=>usageRequests.length>before&&last().get('group_by')===next,'missing '+next+' request');
  };
  try{
    await waitFor(()=>last()?.get('usage_period')==='2025-04-09'&&!card.classList.contains('hidden'),'valid day period was not restored');
    await change('day');
    if(last().get('usage_period')!=='2025-04-09')throw new Error('same grouping dropped a valid period');

    await change('month');
    const monthly=new URLSearchParams(location.search);
    if(monthly.has('usage_period')||monthly.has('usage_model')||last().has('usage_period'))throw new Error('day period survived the month change');
    if(monthly.get('project_id')!=='p'||monthly.get('range')!=='all')throw new Error('grouping changed project or range');
    if(!label.classList.contains('hidden')||!card.classList.contains('hidden'))throw new Error('old period evidence stayed visible');

    history.pushState({},'',location.pathname+initial+'&usage_provider=openai&usage_model_name=fixture');
    window.dispatchEvent(new PopStateEvent('popstate'));
    await waitFor(()=>group.value==='day'&&last()?.get('usage_period')==='2025-04-09','history did not restore valid day period');
    await change('week');
    if(last().has('usage_period')||last().get('usage_provider')!=='openai'||last().get('usage_model_name')!=='fixture')throw new Error('group change lost model evidence or retained day period');
    if(label.classList.contains('hidden')||!label.textContent.includes('openai/fixture'))throw new Error('model-only selection label not refreshed');
    result.dataset.testResult='pass';
  }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}
});
</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsOutcomesGroupingKeepsFailedStatusEvidenceInChrome(t *testing.T) {
	project := &models.Project{ID: "p", Name: "Project"}
	var rendered bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}
	fixture := `<main id="reconnect-result"></main><script>
history.replaceState({},'',location.pathname+'?project_id=p&view=outcomes&range=all&group_by=day&evidence=technical_status&technical_status=failed&period=2026-05-12');
window.Chart=function(){this.destroy=function(){};};
const dashboardRequests=[];
window.fetch=async function(url){
  const request=new URL(url,location.href);
  const params=request.searchParams;
  if(request.pathname==='/api/analytics/dashboard'){
    dashboardRequests.push(params);
    const key=params.get('group_by')==='month'?'2026-05':'2026-05-12';
    const row=(title,failed)=>({task_id:title,task_title:title,agent_name:'Agent',model:'model',model_config_ids:[],category:'',execution_count:1,follow_up_count:0,period_failed_count:failed,period_completed_count:failed?0:1,period_cancelled_count:0,terminal_period_statuses:[key+(failed?'|failed':'|completed')],created_in_period:true,started_in_period:true,funnel_technical_completed:!failed,cycle_eligible:false,known_cost_eligible:false});
    return {ok:true,json:async()=>({definitions:[],current:{technical_completion:{},goal_achievement:{},first_pass:{},follow_up:{}},previous:{},agents:[],workflows:[],funnel:[],outcome_trend:[],insights:[],recent_outcomes:[row('failed task',1),row('completed task',0)]})};
  }
  return {ok:true,json:async()=>([])};
};
const wait=ms=>new Promise(resolve=>setTimeout(resolve,ms));
async function waitFor(check,message){
  for(let i=0;i<100;i++){if(check())return;await wait(20);}
  throw new Error(message);
}
window.addEventListener('load',async function(){
  const result=document.getElementById('reconnect-result');
  const group=document.getElementById('groupBy');
  const label=document.getElementById('outcomeEvidenceFilter');
  try{
    await waitFor(()=>label.textContent.includes('matching loaded rows n=1'),'daily failed evidence not shown: '+label.textContent);
    group.value='month';
    group.dispatchEvent(new Event('change'));
    await waitFor(()=>dashboardRequests.some(p=>p.get('group_by')==='month'),'missing monthly dashboard request');
    await waitFor(()=>label.textContent.includes('matching loaded rows n='),'monthly evidence label missing');
    await wait(100);
    const url=new URLSearchParams(location.search);
    if(url.has('period')||url.get('evidence')!=='technical_status'||url.get('technical_status')!=='failed')throw new Error('monthly change did not clear period while keeping failed status: '+location.search);
    if(url.get('group_by')!=='month'||url.get('project_id')!=='p'||url.get('range')!=='all')throw new Error('grouping changed project or range');
    if(!label.textContent.includes('matching loaded rows n=1'))throw new Error('failed task hidden after month change: '+label.textContent);
    result.dataset.testResult='pass';
  }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}
});
</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_DirectFilteredURLAppliesFirstRequestsInChrome(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var rendered bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}
	fixture := `<main id="reconnect-result"></main><script>
(function(){
  history.replaceState({},'',location.pathname+'?project_id=project-1&view=agents&range=30d&agent=agent-1&workflow=workflow-1');
  var result=document.getElementById('reconnect-result'),urls=[];
  function dashboard(){return {definitions:[],current:{technical_completion:{},goal_achievement:{},first_pass:{},follow_up:{}},funnel:[],cycle_distribution:[],follow_up_distribution:[],agents:[{agent_id:'agent-1',agent_name:'Agent One',technical_completion:{},goal_achievement:{},first_pass:{},follow_up:{}}],skill_outcomes:[],model_categories:[],workflows:[{workflow_id:'workflow-1',workflow_name:'Workflow One'}],recent_outcomes:[],insights:[]};}
  window.Chart=function(){this.destroy=function(){};};
  window.fetch=function(url){var value=String(url);urls.push(value);result.setAttribute('data-observed-urls',urls.join('|'));var payload=[];if(value.indexOf('/api/analytics/dashboard')>=0)payload=dashboard();if(value.indexOf('/api/analytics/usage')>=0)payload={usage_rate:[],usage_rate_by_model:[],totals:{},model_breakdown:[],account_limits:[]};if(value.indexOf('/api/analytics/skills')>=0)payload={usage_over_time:[],top_skills:[],follow_through:[],agent_usage:{},underused:[]};return Promise.resolve({ok:true,json:function(){return Promise.resolve(payload);}});};
	  function wait(){var dashboardURL=urls.find(function(url){return url.indexOf('/api/analytics/dashboard')>=0&&url.indexOf('agent=agent-1')>=0;});if(dashboardURL&&document.getElementById('analyticsAgentFilter').value==='agent-1'&&document.getElementById('analyticsWorkflowFilter').value==='workflow-1'){if(new URL(dashboardURL,location.href).searchParams.has('workflow')){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error','hidden Automation filter affected Agents');return;}if(urls.some(function(url){return url.indexOf('/api/analytics/usage')>=0||url.indexOf('/api/analytics/skills')>=0||url.indexOf('success-failure-rates')>=0||url.indexOf('avg-execution-time-by-agent')>=0||url.indexOf('agent-usage-by-project')>=0;})){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error','agents view loaded unrelated analytics');return;}result.setAttribute('data-test-result','pass');return;}setTimeout(wait,20);}  window.addEventListener('load',wait);
})();
</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_ModelAndAgentLoadingInChrome(t *testing.T) {
	for _, view := range []string{"models", "agents"} {
		t.Run(view, func(t *testing.T) {
			var rendered bytes.Buffer
			if err := AnalyticsContent(&models.Project{ID: "project-1", Name: "Project"}).Render(context.Background(), &rendered); err != nil {
				t.Fatal(err)
			}
			fixture := `<main id="reconnect-result"></main><script>
(function(){
  history.replaceState({},'',location.pathname+'?project_id=project-1&view=__VIEW__');
  var result=document.getElementById('reconnect-result'),calls=0;
  var ids='__VIEW__'==='models'?['modelScorecard']:['agentPerformanceTable','agentEvidenceTable','agentFailureTable','agentSkillTable'];
  function fail(message){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error',message);throw new Error(message);}
  window.Chart=function(){this.destroy=function(){};};
  window.fetch=function(){
    calls++;
    ids.forEach(function(id){var node=document.getElementById(id),p=node.querySelector('[data-panel-loading-text]');if(node.getAttribute('aria-busy')!=='true'||!p||p.textContent!=='Loading analytics…'||p.className!=='text-center opacity-50 py-12')fail('inconsistent loading: '+id);});
    if(calls===3)return Promise.reject(new Error('test error'));
    return Promise.resolve({ok:true,json:function(){return Promise.resolve({current:{},definitions:[],agents:[],models:[],recent_outcomes:[],insights:[]});}});
  };
  function wait(n){
    if(result.getAttribute('data-test-result')==='fail')return;
    var pending=ids.some(function(id){return document.getElementById(id).hasAttribute('aria-busy');});
    if(calls&&!pending){
      if(calls<3){document.getElementById('refreshBtn').click();setTimeout(function(){wait(n+1);},20);return;}
      ids.forEach(function(id){if(document.getElementById(id).textContent.indexOf('Loading analytics')>=0)fail('loading survived error: '+id);});
      result.setAttribute('data-test-result','pass');return;
    }
    if(n>100)fail('loading did not settle');setTimeout(function(){wait(n+1);},20);
  }
  window.addEventListener('load',function(){wait(0);});
})();
</script>` + rendered.String()
			runReconnectChromeFixture(t, strings.ReplaceAll(fixture, "__VIEW__", view))
		})
	}
}

func TestBrowserFunctional_AnalyticsContent_ModelScorecardIsReadableWithoutHoverInChrome(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var rendered bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}
	fixture := `<main id="reconnect-result"></main><script>
(function(){
	  history.replaceState({},'',location.pathname+'?project_id=project-1&view=models&range=30d&agent=agent-1&workflow=workflow-1&work_type=recurring');
	  var result=document.getElementById('reconnect-result'),dashboardURL='';
  function fail(message){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error',message);throw new Error(message);}
  var chartConfigs={}; window.Chart=function(ctx,config){chartConfigs[ctx.canvas.id]=config;this.destroy=function(){};};
	  window.fetch=function(url){var value=String(url),payload=[];if(value.indexOf('/api/analytics/dashboard')>=0){dashboardURL=value;payload={definitions:[],current:{technical_completion:{},goal_achievement:{},first_pass:{},follow_up:{}},agents:[],workflows:[],model_categories:[{model_config_id:'model-1',model:'Fable',category:'backlog',tasks_evaluated:1,technical_completion:{numerator:1,denominator:2,percent:50}}],models:[{model_config_id:'model-1',config_name:'Fable',provider:'anthropic',model:'claude-fable',reasoning_effort:'high',outcome_trend:[{period:'2026-09-01',goal_achievement:{numerator:1,denominator:1,percent:100},merge_completion:{numerator:1,denominator:2,percent:50}},{period:'2026-09-02',goal_achievement:{numerator:0,denominator:0,percent:0},merge_completion:{numerator:0,denominator:1,percent:0}}],tasks_used:1,run_count:2,average_runs:2,total_follow_ups:1,average_follow_ups:1,acceptance:{numerator:1,denominator:1,percent:100},first_run_acceptance:{numerator:0,denominator:1,percent:0},technical_completion:{numerator:2,denominator:2,percent:100},goal_achievement:{numerator:1,denominator:1,percent:100},merge_completion:{numerator:1,denominator:2,percent:50},first_pass:{numerator:0,denominator:1,percent:0},follow_up:{numerator:1,denominator:1,percent:100},total_duration_ms:60000,median_duration_ms:60000,p90_duration_ms:120000,duration_sample_size:1,total_tokens:1000,token_covered_tasks:1,known_cost_usd:0.25,cost_covered_tasks:1}],recent_outcomes:[],insights:[]};}return Promise.resolve({ok:true,json:function(){return Promise.resolve(payload);}});};
	  async function wait(attempt){
	    var card=document.getElementById('modelScorecard'),score=card.textContent;
	    if(score.indexOf('Fable')>=0){
	      if(document.getElementById('analyticsWorkType')||new URL(dashboardURL,location.href).searchParams.has('work_type'))fail('Models must not expose or apply a work-type filter');
	      if(score.indexOf('100.0%')<0||score.indexOf('50.0%')<0||score.indexOf('1 / 1 tasks')<0||score.indexOf('1 / 2 tasks')<0)fail('goal and merge outcomes must both be visible');
	      if(score.indexOf('1m 0s')<0||score.indexOf('1,000')<0||score.indexOf('$0.2500')<0||score.indexOf('Follow-up runs')<0)fail('whole-task effort missing');
	      if(card.querySelectorAll('thead th').length!==7||card.querySelectorAll('tbody tr').length!==1)fail('expected one compact seven-column scorecard');
	      if(card.querySelectorAll('thead button[data-model-help]').length!==7||card.querySelector('button[title]'))fail('metric explanations must not use delayed browser titles');
	      var help=card.querySelector('thead button'),tip=document.getElementById('ov-shared-tooltip');
	      help.dispatchEvent(new PointerEvent('pointerover',{bubbles:true}));await new Promise(resolve=>setTimeout(resolve,450));
	      if(!tip.matches(':popover-open')||tip.textContent!==help.dataset.modelHelp)fail('hover help must open after delay');
	      help.click();help.dispatchEvent(new PointerEvent('pointerout',{bubbles:true}));
	      if(!tip.matches(':popover-open'))fail('clicked help must remain open');
	      document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));
	      if(tip.matches(':popover-open'))fail('Escape must close help');
	      // Escape may restore focus to the help button; leave it before testing a new focus entry.
	      help.blur();
	      // A headless page under load can lack system focus; Chrome then moves focus without
	      // firing focus events, so deliver them as a real keyboard focus change would.
	      document.dispatchEvent(new KeyboardEvent('keydown',{key:'Tab',bubbles:true}));help.focus();if(!document.hasFocus())help.dispatchEvent(new FocusEvent('focusin',{bubbles:true}));await new Promise(resolve=>setTimeout(resolve,450));
	      if(!tip.matches(':popover-open'))fail('keyboard focus must open help');
	      help.blur();if(!document.hasFocus())help.dispatchEvent(new FocusEvent('focusout',{bubbles:true}));
	      if(tip.matches(':popover-open'))fail('leaving focus must close help');
	      help.click();document.body.click();if(tip.matches(':popover-open'))fail('outside click must close help');
	      if(!card.querySelector('td.bg-success\\/10')||!card.querySelector('td.bg-primary\\/10'))fail('colored scorecard missing');
	      if(document.getElementById('modelTaskTime')||document.getElementById('modelTaskUsage'))fail('duplicate model lists remain');
	      if(document.getElementById('modelCategoryMatrix')||document.querySelector('[data-model-task-evidence]'))fail('unwanted category breakdown or drill-down');
	      var timeChart=chartConfigs.modelTimeChart,tokensChart=chartConfigs.modelTokensChart,goalsChart=chartConfigs.modelOutcomesChart,followupsChart=chartConfigs.modelFollowupsChart;
          if(!timeChart||!tokensChart||!goalsChart||!followupsChart)fail('comparison charts missing');
          var colors=timeChart.data.datasets[0].backgroundColor;
          if(!Array.isArray(colors)||colors[0]!==tokensChart.data.datasets[0].backgroundColor[0]||colors[0]!==goalsChart.data.datasets[0].backgroundColor[0]||colors[0]!==followupsChart.data.datasets[0].backgroundColor[0])fail('model colors must match across effort and outcome charts');
          if(timeChart.type!=='bar'||timeChart.data.datasets[0].data[0]!==60000||tokensChart.data.datasets[0].data[0]!==1000)fail('effort charts differ from scorecard');
          if(goalsChart.type!=='bar'||goalsChart.data.datasets.length!==1||goalsChart.data.labels.join('|')!=='Fable'||goalsChart.data.datasets[0].data[0]!==100)fail('outcome bars must compare models, not days');
          if(followupsChart.type!=='bar'||followupsChart.data.datasets[0].data[0]!==1||!followupsChart.options.plugins.tooltip.callbacks.label({dataIndex:0}).includes('n=1'))fail('follow-up average or denominator incorrect');
          var scoreBefore=card.innerHTML,selector=document.getElementById('modelOutcomeMetric');selector.value='merge_completion';selector.dispatchEvent(new Event('change'));
          var mergedChart=chartConfigs.modelOutcomesChart;
          if(mergedChart.type!=='bar'||mergedChart.data.labels.join('|')!=='Fable'||mergedChart.data.datasets[0].data[0]!==50)fail('merge selector must update model bars');
          if(mergedChart===goalsChart||chartConfigs.modelTimeChart!==timeChart||chartConfigs.modelTokensChart!==tokensChart||chartConfigs.modelFollowupsChart!==followupsChart)fail('dropdown must refresh only the outcome chart');
          if(!mergedChart.options.plugins.tooltip.callbacks.label({datasetIndex:0,dataIndex:0}).includes('1/2 tasks'))fail('outcome tooltip sample missing');
          if(card.innerHTML!==scoreBefore||document.getElementById('modelComparisonSort'))fail('scorecard must remain unchanged');
          if(document.getElementById('modelGoalsTrendChart')||document.getElementById('modelMergesTrendChart'))fail('old separate trends remain');
          result.setAttribute('data-test-result','pass');return;
	    }
	    if((attempt||0)>100)fail('model comparisons did not render');
	    setTimeout(function(){wait((attempt||0)+1);},20);
	  }
  window.addEventListener('load',function(){wait(0);});
})();
</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsContent_DelayedChartLoaderInitializesNewestGenerationOnceInChrome(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var rendered bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}
	content := rendered.String()
	fixture := `<main id="reconnect-result"></main><script>
(function(){
  history.replaceState({}, '', location.pathname+'?project_id=project-1&view=models');
  var result=document.getElementById('reconnect-result'),loader=null,dashboardCalls=0,append=document.head.appendChild.bind(document.head);
  document.head.appendChild=function(node){if(node&&node.matches&&node.matches('script[data-analytics-chart-loader]')){loader=node;node.removeAttribute('src');return append(node);}return append(node);};
  window.fetch=function(url){if(String(url).indexOf('/api/analytics/dashboard')>=0)dashboardCalls++;var payload=[];if(String(url).indexOf('/api/analytics/dashboard')>=0)payload={definitions:[],current:{technical_completion:{},goal_achievement:{},first_pass:{},follow_up:{}},funnel:[],cycle_distribution:[],follow_up_distribution:[],agents:[],skill_outcomes:[],model_categories:[],workflows:[],recent_outcomes:[],insights:[]};if(String(url).indexOf('/api/analytics/usage')>=0)payload={usage_rate:[],usage_rate_by_model:[],totals:{},model_breakdown:[],account_limits:[]};if(String(url).indexOf('/api/analytics/skills')>=0)payload={usage_over_time:[],top_skills:[],follow_through:[],agent_usage:{},underused:[]};return Promise.resolve({ok:true,json:function(){return Promise.resolve(payload);}});};
  window.__finishAnalyticsLoaderTest=function(){if(!loader){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error','loader missing');return;}window.Chart=function(){this.destroy=function(){};};loader.dispatchEvent(new Event('load'));setTimeout(function(){if(dashboardCalls!==1){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error','dashboard initialized '+dashboardCalls+' times');return;}if(document.querySelectorAll('script[data-analytics-chart-loader]').length!==1){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error','duplicate loaders');return;}result.setAttribute('data-test-result','pass');},100);};
})();
</script>` + content + content + `<script>window.__finishAnalyticsLoaderTest();</script>`
	runReconnectChromeFixture(t, fixture)
}

func TestAgentsContent_OpensProjectScopedAgentFromAnalyticsLink(t *testing.T) {
	var rendered bytes.Buffer
	agent := models.Agent{ID: "agent-1", Name: "Agent One", Model: "inherit", Enabled: true}
	if err := AgentsContent([]models.Agent{agent}, nil).Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render Agents content: %v", err)
	}
	content := rendered.String()
	for _, expected := range []string{"get('agent_id')", "card.dataset.agentId === selectedAgentID", "editAgentFromData(selectedCard)"} {
		if !strings.Contains(content, expected) {
			t.Fatalf("Agents page does not hydrate Analytics agent detail link; missing %q", expected)
		}
	}
}

func TestAnalyticsContent_TokenUsageModelSelectStaysWithinCard(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}

	var buf bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}

	content := buf.String()
	required := []string{
		`<div data-analytics-chart-controls>`,
		`<div class="form-control min-w-0 w-full sm:w-auto">`,
		`id="usageRateModelSelect" class="select select-bordered select-xs w-full max-w-full sm:min-w-48"`,
	}
	for _, expected := range required {
		if !strings.Contains(content, expected) {
			t.Fatalf("Token Usage model select should stay within its card on narrow screens; missing %q", expected)
		}
	}
	if strings.Contains(content, `id="usageRateModelSelect" class="select select-bordered select-xs min-w-48"`) {
		t.Fatal("Token Usage model select should not force a fixed minimum width on mobile")
	}
}

func TestAnalyticsContent_HasPersistentViewsDefinitionsAndSafeRendering(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var buf bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}
	content := buf.String()
	for _, expected := range []string{
		`data-analytics-view="agents"`,
		`data-analytics-view="learning"`, `data-analytics-view="usage"`,
		`data-analytics-section="overview"`, `data-analytics-section="outcomes"`,
		`data-analytics-section="agents"`, `data-analytics-section="automations"`,
		`Run success rate`, `Goal achievement rate`, `First-run success rate`,
		`Follow-up run rate`, `Median task duration`, `Cost per achieved goal`,
		`Outcome funnel`, `Supporting task evidence`, `Agent outcome comparison`, `Automation comparison`, `id="outcomeReadout"`,
		`Observed skill outcomes`, `id="accountUsageCards"`,
		`Run time per task by agent`, `Follow-ups per task by agent`, `Model comparison`,
		`Visual node funnel`, `Duration by node`, `Failures by node`, `Current bottlenecks`,
		`Run results over time`, `id="skillSummary"`, `id="loadMoreEvidence"`, `loaded ' + recent.length + ' of '`, `row.cycle_eligible ? formatDuration`, `row.duration_sample_size`, `focusUsageEvidence`, `id="skillEvidenceSelection"`, `id="usageEvidenceSelection"`, `loadSkillEvidence()`, `showUsageModelEvidence`, `history.replaceState`, `history.pushState`, `params.set('view'`, `params.set('agent'`, `params.set('workflow'`, `params.set('evidence', key)`, `window.addEventListener('popstate'`, `renderChartState`, `destroyChart`, `escapeHTML(task.TaskTitle`, `canvas.setAttribute('aria-label'`,
	} {
		if !strings.Contains(content, expected) {
			t.Errorf("analytics outcome dashboard missing %q", expected)
		}
	}
	if strings.Contains(content, `data-analytics-view="all"`) || strings.Contains(content, `>All Metrics</button>`) {
		t.Fatal("Analytics should not expose the All Metrics view")
	}
	for _, view := range []string{"overview", "outcomes", "automations", "usage", "models", "learning", "agents"} {
		if !strings.Contains(content, `data-analytics-section="`+view+`" class="hidden space-y-6 mb-6"`) {
			t.Errorf("%s must stay hidden until analytics initializes the selected view", view)
		}
	}
	if strings.Contains(content, `usageFindings`) || strings.Contains(content, `Usage readout`) || strings.Contains(content, `renderUsageFindings`) {
		t.Fatal("Usage must not duplicate KPI cards with a readout")
	}
	if strings.Contains(content, `onClick:`) || strings.Contains(content, `data-analytics-evidence-link`) {
		t.Fatal("Analytics charts, KPI cards, and funnel visuals must be display-only")
	}
	if strings.Contains(content, `id="overviewAccountUsageCards"`) || strings.Contains(content, `data-analytics-provider-usage`) {
		t.Fatal("provider usage should live only on the Usage view")
	}
	if !strings.Contains(content, `data-model-attribution-help`) || !strings.Contains(content, `tip.id='ov-shared-tooltip'`) {
		t.Fatal("model metric attribution guidance should be available from a compact tooltip")
	}
	if strings.Contains(content, `<div class="alert"><span>Run results belong to the model`) {
		t.Fatal("model metric attribution guidance should not occupy a persistent alert")
	}
	if !strings.Contains(content, `openvibely.analytics.lastView.`) || !strings.Contains(content, `savedAnalyticsView()`) {
		t.Fatal("Analytics should remember the selected view across navigation")
	}
	if !strings.Contains(content, `return 'Unavailable · n=0'`) {
		t.Fatal("Analytics should distinguish unavailable ratios")
	}
	if strings.Contains(content, `label:'Sample size'`) || strings.Contains(content, `Definition and denominator`) {
		t.Fatal("KPI cards should not imply one universal sample or repeat definition tooltips")
	}
	for _, expected := range []string{`Current: n=`, `Compared with previous:`, `finished runs`, `goal-bearing tasks`, `tasks with runs`} {
		if !strings.Contains(content, expected) {
			t.Errorf("KPI comparison context missing %q", expected)
		}
	}
	if strings.Contains(content, `Low sample`) {
		t.Fatal("Analytics should rely on visible n values instead of low-sample badges")
	}
	if strings.Contains(content, `sticky top-0`) {
		t.Fatal("Analytics navigation should scroll with the page")
	}
	if !strings.Contains(content, `slice(0,12)`) || !strings.Contains(content, `skillOutcomeValues`) || !strings.Contains(content, `id="skillOutcomeMetric"`) {
		t.Fatal("Skill outcomes should show bounded, labeled bars with one selected metric")
	}
	for _, expected := range []string{`gap-6 items-start`, `type:'scatter'`, `pointRadius:7`, `clip:false`, `layout:{padding:{top:12,right:10}}`, `Farther right means used on more tasks; higher means more goals achieved.`} {
		if !strings.Contains(content, expected) {
			t.Errorf("Skill effectiveness chart layout fix missing %q", expected)
		}
	}
	if strings.Contains(content, `>${task.TaskTitle || 'Unknown'}<`) || strings.Contains(content, `<td>${pattern.TaskTitle || 'Unknown'}</td>`) {
		t.Fatal("dynamic task titles must be escaped before innerHTML insertion")
	}
}

func TestAnalyticsContent_CanonicalViewsOwnVisualizationsAndHideEvidence(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var buf bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}
	content := buf.String()

	views := []string{"usage", "models", "learning", "agents"}
	if got := strings.Count(content, `data-analytics-view=`); got != len(views) {
		t.Fatalf("Analytics view count = %d, want exactly %d", got, len(views))
	}
	for _, view := range views {
		if !strings.Contains(content, `data-analytics-view="`+view+`"`) || !strings.Contains(content, `data-analytics-section="`+view+`"`) {
			t.Errorf("Analytics missing canonical %q view or section", view)
		}
	}
	previous := -1
	for _, view := range views {
		at := strings.Index(content, `data-analytics-view="`+view+`"`)
		if at <= previous {
			t.Fatalf("Analytics navigation order is wrong at %q", view)
		}
		previous = at
	}
	for _, forbidden := range []string{`data-analytics-view="all"`, `data-analytics-view="overview"`, `data-analytics-view="outcomes"`, `data-analytics-view="automations"`, `data-analytics-section="workflows"`, `viewDetailElements`} {
		if strings.Contains(content, forbidden) {
			t.Errorf("Analytics retains removed navigation/ownership construct %q", forbidden)
		}
	}

	section := func(name, next string) string {
		start := strings.Index(content, `data-analytics-section="`+name+`"`)
		if start < 0 {
			t.Fatalf("missing %s section", name)
		}
		end := len(content)
		if next != "" {
			end = strings.Index(content[start:], `data-analytics-section="`+next+`"`)
			if end < 0 {
				t.Fatalf("missing %s section after %s", next, name)
			}
			end += start
		}
		return content[start:end]
	}
	for name, expected := range map[string][]string{
		"overview":    {`id="projectOutcomeTrendChart"`, `id="overviewOutcomeFunnel"`, `Actionable exceptions`},
		"outcomes":    {`id="successFailureChart"`, `id="hourlyTrendsChart"`, `id="avgTimeTaskChart"`, `id="frequentTasksList"`, `id="failedPatternsChart"`, `id="failedPatternsTable"`},
		"agents":      {`id="agentComparisonChart"`, `id="agentRunTimeChart"`, `id="agentFollowupsChart"`},
		"models":      {`id="modelScorecard"`, `Model comparison`},
		"automations": {`id="automationComparisonChart"`, `id="automationFunnelChart"`, `id="automationDurationChart"`, `id="automationFailureChart"`, `id="automationBottleneckChart"`},
		"learning":    {`id="skillUsageTrendChart"`, `id="skillTopChart"`, `id="skillFollowChart"`, `id="skillAgentChart"`, `id="underusedSkillsTable"`, `id="skillOutcomeChart"`, `id="skillEffectivenessChart"`},
		"usage":       {`id="accountUsageCards"`, `id="usageRateChart"`, `id="modelTokenBreakdownChart"`, `id="usageBreakdownTable"`, `id="usageSummary"`},
	} {
		next := map[string]string{"overview": "outcomes", "outcomes": "agents", "agents": "models", "models": "automations", "automations": "learning", "learning": "usage"}[name]
		body := section(name, next)
		for _, marker := range expected {
			if !strings.Contains(body, marker) {
				t.Errorf("%s does not physically own %q", name, marker)
			}
		}
	}
	for _, removed := range []string{`id="modelOutcomeChart"`, `id="modelCostQualityChart"`, `id="modelAttemptsChart"`} {
		if strings.Contains(content, removed) {
			t.Errorf("Models view should not render clipped scatter or dense comparison chart %q", removed)
		}
	}
	if strings.Contains(section("overview", "outcomes"), `id="recentOutcomesTable"`) || strings.Contains(section("overview", "outcomes"), `Recent outcomes`) {
		t.Fatal("Overview must not render a generic recent-outcomes table")
	}
	for _, id := range []string{"outcomeEvidenceTable", "agentEvidenceTable", "skillEventEvidenceTable", "usageEventEvidenceTable"} {
		at := strings.Index(content, `id="`+id+`"`)
		if at < 0 {
			t.Errorf("missing evidence region %s", id)
			continue
		}
		before := content[:at]
		open := strings.LastIndex(before, `<details`)
		close := strings.LastIndex(before, `</details>`)
		if open < 0 || close > open {
			t.Errorf("evidence region %s is not hidden in a disclosure", id)
		}
	}
}

func TestAnalyticsContent_FocusedViewsPreserveExistingMetrics(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var buf bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}
	content := buf.String()
	for _, metric := range []string{
		"Token Usage", "Model Breakdown by Tokens", "Token Usage Breakdown",
		"Runs by hour", "Average run time by task", "Model comparison",
		"Most Frequently Run Tasks", "Skill Activity Over Time",
		"Top Skills", "Follow-through / Selected Outcomes", "Top Agent/Skill Pairs",
		"Least Active Enabled Skills", "Observed skill outcomes", "Failed Task Patterns", "accountUsageCards",
	} {
		if !strings.Contains(content, metric) {
			t.Errorf("Focused Analytics views lost existing metric %q", metric)
		}
	}
}

func TestBrowserFunctional_AnalyticsContent_GraphPreviewInChrome(t *testing.T) {
	var rendered bytes.Buffer
	if err := layout.ModalInitialFocus().Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	if err := AnalyticsContent(&models.Project{ID: "project-1", Name: "Project One"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><style>html{overflow-y:scroll}::-webkit-scrollbar{width:16px;height:16px}.flex{display:flex}.items-center{align-items:center}.card-title{display:flex;align-items:center;margin:0}.card-body{display:flex;flex-direction:column;gap:12px}.card-body p{flex-grow:1}.relative{position:relative}.h-80{height:320px}.h-64{height:256px}.hidden{display:none}.overflow-x-auto{overflow-x:auto}</style><script>
 history.replaceState({},'',location.pathname+'?project_id=project-1&view=models');
 window.fetch=()=>new Promise(()=>{});
 window.Chart=function(){};
 window.addEventListener('load',async function(){
  const result=document.getElementById('reconnect-result');
  function check(ok,message){if(!ok)throw new Error(message);}
  const tick=()=>new Promise(resolve=>setTimeout(resolve,30));
  try {
   for(let i=0;i<100&&!document.querySelector('[data-analytics-preview]');i++)await tick();
   const dialog=document.querySelector('[data-analytics-preview]');
   check(dialog,'graph preview dialog missing');
   for(const canvas of document.querySelectorAll('canvas'))check(canvas.closest('.card').querySelector('[data-analytics-expand]'),'missing expand button: '+canvas.id);
   const comparison=Array.from(document.querySelectorAll('h4')).find(title=>title.textContent==='Model comparison');
   check(comparison&&!comparison.closest('.card').querySelector('[data-analytics-expand]'),'model comparison table has expand control');
   function checkTitleAlignment(card,control){
    const title=card.querySelector('h4').getBoundingClientRect(),icon=control.getBoundingClientRect();
    check(Math.abs(title.top+title.height/2-icon.top-icon.height/2)<1,'control is not centered with title');
    const select=card.querySelector('select');
    if(select)check(select.getBoundingClientRect().top>=title.bottom,'dropdown is not below title');
   }
   for(const controls of document.querySelectorAll('[data-analytics-chart-controls]')){
    const card=controls.closest('.card'),expand=card.querySelector('[data-analytics-expand]');
    expand.click(); await tick();
    checkTitleAlignment(card,dialog.querySelector('[aria-label="Close graph preview"]'));
    dialog.querySelector('[aria-label="Close graph preview"]').click(); await tick();
   }
   const canvas=document.getElementById('modelRunTimeTrendChart'),card=canvas.closest('.card'),parent=card.parentElement,next=card.nextSibling;
   const button=card.querySelector('[data-analytics-expand]'),select=card.querySelector('select'),plot=canvas.parentElement;
   const header=button.parentElement,headerRect=header.getBoundingClientRect(),buttonRect=button.getBoundingClientRect();
   check(header.hasAttribute('data-analytics-chart-header')&&Math.abs(buttonRect.top+buttonRect.height/2-headerRect.top-headerRect.height/2)<1&&Math.abs(headerRect.right-buttonRect.right)<1,'expand icon is not inline at header right');
   check(getComputedStyle(card.querySelector('.card-body')).paddingTop!=='56px','header still reserves an empty row');
   checkTitleAlignment(card,button);
   const close=dialog.firstElementChild;
   check(close.querySelector('svg')&&!close.textContent.trim(),'exit control is not icon only');
   check(close.getAttribute('aria-label')==='Close graph preview'&&close.hasAttribute('data-tooltip-disabled'),'exit icon lacks accessible label or tooltip opt-out');
   const originalStyle=plot.getAttribute('style');
   let resized=0;
   window._analyticsCharts.previewTest={canvas,resize(){resized++;},destroy(){}};
   button.dispatchEvent(new MouseEvent('click',{bubbles:true,detail:1})); await tick();
   check(dialog.open&&dialog.contains(card),'chart did not enter graph preview');
   const bounds=dialog.getBoundingClientRect();
   const viewportWidth=document.documentElement.clientWidth;
   check(viewportWidth<innerWidth,'fixture must reserve space for a scrollbar');
   const geometry=JSON.stringify({bounds:bounds.toJSON(),viewportWidth,innerWidth,innerHeight});
   check(bounds.left>=16&&bounds.top>=24&&bounds.right<=viewportWidth-16&&bounds.bottom<=innerHeight-24,'preview lacks viewport margins: '+geometry);
   check(bounds.width===Math.min(1200,viewportWidth-32)&&bounds.height===Math.min(900,innerHeight-48),'preview dimensions differ from gallery: '+geometry);
   check(getComputedStyle(dialog).borderRadius==='12px','preview lacks rounded corners');
   check(plot.getBoundingClientRect().height>=bounds.height-200,'plot did not fill available height: '+plot.getBoundingClientRect().height+' of '+innerHeight);
   checkTitleAlignment(card,close);
   const closeRect=close.getBoundingClientRect();
   const fullHeaderRect=header.getBoundingClientRect();
   check(close.parentElement===header&&Math.abs(closeRect.top+closeRect.height/2-fullHeaderRect.top-fullHeaderRect.height/2)<1&&Math.abs(fullHeaderRect.right-closeRect.right)<1,'exit icon is not inline at header right');
   check(dialog.querySelector('select')===select,'model filter was replaced');
   check(dialog.querySelector('canvas')===canvas&&resized>0,'chart was replaced or not resized');
   check(document.activeElement===card.querySelector('h4'),'mouse opening did not focus the heading');
   check(getComputedStyle(document.activeElement).outlineStyle==='none','mouse opening highlighted the heading');
   const help=card.querySelector('[data-model-help]'),tip=document.getElementById('ov-shared-tooltip'),tipParent=tip.parentElement;
   help.dispatchEvent(new PointerEvent('pointerover',{bubbles:true}));await new Promise(resolve=>setTimeout(resolve,450)); await tick();
   check(tip.matches(':popover-open')&&tip.textContent===help.dataset.modelHelp,'preview info hover did not show tooltip');
   check(dialog.contains(tip),'preview tooltip is outside modal and inert');
   // Native close events are queued and can arrive after a preview has reopened.
   dialog.dispatchEvent(new Event('close'));
   check(tip.matches(':popover-open'),'stale preview close event dismissed reopened preview help');
   help.dispatchEvent(new PointerEvent('pointerout',{bubbles:true,relatedTarget:canvas})); await new Promise(resolve=>setTimeout(resolve,150));
   check(!tip.matches(':popover-open'),'preview info tooltip did not dismiss on pointer exit');
   document.dispatchEvent(new KeyboardEvent('keydown',{key:'Tab',bubbles:true}));help.focus(); await new Promise(resolve=>setTimeout(resolve,450));
   check(document.activeElement===help&&tip.matches(':popover-open'),'preview info keyboard focus did not show tooltip');
   help.click(); await tick();
   help.dispatchEvent(new PointerEvent('pointerout',{bubbles:true,relatedTarget:canvas})); await new Promise(resolve=>setTimeout(resolve,150));
   check(tip.matches(':popover-open'),'preview info click did not pin tooltip');
   canvas.click(); await tick();
   check(dialog.open&&!tip.matches(':popover-open'),'chart interaction did not dismiss only tooltip');
   help.dispatchEvent(new PointerEvent('pointerover',{bubbles:true}));await new Promise(resolve=>setTimeout(resolve,450)); await tick();
   close.dispatchEvent(new MouseEvent('click',{bubbles:true,detail:1})); await tick();
   check(!tip.matches(':popover-open')&&tip.parentElement===tipParent,'closing preview left tooltip behind');
   check(!dialog.open&&card.parentElement===parent&&card.nextSibling===next,'chart not restored in original position');
   check(document.activeElement!==button&&!button.matches(':focus-visible'),'mouse closing leaves expand button focused');
   help.dispatchEvent(new PointerEvent('pointerover',{bubbles:true}));await new Promise(resolve=>setTimeout(resolve,450)); await tick();
   check(tip.matches(':popover-open'),'restored card info tooltip no longer works');
   dialog.dispatchEvent(new Event('close'));
   check(tip.matches(':popover-open'),'stale preview close event dismissed restored card help');
   help.dispatchEvent(new PointerEvent('pointerout',{bubbles:true,relatedTarget:canvas})); await new Promise(resolve=>setTimeout(resolve,150));
   check(plot.getAttribute('style')===originalStyle&&!plot.hasAttribute('data-analytics-preview-plot'),'plot sizing not restored');
   button.click(); await tick();
   check(document.activeElement===card.querySelector('h4'),'keyboard opening did not focus the heading');
   check(getComputedStyle(document.activeElement).outlineStyle==='none','keyboard opening highlighted the heading');
   let outerEscapes=0;
   const outerEscape=event=>{if(event.key==='Escape')outerEscapes++;};
   window.addEventListener('keydown',outerEscape);
   const escape=new KeyboardEvent('keydown',{key:'Escape',bubbles:true,cancelable:true});
   close.dispatchEvent(escape); await tick();
   check(escape.defaultPrevented&&outerEscapes===0,'preview Escape reached outer window handling');
   check(!dialog.open&&card.parentElement===parent,'Escape did not restore chart');
   check(document.activeElement!==button&&!button.matches(':focus-visible'),'Escape leaves expand button highlighted');
   button.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true,cancelable:true}));
   check(outerEscapes===1,'closed preview still intercepts Escape');
   window.removeEventListener('keydown',outerEscape);
   button.click(); await tick();
   // Keep native dialog cancellation available to other close requests.
   if(dialog.dispatchEvent(new Event('cancel',{cancelable:true})))dialog.close();
   await tick(); check(!dialog.open&&card.parentElement===parent,'cancel did not restore chart');
   check(document.activeElement!==button&&!button.matches(':focus-visible'),'cancel leaves expand button highlighted');
   button.click(); await tick();
   dialog.dispatchEvent(new MouseEvent('click',{bubbles:true,detail:1,clientX:0,clientY:0})); await tick();
   check(!dialog.open&&card.parentElement===parent,'backdrop click did not restore chart');
   check(document.activeElement!==button,'backdrop closing leaves expand button focused');
   const skillCanvas=document.getElementById('skillOutcomeChart'),skillCard=skillCanvas.closest('.card'),skillParent=skillCard.parentElement;
   const description=document.getElementById('skillOutcomeDescription');
   description.textContent='Observed outcomes for tasks using each skill. Association only; not causation.';
   skillCard.querySelector('[data-analytics-expand]').click(); await tick();
   const descriptionBounds=description.getBoundingClientRect(),skillPlot=skillCanvas.parentElement.getBoundingClientRect();
   check(dialog.contains(skillCard)&&getComputedStyle(description).flexGrow==='0','skill description grows in preview');
   check(descriptionBounds.height<60,'skill description leaves excess empty space');
   check(skillPlot.top-descriptionBounds.bottom<60,'skill plot is separated from description by empty space');
   check(skillPlot.height>dialog.getBoundingClientRect().height-220,'skill plot does not fill remaining preview height');
   close.click(); await tick();
   check(skillCard.parentElement===skillParent,'skill chart was not restored');
   button.click(); await tick();
   window._analyticsAbortController.abort();
   check(!dialog.isConnected&&card.parentElement===parent,'navigation left graph preview overlay behind');
   result.setAttribute('data-test-result','pass');
  }catch(error){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error',error.message);}
 });
 </script><section>` + rendered.String() + `</section>`
	runReconnectChromeFixture(t, fixture)
}

func TestAnalyticsValueLabelsFollowSelectedTheme(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	html := rendered.String()
	if strings.Contains(html, "ctx.fillStyle='#9ca3af'") || strings.Contains(html, "ctx.fillStyle=Chart.defaults") {
		t.Fatal("value labels bypass the current theme")
	}
	for _, fragment := range []string{"ctx.fillStyle=analyticsValueColor()", "analyticsValueColor(Chart.defaults?.color||'#9ca3af')", "function analyticsValueColor(nativeColor = '#9ca3af')", "if (document.documentElement.getAttribute('data-ov-theme-layer') !== 'custom') return nativeColor;", "getPropertyValue('--ov-text-muted')", "attributeFilter:['data-color-theme']", "chart.update('none')", "themeObserver.disconnect()"} {
		if !strings.Contains(html, fragment) {
			t.Errorf("missing theme-aware chart behavior: %s", fragment)
		}
	}
}

func TestBrowserFunctional_AnalyticsSharedModelActivity(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 history.replaceState({},'',location.pathname+'?project_id=p&view=models');
 var configs={};window.Chart=function(ctx,config){configs[ctx.canvas.id]=config;this.destroy=function(){};};
 var activity=[{model_config_id:'a',config_name:'Astra',tasks_used:2,total_tokens:100,token_covered_tasks:1,total_duration_ms:60000,median_duration_ms:60000,duration_sample_size:1,total_follow_ups:2,average_follow_ups:2,effort_trend:[{period:'2026-09-01',tasks:1,tokens:100,token_samples:1,follow_ups:2,total_duration_ms:60000,median_duration_ms:60000,duration_samples:1},{period:'2026-09-02',tasks:1,tokens:50,token_samples:1,follow_ups:1,total_duration_ms:30000,median_duration_ms:30000,duration_samples:1}]},{model_config_id:'b',config_name:'Opus',tasks_used:1,total_tokens:200,token_covered_tasks:1,total_duration_ms:120000,median_duration_ms:120000,duration_sample_size:1,total_follow_ups:1,average_follow_ups:1,effort_trend:[]}];
 window.fetch=async function(url){var data={};if(String(url).includes('/dashboard'))data={models:[{model_config_id:'a',config_name:'Astra',tasks_used:1,goal_achievement:{numerator:1,denominator:1,percent:100}},{model_config_id:'__mixed__',config_name:'Mixed models',mixed_models:true,tasks_used:1,goal_achievement:{numerator:1,denominator:1,percent:100}}],model_activity:activity,model_effort_trend:[{period:'2026-09-01',tasks:1,tokens:300,token_samples:1,follow_ups:3,total_duration_ms:180000,median_duration_ms:180000,duration_samples:1},{period:'2026-09-02',tasks:1,tokens:50,token_samples:1,follow_ups:1,total_duration_ms:30000,median_duration_ms:30000,duration_samples:1}],agents:[],recent_outcomes:[]};else if(String(url).includes('/task-run-activity'))data={models:[],hours:[]};return {ok:true,json:async()=>data};};
 window.addEventListener('load',async function(){var result=document.getElementById('reconnect-result');function assert(ok,msg){if(!ok)throw Error(msg);}try{
 for(var i=0;i<100&&!configs.modelTokensChart;i++)await new Promise(r=>setTimeout(r,20));
 assert(configs.modelTokensChart.data.labels.join('|')==='Astra|Opus','shared-task models missing');
 assert(configs.modelTokensChart.data.datasets[0].data.join('|')==='100|200','tokens not attributed to actual model');
 assert(configs.modelTimeChart.data.datasets[0].data.join('|')==='60000|120000','time not attributed to actual model');
 assert(configs.modelFollowupsChart.data.datasets[0].data.join('|')==='2|1','follow-ups not attributed to actual model');
 assert(configs.modelTokenTrendChart.data.datasets[0].data[0]===300,'combined tokens must include shared task once');
 assert(configs.modelTaskTimeTrendChart.data.datasets[0].data[0]===180000,'combined duration must include whole shared task');
 for(var [key,expected] of [['modelTaskTimeTrend','60000|30000'],['modelTokenTrend','100|50'],['modelFollowupTrend','2|1']]){
 var chooser=document.getElementById(key+'Select');chooser.value='a';chooser.dispatchEvent(new Event('change'));
 var chart=configs[key+'Chart'];
 assert(chart.data.labels.join('|')==='2026-09-01|2026-09-02','activity dates missing: '+key);
 assert(chart.data.datasets[0].data.join('|')===expected,'daily values missing: '+key);
}
 var select=document.getElementById('modelTokenTrendSelect');select.value='a';select.dispatchEvent(new Event('change'));
 assert(configs.modelTokenTrendChart.data.datasets[0].data[0]===100,'individual trend lost shared task');
 var score=document.getElementById('modelScorecard').textContent;
 assert(score.includes('Astra')&&score.includes('Opus')&&score.includes('Mixed models')&&score.includes('100.0%'),'scorecard lost effort or shared outcome');
 assert(configs.modelOutcomesChart.data.datasets[0].data[0]===100&&configs.modelOutcomesChart.data.datasets[0].data[1]===null,'must preserve single-model outcomes without crediting shared outcomes');
 result.dataset.testResult='pass';
 }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}});
 </script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_LearningSeparatesSkillEventTypes(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 history.replaceState({},'',location.pathname+'?project_id=p&view=learning');
 var configs={};window.Chart=function(ctx,config){configs[ctx.canvas.id]=config;this.destroy=function(){};};
 window.fetch=async function(url){return {ok:true,json:async()=>String(url).includes('/analytics/skills')?{usage_over_time:[{period:'2026-09-01',selected_count:3,loaded_count:0,viewed_count:0,created_count:1,edited_count:2},{period:'2026-09-02',selected_count:1,loaded_count:1,viewed_count:1}]}:{}};};
 window.addEventListener('load',async function(){var result=document.getElementById('reconnect-result');try{
 for(var i=0;i<100&&!configs.skillUsageTrendChart;i++)await new Promise(r=>setTimeout(r,20));
 var series=configs.skillUsageTrendChart.data.datasets;
 var expected={Selected:'3|1',Loaded:'0|1',Viewed:'0|1',Created:'1|0',Edited:'2|0'};
 if(series.length!==5)throw Error('expected separate event series');
 for(var s of series)if(s.data.join('|')!==expected[s.label])throw Error('wrong counts or misleading label: '+s.label);
 result.dataset.testResult='pass';
 }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}});
 </script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsUsageResetSelection(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 history.replaceState({},'',location.pathname+'?project_id=p&view=usage');
 window.Chart=function(){this.destroy=function(){};};
 let redeemed=false,requests=[],finish,toasts=[];window.showToast=(message,status)=>toasts.push({message,status});
 function response(data){return {ok:true,json:async()=>data};}
 window.fetch=async function(url,opts){
 const u=new URL(url,location.href),p=u.searchParams;
 if(u.pathname.endsWith('/resets/consume')){requests.push(JSON.parse(opts.body));if(requests.length===1)return {ok:false,json:async()=>({message:'Temporary failure'})};return new Promise(resolve=>finish=()=>{redeemed=true;resolve(response({outcome:'reset',retry_same_request:false}));});}
 if(u.pathname.endsWith('/resets'))return response({available_count:redeemed?1:2,credits:redeemed?[{id:'a',status:'available',title:'Earlier reset',expires_at:'2035-01-01T00:00:00Z'}]:[{id:'a',status:'available',title:'Earlier reset',expires_at:'2035-01-01T00:00:00Z'},{id:'b',status:'available',title:'My reset',expires_at:null}]});
 if(p.get('projection')==='accounts')return response({accounts:[{key:'account',provider:'openai'}]});
 if(p.get('projection')==='snapshots')return response({snapshots:{'account':{account_limits:[{provider:'openai',plan_type:'Pro',limits:[{label:'Weekly',used_percent:redeemed?0:99}]}]}}});
 if(p.get('projection')==='account_limits')return response({account_limits:[{provider:'openai',plan_type:'Pro',limits:[{label:'Weekly',used_percent:redeemed?0:99}]}]});
 return response({totals:{},usage_rate:[],model_breakdown:[]});
 };
 window.addEventListener('load',async()=>{
 const result=document.getElementById('reconnect-result');const wait=()=>new Promise(r=>setTimeout(r,20));const assert=(x,m)=>{if(!x)throw Error(m);};
 try{
 const card=document.getElementById('accountUsageCards');
 for(let i=0;i<150&&card.querySelectorAll('button').length!==2;i++)await wait();
 assert(card.textContent.includes('Expires')&&card.textContent.includes('Does not expire'),'expiration labels missing');
 const buttons=card.querySelectorAll('button');assert(buttons.length===2,'individual reset actions missing');buttons[1].click();
 await wait();assert(requests.length===1&&requests[0].credit_id==='b'&&requests[0].account_key==='account','selected credit not redeemed directly');
 assert(toasts.length===1&&toasts[0].status==='error'&&toasts[0].message==='Usage reset failed: Temporary failure','failed reset missing red toast');assert(requests[0].idempotency_key,'missing idempotency key');assert(buttons[1].getAttribute('aria-label')==='Retry reset: My reset'&&!!buttons[1].querySelector('svg'),'failed reset has no retry');buttons[1].click();await wait();assert(requests.length===2&&requests[1].idempotency_key===requests[0].idempotency_key,'retry changed logical attempt');assert(Array.from(buttons).every(b=>b.disabled),'duplicate submission allowed');
 finish();for(let i=0;i<150&&!card.textContent.includes('Usage reset.');i++)await wait();
 assert(card.textContent.includes('Usage resets available: 1')&&card.textContent.includes('0.0%'),'credits and limits not refreshed');
 assert(toasts.length===2&&toasts[1].message==='Usage reset.'&&toasts[1].status==='completed','successful retry missing green toast');assert(!card.textContent.includes('My reset'),'redeemed credit still offered');result.dataset.testResult='pass';
 }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}
 });</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsUsageResetOutcomeToasts(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 history.replaceState({},'',location.pathname+'?project_id=p&view=usage');
 window.Chart=function(){this.destroy=function(){};};
 const toasts=[],keys=[];let payload={};
 window.showToast=(text,status)=>toasts.push({text,status});
 const response=data=>({ok:true,json:async()=>data});
 window.fetch=async function(url,opts){
 const u=new URL(url,location.href),p=u.searchParams;
 if(u.pathname.endsWith('/resets/consume')){keys.push(JSON.parse(opts.body).idempotency_key);return response(payload);}
 if(u.pathname.endsWith('/resets'))return response({available_count:1,credits:[{id:'credit',title:'Reset',status:'available',usable:true}]});
 if(p.get('projection')==='accounts')return response({accounts:[{key:'account',provider:'anthropic'}]});
 if(p.get('projection')==='snapshots')return response({snapshots:{'account':{account_limits:[{provider:'anthropic',plan_type:'Max',limits:[{label:'Weekly',used_percent:99}]}]}}});
 if(p.get('projection')==='account_limits')return response({account_limits:[{provider:'anthropic',plan_type:'Max',limits:[{label:'Weekly',used_percent:99}]}]});
 return response({totals:{},usage_rate:[],model_breakdown:[]});
 };
 window.addEventListener('load',async()=>{
 const result=document.getElementById('reconnect-result');
 const wait=()=>new Promise(r=>setTimeout(r,20));
 const assert=(ok,message)=>{if(!ok)throw Error(message);};
 const settled=r=>({outcome:r,retry_same_request:false}),pending=r=>({outcome:r,retry_same_request:true});
 const cases=[
 [settled('reset'),'completed','Usage reset.'],
 [settled('not_needed'),'info','Your usage does not need a reset right now.'],
 [settled('already_used'),'error','That reset was already used.'],
 [settled('no_longer_available'),'error',"This reset isn't available any more. Nothing was used."],
 [settled('cooldown'),'error',"Another reset was just started on your account. This one wasn't used. Try again in a minute."],
 [pending('in_progress'),'warning','Your earlier reset may still be going through. Try again in a minute.'],
 [pending('in_progress'),'warning','Your earlier reset may still be going through. Try again in a minute.'],
 [settled('reset'),'completed','Usage reset.'],
 [pending('unknown'),'warning',"Couldn't reset usage. Please try again."],
 [settled('reset'),'completed','Usage reset.'],
 [settled('reset'),'completed','Usage reset.']
 ];
 try{
 const card=document.getElementById('accountUsageCards');
 for(const [data,status,text] of cases){
 for(let i=0;i<150&&(!card.querySelector('button')||card.querySelector('button').disabled);i++)await wait();
 payload=data;const before=toasts.length;card.querySelector('button').click();
 for(let i=0;i<150&&(!card.textContent.includes(text)||toasts.length===before||!card.querySelector('button')||card.querySelector('button').disabled);i++)await wait();
 assert(toasts.length===before+1,'expected one toast per result');
 assert(toasts[before].status===status&&toasts[before].text===text,'incorrect toast for '+JSON.stringify(data)+': '+JSON.stringify(toasts[before]));
 assert(card.textContent.includes(text),'inline result missing');
 }
 assert(new Set(keys.slice(0,5)).size===5,'settled outcomes must start a new attempt each time');
 assert(keys[5]!==keys[4]&&keys[6]===keys[5]&&keys[7]===keys[5],'in-progress reset must retry with the same idempotency key');
 assert(keys[8]!==keys[7]&&keys[9]===keys[8],'unknown reset must retry with the same idempotency key');
 assert(keys[10]!==keys[9],'a confirmed retry must clear the key');
 result.dataset.testResult='pass';
 }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}
 });</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsHidesUnavailableResets(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
	history.replaceState({},'',location.pathname+'?project_id=p&view=usage');
	window.Chart=function(){this.destroy=function(){};};
	let resetsLoaded=false;
	const response=data=>({ok:true,json:async()=>data});
	window.fetch=async function(url){
	 const u=new URL(url,location.href),p=u.searchParams;
	 if(u.pathname.endsWith('/resets')){resetsLoaded=true;return response({available_count:0,unavailable_reason:'surface',credits:[]});}
	 if(p.get('projection')==='accounts')return response({accounts:[{key:'claude',provider:'anthropic'}]});
	 if(p.get('projection')==='snapshots')return response({snapshots:{'claude':{account_limits:[{provider:'anthropic',plan_type:'Max',limits:[]}]}}});
 if(p.get('projection')==='account_limits')return response({account_limits:[{provider:'anthropic',plan_type:'Max',limits:[]}]});
	 return response({totals:{},usage_rate:[],model_breakdown:[]});
	};
	window.addEventListener('load',async()=>{
	 const result=document.getElementById('reconnect-result');const wait=()=>new Promise(r=>setTimeout(r,20));
	 try{
	  const card=document.getElementById('accountUsageCards');
	  for(let i=0;i<150&&!resetsLoaded;i++)await wait();
	  await wait();
	  if(!resetsLoaded)throw Error('usage resets request did not finish');
	  if(card.textContent.includes('Usage resets')||card.textContent.includes('surface')||card.textContent.includes('Loading usage resets'))throw Error('unavailable reset details were rendered');
	  result.dataset.testResult='pass';
	 }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}
	});</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsAnthropicResets(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 history.replaceState({},'',location.pathname+'?project_id=p&view=usage');
 window.Chart=function(){this.destroy=function(){};};
 const requests=[];let uses=2;
 function response(data){return {ok:true,json:async()=>data};}
 // Exercise UUID creation without the secure-context-only randomUUID API.
 Object.defineProperty(crypto,'randomUUID',{value:undefined,configurable:true});
 window.fetch=async function(url,opts){
 const u=new URL(url,location.href),p=u.searchParams;
 if(u.pathname.endsWith('/resets/consume')){requests.push(JSON.parse(opts.body));uses--;return response({outcome:'reset',retry_same_request:false});}
 if(u.pathname.endsWith('/resets'))return response({available_count:uses+1,credits:[{id:'weekly',title:'Weekly reset',status:'available',expires_at:'2035-01-01T00:00:00Z',remaining_uses:uses,clears:['seven_day'],usable:uses>0},{id:'paused',title:'Paused reset',status:'available',expires_at:null,remaining_uses:1,usable:false,unavailable_reason:'paused'}]});
 if(p.get('projection')==='accounts')return response({accounts:[{key:'claude',provider:'anthropic'}]});
 if(p.get('projection')==='snapshots')return response({snapshots:{'claude':{account_limits:[{provider:'anthropic',plan_type:'Max',limits:[]}]}}});
 if(p.get('projection')==='account_limits')return response({account_limits:[{provider:'anthropic',plan_type:'Max',limits:[]}]});
 return response({totals:{},usage_rate:[],model_breakdown:[]});
 };
 window.addEventListener('load',async()=>{
 const result=document.getElementById('reconnect-result');const wait=()=>new Promise(r=>setTimeout(r,20));const assert=(v,m)=>{if(!v)throw Error(m);};
 try{
 const card=document.getElementById('accountUsageCards');
 for(let i=0;i<150&&card.querySelectorAll('button').length!==2;i++)await wait();
 assert(card.textContent.includes('2 use(s) remaining')&&card.textContent.includes('Resets Weekly limit'),'grant details missing');
 assert(card.textContent.includes('Expires')&&card.textContent.includes('Does not expire'),'expiration details missing');
 assert(card.querySelectorAll('button')[1].disabled,'unavailable grant selectable');
 card.querySelector('button').click();
 for(let i=0;i<150&&!card.textContent.includes('Usage reset.');i++)await wait();
 assert(requests.length===1&&requests[0].credit_id==='weekly'&&requests[0].account_key==='claude','wrong claim');
 card.querySelector('button').click();
 for(let i=0;i<150&&requests.length<2;i++)await wait();
 assert(requests.length===2&&requests[0].idempotency_key!==requests[1].idempotency_key,'new confirmed use reused previous request ID');
 assert(!card.querySelector('dialog'),'confirmation added');result.dataset.testResult='pass';
 }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}
 });</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsAccountAlerts(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 history.replaceState({},'',location.pathname+'?project_id=p&view=usage&account_key=account');
 window.Chart=function(){this.destroy=function(){};};
 const response=data=>({ok:true,json:async()=>data});
 window.fetch=async function(url,opts){const u=new URL(url,location.href),p=u.searchParams;
 if(p.get('projection')==='accounts')return response({accounts:[{key:'account',provider:'openai'}]});
 if(p.get('projection')==='snapshots')return response({snapshots:{'account':{account_limits:[{provider:'openai',limits:[]}]}}});
 if(p.get('projection')==='account_limits')return response({account_limits:[{provider:'openai',limits:[]}]});
 if(u.pathname.endsWith('/resets'))return response({available_count:0,credits:[]});
 return response({totals:{},usage_rate:[],model_breakdown:[]});};
 window.addEventListener('load',async()=>{const result=document.getElementById('reconnect-result');try{
 const wait=()=>new Promise(r=>setTimeout(r,20));
 for(let i=0;i<150&&!document.getElementById('usage-account-account');i++)await wait();
 if(!document.getElementById('usage-account-account').classList.contains('ring-primary'))throw Error('target account not highlighted');
 result.dataset.testResult='pass';}catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}});
 </script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsMemberSkipsAccounts(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}, false).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<!doctype html><html><body><main id="reconnect-result"></main><script>
 history.replaceState({},'',location.pathname+'?project_id=p&view=usage');
 window.Chart=function(){this.destroy=function(){};};
 let forbidden=0;
 window.fetch=async function(url){
  const u=new URL(url,location.href), projection=u.searchParams.get('projection');
  if(projection==='accounts'||projection==='account_limits'||projection==='snapshots'||u.pathname.includes('/resets'))forbidden++;
  return {ok:true,json:async()=>({totals:{},models:[],configuration_breakdown:[],usage_rate:[],accounts:[]})};
 };
 window.addEventListener('load',async()=>{
  const result=document.getElementById('reconnect-result');
  try {
   for(let i=0;i<100&&!document.getElementById('accountUsageCards').textContent.includes('organization admins');i++)await new Promise(r=>setTimeout(r,20));
   if(!document.getElementById('accountUsageCards').textContent.includes('organization admins'))throw new Error('missing permission explanation');
   document.getElementById('refreshBtn').click();
   await new Promise(r=>setTimeout(r,100));
   if(forbidden)throw new Error('member requested account data');
   result.dataset.testResult='pass';
  }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}
 });</script>` + rendered.String() + `</body></html>`
	runReconnectChromeFixture(t, fixture)
}

// A usage-alert deep link must reveal the account without scrolling hidden shell
// ancestors. In the desktop app those ancestors also contain the native title bar.
func TestBrowserFunctional_AnalyticsAccountLinkPreservesShellPosition(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	content := rendered.String()
	start := strings.Index(content, "async function loadUsageAccounts(refreshUsage)")
	end := strings.Index(content, "// Load Success/Failure Rates")
	if start < 0 || end <= start {
		t.Fatal("account loading script missing")
	}
	fixture := `<!doctype html><html><head><style>
html,body { margin:0; height:100%; overflow:hidden; }
#shell { height:400px; overflow:hidden; }
#titlebar { height:54px; }
#main-content { height:400px; overflow:auto; border-top:2px solid transparent; }
.card { height:220px; }
</style></head><body><div id="shell"><header id="titlebar">Project tabs</header><main id="main-content"><div style="height:300px">Analytics</div><div id="accountUsageCards"></div><div style="height:500px"></div></main></div><div id="reconnect-result"></div><script>
history.replaceState({},'',location.pathname+'?account_key=anthropic');
const dataGeneration=1;
var accountRenderGeneration=0;
async function loadResetCredits(){}
function usageEvidenceParams(){return new URLSearchParams();}
function escapeHTML(s){return s;}
async function fetchJSON(url){return {accounts:[{key:'first',provider:'openai'},{key:'second',provider:'openai'},{key:'anthropic',provider:'anthropic'}]};}
function renderAccountUsageCards(){}
` + content[start:end] + `
(async()=>{
 const result=document.getElementById('reconnect-result');
 try {
  const panel=document.getElementById('main-content');
  const title=document.getElementById('titlebar');
  const originalTop=title.getBoundingClientRect().top;
  for(let attempt=0;attempt<2;attempt++) {
   panel.scrollTop=0;
   document.getElementById('accountUsageCards').replaceChildren();
   await loadUsageAccounts(false);
   const card=document.getElementById('usage-account-anthropic');
   if(!card.classList.contains('ring-primary'))throw Error('linked account not highlighted');
   if(panel.scrollTop<=0)throw Error('account was not revealed');
   if(title.getBoundingClientRect().top!==originalTop)throw Error('title bar moved');
   if(document.getElementById('shell').scrollTop||document.documentElement.scrollTop||document.body.scrollTop)throw Error('outer shell scrolled');
   const bounds=card.getBoundingClientRect(), viewport=panel.getBoundingClientRect();
   if(bounds.top<viewport.top+panel.clientTop||bounds.bottom>viewport.bottom)throw Error('linked account outside content viewport');
  }
  result.dataset.testResult='pass';
 }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}
})();</script></body></html>`
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsSharedResetAttempt(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 history.replaceState({},'',location.pathname+'?project_id=p&view=usage');window.Chart=function(){this.destroy=function(){}};
 let key='old-model-group',requests=[],redeemed=false;
 // This is the same shared map populated by the rail after an uncertain result.
 window.openVibelyResetAttempts=new Map([[JSON.stringify(['stable-account','grant']),'original-rail-attempt']]);
 const response=data=>({ok:true,json:async()=>data});
 window.fetch=async(url,opts)=>{const u=new URL(url,location.href),p=u.searchParams;
 if(u.pathname.endsWith('/resets/consume')){requests.push(JSON.parse(opts.body));if(requests.length===1)return response({outcome:'in_progress',retry_same_request:true});redeemed=true;return response({outcome:'reset',retry_same_request:false});}
 if(u.pathname.endsWith('/resets'))return response({available_count:redeemed?0:1,credits:[{id:'grant',status:'available',title:'Reset'}]});
 if(p.get('projection')==='accounts')return response({accounts:[{key,stable_key:'stable-account',provider:'openai'}]});
 const limits=[{provider:'openai',limits:[{label:'Weekly',used_percent:70}]}];
 if(p.get('projection')==='snapshots')return response({snapshots:{[key]:{account_limits:limits}}});
 if(p.get('projection')==='account_limits')return response({account_limits:limits});
 return response({totals:{},usage_rate:[],model_breakdown:[]});};
 window.addEventListener('load',async()=>{const result=document.getElementById('reconnect-result');const wait=()=>new Promise(r=>setTimeout(r,20));const assert=(x,m)=>{if(!x)throw Error(m)};
 try{for(let i=0;i<150&&!document.querySelector('#accountUsageCards button');i++)await wait();document.querySelector('#accountUsageCards button').click();for(let i=0;i<150&&requests.length<1;i++)await wait();await wait();
 assert(requests[0].idempotency_key==='original-rail-attempt','Analytics lost rail attempt');
 key='new-model-group';document.body.dispatchEvent(new CustomEvent('accountUsageUpdated'));
 for(let i=0;i<150&&!document.querySelector('#usage-account-new-model-group button');i++)await wait();document.querySelector('#usage-account-new-model-group button').click();
 for(let i=0;i<150&&window.openVibelyResetAttempts.size;i++)await wait();
 assert(requests.length===2&&requests[1].account_key===key&&requests[1].idempotency_key===requests[0].idempotency_key,'model change lost attempt');assert(window.openVibelyResetAttempts.size===0,'definite result retained attempt');result.dataset.testResult='pass';
 }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}});
 </script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestBrowserFunctional_AnalyticsUsageRecoveryClearsError(t *testing.T) {
	var rendered bytes.Buffer
	if err := AnalyticsContent(&models.Project{ID: "p", Name: "P"}).Render(context.Background(), &rendered); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 history.replaceState({},'',location.pathname+'?project_id=p&view=usage');
 window.Chart=function(){this.destroy=function(){}};
 let failing=true;
 const response=data=>({ok:true,json:async()=>data});
 window.fetch=async(url)=>{const p=new URL(url,location.href).searchParams;
 if(p.get('projection')==='accounts'){if(failing)throw Error('temporary network error');return response({accounts:[{key:'a',provider:'openai'}]});}
 if(p.get('projection')==='snapshots')return response({snapshots:{a:{account_limits:[{provider:'openai',plan_type:'ChatGPT Pro',limits:[]}]}}});
 return response({totals:{},usage_rate:[],model_breakdown:[]});};
 window.addEventListener('load',async()=>{
 const result=document.getElementById('reconnect-result'),wait=()=>new Promise(r=>setTimeout(r,20));
 try {
 for(let i=0;i<100&&!document.getElementById('accountUsageCards').textContent.includes('Account usage unavailable');i++)await wait();
 if(!document.getElementById('accountUsageCards').textContent.includes('Account usage unavailable'))throw Error('failure not shown');
 failing=false;document.body.dispatchEvent(new CustomEvent('accountUsageUpdated'));
 for(let i=0;i<100&&!document.getElementById('usage-account-a')?.textContent.includes('ChatGPT Pro');i++)await wait();
 if(!document.getElementById('usage-account-a')?.textContent.includes('ChatGPT Pro'))throw Error('recovery card not rendered');
 if(document.getElementById('accountUsageCards').textContent.includes('Account usage unavailable'))throw Error('Recovered account still displays Account usage unavailable beside valid card');
 result.dataset.testResult='pass';
 }catch(e){result.dataset.testResult='fail';result.dataset.testError=e.message;}
 });</script>` + rendered.String()
	runReconnectChromeFixture(t, fixture)
}

func TestAnalyticsContent_BeginDataGenerationClearsLatestUsageAnalytics(t *testing.T) {
	project := &models.Project{ID: "project-1", Name: "Project One"}
	var buf bytes.Buffer
	if err := AnalyticsContent(project).Render(context.Background(), &buf); err != nil {
		t.Fatalf("render analytics content: %v", err)
	}
	content := buf.String()
	start := strings.Index(content, "function beginDataGeneration()")
	if start == -1 {
		t.Fatal("missing beginDataGeneration() in rendered analytics script")
	}
	end := strings.Index(content[start:], "async function fetchJSON")
	if end == -1 {
		t.Fatal("missing fetchJSON() after beginDataGeneration()")
	}
	body := content[start : start+end]
	if !strings.Contains(body, "latestUsageAnalytics = null;") {
		t.Fatal("beginDataGeneration() must clear latestUsageAnalytics so changing #usageRateModelSelect cannot restore stale data after a reload or failure")
	}
}
