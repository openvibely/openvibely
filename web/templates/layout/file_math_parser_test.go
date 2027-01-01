package layout

import (
	"os/exec"
	"path/filepath"
	"testing"
)

func TestFileMathParserBlockMathToleratesTrailingWhitespaceAfterCloser(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available")
	}
	script := `
const root = process.argv[1];
global.window = global;
global.marked = require(root + '/web/static/dist/vendor/marked.min.js');
require(root + '/web/static/dist/file-math-parser.js');
for (const gap of ['  ', '\t', '']) {
  const md = '$$x$$' + gap + '\n\nImportant **details**\n\n$$y$$';
  const html = marked.parse(md);
  const tex = [...html.matchAll(/data-math-tex="([^"]*)"/g)].map(m => m[1]);
  if (tex.length !== 2 || tex[0] !== 'x' || tex[1] !== 'y') {
    throw new Error('gap ' + JSON.stringify(gap) + ' got tex ' + JSON.stringify(tex));
  }
  if (!html.includes('<strong>details</strong>')) {
    throw new Error('gap ' + JSON.stringify(gap) + ' lost paragraph formatting');
  }
}
const bracket = '\\[x\\]  \n\nNote\n\n\\[y\\]';
const bracketHTML = marked.parse(bracket);
const bracketTex = [...bracketHTML.matchAll(/data-math-tex="([^"]*)"/g)].map(m => m[1]);
if (bracketTex.length !== 2 || bracketTex[0] !== 'x' || bracketTex[1] !== 'y') {
  throw new Error('bracket delimiters merged: ' + JSON.stringify(bracketTex));
}
`
	if output, err := exec.Command(node, "-e", script, root).CombinedOutput(); err != nil {
		t.Fatalf("file math parser regression failed: %v\n%s", err, output)
	}
}