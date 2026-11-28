package handler

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	llmattachment "github.com/openvibely/openvibely/internal/llm/attachment"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestFilePreviewRoutesPreserveOriginalAndProjectScope(t *testing.T) {
	tc := NewStoreTestContext(t)
	useTempUploadsDir(t)
	project := tc.CreateProject().Build()
	other := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	for _, sample := range []struct{ name, content, marker string }{{"page.html", "<script>window.localDemo=1</script><h1>Hello</h1>", "sandbox=\"allow-scripts\""}, {"data.json", `{"amount":12345678901234567890}`, "12345678901234567890"}, {"report.pdf", "%PDF-1.4", "data-pdf-viewer"}, {"table.xlsx", "PK", "data-spreadsheet-url"}, {"old.doc", "binary", "Preview not available"}} {
		t.Run(sample.name, func(t *testing.T) {
			path := filepath.Join(uploadsDir, sample.name)
			require.NoError(t, os.WriteFile(path, []byte(sample.content), 0600))
			att := &models.Attachment{TaskID: task.ID, FileName: sample.name, FilePath: path, FileSize: int64(len(sample.content))}
			require.NoError(t, tc.handler.attachmentRepo.Create(context.Background(), att))
			base := "/attachments/" + att.ID + "/download?project_id=" + project.ID
			response := tc.HTTP().Get(base + "&view=1").Execute()
			require.Equal(t, 200, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), sample.marker)
			response = tc.HTTP().Get(base + "&download=1").Execute()
			require.Equal(t, sample.content, response.Body.String())
			require.Contains(t, response.Header().Get("Content-Disposition"), "attachment")
			response = tc.HTTP().Get("/attachments/" + att.ID + "/download?project_id=" + other.ID + "&view=1").Execute()
			require.Equal(t, 404, response.Code)
			if sample.name == "page.html" {
				response = tc.HTTP().Get(base + "&raw=1").Execute()
				require.Contains(t, response.Header().Get("Content-Security-Policy"), "sandbox allow-scripts")
				require.Contains(t, response.Header().Get("Content-Security-Policy"), "connect-src 'none'")
			}
		})
	}
}
func TestFileUploadTextLimitAndVideoAdmission(t *testing.T) {
	tc := NewStoreTestContext(t)
	useTempUploadsDir(t)
	for _, tcFile := range []struct {
		name   string
		size   int
		status int
	}{{"too-large.txt", 256*1024 + 1, 400}, {"accepted.txt", 256 * 1024, 200}, {"clip.mp4", 26 * 1024 * 1024, 200}, {"large.png", 26 * 1024 * 1024, 413}} {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreateFormFile("files", tcFile.name)
		require.NoError(t, err)
		_, err = part.Write([]byte(strings.Repeat("x", tcFile.size)))
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		request := httptest.NewRequest(http.MethodPost, "/chat/attachments", &body)
		request.Header.Set("Content-Type", writer.FormDataContentType())
		recorder := httptest.NewRecorder()
		tc.echo.ServeHTTP(recorder, request)
		require.Equal(t, tcFile.status, recorder.Code, recorder.Body.String())
	}
}

func TestChatBinaryAttachmentsReachModelPreparation(t *testing.T) {
	dir := t.TempDir()
	var files []chatAttachmentModelContextFile
	for _, name := range []string{"document.pdf", "workbook.xlsx", "slides.pptx", "drawing.svg", "clip.mp4", "voice.mp3"} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("original binary bytes"), 0600))
		files = append(files, chatAttachmentModelContextFile{FileName: name, FilePath: path, FileSize: 21, MediaType: mediaTypeFromExtension(name)})
	}
	text, attachments, err := buildChatAttachmentModelContext(files, chatAttachmentModelContextOptions{})
	require.NoError(t, err)
	require.NotContains(t, text, "original binary bytes", "binary bytes must never be injected into the prompt")
	require.Contains(t, text, "document.pdf")
	require.Len(t, attachments, len(files))
	for i, att := range attachments {
		require.Equal(t, files[i].FilePath, att.FilePath)
	}
}

