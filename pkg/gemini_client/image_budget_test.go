package geminiclient

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/llm/requestjson"
	"github.com/openvibely/openvibely/internal/llm/tokenestimate"
)

func TestImagePreflightBudget(t *testing.T) {
	for _, oauth := range []bool{false, true} {
		for _, nested := range []bool{false, true} {
			inline := &InlineData{MimeType: "image/png", Data: strings.Repeat("A", 6*1024*1024)}
			part := Part{InlineData: inline}
			if nested {
				part = Part{FunctionResponse: &FunctionResponse{Name: "screenshot", Response: map[string]any{"result": "ok"}, Parts: []FunctionResponsePart{{InlineData: inline}}}}
			}
			req := generateRequest{Contents: []Content{{Role: "user", Parts: []Part{part}}}}
			var wire any = req
			if oauth {
				wire = map[string]any{"model": "test", "project": "test", "request": req}
			}
			body, err := json.Marshal(wire)
			if err != nil {
				t.Fatal(err)
			}
			before := append([]byte(nil), body...)
			if err := ensureRequestFits(body, &Options{ContextWindow: 32768, MaxOutputTokens: 4096}); err != nil {
				t.Fatalf("oauth=%v nested=%v: %v", oauth, nested, err)
			}
			if tokens := estimateRequestTokens(body); tokens < 1122 || tokens > 1400 {
				t.Fatalf("unexpected image budget: %d", tokens)
			}
			if !bytes.Equal(before, body) {
				t.Fatal("budgeting modified request")
			}
		}
	}
}

func TestImageDimensionBudget(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 1920, 1080))); err != nil {
		t.Fatal(err)
	}
	if got := estimateInlineImageTokens(base64.StdEncoding.EncodeToString(buf.Bytes())); got != 2764 {
		t.Fatalf("got %d, want 2764", got)
	}
	if got := estimateInlineImageTokens("bad data"); got != 1122 {
		t.Fatalf("fallback: %d", got)
	}
}

