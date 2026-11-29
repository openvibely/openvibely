package pages

import (
	"bytes"
	"context"
	"testing"
)

func TestBrowserFunctional_Qwen4MaxPresetSelection(t *testing.T) {
	var content bytes.Buffer
	if err := ModelsContent(nil, nil, false).Render(context.Background(), &content); err != nil {
		t.Fatal(err)
	}
	fixture := `<main id="reconnect-result"></main><script>
 window.htmx={process:function(){},ajax:function(){return Promise.resolve();}};
 var discoveryMode='failure';
 window.fetch=function(){
  if(discoveryMode==='failure') return Promise.reject(Error('offline'));
  var models=discoveryMode==='empty'?[]:[{id:'qwen-plus'}];
  if(discoveryMode==='present') models.push({id:'qwen4-max',context_length:1000000,max_output_tokens:262144});
  return Promise.resolve({ok:true,json:function(){return Promise.resolve({models:models});}});
 };
 </script>` + content.String() + `<script>
 (async function(){
 var result=document.getElementById('reconnect-result');
 var field=function(id){return document.getElementById(id);};
 var expect=function(value,message){if(!value) throw Error(message);};
 var settle=async function(){
  for(var i=0;i<100;i++) {
   await new Promise(function(resolve){setTimeout(resolve,10);});
   if(field('model_refresh').getAttribute('aria-busy')!=='true') return;
  }
  throw Error('discovery did not finish');
 };
 var choices=function(){return Array.from(field('model_id').options).map(function(o){return o.value;});};
 var selectQwen=function(label){
  expect(choices().filter(function(id){return id==='qwen4-max';}).length===1,label+': missing or duplicate Qwen choice');
  expect(!choices().includes('qwen4-max-preview'),label+': preview exposed');
  field('model_id').value='qwen4-max';
  field('model_id').dispatchEvent(new Event('change'));
  expect(!field('model_id').disabled && !field('model_id').selectedOptions[0].disabled,label+': model disabled');
  expect(Array.from(field('model_reasoning_effort').options).map(function(o){return o.value;}).join(',')==='low,high,xhigh',label+': incorrect efforts');
  expect(field('model_reasoning_effort').value==='high',label+': default effort not high');
  expect(normalizeModelFormBeforeSubmit(),label+': submit normalization failed');
  var values=new FormData(field('model_form'));
  expect(values.get('model')==='qwen4-max' && values.get('reasoning_effort')==='high',label+': model/effort missing from submission');
  expect(values.get('provider')==='openai_compatible',label+': incorrect provider');
 };
 try {
  openNewModelModal();
  for(var preset of ['dashscope','dashscope_intl']) {
   discoveryMode='failure';
   field('model_provider').value='openai_compatible_'+preset;
   field('model_provider').dispatchEvent(new Event('change'));
   selectQwen(preset+' pending discovery');
   await settle();
   expect(field('openai_compatible_discovery_status').textContent.includes('offline'),'failure mock not exercised');
   selectQwen(preset+' failed discovery');
   for(var mode of ['omitted','empty','present']) {
    discoveryMode=mode;
    discoverOpenAICompatibleModels();await settle();
    selectQwen(preset+' '+mode);
    if(mode==='omitted') expect(choices().includes('qwen-plus'),'discovered models lost');
    if(mode==='present') expect(field('model_provider_context_window').value==='1000000','discovered metadata lost');
   }
   // Endpoint editing clears stale discovery data but must retain preset choices.
   discoveryMode='failure';
   field('model_base_url').value='https://workspace.example/compatible-mode/v1/';
   field('model_base_url').dispatchEvent(new Event('input'));
   selectQwen(preset+' endpoint edit');
   runAutoDiscoverOpenAICompatibleModels();await settle();
   selectQwen(preset+' endpoint failure');
  }
  for(var preset of ['alibaba_coding_plan','moonshot','custom']) {
   discoveryMode='empty';
   field('model_provider').value='openai_compatible_'+preset;
   field('model_provider').dispatchEvent(new Event('change'));
   await settle();
   expect(!choices().includes('qwen4-max') && !choices().includes('qwen4-max-preview'),preset+': Qwen fallback leaked');
  }
  result.setAttribute('data-test-result','pass');
 }catch(e){result.setAttribute('data-test-result','fail');result.setAttribute('data-test-error',String(e.stack));}
 })();</script>`
	runReconnectChromeFixture(t, fixture)
}
