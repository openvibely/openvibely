package pages

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_VideoAttachmentPreviewStableLayout(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	ready := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(ready) }) }
	defer release()
	// Use a codec supported by both Chrome and Chromium; this exercises layout,
	// not the optional H.264/AAC support covered by the computer image tests.
	fixture, err := filepath.Abs("testdata/video-preview.webm")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/events/ws":
			serveBrowserLiveFixture(w, r, nil)
			return
		case "/release":
			release()
			return
		case "/chat/attachments/clip/download":
			if r.URL.Query().Has("view") {
				_ = components.FilePreview("recording.webm", "video", "", r.URL.Path).Render(r.Context(), w)
				return
			}
			select {
			case <-ready:
			case <-r.Context().Done():
				return
			}
			http.ServeFile(w, r, fixture)
			return
		case "/broken":
			http.NotFound(w, r)
			return
		case "/":
			child := templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
				return components.ChatBubbleWithAttachments("User", "Attached video", []models.ChatAttachment{{ID: "clip", FileName: "Screen Recording with a long filename.webm", MediaType: "video/webm", FileSize: 4096}}, "project").Render(ctx, w)
			})
			_ = layout.Base("Video", nil, "project").Render(templ.WithChildren(r.Context(), child), w)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer func() { release(); server.Close() }()
	runComposerFocusCDP(t, chrome, server.URL, "video-attachment", func(b *composerFocusCDP) {
		// The gallery styles follow the attachment markup. Element existence
		// alone can capture an unstyled baseline while the page is still parsing.
		// Do not wait for load: the held video response can delay that event.
		b.waitFor("page parsed", `String(document.readyState!=='loading')`, "true")
		b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('settled'))))`)
		b.waitFor("thumbnail reserved before metadata", `String((()=>{const video=document.querySelector('.attachment-video-thumbnail video');return !!video && video.readyState===0 && video.getBoundingClientRect().width===48 && video.getBoundingClientRect().height===48})())`, "true")
		defer func() {
			if t.Failed() {
				t.Logf("video layout: %s", b.evaluate(`JSON.stringify({before:window.before,card:window.card&&card.getBoundingClientRect().toJSON(),thumbnail:window.thumb&&thumb.getBoundingClientRect().toJSON(),paused:window.thumb&&thumb.paused,readyState:window.thumb&&thumb.readyState})`))
			}
		}()
		b.evaluate(`window.card=document.querySelector('.thread-video-attachment');window.thumb=card.querySelector('video');window.before=card.getBoundingClientRect().toJSON();fetch('/release');'released'`)
		b.waitFor("decoded preview frame", `String(thumb.readyState>=2 && thumb.style.opacity==='1' && thumb.currentTime>0)`, "true")
		b.waitFor("metadata does not resize card", `String(Math.abs(card.getBoundingClientRect().height-before.height)<1 && Math.abs(card.getBoundingClientRect().width-before.width)<1 && thumb.getBoundingClientRect().height===48 && thumb.paused)`, "true")
		b.evaluate(`card.click();'opened'`)
		b.waitFor("video opens in viewer", `String(!!document.querySelector('#image-gallery[open] video[controls]'))`, "true")
		b.evaluate(`document.getElementById('image-gallery').close();thumb.src='/broken';'failed'`)
		b.waitFor("unsupported video keeps compact fallback", `String(!!thumb.error && thumb.style.opacity==='0' && Math.abs(card.getBoundingClientRect().height-before.height)<1 && !!card.querySelector('.attachment-video-play'))`, "true")
	})
}
