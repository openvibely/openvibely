package filecontent

import (
	"archive/zip"
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestDocxOptionalParts(t *testing.T) {
	for _, part := range []struct {
		name, valid, limitError, xmlError string
		limit                             int
	}{
		{"numbering", `<numbering/>`, "Office numbering exceeds preview limit", "Could not read Office numbering XML", 1 << 20},
		{"footnotes", `<footnotes/>`, "Office notes exceed preview limit", "Could not read Office notes", 2 << 20},
		{"endnotes", `<endnotes/>`, "Office notes exceed preview limit", "Could not read Office notes", 2 << 20},
	} {
		t.Run(part.name, func(t *testing.T) {
			for _, scenario := range []struct {
				name, content, wantError string
				copies                   int
				corrupt                  bool
			}{
				{"valid", part.valid, "", 1, false},
				{"missing", "", "", 0, false},
				{"duplicate", part.valid, part.limitError, 2, false},
				{"at limit", part.valid + strings.Repeat(" ", part.limit-len(part.valid)), "", 1, false},
				{"oversized", strings.Repeat("x", part.limit+1), part.limitError, 1, false},
				{"malformed", "<" + part.name + ">", part.xmlError, 1, false},
				{"read failure", part.valid, "", 1, true},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					var buf bytes.Buffer
					w := zip.NewWriter(&buf)
					for i := 0; i < scenario.copies; i++ {
						entry, err := w.CreateHeader(&zip.FileHeader{Name: "word/" + part.name + ".xml", Method: zip.Store})
						if err != nil {
							t.Fatal(err)
						}
						if _, err := entry.Write([]byte(scenario.content)); err != nil {
							t.Fatal(err)
						}
					}
					if err := w.Close(); err != nil {
						t.Fatal(err)
					}
					data := buf.Bytes()
					z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
					if err != nil {
						t.Fatal(err)
					}
					if scenario.corrupt {
						offset, err := z.File[0].DataOffset()
						if err != nil {
							t.Fatal(err)
						}
						data[offset] ^= 1 // Keep ZIP metadata intact but invalidate the content checksum.
					}
					if part.name == "numbering" {
						_, err = docxNumberingDefinitions(z)
					} else {
						_, err = docxNotes(z, nil, nil)
					}
					if scenario.corrupt {
						if !errors.Is(err, zip.ErrChecksum) {
							t.Fatalf("got %v, want ZIP checksum error", err)
						}
					} else if scenario.wantError != "" {
						if err == nil || err.Error() != scenario.wantError {
							t.Fatalf("got %v, want %q", err, scenario.wantError)
						}
					} else if err != nil {
						t.Fatal(err)
					}
				})
			}
		})
	}
}

func TestDocxNumberingMarkers(t *testing.T) {
	d, _, err := DocxPreview("lists.docx", officeFixture(t, map[string]string{
		"word/numbering.xml": `<numbering><abstractNum abstractNumId="0"><lvl ilvl="0"><start val="3"/><numFmt val="decimal"/><lvlText val="%1."/></lvl></abstractNum><abstractNum abstractNumId="1"><lvl ilvl="0"><numFmt val="bullet"/><lvlText val="•"/></lvl></abstractNum><num numId="1"><abstractNumId val="0"/></num><num numId="2"><abstractNumId val="1"/></num></numbering>`,
		"word/document.xml":  `<document><p><pPr><numPr><ilvl val="0"/><numId val="1"/></numPr></pPr><r><t>First</t></r></p><p><pPr><numPr><ilvl val="0"/><numId val="1"/></numPr></pPr><r><t>Second</t></r></p><p><pPr><numPr><ilvl val="0"/><numId val="2"/></numPr></pPr><r><t>Bullet</t></r></p></document>`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Blocks) != 3 {
		t.Fatalf("got %d blocks", len(d.Blocks))
	}
	for i, marker := range []string{"3.", "4.", "•"} {
		if d.Blocks[i].ListMarker != marker || d.Blocks[i].ListOrdered != (i < 2) {
			t.Fatalf("block %d: %+v", i, d.Blocks[i])
		}
	}
}
