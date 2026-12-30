package filecontent

import "testing"

func TestDocxListInTableCell(t *testing.T) {
	const numbering = `<numbering><abstractNum abstractNumId="0"><lvl ilvl="0"><numFmt val="decimal"/><lvlText val="%1."/></lvl><lvl ilvl="1"><numFmt val="bullet"/><lvlText val="•"/></lvl></abstractNum><num numId="1"><abstractNumId val="0"/></num></numbering>`
	const steps = `<p><pPr><numPr><numId val="1"/></numPr></pPr><r><t>Back up</t></r></p>` +
		`<p><pPr><numPr><numId val="1"/></numPr></pPr><r><t>Restart</t></r></p>`
	const bullet = `<p><pPr><numPr><ilvl val="1"/><numId val="1"/></numPr></pPr><r><t>Verify</t></r></p>`
	const plain = `<p><r><t>Plain</t></r></p>`
	const nested = `<tbl><tr><tc>` + plain + `</tc></tr></tbl>`
	parse := func(body string) []DocumentBlock {
		t.Helper()
		d, _, err := DocxPreview("steps.docx", officeFixture(t, map[string]string{
			"word/numbering.xml": numbering,
			"word/document.xml":  `<document>` + body + `</document>`,
		}))
		if err != nil {
			t.Fatal(err)
		}
		return d.Blocks
	}
	control := parse(steps)
	cells := parse(`<tbl><tr><tc>` + steps + `</tc><tc>` + plain + `</tc></tr></tbl>`)[0].Table.Rows[0]
	items := cells[0].Blocks
	if len(items) != 2 || len(cells[0].Runs) != 0 {
		t.Fatalf("list cell: %+v", cells[0])
	}
	for i, want := range []string{"1.", "2."} {
		if items[i].ListMarker != want || items[i].ListMarker != control[i].ListMarker || !items[i].ListOrdered || items[i].Text() != control[i].Text() {
			t.Fatalf("item %d: %+v", i, items[i])
		}
	}
	if len(cells[1].Blocks) != 0 || len(cells[1].Runs) != 1 || cells[1].Runs[0].Text != "Plain" {
		t.Fatalf("plain cell: %+v", cells[1])
	}

	mixed := parse(`<tbl><tr><tc><p><r><t>Before</t></r></p>` + steps + bullet + nested + bullet + `<p><r><t>After</t></r></p></tc></tr></tbl>`)[0].Table.Rows[0][0]
	blocks := mixed.Blocks
	if len(mixed.Runs) != 0 || len(blocks) != 7 || blocks[4].Table == nil {
		t.Fatalf("mixed cell: %+v", mixed)
	}
	for i, want := range []string{"Before", "Back up", "Restart", "Verify", "", "Verify", "After"} {
		if blocks[i].Text() != want {
			t.Fatalf("block %d: got %q, want %q", i, blocks[i].Text(), want)
		}
	}
	for _, i := range []int{3, 5} {
		if blocks[i].ListMarker != "•" || blocks[i].ListLevel != 1 || blocks[i].ListOrdered {
			t.Fatalf("bullet %d: %+v", i, blocks[i])
		}
	}
}
