package components

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/stretchr/testify/require"
)

func TestBrowserFunctional_MessageAuthorVisibility(t *testing.T) {
	chrome := testChromePath(t)
	ctx := templateui.WithMessageAuthors(t.Context(), true)
	var base, page bytes.Buffer
	require.NoError(t, layout.Base("Chat", nil, "default").Render(ctx, &base))
	// Use the application's inline bubble styles without running the shell scripts.
	page.WriteString(`<!doctype html>`)
	for _, block := range regexp.MustCompile(`(?s)<style>.*?</style>`).FindAllString(base.String(), -1) {
		page.WriteString(block)
	}
	utilities, err := os.ReadFile("../../static/dist/app-utilities.css")
	require.NoError(t, err)
	page.WriteString(`<style>` + string(utilities) + `</style><body>`)
	require.NoError(t, ChatBubble("User", "first", "alice").Render(ctx, &page))
	require.NoError(t, ChatBubbleWithAttachments("User", "second", []models.ChatAttachment{{FileName: "note.txt"}}, "default", "bob@example.com").Render(ctx, &page))
	require.NoError(t, ChatBubble("User", "legacy").Render(ctx, &page))
	require.NoError(t, ChatBubble("Assistant", "reply").Render(ctx, &page))
	local := templateui.WithMessageAuthors(ctx, false)
	require.NoError(t, ChatBubble("User", "local", "private@example.com").Render(local, &page))
	require.NoError(t, ChatBubbleWithAttachments("User", "file", []models.ChatAttachment{{FileName: "note.txt"}}, "default", "private@example.com").Render(local, &page))
	require.NotContains(t, page.String(), "private@example.com")
	page.WriteString(`<script>
 const headers = [...document.querySelectorAll('.chat-bubble-user-msg, .chat-bubble-assistant-msg')].map(b=>b.firstElementChild).filter(h=>!h.classList.contains('chat-bubble-inner'));
 document.body.dataset.opacity = headers.slice(0,2).map(h=>getComputedStyle(h).opacity).join(',');
 for (const width of ['focused','full']) {
   document.documentElement.dataset.threadWidth = width;
   const visible = headers.filter(h=>h.offsetHeight && h.offsetWidth).map(h=>h.firstChild.nodeType === Node.TEXT_NODE ? h.firstChild.textContent.trim() : '').filter(Boolean);
   document.body.setAttribute('data-'+width,visible.join(','));
 }
 </script>`)
	path := filepath.Join(t.TempDir(), "chat.html")
	require.NoError(t, os.WriteFile(path, page.Bytes(), 0600))
	output, err := exec.CommandContext(t.Context(), chrome, "--headless", "--no-sandbox", "--user-data-dir="+t.TempDir(), "--dump-dom", "file://"+path).Output()
	require.NoError(t, err)
	_, body, _ := strings.Cut(string(output), "<body")
	attrs, _, _ := strings.Cut(body, ">")
	require.Contains(t, attrs, `data-opacity="0.75,0.75"`)
	require.Contains(t, attrs, `data-focused="alice,bob@example.com"`)
	require.Contains(t, attrs, `data-full="alice,bob@example.com,User,Assistant"`)
}
