package filecontent

import (
	"bytes"
	"strings"
	"testing"
)

func TestDocxInlineTabs(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"same run", `<w:r><w:t>12</w:t><w:tab/><w:t>34</w:t></w:r>`, "12\t34"},
		{"tab only run", `<w:r><w:t>12</w:t></w:r><w:r><w:tab/></w:r><w:r><w:t>34</w:t></w:r>`, "12\t34"},
		{"repeated and edge tabs", `<w:r><w:tab/><w:tab/><w:t>12</w:t><w:tab/><w:tab/><w:t>34</w:t><w:tab/><w:tab/></w:r>`, "\t\t12\t\t34\t\t"},
		{"tab stops only", `<w:pPr><w:tabs><w:tab w:val="left" w:pos="720"/></w:tabs></w:pPr>`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := officeFixture(t, map[string]string{"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p>` + tc.body + `</w:p></w:body></w:document>`})
			original := bytes.Clone(data)
			d, supported, err := DocxPreview("tabs.docx", data)
			if err != nil || !supported {
				t.Fatalf("supported=%v err=%v", supported, err)
			}
			if len(d.Blocks) != 1 || d.Blocks[0].Text() != tc.want {
				t.Fatalf("blocks=%+v, want text %q", d.Blocks, tc.want)
			}
			if !bytes.Equal(data, original) {
				t.Fatal("modified original bytes")
			}
		})
	}
}

func TestDocxTabsInTablesAndNotes(t *testing.T) {
	content := `<w:p><w:r><w:t>12</w:t><w:tab/><w:t>34</w:t></w:r></w:p>`
	d, _, err := DocxPreview("tabs.docx", officeFixture(t, map[string]string{
		"word/document.xml":  `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:tbl><w:tr><w:tc>` + content + `</w:tc></w:tr></w:tbl><w:p><w:r><w:footnoteReference w:id="1"/><w:endnoteReference w:id="2"/></w:r></w:p></w:body></w:document>`,
		"word/footnotes.xml": `<w:footnotes xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:footnote w:id="1">` + content + `</w:footnote></w:footnotes>`,
		"word/endnotes.xml":  `<w:endnotes xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:endnote w:id="2">` + content + `</w:endnote></w:endnotes>`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	cell := d.Blocks[0].Table.Rows[0][0]
	if got := (DocumentBlock{Runs: cell.Runs}).Text(); got != "12\t34" {
		t.Fatalf("cell text=%q", got)
	}
	if len(d.Notes) != 2 {
		t.Fatalf("notes=%+v", d.Notes)
	}
	for _, note := range d.Notes {
		if note.Blocks[0].Text() != "12\t34" {
			t.Fatalf("note=%+v", note)
		}
	}
}

func TestDocxTabsCountTowardTextLimit(t *testing.T) {
	_, _, err := parseDocxPreview(strings.NewReader(`<document><p><r><t>`+strings.Repeat("x", 1<<20)+`</t><tab/></r></p></document>`), nil, nil, nil)
	if err == nil {
		t.Fatal("tab exceeded text limit without error")
	}
}
