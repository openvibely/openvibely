package handler

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Exercise the actual modal functions with unrelated model IDs, so capability
// rendering cannot accidentally depend on the five initial model names.
func TestManagedReasoningModalMetadata(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	source, err := os.ReadFile("../../web/templates/pages/models.templ")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	start := strings.Index(text, "function updateManagedEffortAvailability()")
	end := strings.Index(text[start:], "function setReasoningEffortOptions(") + start
	script := `
const assert = require('assert');
class Element {
 constructor() { this.dataset={}; this.options=[]; this.value=''; this.disabled=false; this.classes=new Set(); this.classList={add:v=>this.classes.add(v),toggle:(v,on)=>on?this.classes.add(v):this.classes.delete(v),remove:v=>this.classes.delete(v)}; }
 set innerHTML(v) { this.options=[]; this.value=''; }
 add(v) { this.options.push(v); }
 setAttribute() {}
}
const elements={};
const document={getElementById:id=>elements[id]||(elements[id]=new Element()),querySelector:()=>new Element()};
function Option(label,value) { return {label,value}; }
function isOpenAICompatibleProvider(p) { return p==='managed'; }
function openAICompatiblePresetForProvider() { return 'openvibely'; }
const reasoningEffortOptions={};
const openAICompatibleDiscoveredModels={};
` + text[start:end] + `
const thinking=document.getElementById('model_managed_thinking');
const effort=document.getElementById('model_reasoning_effort');
const effortField=document.getElementById('reasoning_effort_field');
openAICompatibleDiscoveredModels.a={reasoning:{supported:true,can_disable:true,supported_efforts:['high','max'],effort_requires_thinking:true}};
assert(setManagedReasoningOptions('managed','a',''));
assert.equal(thinking.value,'enabled'); assert.equal(effort.value,'high');
assert.deepEqual(JSON.parse(document.getElementById('model_capabilities_json').value).reasoning.supported_efforts,['high','max']);
assert(!effort.options.some(o=>o.value===''));
thinking.value='enabled'; effort.value='max';
setManagedReasoningOptions('managed','a','');
assert.equal(effort.value,'max');
thinking.value='disabled'; updateManagedEffortAvailability(); assert(effort.disabled);
thinking.value='enabled'; updateManagedEffortAvailability(); assert(!effort.disabled); assert.equal(effort.value,'max');
openAICompatibleDiscoveredModels.b={reasoning:{supported:true,can_disable:false,default_enabled:true,supported_efforts:['low','medium','high','xhigh','max'],default_effort:'medium',effort_requires_thinking:true}};
setManagedReasoningOptions('managed','b','max');
assert.equal(effort.value,'medium'); assert.equal(thinking.value,'enabled'); assert(thinking.classes.has('hidden'));
assert(!document.getElementById('managed_thinking_always').classes.has('hidden'));
effort.value=''; setManagedReasoningOptions('managed','b',''); assert.equal(effort.value,'medium','old unset configurations must receive the OV default');
effort.value='xhigh'; setManagedReasoningOptions('managed','b',''); assert.equal(effort.value,'xhigh','saved choices must survive refresh');
openAICompatibleDiscoveredModels.c={reasoning:{supported:true,can_disable:true,default_enabled:true,supported_efforts:[],effort_requires_thinking:true}};
setManagedReasoningOptions('managed','c',''); assert.equal(thinking.value,'enabled'); assert(effort.disabled); assert(effortField.classes.has('hidden'));
thinking.dataset.model='saved'; thinking.dataset.initialized='true'; thinking.value='disabled'; effort.innerHTML=''; effort.add(new Option('max','max')); effort.value='max';
setManagedReasoningOptions('managed','saved',''); assert.equal(effort.value,'max'); assert.equal(thinking.value,'disabled');
openAICompatibleDiscoveredModels.saved=openAICompatibleDiscoveredModels.a;
setManagedReasoningOptions('managed','saved',''); assert.equal(thinking.value,'disabled'); assert(effort.disabled);
openAICompatibleDiscoveredModels.offDefault={reasoning:{supported:true,can_disable:true,default_enabled:false,supported_efforts:[]}};
setManagedReasoningOptions('managed','offDefault',''); assert.equal(thinking.value,'disabled');
setManagedReasoningOptions('managed','loading',''); assert.equal(thinking.value,'enabled');
openAICompatibleDiscoveredModels.loading=openAICompatibleDiscoveredModels.offDefault;
setManagedReasoningOptions('managed','loading',''); assert.equal(thinking.value,'disabled','defined default must apply after discovery');
const state=document.getElementById('model_managed_reasoning_state');
setManagedReasoningOptions('managed','undiscovered','');
assert.equal(state.value,'pending'); assert(thinking.disabled); assert(effort.disabled);
openAICompatibleDiscoveredModels.undiscovered={};
setManagedReasoningOptions('managed','undiscovered','');
assert.equal(state.value,'unsupported'); assert(thinking.disabled); assert(effort.disabled); assert.equal(effort.value,'');
openAICompatibleDiscoveredModels.disabled={reasoning:{supported:false,supported_efforts:['high']}};
setManagedReasoningOptions('managed','disabled','');
assert.equal(state.value,'unsupported'); assert(thinking.disabled); assert(effort.disabled);
openAICompatibleDiscoveredModels.noEffort={reasoning:{supported:true,can_disable:true,default_effort:'high'}};
setManagedReasoningOptions('managed','noEffort','');
assert.equal(state.value,'supported'); assert.equal(thinking.value,'enabled'); assert(!thinking.disabled); assert(effort.disabled); assert.equal(effort.value,'');
assert.equal(setManagedReasoningOptions('other','saved',''),false); assert(thinking.disabled);
`
	cmd := exec.Command(node, "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("modal state regression: %v\n%s", err, out)
	}
}
