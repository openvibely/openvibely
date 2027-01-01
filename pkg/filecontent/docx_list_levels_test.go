package filecontent

import (
	"strings"
	"testing"
)

func TestDocxMultiLevelListMarkers(t *testing.T) {
	d, _, err := DocxPreview("outline.docx", officeFixture(t, map[string]string{
		"word/numbering.xml": `<numbering><abstractNum abstractNumId="0"><lvl ilvl="0"><numFmt val="decimal"/><lvlText val="%1."/></lvl><lvl ilvl="1"><numFmt val="decimal"/><lvlText val="%1.%2."/></lvl></abstractNum><num numId="1"><abstractNumId val="0"/></num></numbering>`,
		"word/document.xml": `<document>` +
			`<p><pPr><numPr><ilvl val="0"/><numId val="1"/></numPr></pPr><r><t>Setup</t></r></p>` +
			`<p><pPr><numPr><ilvl val="1"/><numId val="1"/></numPr></pPr><r><t>Install</t></r></p>` +
			`<p><pPr><numPr><ilvl val="1"/><numId val="1"/></numPr></pPr><r><t>Configure</t></r></p>` +
			`<p><pPr><numPr><ilvl val="0"/><numId val="1"/></numPr></pPr><r><t>Deploy</t></r></p>` +
			`<p><pPr><numPr><ilvl val="1"/><numId val="1"/></numPr></pPr><r><t>Build</t></r></p>` +
			`</document>`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"1.", "1.1.", "1.2.", "2.", "2.1."}
	if len(d.Blocks) != len(want) {
		t.Fatalf("got %d blocks, want %d", len(d.Blocks), len(want))
	}
	for i, marker := range want {
		if d.Blocks[i].ListMarker != marker {
			t.Fatalf("block %d: got marker %q, want %q", i, d.Blocks[i].ListMarker, marker)
		}
	}
}

func docxListMarkersFor(t *testing.T, numbering string, items []string) []string {
	t.Helper()
	var doc strings.Builder
	doc.WriteString(`<document>`)
	for _, ilvl := range items {
		doc.WriteString(`<p><pPr><numPr><ilvl val="` + ilvl + `"/><numId val="1"/></numPr></pPr><r><t>Item</t></r></p>`)
	}
	doc.WriteString(`</document>`)
	d, _, err := DocxPreview("list.docx", officeFixture(t, map[string]string{
		"word/numbering.xml": numbering,
		"word/document.xml":  doc.String(),
	}))
	if err != nil {
		t.Fatal(err)
	}
	markers := make([]string, 0, len(d.Blocks))
	for _, block := range d.Blocks {
		markers = append(markers, block.ListMarker)
	}
	return markers
}

func checkDocxMarkers(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d markers %q, want %d %q", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("item %d: got marker %q, want %q (all: %q)", i, got[i], want[i], got)
		}
	}
}

func TestDocxThreeLevelListRestartsDeeperLevels(t *testing.T) {
	numbering := `<numbering><abstractNum abstractNumId="0">` +
		`<lvl ilvl="0"><numFmt val="decimal"/><lvlText val="%1."/></lvl>` +
		`<lvl ilvl="1"><numFmt val="decimal"/><lvlText val="%1.%2."/></lvl>` +
		`<lvl ilvl="2"><numFmt val="decimal"/><lvlText val="%1.%2.%3."/></lvl>` +
		`</abstractNum><num numId="1"><abstractNumId val="0"/></num></numbering>`
	got := docxListMarkersFor(t, numbering, []string{"0", "1", "2", "2", "1", "2", "0", "1", "2"})
	checkDocxMarkers(t, got, []string{"1.", "1.1.", "1.1.1.", "1.1.2.", "1.2.", "1.2.1.", "2.", "2.1.", "2.1.1."})
}

func TestDocxMixedFormatListMarkers(t *testing.T) {
	numbering := `<numbering><abstractNum abstractNumId="0">` +
		`<lvl ilvl="0"><numFmt val="upperRoman"/><lvlText val="%1"/></lvl>` +
		`<lvl ilvl="1"><numFmt val="decimal"/><lvlText val="%1.%2"/></lvl>` +
		`</abstractNum><num numId="1"><abstractNumId val="0"/></num></numbering>`
	got := docxListMarkersFor(t, numbering, []string{"0", "1", "1", "0", "1"})
	checkDocxMarkers(t, got, []string{"I", "I.1", "I.2", "II", "II.1"})
}

