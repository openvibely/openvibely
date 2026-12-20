package filecontent

import (
	"strings"
	"testing"
)

func TestDocxTextBoxDoesNotDropParagraphSuffix(t *testing.T) {
	body := `<document><w:body>` +
		`<w:p><w:r><w:t>Approved</w:t></w:r>` +
		`<w:r><w:pict><v:shape><v:textbox><w:txbxContent><w:p><w:r><w:t>Note</w:t></w:r></w:p></w:txbxContent></v:textbox></v:shape></w:pict></w:r>` +
		`<w:r><w:t xml:space="preserve"> only for testing</w:t></w:r></w:p>` +
		`<w:p><w:r><w:t>Next paragraph</w:t></w:r></w:p>` +
		`</w:body></document>`
	d, _, err := DocxPreview("textbox.docx", officeFixture(t, map[string]string{"word/document.xml": body}))
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, b := range d.Blocks {
		var sb strings.Builder
		for _, r := range b.Runs {
			sb.WriteString(r.Text)
		}
		texts = append(texts, sb.String())
	}
	got := strings.Join(texts, "|")
	if got != "Note|Approved only for testing|Next paragraph" && got != "Approved only for testing|Note|Next paragraph" {
		t.Fatalf("text box altered body text: %q", got)
	}
}
