package filecontent

import (
	"strings"
	"testing"
)

func TestDocxNotesResolveInReferenceOrder(t *testing.T) {
	data := officeFixture(t, map[string]string{
		"word/document.xml":             `<document><p><r><t>Text</t><endnoteReference id="9"/><footnoteReference id="2"/><endnoteReference id="9"/><footnoteReference id="404"/></r></p></document>`,
		"word/endnotes.xml":             `<endnotes><endnote id="9"><p><r><rPr><b/></rPr><t>End note</t></r></p></endnote></endnotes>`,
		"word/footnotes.xml":            `<footnotes><footnote id="0" type="separator"><p><r><t>Separator</t></r></p></footnote><footnote id="3"><p><r><t>Unused</t></r></p></footnote><footnote id="2"><p><hyperlink id="link"><r><t>Foot note</t></r></hyperlink></p></footnote></footnotes>`,
		"word/_rels/footnotes.xml.rels": `<Relationships><Relationship Id="link" Type="x/hyperlink" Target="https://example.com/source"/></Relationships>`,
	})
	d, _, err := DocxPreview("notes.docx", data)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Notes) != 3 || d.Notes[0].Blocks[0].Text() != "End note" || !d.Notes[0].Blocks[0].Runs[0].Bold || d.Notes[1].Blocks[0].Runs[0].Link != "https://example.com/source" {
		t.Fatalf("notes lost formatting or source: %+v", d.Notes)
	}
	r := d.Blocks[0].Runs
	if len(r) != 5 || r[1].NoteNumber != 1 || r[2].NoteNumber != 2 || r[3].NoteNumber != 3 || r[1].NoteReference == r[3].NoteReference || r[4].Text != "[Missing note]" {
		t.Fatalf("bad references: %+v", r)
	}
	if d.Notes[0].Reference != r[1].NoteReference {
		t.Fatal("backlink is not the first reference")
	}
}
func TestDocxNotesRejectMalformedAndOversizedParts(t *testing.T) {
	for _, notes := range []string{`<footnotes><footnote>`, strings.Repeat("x", (2<<20)+1), `<footnotes><footnote id="1"/><footnote id="1"/></footnotes>`} {
		_, _, err := DocxPreview("notes.docx", officeFixture(t, map[string]string{"word/document.xml": `<document/>`, "word/footnotes.xml": notes}))
		if err == nil {
			t.Fatal("accepted invalid note part")
		}
	}
}

func TestDocxRepeatedNotesBoundOutput(t *testing.T) {
	for _, fixture := range []struct {
		refs int
		text string
	}{{1001, "small"}, {100, strings.Repeat("x", 30000)}} {
		_, _, err := DocxPreview("notes.docx", officeFixture(t, map[string]string{
			"word/document.xml":  "<document><p><r>" + strings.Repeat(`<footnoteReference id="1"/>`, fixture.refs) + "</r></p></document>",
			"word/footnotes.xml": `<footnotes><footnote id="1"><p><r><t>` + fixture.text + `</t></r></p></footnote></footnotes>`,
		}))
		if err == nil {
			t.Fatal("unbounded repeated note output")
		}
	}
}

func TestDocxBodyAndNoteRelationshipParity(t *testing.T) {
	const link = `<hyperlink id="link"><r><t>source</t></r></hyperlink>`
	const relationships = `<Relationships><Relationship Id="link" Type="x/hyperlink" Target="https://example.com/source"/><Relationship Id="image" Type="x/image" Target="media/duplicate.png"/></Relationships>`
	data := docxFixtureWithEntries(t,
		docxBenchmarkEntry{name: "word/document.xml", data: []byte(`<document><p>` + link + `<r><footnoteReference id="1"/><endnoteReference id="1"/></r></p></document>`)},
		docxBenchmarkEntry{name: "word/footnotes.xml", data: []byte(`<footnotes><footnote id="1"><p>` + link + `<r><drawing><blip embed="image"/></drawing></r></p></footnote></footnotes>`)},
		docxBenchmarkEntry{name: "word/endnotes.xml", data: []byte(`<endnotes><endnote id="1"><p>` + link + `<r><drawing><blip embed="image"/></drawing></r></p></endnote></endnotes>`)},
		docxBenchmarkEntry{name: "word/_rels/document.xml.rels", data: []byte(`<Relationships><Relationship Id="link" Type="x/hyperlink" Target="https://example.com/source"/></Relationships>`)},
		docxBenchmarkEntry{name: "word/_rels/footnotes.xml.rels", data: []byte(relationships)},
		docxBenchmarkEntry{name: "word/_rels/endnotes.xml.rels", data: []byte(relationships)},
		// Loading these note image targets would fail as ambiguous.
		docxBenchmarkEntry{name: "word/media/duplicate.png", data: benchmarkPNG},
		docxBenchmarkEntry{name: "word/media/duplicate.png", data: benchmarkPNG},
	)
	preview, _, err := DocxPreview("notes.docx", data)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Notes) != 2 {
		t.Fatalf("notes = %+v", preview.Notes)
	}
	for _, blocks := range [][]DocumentBlock{preview.Blocks, preview.Notes[0].Blocks, preview.Notes[1].Blocks} {
		if blocks[0].Runs[0].Link != "https://example.com/source" {
			t.Fatalf("source link lost: %+v", blocks)
		}
		for _, block := range blocks {
			for _, run := range block.Runs {
				if run.ImageDataURI != "" {
					t.Fatal("loaded note image")
				}
			}
		}
	}
}
