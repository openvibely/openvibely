package pages

import (
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/stretchr/testify/require"
)

func serveTestPoster(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "image/jpeg")
	_ = jpeg.Encode(w, image.NewRGBA(image.Rect(0, 0, 120, 80)), nil)
}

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
			if r.URL.Query().Has("thumbnail") {
				serveTestPoster(w)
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
		b.waitFor("thumbnail reserved before JPEG", `String((()=>{const video=document.querySelector('.attachment-video-thumbnail img');return !!video && !video.complete && video.loading==='lazy' && video.src.includes('thumbnail=1') && video.getBoundingClientRect().width===48 && video.getBoundingClientRect().height===48})())`, "true")
		defer func() {
			if t.Failed() {
				t.Logf("video layout: %s", b.evaluate(`JSON.stringify({before:window.before,card:window.card&&card.getBoundingClientRect().toJSON(),thumbnail:window.thumb&&thumb.getBoundingClientRect().toJSON(),loaded:window.thumb&&thumb.complete})`))
			}
		}()
		b.evaluate(`window.card=document.querySelector('.thread-video-attachment');window.thumb=card.querySelector('img');window.before=card.getBoundingClientRect().toJSON();fetch('/release');'released'`)
		b.waitFor("loaded JPEG", `String(thumb.complete && thumb.naturalWidth===120)`, "true")
		b.waitFor("JPEG does not resize card", `String(Math.abs(card.getBoundingClientRect().height-before.height)<1 && Math.abs(card.getBoundingClientRect().width-before.width)<1 && thumb.getBoundingClientRect().height===48)`, "true")
		// A transcript refresh can move a preserved message through a detached fragment.
		// WebKit defers even a cached JPEG on reinsertion if it still uses lazy loading.
		require.Equal(t, "true", b.evaluate(`(()=>{
            const parent=card.parentNode, next=card.nextSibling;
            document.createDocumentFragment().append(card);
            parent.insertBefore(card,next);
            return String(thumb.loading==='eager' && thumb.complete && thumb.naturalWidth===120);
        })()`))
		b.evaluate(`card.click();'opened'`)
		b.waitFor("video opens in viewer", `String(!!document.querySelector('#image-gallery[open] video[controls]'))`, "true")
		b.evaluate(`document.getElementById('image-gallery').close();thumb.src='/broken';'failed'`)
		b.waitFor("unsupported video keeps compact fallback", `String(thumb.complete && !thumb.naturalWidth && thumb.style.visibility==='hidden' && Math.abs(card.getBoundingClientRect().height-before.height)<1 && !!card.querySelector('.attachment-video-play'))`, "true")
	})
}