func TestImageBudgetRetainsTextAndToolData(t *testing.T) {
	large := strings.Repeat("x", 128*1024)
	for _, part := range []Part{
		{Text: large},
		{FunctionResponse: &FunctionResponse{Name: "read", Response: map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": large}}}},
		{FunctionCall: &FunctionCall{Name: "write", Args: json.RawMessage(`{"data":"` + large + `"}`)}},
	} {
		body, err := json.Marshal(generateRequest{Contents: []Content{{Parts: []Part{part}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := ensureRequestFits(body, &Options{ContextWindow: 32768, MaxOutputTokens: 4096}); err == nil {
			t.Fatal("oversized text should fail preflight")
		}
	}
}

func TestRemoteAndMultipleImageBudget(t *testing.T) {
	body, err := json.Marshal(generateRequest{Contents: []Content{{Parts: []Part{
		{FileData: &FileData{MimeType: "image/jpeg", FileURI: "gs://bucket/image.jpg"}},
		{InlineData: &InlineData{MimeType: "image/png", Data: "bad"}},
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := estimateRequestTokens(body); got < 2244 || got > 2400 {
		t.Fatalf("two-image budget: %d", got)
	}
}

func TestImageURLWithoutMimeBudget(t *testing.T) {
	tokens, err := EstimateContentsTokens([]Content{{Role: "user", Parts: []Part{{FileData: &FileData{FileURI: "https://example.com/image"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if tokens < 1122 || tokens > 1250 {
		t.Fatalf("URL image estimate: %d", tokens)
	}
}

// originalContentTokens preserves the full-size/subtract calculation as an
// independent oracle for both history estimates and prepared requests.
func originalContentTokens(size int, contents []Content) int {
	mediaTokens := 0
	add := func(inline *InlineData, file *FileData) {
		if inline != nil && strings.HasPrefix(strings.ToLower(inline.MimeType), "image/") {
			size -= requestjson.StringSize(inline.Data) - 2
			mediaTokens += estimateInlineImageTokens(inline.Data)
		}
		if file != nil && (file.MimeType == "" || strings.HasPrefix(strings.ToLower(file.MimeType), "image/")) {
			mediaTokens += fallbackImageTokens
		}
	}
	for _, c := range contents {
		for _, p := range c.Parts {
			add(p.InlineData, p.FileData)
			if p.FunctionResponse != nil {
				for _, m := range p.FunctionResponse.Parts {
					add(m.InlineData, m.FileData)
				}
			}
		}
	}
	return tokenestimate.FromByteCount(max(0, size)) + mediaTokens
}

func TestHistoryImageEstimateMatchesOriginal(t *testing.T) {
	dimensionData := paddedHistoryPNG(t, 128*1024)
	var small bytes.Buffer
	if err := png.Encode(&small, image.NewGray(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	smallData := base64.StdEncoding.EncodeToString(small.Bytes())
	escaped := "quotes \" slash \\ newline\n <>& \u2028 \x00 invalid \xff"
	cases := []struct {
		name     string
		contents []Content
	}{
		{"nil", nil}, {"empty", []Content{}},
		{"nil-parts", []Content{{Role: "user"}}},
		{"empty-parts", []Content{{Parts: []Part{}}}},
		{"escaped-text", []Content{TextContent("user", escaped)}},
	}
	for _, nested := range []bool{false, true} {
		location := "direct/"
		if nested {
			location = "nested/"
		}
		for _, tc := range []struct{ name, mime, data string }{
			{"dimensions", "image/png", dimensionData},
			{"small-dimensions", "image/png", smallData},
			{"mixed-case", "ImAgE/PNG", dimensionData},
			{"malformed", "image/png", "not base64"},
			{"escaped", "image/png", escaped},
			{"empty-image", "image/png", ""},
			{"nonimage", "application/octet-stream", escaped + dimensionData},
			{"no-mime", "", escaped},
		} {
			inline := &InlineData{MimeType: tc.mime, Data: tc.data}
			part := Part{InlineData: inline}
			if nested {
				part = Part{FunctionResponse: &FunctionResponse{Name: "screenshot", Response: map[string]any{"data": escaped, "inlineData": map[string]any{"mimeType": "image/png", "data": escaped}}, Parts: []FunctionResponsePart{{InlineData: inline}}}}
			}
			cases = append(cases, struct {
				name     string
				contents []Content
			}{location + tc.name, []Content{{Role: "user", Parts: []Part{{Text: escaped}, part}}}})
		}
	}
	cases = append(cases, struct {
		name     string
		contents []Content
	}{"mixed-media", []Content{{Role: "user", Parts: []Part{
		{InlineData: &InlineData{MimeType: "image/png", Data: dimensionData}},
		{FileData: &FileData{MimeType: "ImAgE/PNG", FileURI: "gs://bucket/image"}},
		{FileData: &FileData{FileURI: "https://example.com/image"}},
		{FileData: &FileData{MimeType: "application/pdf", FileURI: "gs://bucket/document"}},
		{FunctionResponse: &FunctionResponse{Name: "tool", Response: map[string]any{"data": escaped}, Parts: []FunctionResponsePart{
			{InlineData: &InlineData{MimeType: "IMAGE/png", Data: dimensionData}},
			{InlineData: &InlineData{MimeType: "text/plain", Data: escaped}},
			{FileData: &FileData{MimeType: "image/png", FileURI: "gs://bucket/nested"}},
			{FileData: &FileData{FileURI: "gs://bucket/no-mime"}},
			{FileData: &FileData{MimeType: "application/pdf", FileURI: "gs://bucket/pdf"}},
		}}},
	}}}})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before, err := json.Marshal(tc.contents)
			if err != nil {
				t.Fatal(err)
			}
			var values []any
			if tc.contents != nil {
				values = make([]any, len(tc.contents))
			}
			for i, c := range tc.contents {
				values[i] = contentValue(c)
			}
			size, err := requestjson.Size(values)
			if err != nil {
				t.Fatal(err)
			}
			if size != len(before) {
				t.Fatalf("original size %d != serialized size %d", size, len(before))
			}
			want := originalContentTokens(size, tc.contents)
			client := NewWithAPIKey("test")
			opts := &Options{Model: "gemini-3.8-flash", MaxOutputTokens: 1024}
			bodyBefore, _, err := client.prepareRequest(tc.contents, nil, opts, &requestPreparation{})
			if err != nil {
				t.Fatal(err)
			}
			cache := &requestPreparation{}
			for i := 0; i < 3; i++ {
				got, err := EstimateContentsTokens(tc.contents)
				if err != nil || got != want {
					t.Fatalf("estimate=%d want=%d err=%v", got, want, err)
				}
				after, err := json.Marshal(tc.contents)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(before, after) {
					t.Fatal("estimate mutated contents")
				}
				bodyAfter, tokens, err := client.prepareRequest(tc.contents, nil, opts, cache)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(bodyBefore, bodyAfter) {
					t.Fatal("estimate changed outgoing request bytes")
				}
				if want := originalContentTokens(len(bodyAfter), wireContents(tc.contents)); tokens != want {
					t.Fatalf("prepared tokens=%d want=%d", tokens, want)
				}
			}
		})
	}
}

func TestHistorySizingProjectionOmitsOnlyImageInteriors(t *testing.T) {
	imageData := &InlineData{MimeType: "ImAgE/png", Data: strings.Repeat("<&>\n", 1024)}
	otherData := &InlineData{MimeType: "application/pdf", Data: imageData.Data}
	content := Content{Parts: []Part{
		{InlineData: imageData}, {InlineData: otherData},
		{FunctionResponse: &FunctionResponse{Name: "tool", Response: map[string]any{"data": imageData.Data}, Parts: []FunctionResponsePart{{InlineData: imageData}, {InlineData: otherData}}}},
	}}
	value := contentValueForSizing(content, true)
	parts := value["parts"].([]any)
	nested := parts[2].(map[string]any)["functionResponse"].(map[string]any)
	media := nested["parts"].([]any)
	for _, pair := range [][]any{parts[:2], media} {
		for i, part := range pair {
			inline := part.(map[string]any)["inlineData"].(map[string]any)
			want := ""
			if i == 1 {
				want = otherData.Data
			}
			if got, exists := inline["data"]; !exists || got != want {
				t.Fatalf("data field=%v exists=%v; want %q", got, exists, want)
			}
		}
	}
	if nested["response"].(map[string]any)["data"] != imageData.Data {
		t.Fatal("tool response data changed")
	}
	fullSize, err := requestjson.Size(contentValue(content))
	if err != nil {
		t.Fatal(err)
	}
	size, err := requestjson.Size(value)
	if err != nil {
		t.Fatal(err)
	}
	if want := fullSize - 2*(requestjson.StringSize(imageData.Data)-2); size != want {
		t.Fatalf("size=%d want=%d (retain data fields and quotes)", size, want)
	}
}
