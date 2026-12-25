package components

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTaskQuote(t *testing.T) {
	const message = "> Quoted context\n> <first>\n> \n> second\n\nTell me more"
	var b strings.Builder
	require.NoError(t, ChatBubble("User", message).Render(t.Context(), &b))
	require.Contains(t, b.String(), `<blockquote class="ov-task-quote">&lt;first&gt;`)
	require.Contains(t, b.String(), "second</blockquote>")
	require.Contains(t, b.String(), "Tell me more")
	require.Equal(t, "Tell me more", pendingInputPreview(message))
	for _, text := range []string{"> plain Markdown\n\nquestion", "> Quoted context\n> incomplete", "ordinary text"} {
		b.Reset()
		require.NoError(t, ChatBubble("User", text).Render(t.Context(), &b))
		require.NotContains(t, b.String(), "ov-task-quote")
	}
}
