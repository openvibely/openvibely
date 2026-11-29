package pages

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestMistralLarge4EditorReasoning(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	raw, err := os.ReadFile("models.templ")
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	start := strings.Index(source, "var reasoningEffortOptions =")
	end := strings.Index(source[start:], "function setModelOptions")
	script := `const assert = require('node:assert/strict');
const elements = {};
function element(id) {
 if (!elements[id]) elements[id] = {value:'',dataset:{},options:[],hidden:false,disabled:false,
 classList:{add(){elements[id].hidden=true},remove(){elements[id].hidden=false}},
 set innerHTML(v){this.options=[]},appendChild(o){this.options.push(o)},setAttribute(){}};
 return elements[id];
}
global.document = {getElementById:element,querySelector:element,createElement:()=>({})};
` + source[start:start+end] + `
for (const model of ['mistral-large-4','mistral-large-4-0']) {
 setReasoningEffortOptions('openai_compatible_mistral',model,'');
 const select=element('model_reasoning_effort');
 assert.deepEqual(select.options.map(o=>o.value),['low','medium','high']);
 assert.equal(select.value,'high');
 assert.equal(select.disabled,false);
 for (const effort of ['low','medium','high']) {
  setReasoningEffortOptions('openai_compatible_mistral',model,effort);
  assert.equal(select.value,effort);
 }
 for (const provider of ['openai_compatible_custom','openai_compatible_openrouter','openai']) {
  setReasoningEffortOptions(provider,model,'high');
  assert.equal(select.disabled,true);
  assert.deepEqual(select.options,[]);
 }
}
for (const model of ['mistral-large-4-preview','mistral-small-2603']) {
 setReasoningEffortOptions('openai_compatible_mistral',model,'');
 assert.equal(element('model_reasoning_effort').disabled,true);
}
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("editor behavior: %v\n%s", err, output)
	}
}
