package templates

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"sync"

	"github.com/openvibely/openvibely/web/static"
)

// Only reuse globals from this build. An old browser tab can outlive a server update.
var ChatScriptVersion = sync.OnceValue(func() string {
	urls := static.URL("task-mentions.js") + static.URL("chat-composer.js") + static.URL("chat-rendering.js") + static.URL("chat-model-picker.js")
	digest := sha256.Sum256([]byte(urls))
	return fmt.Sprintf("%x", digest[:6])
})

type chatScriptKey struct{}
type scriptMode int

const (
	ChatScriptsExternal scriptMode = iota + 1
	ChatScriptsReady
)

func WithChatScripts(ctx context.Context, headers http.Header, fragment bool) context.Context {
	if fragment && headers.Get("X-OV-Chat-Scripts") == ChatScriptVersion() {
		return context.WithValue(ctx, chatScriptKey{}, ChatScriptsReady)
	}
	if !fragment && headers.Get("Sec-Fetch-Dest") == "document" {
		return WithExternalChatScripts(ctx)
	}
	return ctx
}

func ChatScriptMode(ctx context.Context) scriptMode {
	mode, _ := ctx.Value(chatScriptKey{}).(scriptMode)
	return mode
}

// WithExternalChatScripts keeps shared JS out of detached startup templates.
func WithExternalChatScripts(ctx context.Context) context.Context {
	return context.WithValue(ctx, chatScriptKey{}, ChatScriptsExternal)
}
