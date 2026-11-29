package filecontent

import (
	"archive/zip"
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestDocxRelationshipLinkParity(t *testing.T) {
	for _, part := range []string{"document", "footnotes", "endnotes"} {
		t.Run(part, func(t *testing.T) {
			name := "word/_rels/" + part + ".xml.rels"
			for _, tc := range []struct {
				name      string
				xml       string
				missing   bool
				want      map[string]string
				wantError bool
			}{
				{name: "filtered and duplicate IDs", xml: `<Relationships>
<Relationship Id="link" Type="x/hyperlink" Target="https://example.com/first"/>
<Relationship Id="link" Type="x/hyperlink" Target="https://example.com/last"/>
<Relationship Id="link" Type="x/hyperlink" Target="javascript:ignored"/>
<Relationship Id="" Type="x/hyperlink" Target="https://example.com/empty"/>
<Relationship Id="unsafe" Type="x/hyperlink" Target="javascript:alert(1)"/>
<Relationship Id="file" Type="x/hyperlink" Target="file:///tmp/file"/>
<Relationship Id="credentials" Type="x/hyperlink" Target="https://user:password@example.com/"/>
<Relationship Id="unrelated" Type="x/styles" Target="https://example.com/styles"/>
<Relationship Id="http" Type="x/hyperlink" Target=" http://example.com/plain "/>
</Relationships>`, want: map[string]string{"link": "https://example.com/last", "http": "http://example.com/plain"}},
				{name: "missing", missing: true, want: map[string]string{}},
				{name: "malformed", xml: `<Relationships><Relationship>`, wantError: true},
				{name: "bounded", xml: `<Relationships>` + strings.Repeat(" ", 1<<20) + `</Relationships>`, wantError: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var entries []docxBenchmarkEntry
					if !tc.missing {
						entries = append(entries,
							docxBenchmarkEntry{name: name, data: []byte(tc.xml)},
							docxBenchmarkEntry{name: name, data: []byte(`<Relationships><Relationship Id="second" Type="x/hyperlink" Target="https://example.com/second"/></Relationships>`)},
						)
					}
					data := docxFixtureWithEntries(t, entries...)
					z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
					if err != nil {
						t.Fatal(err)
					}
					links, err := docxHyperlinkTargets(z, name)
					if part == "document" {
						var images map[string]string
						var selected *zip.File
						links, images, selected, err = docxDocumentRelationships(z)
						if err == nil {
							if images == nil || len(images) != 0 {
								t.Fatalf("unexpected images: %v", images)
							}
							if tc.missing && selected != nil || !tc.missing && selected != z.File[0] {
								t.Fatal("did not preserve first selected ZIP entry")
							}
						}
					}
					if tc.wantError {
						if err == nil || err.Error() != "Could not read Office relationships" {
							t.Fatalf("unexpected error: %v", err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(links, tc.want) {
						t.Fatalf("links = %v, want %v", links, tc.want)
					}
				})
			}
		})
	}
}