func TestBrowserFunctional_PublishedVideoTaskPreview(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/events/ws":
			serveBrowserLiveFixture(w, r, nil)
		case "/files/abc123", "/files/def456":
			if r.URL.Query().Get("project_id") != "project" {
				http.NotFound(w, r)
				return
			}
			if r.URL.Query().Has("metadata") {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"file_name":"clip.webm","media_type":"video/webm"}`)
			} else if r.URL.Query().Has("thumbnail") {
				serveTestPoster(w)
			} else if r.URL.Query().Has("raw") {
				// Loop the one-second preview fixture 20 times for native seeking.
				http.ServeFile(w, r, "testdata/video-seek.webm")
			}
		case "/":
			child := templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
				if err := components.ChatAutoScrollScript().Render(ctx, w); err != nil {
					return err
				}
				_, err := io.WriteString(w, `<div id="task-thread-messages" data-chat-transcript><div id="response"></div></div>`)
				return err
			})
			_ = layout.Base("Video", nil, "project").Render(templ.WithChildren(r.Context(), child), w)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "published-video", func(b *composerFocusCDP) {
		b.waitFor("renderer ready", `String(document.readyState==='complete' && !!window.renderLiveChatContent)`, "true")
		b.evaluateAwait(`(async()=>{await renderLiveChatContent(document.querySelector('#response'),'[Watch the animation](/files/abc123?project_id=project)',true,true);return 'ready'})()`)
		b.waitFor("published frame", `String((()=>{const v=document.querySelector('#response a img');return !!v && v.naturalWidth===120 && v.loading==='lazy' && v.src.includes('thumbnail=1') && !document.querySelector('#response video') && v.getBoundingClientRect().width>0})())`, "true")
		b.click("#response a img")
		b.waitFor("full video starts at beginning", `String((()=>{const v=document.querySelector('#image-gallery[open] video[controls]');return !!v && v.readyState>=1 && v.currentTime===0})())`, "true")
		b.evaluate(`window.clip=document.querySelector('#image-gallery video');clip.loop=true;'ready'`)
		b.waitFor("video wheel keeps native behavior", `String(clip.dispatchEvent(new WheelEvent('wheel', {deltaY:-40, bubbles:true, cancelable:true})) && clip.style.transform==='')`, "true")
		pressSpace := func() {
			for _, event := range []string{"keyDown", "keyUp"} {
				b.call("Input.dispatchKeyEvent", map[string]any{"type": event, "key": " ", "code": "Space", "windowsVirtualKeyCode": 32}, nil)
			}
		}
		pressSpace()
		b.waitFor("Space starts playback without clicking the video", `String(!clip.paused && clip.currentTime>0)`, "true")
		pressSpace()
		b.waitFor("Space pauses playback", `String(clip.paused)`, "true")

		pressArrow := func(key string, code int) {
			t.Helper()
			for _, event := range []string{"keyDown", "keyUp"} {
				b.call("Input.dispatchKeyEvent", map[string]any{"type": event, "key": key, "code": key, "windowsVirtualKeyCode": code}, nil)
			}
		}
		b.evaluate(`window.gallery=document.querySelector('#image-gallery');
          gallery.addEventListener('keydown', e=>{if(e.key.startsWith('Arrow'))window.arrowCancelled=e.defaultPrevented});
          'ready'`)
		seek := func(key string, code int, count, direction string) {
			t.Helper()
			b.evaluate(`window.clip=gallery.querySelector('video');clip.pause();clip.focus();clip.currentTime=10;
              window.clipSource=clip.currentSrc;window.arrowCancelled=null;'ready'`)
			b.waitFor("focused player ready to seek", `String(document.activeElement===clip && !clip.seeking && clip.currentTime===10)`, "true")
			pressArrow(key, code)
			if got := b.evaluate(`String(window.arrowCancelled)`); got != "false" {
				t.Fatalf("%s cancelled by gallery at %s: %s", key, count, got)
			}
			b.waitFor("native seek preserves player and attachment", `String(clip===gallery.querySelector('video') && clip.currentSrc===clipSource &&
              gallery.querySelector('[data-gallery-count]').textContent==='`+count+`' && !clip.seeking && clip.currentTime`+direction+`10)`, "true")
		}
		seek("ArrowRight", 39, "1 / 1", ">")
		b.evaluate(`gallery.close();'closed'`)
		b.waitFor("single preview removed", `String(!gallery.open && !clip.hasAttribute('src'))`, "true")
		b.evaluateAwait(`(async()=>{await renderLiveChatContent(document.querySelector('#response'),
          '[First](/files/abc123?project_id=project) [Second](/files/def456?project_id=project)',true,true);return 'ready'})()`)
		b.waitFor("two clips", `String(document.querySelectorAll('#response a img').length)`, "2")
		b.click("#response a img")
		waitForClip := func(count string) {
			t.Helper()
			b.waitFor("loaded clip "+count, `String(gallery.querySelector('[data-gallery-count]').textContent==='`+count+`' && gallery.querySelector('video')?.readyState>=1)`, "true")
		}
		waitForClip("1 / 2")
		seek("ArrowRight", 39, "1 / 2", ">")
		b.evaluate(`gallery.focus();'ready'`)
		pressArrow("ArrowRight", 39)
		waitForClip("2 / 2")
		seek("ArrowLeft", 37, "2 / 2", "<")
		b.evaluate(`gallery.focus();'ready'`)
		pressArrow("ArrowLeft", 37)
		waitForClip("1 / 2")

	})
}

func TestBrowserFunctional_HiddenVideoFiles(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var thumbnails, originals atomic.Int32
	var files []models.GeneratedFile
	for i := range 100 {
		files = append(files, models.GeneratedFile{ID: fmt.Sprintf("%032x", i), FileName: "movie.mp4", MediaType: "video/mp4"})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch {
		case r.URL.Path == "/":
			child := templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
				io.WriteString(w, `<textarea id="typing"></textarea><div id="tab-attachments" style="display:none;overflow:auto;width:480px;height:280px">`)
				if err := components.TaskFilesList(nil, "project", nil, files).Render(ctx, w); err != nil {
					return err
				}
				io.WriteString(w, `</div>`)
				return nil
			})
			_ = layout.Base("Clips", nil, "project").Render(templ.WithChildren(r.Context(), child), w)
		case strings.HasPrefix(r.URL.Path, "/files/"):
			if r.URL.Query().Get("thumbnail") == "1" {
				thumbnails.Add(1)
				serveTestPoster(w)
			} else {
				originals.Add(1)
				http.NotFound(w, r)
			}
		case r.URL.Path == "/events/ws":
			serveBrowserLiveFixture(w, r, nil)
		default:
			w.WriteHeader(204)
		}
	}))
	defer srv.Close()
	runComposerFocusCDP(t, chrome, srv.URL, "hidden-files", func(b *composerFocusCDP) {
		b.waitFor("hidden video grid", `String(document.readyState==='complete' && document.querySelectorAll('#attachment-list img[loading=lazy]').length===100 && !document.querySelector('#attachment-list video'))`, "true")
		b.evaluateAwait(`(async()=>{for(let i=0;i<10;i++){dispatchEvent(new Event('resize'));await new Promise(requestAnimationFrame)}return 'done'})()`)
		require.Zero(t, thumbnails.Load())
		require.Zero(t, originals.Load())
		b.evaluate(`window.panel=document.querySelector('#tab-attachments');panel.style.display='block';'open'`)
		b.waitFor("visible thumbnail loaded", `String(panel.querySelector('img').naturalWidth===120)`, "true")
		require.Less(t, thumbnails.Load(), int32(100))
		b.click("#typing")
		b.typeText("draft")
		b.waitFor("typing during preview load", `document.querySelector('#typing').value`, "draft")
		b.evaluate(`panel.scrollTop=panel.scrollHeight;'end'`)
		b.waitFor("last row loaded on scroll", `String([...panel.querySelectorAll('img')].at(-1).naturalWidth===120)`, "true")
		require.Zero(t, originals.Load())
	})
}