func TestGeneratedFileRoutesAndFilesPanelAreProjectScoped(t *testing.T) {
	tc := NewStoreTestContext(t)
	useTempUploadsDir(t)
	p := tc.CreateProject().Build()
	other := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).Build()
	execution := tc.CreateExecution(task.ID, "").Build()
	path := filepath.Join(uploadsDir, "result.html")
	require.NoError(t, os.WriteFile(path, []byte("<button>Result</button>"), 0600))
	f := &models.GeneratedFile{ProjectID: p.ID, ExecutionID: execution.ID, FileName: "result.html", FilePath: path, Display: "canvas", MediaType: "text/html", FileSize: 23}
	require.NoError(t, tc.handler.attachmentRepo.CreateGeneratedFile(context.Background(), f))
	response := tc.HTTP().Get("/files/" + f.ID + "?project_id=" + other.ID + "&metadata=1").Execute()
	require.Equal(t, 404, response.Code)
	response = tc.HTTP().Get("/files/" + f.ID + "?project_id=" + p.ID + "&metadata=1").Execute()
	require.Equal(t, 200, response.Code)
	require.NotContains(t, response.Body.String(), path)
	require.Contains(t, response.Body.String(), "canvas")
	response = tc.HTTP().Get("/files?project_id=" + p.ID + "&task_id=" + task.ID).Execute()
	require.Equal(t, 200, response.Code)
	require.Contains(t, response.Body.String(), "result.html")
	require.Contains(t, response.Body.String(), "Attach to message")
	response = tc.HTTP().Get("/files?project_id=" + other.ID).Execute()
	require.NotContains(t, response.Body.String(), "result.html")
}

func TestSteeringDocumentReferenceUsesCommittedPath(t *testing.T) {
	tc := NewStoreTestContext(t)
	useTempUploadsDir(t)
	session := "reference-test"
	source := filepath.Join(uploadsDir, "chat", "pending", session, "report.pdf")
	require.NoError(t, os.MkdirAll(filepath.Dir(source), 0700))
	require.NoError(t, os.WriteFile(source, []byte("%PDF-original"), 0600))
	h := tc.handler
	text, files, err := h.previewSteeringAttachments(session, "exec", models.ProviderOpenAI)
	require.NoError(t, err)
	require.Len(t, files, 1)
	target := filepath.Join(uploadsDir, "chat", "exec", "steering", session, "report.pdf")
	require.Contains(t, text, target)
	require.NotContains(t, text, source)
	require.Equal(t, source, files[0].FilePath)
	require.Equal(t, target, files[0].ReferencePath)
	parts, err := llmattachment.ModelInputs(context.Background(), files)
	require.NoError(t, err)
	require.Contains(t, string(parts[0].Data), target)
	require.NotContains(t, string(parts[0].Data), "%PDF-original")
}

func TestFilePreviewReportsUnsupportedEncoding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.txt")
	require.NoError(t, os.WriteFile(path, []byte("caf\xe9"), 0600))
	e := echo.New()
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/file?view=1", nil), rec)
	require.NoError(t, serveFileContent(c, path, "legacy.txt"))
	require.Contains(t, rec.Body.String(), "Unsupported text encoding")
	rec = httptest.NewRecorder()
	c = e.NewContext(httptest.NewRequest(http.MethodGet, "/file?download=1", nil), rec)
	require.NoError(t, serveFileContent(c, path, "legacy.txt"))
	require.Equal(t, []byte("caf\xe9"), rec.Body.Bytes())
}

