package pages

import (
	"bytes"
	"context"
	"testing"
)

func TestBrowserFunctional_Step5Preset(t *testing.T) {
	var content bytes.Buffer
	if err := ModelsContent(nil, nil, false).Render(context.Background(), &content); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 window.htmx={process:function(){},ajax:function(){return Promise.resolve();}};
 var discoveryFails=false;
 window.fetch=function(){if(discoveryFails)return Promise.reject(Error('offline'));return Promise.resolve({ok:true,json:function(){return Promise.resolve({models:[{id:'step-5'},{id:'manual-model'}]});}});};
 </script>` + content.String() + `<script>
 (async function(){
 const result=document.getElementById('reconnect-result'), field=id=>document.getElementById(id);
 const expect=(v,m)=>{if(!v)throw Error(m)};
 const wait=()=>new Promise(resolve=>setTimeout(resolve,100));
 try {
 openNewModelModal();
 field('model_provider').value='openai_compatible_stepfun';toggleProviderFields();await wait();
 field('model_id').value='step-5';handleModelChange();
 const spec=selectedModelOption('openai_compatible_stepfun','step-5');
 expect(spec.context_length===1000000 && spec.max_output_tokens===64000,'metadata');
 expect(Array.from(field('model_reasoning_effort').options).map(o=>o.value).join(',')==='low,medium,high,xhigh,max','effort choices');
 expect(field('model_reasoning_effort').value==='medium','default effort');
 expect(field('model_context_window_cap').value==='1000000','context default');
 expect(field('model_default_max_tokens').value==='64000','output default');
 discoveryFails=true;discoverOpenAICompatibleModels();await wait();
 expect(Array.from(field('model_id').options).some(o=>o.value==='step-5'),'offline fallback');
 field('model_openai_compatible_custom_model').value='step-5';syncOpenAICompatibleModel();
 expect(field('model_provider_context_window').value==='1000000' && field('model_provider_max_output_tokens').value==='64000','manual metadata');
 expect(field('model_context_window_cap').value==='1000000' && field('model_default_max_tokens').value==='64000','offline defaults');
 discoveryFails=false;
 field('model_context_window_cap').value='64000';
 updateContextLimitInputs(1000000,64000,true);
 expect(field('model_context_window_cap').value==='64000' && field('model_default_max_tokens').value==='16000','output must leave input space');
 for(const effort of spec.efforts){setReasoningEffortOptions('openai_compatible_stepfun','step-5',effort);expect(field('model_reasoning_effort').value===effort,'selected effort');}
 field('model_context_window_cap').value='128000';field('model_default_max_tokens').value='8000';
 setOpenAICompatibleModelValue('step-5','Step 5',true);
 expect(field('model_context_window_cap').value==='128000' && field('model_default_max_tokens').value==='8000','manual lower caps');
 const edit=document.createElement('button');
 Object.assign(edit.dataset,{modelId:'saved',modelName:'Saved Step 5',modelProvider:'openai_compatible',modelModel:'step-5',modelTemperature:'0',modelPresetSlug:'stepfun',modelBaseUrl:'https://api.stepfun.ai/v1/',modelContextWindowCap:'128000',modelDefaultMaxTokens:'8000',modelReasoningEffort:'xhigh',modelExtraBodyJson:'{"custom_field":true}'});
 populateModelEditForm(edit);await wait();
 expect(field('model_context_window_cap').value==='128000' && field('model_default_max_tokens').value==='8000','saved lower caps');
 expect(field('model_reasoning_effort').value==='xhigh','saved effort');
 const values=new FormData(field('model_form'));
 expect(field('model_compatible_extra_body').value==='{"custom_field":true}','custom body preserved');
 expect(values.get('context_window')==='128000' && values.get('default_max_tokens')==='8000','submitted caps');
 for(const id of ['step-5-preview','step-3.7-flash','manual-model']){
 field('model_openai_compatible_custom_model').value=id;syncOpenAICompatibleModel();
 expect(field('model_id').value===id,'manual ID preserved');
 expect(field('model_reasoning_effort').disabled,'unrelated effort leaked');
 }
 for(const provider of ['openai_compatible_stepfun_step_plan','openai_compatible_custom','openai_compatible_openrouter']){
 expect(selectedModelOption(provider,'step-5')===null,'metadata leaked');
 setReasoningEffortOptions(provider,'step-5','max');expect(field('model_reasoning_effort').disabled,'effort leaked');
 }
 result.setAttribute('data-test-result','pass');
 }catch(e){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error',String(e.stack));}
 })();</script>`
	runReconnectChromeFixture(t, fixture)
}
