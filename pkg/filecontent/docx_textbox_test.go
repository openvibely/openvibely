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

func TestDocxTextBoxPreservesListNumbering(t *testing.T) {
	const numPr = `<pPr><numPr><numId val="1"/></numPr></pPr>`
	for _, tc := range []struct{ name, properties, marker string }{
		{"plain", "", ""},
		{"same list ID", numPr, "1."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `<document><body><p>` + numPr + `<r><t>First</t></r></p>` +
				`<p>` + numPr + `<r><t>Second</t><pict><shape><textbox><txbxContent>` +
				`<p>` + tc.properties + `<r><t>Note</t></r></p>` +
				`</txbxContent></textbox></shape></pict></r></p>` +
				`<p>` + numPr + `<r><t>Third</t></r></p></body></document>`
			d, _, err := DocxPreview("lists.docx", officeFixture(t, map[string]string{
				"word/document.xml":  body,
				"word/numbering.xml": `<numbering><abstractNum abstractNumId="0"><lvl ilvl="0"><start val="1"/><numFmt val="decimal"/><lvlText val="%1."/></lvl></abstractNum><num numId="1"><abstractNumId val="0"/></num></numbering>`,
			}))
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"First": "1.", "Second": "2.", "Third": "3.", "Note": tc.marker}
			if len(d.Blocks) != len(want) {
				t.Fatalf("got %d blocks", len(d.Blocks))
			}
			for _, b := range d.Blocks {
				if len(b.Runs) != 1 {
					t.Fatalf("unexpected block: %+v", b)
				}
				text := b.Runs[0].Text
				if marker, ok := want[text]; !ok || b.ListMarker != marker {
					t.Errorf("%q: got marker %q, want %q", text, b.ListMarker, marker)
				}
				delete(want, text)
			}
		})
	}
}

func TestDocxTextBoxPreservesStrongStyle(t *testing.T) {
	body := `<document><body><p><r><rPr><rStyle val="named-bold"/></rPr><t>Before</t>` +
		`<pict><shape><textbox><txbxContent><p><r><t>Note</t></r></p></txbxContent></textbox></shape></pict>` +
		`<t>After</t></r></p></body></document>`
	d, _, err := DocxPreview("strong.docx", officeFixture(t, map[string]string{
		"word/document.xml": body,
		"word/styles.xml":   `<styles><style type="character" styleId="named-bold"><name val="Strong"/></style></styles>`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"Before": true, "Note": false, "After": true}
	for _, block := range d.Blocks {
		for _, run := range block.Runs {
			if bold, ok := want[run.Text]; !ok || run.Bold != bold {
				t.Errorf("unexpected run %q with bold=%t", run.Text, run.Bold)
			}
			delete(want, run.Text)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing runs: %v", want)
	}
}

func TestDocxTextBoxAlternateContent(t *testing.T) {
	box := func(text string) string {
		return `<w:txbxContent><w:p><w:r><w:t>` + text + `</w:t></w:r></w:p></w:txbxContent>`
	}
	for _, tc := range []struct{ name, requires, fallback, want string }{
		{"duplicate", "wps", "Note", "Note"},
		{"alternate prefix", "shape", "Legacy", "Note"},
		{"unsupported requirement", "wps other", "Legacy", "Legacy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:mc="http://schemas.openxmlformats.org/markup-compatibility/2006" xmlns:wps="http://schemas.microsoft.com/office/word/2010/wordprocessingShape" xmlns:other="urn:unknown">` +
				`<w:body><w:p><w:r><w:t>Before</w:t><mc:AlternateContent>` +
				`<mc:Choice Requires="other">` + box("Unsupported") + `</mc:Choice>` +
				`<mc:Choice xmlns:shape="http://schemas.microsoft.com/office/word/2010/wordprocessingShape" Requires="` + tc.requires + `"><w:drawing><wps:txbx>` + box("Note") + `</wps:txbx></w:drawing></mc:Choice>` +
				`<mc:Fallback><w:pict>` + box(tc.fallback) + `</w:pict></mc:Fallback>` +
				`</mc:AlternateContent><w:t>After</w:t></w:r></w:p></w:body></w:document>`
			d, _, err := DocxPreview("alternate.docx", officeFixture(t, map[string]string{"word/document.xml": body}))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, block := range d.Blocks {
				for _, run := range block.Runs {
					got = append(got, run.Text)
				}
			}
			if strings.Join(got, "|") != tc.want+"|Before|After" {
				t.Fatalf("unexpected runs: %q", got)
			}
		})
	}
}

func TestDocxChoiceWithoutFallback(t *testing.T) {
	const text = `<w:r><w:t>Important</w:t></w:r>`
	const transitional = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
	for _, tc := range []struct{ name, wordNS, requires, content string }{
		{"w", transitional, "w", text},
		{"strict", "http://purl.oclc.org/ooxml/wordprocessingml/main", "w", text},
		{"wpg", transitional, "wpg", `<w:r><w:drawing><wpg:wgp><wps:wsp><wps:txbx><w:txbxContent><w:p>` + text +
			`</w:p></w:txbxContent></wps:txbx></wps:wsp></wpg:wgp></w:drawing></w:r>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `<w:document xmlns:w="` + tc.wordNS + `"
				xmlns:mc="http://schemas.openxmlformats.org/markup-compatibility/2006"
				xmlns:wpg="http://schemas.microsoft.com/office/word/2010/wordprocessingGroup"
				xmlns:wps="http://schemas.microsoft.com/office/word/2010/wordprocessingShape">` +
				`<w:body><w:p><w:r><w:t>Before</w:t></w:r><mc:AlternateContent>` +
				`<mc:Choice Requires="` + tc.requires + `">` + tc.content + `</mc:Choice>` +
				`</mc:AlternateContent><w:r><w:t>After</w:t></w:r></w:p></w:body></w:document>`
			d, _, err := DocxPreview("choice.docx", officeFixture(t, map[string]string{"word/document.xml": body}))
			if err != nil {
				t.Fatal(err)
			}
			var runs []string
			for _, block := range d.Blocks {
				for _, run := range block.Runs {
					runs = append(runs, run.Text)
				}
			}
			if got := strings.Join(runs, "|"); got != "Before|Important|After" && got != "Important|Before|After" {
				t.Fatalf("unexpected runs: %q", got)
			}
		})
	}
}