func TestDocxStartOverrideListMarkers(t *testing.T) {
	numbering := `<numbering><abstractNum abstractNumId="0">` +
		`<lvl ilvl="0"><start val="3"/><numFmt val="decimal"/><lvlText val="%1."/></lvl>` +
		`<lvl ilvl="1"><numFmt val="decimal"/><lvlText val="%1.%2."/></lvl>` +
		`</abstractNum><num numId="1"><abstractNumId val="0"/></num></numbering>`
	got := docxListMarkersFor(t, numbering, []string{"0", "1", "0", "1"})
	checkDocxMarkers(t, got, []string{"3.", "3.1.", "4.", "4.1."})
}

func TestDocxZeroLevelRestartKeepsChildNumbering(t *testing.T) {
	numbering := `<numbering><abstractNum abstractNumId="0">` +
		`<lvl ilvl="0"><numFmt val="decimal"/><lvlText val="%1."/></lvl>` +
		`<lvl ilvl="1"><numFmt val="decimal"/><lvlRestart val="0"/><lvlText val="%1.%2."/></lvl>` +
		`</abstractNum><num numId="1"><abstractNumId val="0"/></num></numbering>`
	got := docxListMarkersFor(t, numbering, []string{"0", "1", "1", "0", "1"})
	checkDocxMarkers(t, got, []string{"1.", "1.1.", "1.2.", "2.", "2.3."})
}

func TestDocxExplicitZeroBasedListMarkers(t *testing.T) {
	tests := []struct {
		name     string
		start    string
		format   string
		override string
		want     []string
	}{
		{name: "zero start", start: "0", format: "decimal", want: []string{"0.", "1.", "2."}},
		{name: "zero override", start: "5", format: "decimal", override: `<lvlOverride ilvl="0"><startOverride val="0"/></lvlOverride>`, want: []string{"0.", "1.", "2."}},
		{name: "zero nested level", start: "5", format: "decimal", override: `<lvlOverride ilvl="0"><lvl ilvl="0"><start val="0"/></lvl></lvlOverride>`, want: []string{"0.", "1.", "2."}},
		{name: "positive start", start: "5", format: "decimal", want: []string{"5.", "6.", "7."}},
		{name: "positive override", start: "5", format: "decimal", override: `<lvlOverride ilvl="0"><startOverride val="2"/></lvlOverride>`, want: []string{"2.", "3.", "4."}},
		{name: "missing start", format: "decimal", want: []string{"1.", "2.", "3."}},
		{name: "invalid start", start: "-1", format: "decimal", want: []string{"1.", "2.", "3."}},
		{name: "out of range override", start: "5", format: "decimal", override: `<lvlOverride ilvl="0"><startOverride val="1000001"/></lvlOverride>`, want: []string{"5.", "6.", "7."}},
		{name: "zero alphabetic start", start: "0", format: "upperLetter", want: []string{"A.", "B.", "C."}},
		{name: "zero Roman override", start: "5", format: "upperRoman", override: `<lvlOverride ilvl="0"><startOverride val="0"/></lvlOverride>`, want: []string{"V.", "VI.", "VII."}},
		{name: "zero decimal changes to Roman", start: "0", format: "decimal", override: `<lvlOverride ilvl="0"><lvl ilvl="0"><numFmt val="upperRoman"/></lvl></lvlOverride>`, want: []string{"I.", "II.", "III."}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			start := ""
			if tc.start != "" {
				start = `<start val="` + tc.start + `"/>`
			}
			numbering := `<numbering><abstractNum abstractNumId="0"><lvl ilvl="0">` + start +
				`<numFmt val="` + tc.format + `"/><lvlText val="%1."/></lvl></abstractNum>` +
				`<num numId="1"><abstractNumId val="0"/>` + tc.override + `</num></numbering>`
			checkDocxMarkers(t, docxListMarkersFor(t, numbering, []string{"0", "0", "0"}), tc.want)
		})
	}
}

func TestDocxZeroBasedParentListMarker(t *testing.T) {
	numbering := `<numbering><abstractNum abstractNumId="0">` +
		`<lvl ilvl="0"><start val="0"/><numFmt val="decimal"/><lvlText val="%1."/></lvl>` +
		`<lvl ilvl="1"><start val="1"/><numFmt val="decimal"/><lvlText val="%1.%2."/></lvl>` +
		`</abstractNum><num numId="1"><abstractNumId val="0"/></num></numbering>`
	checkDocxMarkers(t, docxListMarkersFor(t, numbering, []string{"0", "1", "1", "0", "1"}), []string{"0.", "0.1.", "0.2.", "1.", "1.1."})
	checkDocxMarkers(t, docxListMarkersFor(t, numbering, []string{"1", "1"}), []string{"0.1.", "0.2."})
}
