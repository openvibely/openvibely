package handler

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/pkg/filecontent"
	"github.com/stretchr/testify/require"
)

func cachedVideoFixture(t *testing.T, path string) []byte {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte("original video"), 0600))
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 12, 10)), nil))
	dest := filecontent.VideoThumbnailPath(path)
	require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0700))
	require.NoError(t, os.WriteFile(dest, buf.Bytes(), 0600))
	return buf.Bytes()
}

func TestGeneratedVideoThumbnailAndPlayback(t *testing.T) {
	tc := NewStoreTestContext(t)
	useTempUploadsDir(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	execution := tc.CreateExecution(task.ID, "").Build()
	f := &models.GeneratedFile{ProjectID: project.ID, ExecutionID: execution.ID, FileName: "clip.mp4", FilePath: filepath.Join(uploadsDir, "clip.mp4"), MediaType: "video/mp4"}
	data := cachedVideoFixture(t, f.FilePath)
	require.NoError(t, tc.handler.attachmentRepo.CreateGeneratedFile(targetOwnerContext(t), f))
	base := "/files/" + f.ID + "?project_id=" + project.ID
	response := tc.HTTP().Get(base + "&thumbnail=1").Execute()
	require.Equal(t, 200, response.Code)
	require.Equal(t, "image/jpeg", response.Header().Get("Content-Type"))
	require.Equal(t, data, response.Body.Bytes())
	require.Equal(t, "private, max-age=3600", response.Header().Get("Cache-Control"))
	require.Contains(t, response.Header().Values("Vary"), "Cookie, Authorization")
	for _, mode := range []string{"&raw=1", "&download=1"} {
		original := tc.HTTP().Get(base + mode).Execute()
		require.Equal(t, "private, no-store", original.Header().Get("Cache-Control"))
		require.Equal(t, "original video", original.Body.String())
	}
	require.Equal(t, 404, tc.HTTP().Get("/files/"+f.ID+"?thumbnail=1&project_id="+tc.CreateProject().Build().ID).Execute().Code)
	deleted, deleteErr := tc.handler.taskSvc.DeleteWithResult(targetOwnerContext(t), task.ID)
	require.NoError(t, deleteErr)
	require.True(t, deleted)
	require.NoFileExists(t, filecontent.VideoThumbnailPath(f.FilePath))
	// A request that resolved the file just before deletion must not recreate its JPEG.
	_, err := tc.handler.taskSvc.VideoThumbnail(targetOwnerContext(t), task.ID, f.FilePath)
	require.ErrorIs(t, err, service.ErrTaskNotFoundInProject)
	require.NoFileExists(t, filecontent.VideoThumbnailPath(f.FilePath))
}

func TestRemoteVideoThumbnailTask(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			t.Skip("remote video generation requires FFmpeg on this platform")
		}
	}
	testRemoteVideoThumbnail(t, false)
}

func TestRemoteVideoThumbnailCached(t *testing.T) {
	testRemoteVideoThumbnail(t, true)
}

func testRemoteVideoThumbnail(t *testing.T, cached bool) {
	t.Helper()
	h, e := setupHubHandler(t)
	srv, _, owner := fakeRemoteOV(t, "secret")
	project := createProject(t, owner, "Video project")
	task := createTask(t, owner, project.ID, "100 clips")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code)
	sid := savedServerID(t, h)
	require.Eventually(t, func() bool {
		return h.remoteSignedIn(targetOwnerContext(t), sid) && !h.remoteDown(targetOwnerContext(t), sid)
	}, 5*time.Second, 50*time.Millisecond)
	dir := t.TempDir()
	clip, err := os.ReadFile("../service/testdata/computer-media/h264-aac.mp4")
	require.NoError(t, err)
	var selected *models.Attachment
	for i := range 100 {
		name := fmt.Sprintf("clip-%d.mp4", i)
		att := &models.Attachment{TaskID: task.ID, FileName: name, FilePath: filepath.Join(dir, name), MediaType: "video/mp4"}
		require.NoError(t, os.WriteFile(att.FilePath, clip, 0600))
		require.NoError(t, owner.attachmentRepo.Create(targetOwnerContext(t), att))
		selected = att
	}
	poster := filecontent.VideoThumbnailPath(selected.FilePath)
	if cached {
		cachedVideoFixture(t, selected.FilePath)
	} else {
		require.NoFileExists(t, poster)
	}
	base := "/attachments/" + remoteid.ID(sid, selected.ID) + "/download?project_id=" + remoteid.ID(sid, project.ID)
	get := func(query string) *httptest.ResponseRecorder {
		r := httptest.NewRecorder()
		e.ServeHTTP(r, serversRequest(http.MethodGet, base+query, nil))
		return r
	}
	r := get("&thumbnail=1")
	require.Equal(t, 200, r.Code, r.Body.String())
	require.Equal(t, "image/jpeg", r.Header().Get("Content-Type"))
	require.Equal(t, "private, max-age=3600", r.Header().Get("Cache-Control"))
	expected, err := os.ReadFile(poster)
	require.NoError(t, err)
	require.Equal(t, expected, r.Body.Bytes())
	_, err = jpeg.Decode(r.Body)
	require.NoError(t, err)
	previews, err := filepath.Glob(filepath.Join(dir, ".ov-thumbnails", "*.jpg"))
	require.NoError(t, err)
	require.Len(t, previews, 1)
	require.Equal(t, expected, get("&thumbnail=1").Body.Bytes())
	original, err := os.ReadFile(selected.FilePath)
	require.NoError(t, err)
	if !cached {
		require.Equal(t, clip, original)
	}
	playback := get("&raw=1")
	require.Equal(t, "private, no-store", playback.Header().Get("Cache-Control"))
	require.Equal(t, original, playback.Body.Bytes())
	_, res := runAction[thumbnailResult](t, owner, models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}), "file.video_thumbnail", fileReadArgs{Kind: fileKindAttachment, ID: selected.ID, ProjectID: createProject(t, owner, "Other").ID})
	require.Equal(t, "status:404", res.Code)
}
