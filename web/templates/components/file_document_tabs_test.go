package components

import (
	"archive/zip"
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/pkg/filecontent"
)

func TestFileDocumentRunsDocxTabs(t *testing.T) {
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	parts := map[string]string{
		"word/document.xml":            `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><w:body><w:p><w:hyperlink r:id="link"><w:r><w:rPr><w:b/></w:rPr><w:tab/><w:t>12&lt;&amp;</w:t><w:tab/><w:tab/><w:t>34</w:t><w:tab/></w:r></w:hyperlink><w:r><w:rPr><w:i/></w:rPr><w:tab/></w:r><w:r><w:t>End</w:t></w:r></w:p></w:body></w:document>`,
		"word/_rels/document.xml.rels": `<Relationships><Relationship Id="link" Type="x/hyperlink" Target="https://example.com/"/></Relationships>`,
	}
	for name, content := range parts {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	d, _, err := filecontent.DocxPreview("tabs.docx", archive.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	runs := d.Blocks[0].Runs
	if got := d.Blocks[0].Text(); got != "\t12<&\t\t34\t\tEnd" {
		t.Fatalf("text=%q", got)
	}
	if len(runs) != 8 {
		t.Fatalf("runs=%+v", runs)
	}
	for _, run := range runs[:6] {
		if !run.Bold || run.Link != "https://example.com/" {
			t.Fatalf("lost link/formatting: %+v", run)
		}
	}
	if !runs[6].Italic || runs[6].Bold || runs[6].Link != "" || runs[7].Italic || runs[7].Link != "" {
		t.Fatalf("formatting leaked: %+v", runs[6:])
	}
	var html bytes.Buffer
	if err := FileDocumentRuns(runs).Render(context.Background(), &html); err != nil {
		t.Fatal(err)
	}
	gap := strings.Repeat("\u00a0", 4)
	linked := func(text string) string {
		return `<a href="https://example.com/" target="_blank" rel="noopener"><span class="doc-run doc-run-bold">` + text + `</span></a>`
	}
	want := linked(gap) + linked("12&lt;&amp;") + linked(gap) + linked(gap) + linked("34") + linked(gap) + `<span class="doc-run doc-run-italic">` + gap + `</span><span class="doc-run">End</span>`
	if html.String() != want {
		t.Fatalf("HTML=%q\nwant=%q", html.String(), want)
	}
}
