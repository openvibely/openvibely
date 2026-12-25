package filecontent

import (
	"strings"
	"testing"
)

func TestDocxNamedStylesMatchDefaultMappings(t *testing.T) {
	styles := `<w:styles xmlns:w="urn:test"><w:style w:type="paragraph" w:styleId="custom"><w:name w:val="Heading 2"/></w:style><w:style w:type="character" w:styleId="named-bold"><w:name w:val="Strong"/></w:style><w:style w:type="character" w:styleId="custom"><w:name w:val="Strong"/></w:style></w:styles>`
	content := `<w:document xmlns:w="urn:test"><w:body><w:p><w:pPr><w:pStyle w:val="custom"/></w:pPr><w:r><w:rPr><w:rStyle w:val="named-bold"/><w:b w:val="0"/></w:rPr><w:t>Heading text</w:t></w:r><w:r><w:t> plain</w:t></w:r></w:p><w:p><w:pPr><w:pStyle w:val="Heading"/></w:pPr><w:r><w:t>Top heading</w:t></w:r></w:p></w:body></w:document>`
	result, _, err := DocxPreview("styles.docx", officeFixture(t, map[string]string{"word/document.xml": content, "word/styles.xml": styles}))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Blocks) != 2 || result.Blocks[0].Kind != "heading2" || result.Blocks[1].Kind != "heading1" {
		t.Fatalf("lost named headings: %+v", result)
	}
	runs := result.Blocks[0].Runs
	if len(runs) != 2 || !runs[0].Bold || runs[1].Bold {
		t.Fatalf("named strong style missing or leaked: %+v", runs)
	}
}
func docxRevisionPreview(t *testing.T, body string) []DocumentRun {
	t.Helper()
	content := `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p>` + body + `</w:p></w:body></w:document>`
	result, _, err := DocxPreview("revision.docx", officeFixture(t, map[string]string{"word/document.xml": content}))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Blocks) != 1 {
		t.Fatalf("expected one block: %+v", result.Blocks)
	}
	return result.Blocks[0].Runs
}

func TestDocxFormattingRevisionIgnored(t *testing.T) {
	runs := docxRevisionPreview(t, `<w:r><w:rPr><w:strike w:val="0"/><w:rPrChange w:id="1" w:author="Sam"><w:rPr><w:strike/></w:rPr></w:rPrChange></w:rPr><w:t>Payment due</w:t></w:r>`)
	if len(runs) != 1 || runs[0].Text != "Payment due" || runs[0].Strike {
		t.Fatalf("historical strike leaked into current text: %+v", runs)
	}
}

func TestDocxFormattingRevisionKeepsCurrentStrike(t *testing.T) {
	runs := docxRevisionPreview(t, `<w:r><w:rPr><w:strike/><w:rPrChange w:id="1" w:author="Sam"><w:rPr><w:strike w:val="0"/></w:rPr></w:rPrChange></w:rPr><w:t>Cancelled</w:t></w:r>`)
	if len(runs) != 1 || runs[0].Text != "Cancelled" || !runs[0].Strike {
		t.Fatalf("current strike lost or reversed by revision: %+v", runs)
	}
}

func TestDocxFormattingRevisionInHyperlinkKeepsCurrentFormatting(t *testing.T) {
	runs := docxRevisionPreview(t, `<w:hyperlink w:anchor="target"><w:r><w:rPr><w:b/><w:rPrChange w:id="1" w:author="Sam"><w:rPr><w:i/></w:rPr></w:rPrChange></w:rPr><w:t>Due</w:t></w:r></w:hyperlink><w:r><w:t> later</w:t></w:r>`)
	if len(runs) != 2 {
		t.Fatalf("unexpected runs: %+v", runs)
	}
	if runs[0].Text != "Due" || !runs[0].Bold || runs[0].Italic || runs[0].Link == "" {
		t.Fatalf("hyperlink run formatting wrong: %+v", runs[0])
	}
	if runs[1].Text != " later" || runs[1].Bold || runs[1].Italic || runs[1].Strike || runs[1].Link != "" {
		t.Fatalf("following run not plain: %+v", runs[1])
	}
}

func TestDocxFormattingRevisionResetsStateForFollowingRuns(t *testing.T) {
	runs := docxRevisionPreview(t, `<w:r><w:rPr><w:rPrChange w:id="1" w:author="Sam"><w:rPr><w:strike/></w:rPr></w:rPrChange></w:rPr><w:t>A</w:t></w:r><w:r><w:rPr><w:b/></w:rPr><w:t>B</w:t></w:r>`)
	if len(runs) != 2 || runs[0].Text != "A" || runs[0].Strike || runs[1].Text != "B" || !runs[1].Bold || runs[1].Strike {
		t.Fatalf("skip state leaked past rPrChange: %+v", runs)
	}
}

func TestDocxSingleStrikethroughWithoutRevisions(t *testing.T) {
	runs := docxRevisionPreview(t, `<w:r><w:rPr><w:strike/></w:rPr><w:t>Old</w:t></w:r><w:r><w:t> new</w:t></w:r>`)
	if len(runs) != 2 || runs[0].Text != "Old" || !runs[0].Strike || runs[1].Strike {
		t.Fatalf("ordinary strikethrough broken: %+v", runs)
	}
}

func TestDocxStyleLimits(t *testing.T) {
	for _, styles := range []string{`<styles><style>`, "<styles>" + strings.Repeat("<x>", 65) + strings.Repeat("</x>", 65) + "</styles>", `<styles>` + strings.Repeat(`<style type="paragraph" styleId="x"/>`, 4097) + `</styles>`, strings.Repeat(" ", (1<<20)+1)} {
		_, _, err := DocxPreview("styles.docx", officeFixture(t, map[string]string{"word/document.xml": `<document/>`, "word/styles.xml": styles}))
		if err == nil {
			t.Fatal("accepted invalid/unbounded style table")
		}
	}
}
