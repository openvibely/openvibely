package pages

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestGigaChat4ModelSettings(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	var buf bytes.Buffer
	if err := ModelsContent(nil, nil, false).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	page := buf.String()
	extract := func(start, end string) string {
		t.Helper()
		i := strings.Index(page, start)
		if i < 0 {
			t.Fatalf("missing %s", start)
		}
		j := strings.Index(page[i:], end)
		if j < 0 {
			t.Fatalf("missing %s", end)
		}
		return page[i : i+j]
	}
	script := `const assert = require('node:assert/strict');
 const elements = {};
 function element(id) {
  return elements[id] ||= {value:'', dataset:{}, children:[], disabled:false,
   classList:{hidden:false, add(){this.hidden=true}, remove(){this.hidden=false}},
   setAttribute(){}, appendChild(child){this.children.push(child)},
   set innerHTML(value){this.children=[]}};
 }
 const document = {getElementById:element, querySelector:element, createElement:()=>({})};
 function isOpenAICompatibleProvider(provider) {return provider.startsWith('openai_compatible')}
 function modelOptionsForProvider() {return []}
 ` + extract("var reasoningEffortOptions =", "var builtInModelOptions") +
		extract("function openAICompatiblePresetForProvider(", "function isOpenAICompatibleProvider(") +
		extract("function gigaChat4Option(", "function preferredReasoningEffort(") +
		extract("function preferredReasoningEffort(", "function setReasoningEffortOptions(")
	start := strings.Index(page, "function setReasoningEffortOptions(")
	end := strings.Index(page[start+len("function"):], "function ")
	if end < 0 {
		t.Fatal("missing next function")
	}
	script += page[start : start+len("function")+end]
	script += extract("function contextLimitDefaults()", "function updateContextLimitInputs(")
	script += `
 for (const provider of ['openai_compatible', 'openai_compatible_vllm', 'openai_compatible_sglang']) {
  for (const model of ['ai-sage/GigaChat4-37B-A4B','ai-sage/GigaChat4-708B-A41B']) {
   setReasoningEffortOptions(provider,model,'');
   const select=element('model_reasoning_effort');
   assert.deepEqual(select.children.map(x=>[x.value,x.textContent]), [['instant','Instant'],['reasoning','Reasoning']]);
   assert.equal(select.value,'reasoning');
   assert.equal(select.disabled,false);
   setReasoningEffortOptions(provider,model,'instant');
   assert.equal(select.value,'instant');
   element('model_provider').value=provider;
   element('model_id').value=model;
   assert.deepEqual(contextLimitDefaults(),{context:1048576,output:16384});
   assert.equal(selectedModelOption(provider,model).max_output_tokens,undefined);
  }
  for (const model of ['local-model','custom-gigachat','GigaChat4-37B-A4B','ai-sage/GigaChat4-other']) {
   setReasoningEffortOptions(provider,model,'instant');
   assert.equal(element('model_reasoning_effort').disabled,true);
   assert.equal(gigaChat4Option(provider,model),null);
  }
 }
 assert.equal(gigaChat4Option('openai','ai-sage/GigaChat4-37B-A4B'),null);
 `
	if out, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("UI assertions: %v\n%s", err, out)
	}
}
