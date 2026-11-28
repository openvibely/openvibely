package handler

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/pkg/filecontent"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/stretchr/testify/require"
)

func TestHEICGalleryBrowserAndLiveRevocation(t *testing.T) {
	if testing.Short() {
		t.Skip("native decoder/browser integration")
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		t.Skip("native HEIC decoder requires macOS or Windows")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	source, err := os.ReadFile("../../pkg/filecontent/testdata/preview.heic")
	require.NoError(t, err)
	if _, err = filecontent.NativeImagePreview(t.Context(), source); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("native decoder prerequisite: %v", err)
		}
		require.NoError(t, err)
	}
	replacement, err := os.ReadFile("../../pkg/filecontent/testdata/preview-replacement.heic")
	require.NoError(t, err)
	tc, e := organizationTestApp(t, true)
	useTempUploadsDir(t)
	tc.handler.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	ctx := t.Context()
	org := tc.handler.organizationSvc
	token, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	member, err := org.Accept(ctx, token, "heic-viewer", "heic-password-long", "")
	require.NoError(t, err)
	login := orgRequest(e, http.MethodPost, "/login", url.Values{"username": {"heic-viewer"}, "password": {"heic-password-long"}}, nil)
	require.Equal(t, 302, login.Code)
	cookie := orgCookie(t, login)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	policy, err := tc.stores.ProjectAccess.Get(ctx, project.ID)
	require.NoError(t, err)
	policy.Visibility = "private"
	require.NoError(t, tc.stores.ProjectAccess.Update(ctx, models.BootstrapUserID, *policy))
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, member.UserID, "viewer"))
	var paths, urls []string
	for i, name := range []string{"a.heic", "b.heif"} {
		path := filepath.Join(uploadsDir, name)
		data := append(append([]byte(nil), source...), byte(i))
		require.NoError(t, os.WriteFile(path, data, 0600))
		att := &models.Attachment{TaskID: task.ID, FileName: name, FilePath: path, FileSize: int64(len(data))}
		require.NoError(t, tc.handler.attachmentRepo.Create(ctx, att))
		paths = append(paths, path)
		urls = append(urls, "/attachments/"+att.ID+"/download?project_id="+project.ID)
	}
	original := nativePreviewCache
	nativePreviewCache = filecontent.NewPreviewCache()
	defer func() { nativePreviewCache = original }()
	var gallery bytes.Buffer
	require.NoError(t, layout.ImageGallery().Render(ctx, &gallery))
	doc := `<!doctype html><html><body><div data-image-gallery-group><a id="a" data-image-gallery-item data-media-kind="image" data-image-name="a.heic" href="` + urls[0] + `">A</a><a id="b" data-image-gallery-item data-media-kind="image" data-image-name="b.heif" href="` + urls[1] + `">B</a></div>` + gallery.String() + `
 <script src="/fixture/file-image.js"></script><script src="/fixture/file-viewer.js"></script><script>
 (async()=>{const q=s=>document.querySelector(s),assert=(ok,msg)=>{if(!ok)throw Error(msg)};
 const wait=async(fn,label)=>{const end=Date.now()+15000;while(!fn()){if(Date.now()>end)throw Error('timeout '+label);await new Promise(r=>setTimeout(r,20))}};
 const loaded=()=>{const i=q('[data-gallery-image]');return i.complete&&i.naturalWidth>0};
 const open=async()=>{q('#a').click();await wait(loaded,'A loaded')};
 const close=()=>q('[data-gallery-close]').click();
 const stats=()=>fetch('/fixture/stats').then(r=>r.json());
 try {
 if(!sessionStorage.getItem('refreshed')){
  await open();q('[data-gallery-next]').click();await wait(loaded,'B loaded');q('[data-gallery-prev]').click();await wait(loaded,'return A');
  close();await open();close();const s=await stats();assert(s.starts===2,'A/B repeat conversions '+JSON.stringify(s));assert(s.requests>=4,'thumbnail requests absent');
  sessionStorage.setItem('refreshed','yes');location.reload();return;
 }
 await open();close();let s=await stats();assert(s.starts===2,'refresh reconverted');assert(s.requests>=5,'refresh did not request thumbnail');
 // Change real membership while the browser retains its authenticated session.
 let r=await fetch('/fixture/revoke',{method:'POST'});assert(r.ok,'revoke failed');
 r=await fetch(q('#a').href+'&thumbnail=1');assert(r.status===404||r.status===403,'revocation exposed cached preview: '+r.status);
 s=await stats();assert(s.starts===2,'revoked request reached converter');
 assert((await fetch('/fixture/restore',{method:'POST'})).ok,'restore failed');await open();close();
 assert((await fetch('/fixture/replace',{method:'POST'})).ok,'replace failed');
 await open();close();s=await stats();assert(s.starts===3,'replacement did not generate a fresh JPEG');
 assert((await fetch('/fixture/delete',{method:'POST'})).ok,'delete failed');
 r=await fetch(q('#b').href+'&thumbnail=1');assert(r.status===404,'deleted source reused cached JPEG');
 s=await stats();assert(s.starts===3,'unexpected conversion count '+JSON.stringify(s));
 await fetch('/fixture/result?value='+encodeURIComponent('pass '+JSON.stringify(s)+' '+navigator.userAgent));
 }catch(e){await fetch('/fixture/result?value='+encodeURIComponent(String(e)+' '+e.stack))}
 })();</script></body></html>`
	result := make(chan string, 1)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var actionErr error
		switch r.URL.Path {
		case "/fixture/gallery":
			http.SetCookie(w, cookie)
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, doc)
		case "/fixture/file-image.js", "/fixture/file-viewer.js":
			http.ServeFile(w, r, filepath.Join("../../web/assets/files", filepath.Base(r.URL.Path)))
		case "/fixture/stats":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"starts":%d,"requests":%d}`, nativePreviewCache.ConversionStarts(), requests.Load())
		case "/fixture/revoke":
			actionErr = tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, member.UserID, "")
		case "/fixture/restore":
			actionErr = tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, member.UserID, "viewer")
		case "/fixture/replace":
			actionErr = os.WriteFile(paths[0], replacement, 0600)
		case "/fixture/delete":
			actionErr = os.Remove(paths[1])
		case "/fixture/result":
			select {
			case result <- r.URL.Query().Get("value"):
			default:
			}
		default:
			if r.URL.Query().Get("thumbnail") == "1" {
				requests.Add(1)
			}
			e.ServeHTTP(w, r)
		}
		if actionErr != nil {
			http.Error(w, actionErr.Error(), 500)
		}
	}))
	defer server.Close()
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--user-data-dir="+t.TempDir(), server.URL+"/fixture/gallery")
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	defer stopHandlerBrowserProcess(t, cmd)
	select {
	case got := <-result:
		require.True(t, strings.HasPrefix(got, "pass "), got)
		t.Log(got)
	case <-time.After(60 * time.Second):
		t.Fatal("HEIC browser validation timed out")
	}
}
