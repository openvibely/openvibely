package filecontent

import "testing"

func TestDocxPreviewKeepsCurrentParagraphFormatting(t *testing.T) {
	const level0 = `<numPr><ilvl val="0"/><numId val="1"/></numPr>`
	const level1 = `<numPr><ilvl val="1"/><numId val="1"/></numPr>`
	const heading = `<pStyle val="Heading1"/>`
	const normal = `<pStyle val="Normal"/>`
	data := officeFixture(t, map[string]string{
		"word/numbering.xml": `<numbering><abstractNum abstractNumId="0"><lvl ilvl="0"><numFmt val="decimal"/><lvlText val="%1."/></lvl><lvl ilvl="1"><numFmt val="decimal"/><lvlText val="%1.%2."/></lvl></abstractNum><num numId="1"><abstractNumId val="0"/></num></numbering>`,
		"word/document.xml": `<document><body>
			<p><pPr>` + level0 + `</pPr><r><t>First</t></r></p>
			<p><pPr>` + level1 + `<pPrChange><pPr>` + level0 + `</pPr></pPrChange></pPr><r><t>Nested</t></r></p>
			<p><pPr>` + normal + `<jc val="left"/><pPrChange><pPr>` + heading + level0 + `<ind left="720"/><jc val="center"/></pPr></pPrChange></pPr><r><t>Plain</t></r></p>
			<p><pPr>` + heading + `<pPrChange><pPr>` + normal + `</pPr></pPrChange></pPr><r><t>Title</t></r></p>
			<p><pPr><jc val="right"/><pPrChange><pPr/></pPrChange></pPr><r><t>After</t></r></p>
		</body></document>`,
	})
	d, ok, err := DocxPreview("paragraphs.docx", data)
	if err != nil || !ok || len(d.Blocks) != 5 {
		t.Fatalf("preview: ok=%v err=%v blocks=%d", ok, err, len(d.Blocks))
	}
	if b := d.Blocks[1]; b.ListLevel != 1 || b.ListMarker != "1.1." {
		t.Errorf("lost current list level: %+v", b)
	}
	if b := d.Blocks[2]; b.Kind != "paragraph" || b.List || b.ListMarker != "" || b.IndentStart != 0 || b.Alignment != "left" || b.Text() != "Plain" {
		t.Errorf("old paragraph properties leaked: %+v", b)
	}
	if b := d.Blocks[3]; b.Kind != "heading1" || b.Text() != "Title" {
		t.Errorf("lost current heading: %+v", b)
	}
	if b := d.Blocks[4]; b.Alignment != "right" || b.Text() != "After" {
		t.Errorf("unexpected following paragraph: %+v", b)
	}
}

func TestDocxPreviewIgnoresRowAndNoteHistory(t *testing.T) {
	const history = `<pPrChange><pPr><pStyle val="Heading1"/></pPr></pPrChange>`
	data := officeFixture(t, map[string]string{
		"word/document.xml": `<document><body><tbl>
			<tr><trPr><trPrChange><trPr><tblHeader/></trPr></trPrChange></trPr>
			<tc><p><pPr>` + history + `</pPr><r><t>Cell</t></r></p></tc></tr>
			<tr><tc><p><r><t>Next</t></r></p></tc></tr>
		</tbl><p><r><footnoteReference id="1"/></r></p></body></document>`,
		"word/footnotes.xml": `<footnotes><footnote id="1"><p><pPr>` + history + `</pPr><r><t>Note</t></r></p></footnote></footnotes>`,
	})
	d, ok, err := DocxPreview("rows.docx", data)
	if err != nil || !ok || len(d.Blocks) != 2 || d.Blocks[0].Table == nil || len(d.Notes) != 1 {
		t.Fatalf("preview: ok=%v err=%v document=%+v", ok, err, d)
	}
	table := d.Blocks[0].Table
	if table.HeaderRows != 0 || len(table.Rows) != 2 {
		t.Errorf("unexpected rows: %+v", table)
	} else {
		for i, text := range []string{"Cell", "Next"} {
			row := table.Rows[i]
			if len(row) != 1 || row[0].Header || len(row[0].Runs) != 1 || row[0].Runs[0].Text != text {
				t.Errorf("unexpected row %d: %+v", i, row)
			}
		}
	}
	if blocks := d.Notes[0].Blocks; len(blocks) != 1 || blocks[0].Kind != "paragraph" || blocks[0].Text() != "Note" {
		t.Errorf("unexpected footnote: %+v", blocks)
	}
}
