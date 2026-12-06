package openaiclient

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func retentionTestImage(t *testing.T, detail string) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1800, 1200))))
	return map[string]any{"type": "input_image", "detail": detail, "image_url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())}
}

func TestRetainedCompactionBudgetChargesTextAndImages(t *testing.T) {
	for _, detail := range []string{"auto", "original"} {
		t.Run(detail, func(t *testing.T) {
			img := retentionTestImage(t, detail)
			text := map[string]any{"type": "input_text", "text": "Fix this menu"}
			message := map[string]any{"type": "message", "role": "user", "content": []any{text, img}}
			imageBytes := openAIResizedImageBytesEstimate
			if detail == "original" {
				imageBytes = estimateAgenticOriginalImageBytes(img["image_url"].(string))
			}
			require.Equal(t, approxOpenAITokenCount("Fix this menu")+approxOpenAITokensFromByteCount(imageBytes), retainedMessageTokenCountForOpenAIRemoteCompactionV2(message))
		})
	}
	// A URL is a reference, not the token cost of the image it points to.
	remote := map[string]any{"type": "input_image", "image_url": "https://example.test/a.png"}
	require.Equal(t, approxOpenAITokensFromByteCount(openAIResizedImageBytesEstimate), retainedContentTokenCountForOpenAIRemoteCompactionV2(remote))
}

func TestCompactionTruncationKeepsNewestImagesWithinBudget(t *testing.T) {
	img := retentionTestImage(t, "auto")
	older := cloneAgenticMap(img)
	older["detail"] = "low"
	text := map[string]any{"type": "input_text", "text": "Fix this menu"}
	message := map[string]any{"type": "message", "role": "user", "content": []any{text, older, img}}
	original, err := json.Marshal(message)
	require.NoError(t, err)
	imageTokens := retainedContentTokenCountForOpenAIRemoteCompactionV2(img)
	for _, tc := range []struct {
		name   string
		budget int
		count  int
	}{
		{"below one image", imageTokens - 1, 0},
		{"exactly one image", imageTokens, 1},
		{"two images", imageTokens * 2, 2},
		{"text and images", imageTokens*2 + approxOpenAITokenCount("Fix this menu"), 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := truncateRetainedMessageForOpenAIRemoteCompactionV2(message, tc.budget)
			if tc.count == 0 {
				require.False(t, ok)
				return
			}
			require.True(t, ok)
			require.Equal(t, message["content"].([]any)[3-tc.count:], got["content"])
			require.LessOrEqual(t, retainedMessageTokenCountForOpenAIRemoteCompactionV2(got), tc.budget)
		})
	}
	after, err := json.Marshal(message)
	require.NoError(t, err)
	require.Equal(t, original, after)
}

func TestScreenshotHeavyCompactionLeavesRoomToContinue(t *testing.T) {
	img := retentionTestImage(t, "original")
	var input []any
	for i := 0; i < 100; i++ {
		input = append(input, map[string]any{"type": "message", "role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "Fix this menu"}, img,
		}})
	}
	summary := map[string]any{"type": "compaction", "encrypted_content": "opaque-summary"}
	history := buildAgenticRemoteCompactionV2History(input, summary)
	require.Greater(t, len(history), 1)
	require.Less(t, len(history), len(input))
	require.Equal(t, summary, history[len(history)-1])
	tokens := 0
	for _, raw := range history[:len(history)-1] {
		tokens += retainedMessageTokenCountForOpenAIRemoteCompactionV2(raw.(map[string]any))
	}
	require.LessOrEqual(t, tokens, openAIRemoteCompactionV2RetainedMessageTokenBudget)
	require.Less(t, estimateInputItemsTokens(history), 244800)
	// Repeating compaction without new work must not restore discarded images.
	require.Equal(t, history, buildAgenticRemoteCompactionV2History(history, summary))
}

func TestCompactionImageBoundaryDoesNotBackfillOlderMessages(t *testing.T) {
	newest := map[string]any{"type": "message", "role": "user", "content": strings.Repeat("x", (openAIRemoteCompactionV2RetainedMessageTokenBudget-10)*4)}
	imageMessage := map[string]any{"type": "message", "role": "user", "content": []any{retentionTestImage(t, "auto")}}
	older := map[string]any{"type": "message", "role": "user", "content": "old"}
	summary := map[string]any{"type": "compaction", "encrypted_content": "summary"}
	require.Equal(t, []any{newest, summary}, buildAgenticRemoteCompactionV2History([]any{older, imageMessage, newest}, summary))
}

func TestCompactionTruncatesTextAfterChargingImage(t *testing.T) {
	img := retentionTestImage(t, "auto")
	text := map[string]any{"type": "input_text", "text": strings.Repeat("x", 10000)}
	message := map[string]any{"type": "message", "role": "user", "content": []any{text, img}}
	budget := retainedContentTokenCountForOpenAIRemoteCompactionV2(img) + 100
	got, ok := truncateRetainedMessageForOpenAIRemoteCompactionV2(message, budget)
	require.True(t, ok)
	content := got["content"].([]any)
	require.Len(t, content, 2)
	require.Equal(t, img, content[1])
	require.LessOrEqual(t, retainedMessageTokenCountForOpenAIRemoteCompactionV2(got), budget)
	require.Len(t, text["text"], 10000)
}
