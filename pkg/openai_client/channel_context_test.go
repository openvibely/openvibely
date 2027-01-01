package openaiclient

import (
	"testing"

	"github.com/openvibely/openvibely/pkg/channelcontext"
	"github.com/stretchr/testify/require"
)

func TestChannelContextNativeCompactionAndSearchIsolation(t *testing.T) {
	ctx := channelcontext.With(t.Context(), `{"origin":"telegram","channel":"private room","execution_source":"web"}`)
	text := channelcontext.Text(ctx)
	items := []any{
		map[string]any{"type": "message", "role": "user", "content": text},
		map[string]any{"type": "compaction", "encrypted_content": "opaque"},
		map[string]any{"type": "message", "role": "user", "content": "current question"},
		map[string]any{"type": "configuration_update"},
	}
	got := ensureAttachmentContext(ctx, items)
	require.Len(t, got, 5)
	require.Equal(t, items[:2], got[:2])
	require.Equal(t, text, got[2].(map[string]any)["content"])
	require.Equal(t, items[2:], got[3:])
	require.Equal(t, got, ensureAttachmentContext(ctx, got))
	// Some recovered messages encode content as input_text blocks.
	got[2].(map[string]any)["content"] = []any{map[string]any{"type": "input_text", "text": text}}
	require.Equal(t, got, ensureAttachmentContext(ctx, got))
	require.Empty(t, visibleSearchUserText(text))
	require.Equal(t, "current question", visibleSearchUserText(text+"\ncurrent question"))
}
