package components

import (
	"bytes"
	"context"
	"html"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestPendingInputPreviewPreservesOriginal(t *testing.T) {
	for _, prefix := range []string{"", "> Quoted context\n> Login page\n\n"} {
		message := prefix + "first\u2028second\u2029third"
		inputs := []models.ThreadInput{
			{ID: "queued", InputMode: models.ThreadInputModeQueued, Content: message},
			{ID: "steering", InputMode: models.ThreadInputModeSteering, Content: message},
			{ID: "uncertain", InputMode: models.ThreadInputModeSteering, Content: message, ProviderSteeringState: "accepted_ambiguous"},
		}
		var buf bytes.Buffer
		if err := ChatComposerQueuedInputRows(inputs, func(models.ThreadInput) string { return "/steer" }).Render(context.Background(), &buf); err != nil {
			t.Fatal(err)
		}
		markup := buf.String()
		if strings.Count(markup, ">first second third</div>") != 3 {
			t.Fatal("all pending previews must normalize Unicode separators")
		}
		if strings.Count(markup, `data-pending-input-original="`+html.EscapeString(message)+`"`) != 2 {
			t.Fatal("editable previews must preserve exact original text for composer history")
		}
	}
}

func TestPendingInputPreviewLiveUpdates(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	source, err := os.ReadFile("../layout/base.templ")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	start := strings.Index(text, "window.setPendingInputPreview = function")
	end := strings.Index(text[start:], "window.editPendingThreadInput =")
	script := `const assert = require('node:assert/strict'); const window = {};
` + text[start:start+end] + `
const preview = {setAttribute(name,value){this[name]=value}};
for (const message of ['first\u2028second\u2029third', 'edited\u2029message', '<b>plain</b>\nnext']) {
 window.setPendingInputPreview(preview, message);
 assert.equal(preview['data-pending-input-original'],message);
 assert.equal(preview.textContent,message.replace(/[\u2028\u2029]/g,' '));
}
const quote = '> Quoted context\n> First line\n> \n> Last line';
for (const instruction of ['Explain this', 'first\u2028second\u2029third', 'Edited instruction\n\nKeep this too']) {
 const message = quote + '\n\n' + instruction;
 window.setPendingInputPreview(preview, message);
 assert.equal(preview['data-pending-input-original'], message);
 assert.equal(preview.textContent, instruction.replace(/[\u2028\u2029]/g,' '));
}
for (const message of [quote, 'Intro\n' + quote + '\n\nExplain', '> Quoted context\nplain\n\nExplain']) {
 window.setPendingInputPreview(preview, message);
 assert.equal(preview.textContent, message);
}
window.setPendingInputPreview(preview, 'first\u2028second\u2029third');
assert.equal(preview.textContent,'first second third');
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
}