func TestHEICCacheAuthorizedRoutesAndSourceChanges(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		t.Skip("native decoder requires macOS or Windows")
	}
	source, err := os.ReadFile("../../pkg/filecontent/testdata/preview.heic")
	require.NoError(t, err)
	tc := NewStoreTestContext(t)
	useTempUploadsDir(t)
	project := tc.CreateProject().Build()
	other := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	path := filepath.Join(uploadsDir, "photo.heic")
	const session = "16601660166016601660166016601660"
	pending := filepath.Join(uploadsDir, "chat", "pending", session, "photo.heic")
	require.NoError(t, os.MkdirAll(filepath.Dir(pending), 0700))
	require.NoError(t, os.WriteFile(pending, source, 0600))
	pendingURL := "/chat/attachments/pending/" + session + "/photo.heic?thumbnail=1"
	pendingResponse := tc.HTTP().Get(pendingURL).Execute()
	if runtime.GOOS == "windows" && pendingResponse.Code == 415 {
		require.Contains(t, pendingResponse.Body.String(), "download the original image")
		t.Skip("native HEIC decoder unavailable on this Windows host")
	}
	require.Equal(t, 200, pendingResponse.Code, pendingResponse.Body.String())
	// Simulate activation's filesystem move, then resolve through the new row.
	require.NoError(t, os.Rename(pending, path))
	require.Equal(t, 404, tc.HTTP().Get(pendingURL).Execute().Code)
	att := &models.Attachment{TaskID: task.ID, FileName: "photo.heic", FilePath: path, FileSize: int64(len(source))}
	require.NoError(t, tc.handler.attachmentRepo.Create(context.Background(), att))
	base := "/attachments/" + att.ID + "/download?project_id=" + project.ID
	var preview []byte
	for i := 0; i < 20; i++ {
		response := tc.HTTP().Get(base + "&thumbnail=1").Execute()
		require.Equal(t, 200, response.Code, response.Body.String())
		require.Equal(t, "private, no-store", response.Header().Get("Cache-Control"))
		require.Contains(t, response.Header().Get("Content-Security-Policy"), "sandbox")
		require.Equal(t, "image/jpeg", response.Header().Get("Content-Type"))
		if i == 0 {
			preview = append([]byte(nil), response.Body.Bytes()...)
		} else {
			require.Equal(t, preview, response.Body.Bytes())
		}
	}
	response := tc.HTTP().Get(base + "&download=1").Execute()
	require.Equal(t, source, response.Body.Bytes())
	response = tc.HTTP().Get("/attachments/" + att.ID + "/download?project_id=" + other.ID + "&thumbnail=1").Execute()
	require.Equal(t, 404, response.Code)
	// Same path and size with restored timestamps must not reuse cached content.
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte("x"), len(source)), 0600))
	require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
	response = tc.HTTP().Get(base + "&thumbnail=1").Execute()
	require.Equal(t, 415, response.Code)
	require.NoError(t, os.WriteFile(path, source, 0600))
	moved := filepath.Join(uploadsDir, "activated.heif")
	require.NoError(t, os.Rename(path, moved))
	response = tc.HTTP().Get(base + "&thumbnail=1").Execute()
	require.Equal(t, 404, response.Code)
	e := echo.New()
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest("GET", "/file?thumbnail=1", nil), rec)
	require.NoError(t, serveFileContent(c, moved, "activated.heif"))
	require.Equal(t, preview, rec.Body.Bytes())
	require.NoError(t, os.Remove(moved))
	rec = httptest.NewRecorder()
	c = e.NewContext(httptest.NewRequest("GET", "/file?thumbnail=1", nil), rec)
	require.Error(t, serveFileContent(c, moved, "activated.heif"))
	// A distinct path with the same filename must use its own content.
	otherPath := filepath.Join(t.TempDir(), "photo.heic")
	require.NoError(t, os.WriteFile(otherPath, []byte("invalid"), 0600))
	rec = httptest.NewRecorder()
	c = e.NewContext(httptest.NewRequest("GET", "/file?thumbnail=1", nil), rec)
	require.Error(t, serveFileContent(c, otherPath, "photo.heic"))
	// Removing the row denies access even if both source and preview still exist.
	require.NoError(t, os.WriteFile(path, source, 0600))
	require.NoError(t, tc.handler.attachmentRepo.DeleteByIDForProject(context.Background(), att.ID, project.ID))
	require.Equal(t, 404, tc.HTTP().Get(base+"&thumbnail=1").Execute().Code)
}
