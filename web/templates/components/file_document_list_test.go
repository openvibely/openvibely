package components

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/pkg/filecontent"
)

func TestFileDocumentTableListMarkers(t *testing.T) {
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	const item = `<p><pPr><numPr><numId val="1"/></numPr></pPr><r><t>`
	const end = `</t></r></p>`
	for name, content := range map[string]string{
		"word/numbering.xml": `<numbering><abstractNum abstractNumId="0"><lvl ilvl="0"><numFmt val="decimal"/><lvlText val="%1."/></lvl></abstractNum><num numId="1"><abstractNumId val="0"/></num></numbering>`,
		"word/document.xml":  `<document><tbl><tr><tc>` + item + "Back up" + end + item + "Restart" + end + `<tbl><tr><tc><p><r><t>Inner</t></r></p></tc></tr></tbl></tc></tr></tbl></document>`,
	} {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	d, _, err := filecontent.DocxPreview("steps.docx", archive.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := FileDocumentTable(d.Blocks[0].Table).Render(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	html := out.String()
	if strings.Count(html, "result-document-list-marker") != 2 || strings.Count(html, "<table ") != 2 || strings.Contains(html, "<br") {
		t.Fatalf("unexpected table: %s", html)
	}
	rest := html
	for _, part := range []string{"<td>", ">1.</span>", "Back up", ">2.</span>", "Restart", "Inner"} {
		_, after, ok := strings.Cut(rest, part)
		if !ok || (part != "<td>" && strings.Count(html, part) != 1) {
			t.Fatalf("expected %q in order in %s", part, html)
		}
		rest = after
	}
}
