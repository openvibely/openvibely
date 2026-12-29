package filecontent

import (
	"archive/zip"
	"bytes"
	"reflect"
	"testing"
)

func TestDocxPreviewKeepsCurrentCellFormatting(t *testing.T) {
	for _, tc := range []struct{ name, current, previous string }{
		{"column span", "<w:gridSpan w:val=\"1\"/>", "<w:gridSpan w:val=\"2\"/>"},
		{"vertical merge", "", "<w:vMerge/>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preview := func(history string) DocumentPreview {
				t.Helper()
				var data bytes.Buffer
				z := zip.NewWriter(&data)
				f, err := z.Create("word/document.xml")
				if err != nil {
					t.Fatal(err)
				}
				doc := "<w:document xmlns:w=\"http://schemas.openxmlformats.org/wordprocessingml/2006/main\"><w:body><w:tbl>" +
					"<w:tr><w:tc><w:tcPr><w:vMerge w:val=\"restart\"/></w:tcPr><w:p><w:r><w:t>Above</w:t></w:r></w:p></w:tc><w:tc><w:p/></w:tc></w:tr><w:tr>" +
					"<w:tc><w:tcPr>" + tc.current + history + "</w:tcPr><w:p><w:r><w:t>Current</w:t></w:r></w:p></w:tc>" +
					"<w:tc><w:p><w:r><w:t>Next cell</w:t></w:r></w:p></w:tc>" +
					"</w:tr></w:tbl></w:body></w:document>"
				if _, err := f.Write([]byte(doc)); err != nil {
					t.Fatal(err)
				}
				if err := z.Close(); err != nil {
					t.Fatal(err)
				}
				got, ok, err := DocxPreview("revision.docx", data.Bytes())
				if err != nil || !ok {
					t.Fatalf("DocxPreview: ok=%t err=%v", ok, err)
				}
				return got
			}
			history := "<w:tcPrChange w:id=\"1\" w:author=\"QA\"><w:tcPr>" + tc.previous + "</w:tcPr></w:tcPrChange>"
			want, got := preview(""), preview(history)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s: cell history changed the preview:\ngot  %#v\nwant %#v", tc.name, got, want)
			}
		})
	}
}
