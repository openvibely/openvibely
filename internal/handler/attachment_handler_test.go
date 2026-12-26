package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/pkg/filecontent"
)

func TestUploadAttachment_TaskNotFound(t *testing.T) {
	tc := NewStoreTestContext(t)
	rec := tc.HTTP().Post("/tasks/nonexistent-task/attachments").Execute()
	tc.Assert(rec).StatusCode(http.StatusNotFound)
}

func TestUploadAttachment_NoFiles(t *testing.T) {
	tc := NewStoreTestContext(t)
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).Build()

	body := &bytes.Buffer{}
	w := multipart.NewWriter(body)
	w.Close()

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/attachments", body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	rec := httptest.NewRecorder()
	tc.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400, got %d; body=%s", rec.Code, rec.Body.String())
	}
}

func TestTaskAttachmentMultipartAdmissionRejectsMalformedFormAcrossSurfaces(t *testing.T) {
	for _, tcCase := range []struct {
		name  string
		setup func(t *testing.T, tc *TestContext, projectID string) (method, target string)
	}{
		{
			name: "task creation",
			setup: func(t *testing.T, _ *TestContext, projectID string) (string, string) {
				t.Helper()
				return http.MethodPost, "/tasks?project_id=" + projectID
			},
		},
		{
			name: "task edit",
			setup: func(t *testing.T, tc *TestContext, projectID string) (string, string) {
				t.Helper()
				task := tc.CreateTask(projectID).WithCategory(models.CategoryBacklog).Build()
				return http.MethodPut, "/tasks/" + task.ID
			},
		},
		{
			name: "attachment endpoint",
			setup: func(t *testing.T, tc *TestContext, projectID string) (string, string) {
				t.Helper()
				task := tc.CreateTask(projectID).Build()
				return http.MethodPost, "/tasks/" + task.ID + "/attachments"
			},
		},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			method, target := tcCase.setup(t, tc, project.ID)
			req := httptest.NewRequest(method, target, strings.NewReader("malformed multipart body"))
			req.Header.Set("Content-Type", "multipart/form-data; boundary")
			rec := httptest.NewRecorder()

			tc.echo.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d; body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "failed to parse form") {
				t.Fatalf("expected generic parse error, body=%s", rec.Body.String())
			}
		})
	}
}

func TestUploadAttachment_Success(t *testing.T) {
	tc := NewStoreTestContext(t)
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).Build()

	uploadsRoot := withTaskAttachmentUploadsDir(t)
	content := []byte("hello world")

	body := &bytes.Buffer{}
	w := multipart.NewWriter(body)
	fw, err := w.CreateFormFile("files", "hello.txt")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write(content); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	w.Close()

	req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/attachments?project_id="+url.QueryEscape(p.ID), body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	rec := httptest.NewRecorder()
	tc.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `id="attachment-list"`) || !strings.Contains(rec.Body.String(), "hello.txt") {
		t.Fatalf("expected updated attachment list with uploaded file, body=%s", rec.Body.String())
	}

	attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), task.ID)
	if err != nil {
		t.Fatalf("list attachments: %v", err)
	}
	if len(attachments) != 1 {
		t.Fatalf("expected 1 attachment, got %d", len(attachments))
	}
	att := attachments[0]
	wantPath := filepath.Join(uploadsRoot, task.ID, "hello.txt")
	if att.TaskID != task.ID || att.FileName != "hello.txt" || att.FilePath != wantPath || att.FileSize != int64(len(content)) {
		t.Fatalf("unexpected attachment row: %+v", att)
	}
	stored, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("read uploaded file: %v", err)
	}
	if !bytes.Equal(stored, content) {
		t.Fatalf("uploaded content=%q want=%q", stored, content)
	}
}

func TestUploadAttachment_RejectsCrossProjectBeforePersistence(t *testing.T) {
	for _, tcCase := range []struct {
		name               string
		target             func(taskID, foreignProjectID string) string
		useSelectedProject bool
	}{
		{
			name: "query project",
			target: func(taskID, foreignProjectID string) string {
				return "/tasks/" + taskID + "/attachments?project_id=" + url.QueryEscape(foreignProjectID)
			},
		},
		{
			name:               "selected project",
			target:             func(taskID, foreignProjectID string) string { return "/tasks/" + taskID + "/attachments" },
			useSelectedProject: true,
		},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			owningProject := tc.CreateProject().WithName("Attachment owner").Build()
			foreignProject := tc.CreateProject().WithName("Attachment foreign").Build()
			task := tc.CreateTask(owningProject.ID).Build()
			uploadsRoot := withTaskAttachmentUploadsDir(t)
			if tcCase.useSelectedProject {
				if err := tc.settingsRepo.Set(targetOwnerContext(t), uiPreferenceSelectedProjectIDKey, foreignProject.ID); err != nil {
					t.Fatalf("set selected project: %v", err)
				}
			}

			body := &bytes.Buffer{}
			w := multipart.NewWriter(body)
			fw, err := w.CreateFormFile("files", "secret.txt")
			if err != nil {
				t.Fatalf("create form file: %v", err)
			}
			if _, err := fw.Write([]byte("project A secret")); err != nil {
				t.Fatalf("write form file: %v", err)
			}
			w.Close()

			req := httptest.NewRequest(http.MethodPost, tcCase.target(task.ID, foreignProject.ID), body)
			req.Header.Set("Content-Type", w.FormDataContentType())
			rec := httptest.NewRecorder()
			tc.echo.ServeHTTP(rec, req)

			if rec.Code != http.StatusNotFound {
				t.Fatalf("expected 404, got %d; body=%s", rec.Code, rec.Body.String())
			}
			attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), task.ID)
			if err != nil {
				t.Fatalf("list attachments: %v", err)
			}
			if len(attachments) != 0 {
				t.Fatalf("expected no attachment rows, got %+v", attachments)
			}
			if _, err := os.Stat(filepath.Join(uploadsRoot, task.ID)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected no task attachment directory, stat err=%v", err)
			}
		})
	}
}

type taskAttachmentUploadSurface struct {
	name         string
	wantSuccess  int
	wantNoUpload int
	upload       func(t *testing.T, tc *TestContext, projectID string, file taskAttachmentTestFile) (taskID string, rec *httptest.ResponseRecorder)
}

type taskAttachmentTestFile struct {
	name        string
	contentType string
	content     []byte
}

func taskAttachmentUploadSurfaces() []taskAttachmentUploadSurface {
	return []taskAttachmentUploadSurface{
		{
			name:         "task creation",
			wantSuccess:  http.StatusOK,
			wantNoUpload: http.StatusOK,
			upload: func(t *testing.T, tc *TestContext, projectID string, file taskAttachmentTestFile) (string, *httptest.ResponseRecorder) {
				t.Helper()
				title := "task attachment create surface"
				req := newTaskAttachmentMultipartRequest(t, http.MethodPost, "/tasks?project_id="+projectID, map[string]string{
					"title":    title,
					"category": "backlog",
					"priority": "2",
					"prompt":   "created with an attachment",
				}, file)
				req.Header.Set("HX-Request", "true")
				rec := httptest.NewRecorder()
				tc.echo.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					return "", rec
				}
				task, err := tc.taskRepo.GetByProjectAndTitle(targetOwnerContext(t), projectID, title)
				if err != nil {
					t.Fatalf("get created task: %v", err)
				}
				if task == nil {
					t.Fatalf("created task %q not found", title)
				}
				return task.ID, rec
			},
		},
		{
			name:         "task edit",
			wantSuccess:  http.StatusOK,
			wantNoUpload: http.StatusOK,
			upload: func(t *testing.T, tc *TestContext, projectID string, file taskAttachmentTestFile) (string, *httptest.ResponseRecorder) {
				t.Helper()
				task := tc.CreateTask(projectID).
					WithTitle("task attachment edit surface").
					WithCategory(models.CategoryBacklog).
					WithPriority(2).
					Build()
				req := newTaskAttachmentMultipartRequest(t, http.MethodPut, "/tasks/"+task.ID, map[string]string{
					"title":    task.Title,
					"category": "backlog",
					"priority": "2",
					"prompt":   task.Prompt,
				}, file)
				req.Header.Set("HX-Request", "true")
				rec := httptest.NewRecorder()
				tc.echo.ServeHTTP(rec, req)
				return task.ID, rec
			},
		},
		{
			name:         "attachment endpoint",
			wantSuccess:  http.StatusOK,
			wantNoUpload: http.StatusBadRequest,
			upload: func(t *testing.T, tc *TestContext, projectID string, file taskAttachmentTestFile) (string, *httptest.ResponseRecorder) {
				t.Helper()
				task := tc.CreateTask(projectID).
					WithTitle("task attachment endpoint surface").
					WithCategory(models.CategoryBacklog).
					Build()
				req := newTaskAttachmentMultipartRequest(t, http.MethodPost, "/tasks/"+task.ID+"/attachments", nil, file)
				req.Header.Set("HX-Request", "true")
				rec := httptest.NewRecorder()
				tc.echo.ServeHTTP(rec, req)
				return task.ID, rec
			},
		},
	}
}

func newTaskAttachmentMultipartRequest(t *testing.T, method, target string, fields map[string]string, file taskAttachmentTestFile) *http.Request {
	t.Helper()
	var files []taskAttachmentTestFile
	if file.name != "" {
		files = append(files, file)
	}
	return newTaskAttachmentMultipartRequestWithFiles(t, method, target, fields, files)
}

func newTaskAttachmentMultipartRequestWithFiles(t *testing.T, method, target string, fields map[string]string, files []taskAttachmentTestFile) *http.Request {
	t.Helper()
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	for name, value := range fields {
		if err := writer.WriteField(name, value); err != nil {
			t.Fatalf("write field %s: %v", name, err)
		}
	}
	for _, file := range files {
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", `form-data; name="files"; filename="`+file.name+`"`)
		if file.contentType != "" {
			header.Set("Content-Type", file.contentType)
		}
		part, err := writer.CreatePart(header)
		if err != nil {
			t.Fatalf("create file part: %v", err)
		}
		if _, err := part.Write(file.content); err != nil {
			t.Fatalf("write file part: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	req := httptest.NewRequest(method, target, body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func newTaskAttachmentMultipartRequestWithPaddedDelimiters(t *testing.T, method, target string, fields map[string]string, files []taskAttachmentTestFile) *http.Request {
	t.Helper()
	body, contentType := newPaddedDelimiterMultipartBody(t, fields, "files", files)
	req := httptest.NewRequest(method, target, body)
	req.Header.Set("Content-Type", contentType)
	return req
}

func newPaddedDelimiterMultipartBody(t *testing.T, fields map[string]string, fileField string, files []taskAttachmentTestFile) (*bytes.Buffer, string) {
	t.Helper()
	const boundary = "openvibely-issue-748-padded-boundary"
	body := &bytes.Buffer{}
	firstPart := true
	writeBoundary := func(final bool) {
		if firstPart {
			firstPart = false
			if final {
				fmt.Fprintf(body, "--%s-- \t\r\n", boundary)
				return
			}
			fmt.Fprintf(body, "--%s\r\n", boundary)
			return
		}
		if final {
			fmt.Fprintf(body, "\r\n--%s-- \t\r\n", boundary)
			return
		}
		fmt.Fprintf(body, "\r\n--%s \t\r\n", boundary)
	}
	for name, value := range fields {
		writeBoundary(false)
		fmt.Fprintf(body, "Content-Disposition: form-data; name=%q\r\n\r\n%s", name, value)
	}
	for _, file := range files {
		writeBoundary(false)
		fmt.Fprintf(body, "Content-Disposition: form-data; name=%q; filename=%q\r\n", fileField, file.name)
		if file.contentType != "" {
			fmt.Fprintf(body, "Content-Type: %s\r\n", file.contentType)
		}
		body.WriteString("\r\n")
		body.Write(file.content)
	}
	writeBoundary(true)
	return body, "multipart/form-data; boundary=" + boundary
}

func withTaskAttachmentUploadsDir(t *testing.T) string {
	t.Helper()
	tmpDir := t.TempDir()
	origDir := uploadsDir
	SetUploadsDir(tmpDir)
	t.Cleanup(func() { SetUploadsDir(origDir) })
	return tmpDir
}

func TestTaskAttachmentUploadsPersistEquivalentRowsAcrossSurfaces(t *testing.T) {
	for _, surface := range taskAttachmentUploadSurfaces() {
		t.Run(surface.name, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			uploadsRoot := withTaskAttachmentUploadsDir(t)

			file := taskAttachmentTestFile{
				name:    "../equivalent.txt",
				content: []byte("equivalent attachment content"),
			}
			taskID, rec := surface.upload(t, tc, project.ID, file)
			if rec.Code != surface.wantSuccess {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}

			attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), taskID)
			if err != nil {
				t.Fatalf("list attachments: %v", err)
			}
			if len(attachments) != 1 {
				t.Fatalf("expected 1 attachment, got %d", len(attachments))
			}
			att := attachments[0]
			wantPath := filepath.Join(uploadsRoot, taskID, "equivalent.txt")
			if att.TaskID != taskID || att.FileName != "equivalent.txt" || att.FilePath != wantPath || att.MediaType != "text/plain" || att.FileSize != int64(len(file.content)) {
				t.Fatalf("unexpected attachment row: %+v want task=%s file=%s type=%s size=%d", att, taskID, wantPath, "text/plain", len(file.content))
			}
			stored, err := os.ReadFile(att.FilePath)
			if err != nil {
				t.Fatalf("read stored file: %v", err)
			}
			if !bytes.Equal(stored, file.content) {
				t.Fatalf("stored content = %q, want %q", stored, file.content)
			}
		})
	}
}

func TestTaskAttachmentUploadsAllowValidMultiFileBodyAboveSingleFileRequestCapAcrossSurfaces(t *testing.T) {
	for _, tcCase := range []struct {
		name    string
		request func(t *testing.T, tc *TestContext, projectID string, files []taskAttachmentTestFile) (*http.Request, func() string)
	}{
		{
			name: "task creation",
			request: func(t *testing.T, tc *TestContext, projectID string, files []taskAttachmentTestFile) (*http.Request, func() string) {
				t.Helper()
				title := "task attachment create multi file above single cap"
				req := newTaskAttachmentMultipartRequestWithFiles(t, http.MethodPost, "/tasks?project_id="+projectID, map[string]string{
					"title":    title,
					"category": "backlog",
					"priority": "2",
					"prompt":   "created with multiple attachments",
				}, files)
				req.Header.Set("HX-Request", "true")
				return req, func() string {
					task, err := tc.taskRepo.GetByProjectAndTitle(targetOwnerContext(t), projectID, title)
					if err != nil {
						t.Fatalf("get created task: %v", err)
					}
					if task == nil {
						t.Fatalf("created task %q not found", title)
					}
					return task.ID
				}
			},
		},
		{
			name: "task edit",
			request: func(t *testing.T, tc *TestContext, projectID string, files []taskAttachmentTestFile) (*http.Request, func() string) {
				t.Helper()
				task := tc.CreateTask(projectID).
					WithTitle("task attachment edit multi file above single cap").
					WithCategory(models.CategoryBacklog).
					WithPriority(2).
					Build()
				req := newTaskAttachmentMultipartRequestWithFiles(t, http.MethodPut, "/tasks/"+task.ID, map[string]string{
					"title":    task.Title,
					"category": "backlog",
					"priority": "2",
					"prompt":   task.Prompt,
				}, files)
				req.Header.Set("HX-Request", "true")
				return req, func() string { return task.ID }
			},
		},
		{
			name: "attachment endpoint",
			request: func(t *testing.T, tc *TestContext, projectID string, files []taskAttachmentTestFile) (*http.Request, func() string) {
				t.Helper()
				task := tc.CreateTask(projectID).
					WithTitle("task attachment endpoint multi file above single cap").
					WithCategory(models.CategoryBacklog).
					Build()
				req := newTaskAttachmentMultipartRequestWithFiles(t, http.MethodPost, "/tasks/"+task.ID+"/attachments", nil, files)
				req.Header.Set("HX-Request", "true")
				return req, func() string { return task.ID }
			},
		},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			uploadsRoot := withTaskAttachmentUploadsDir(t)
			files := []taskAttachmentTestFile{
				{name: "first.bin", contentType: "application/octet-stream", content: bytes.Repeat([]byte("a"), 14<<20)},
				{name: "second.bin", contentType: "application/octet-stream", content: bytes.Repeat([]byte("b"), 14<<20)},
			}
			req, taskIDAfterUpload := tcCase.request(t, tc, project.ID, files)
			if req.ContentLength <= attachmentRequestLimit(maxUploadSize, 1) {
				t.Fatalf("test request length %d should exceed old one-file cap %d", req.ContentLength, attachmentRequestLimit(maxUploadSize, 1))
			}
			if req.ContentLength > attachmentRequestLimit(maxUploadSize, maxTaskAttachmentFilesPerRequest) {
				t.Fatalf("test request length %d should fit task request cap %d", req.ContentLength, attachmentRequestLimit(maxUploadSize, maxTaskAttachmentFilesPerRequest))
			}

			rec := httptest.NewRecorder()
			tc.echo.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}

			taskID := taskIDAfterUpload()
			attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), taskID)
			if err != nil {
				t.Fatalf("list attachments: %v", err)
			}
			if len(attachments) != len(files) {
				t.Fatalf("expected %d attachments, got %d: %+v", len(files), len(attachments), attachments)
			}
			expectedSizes := map[string]int64{
				"first.bin":  int64(len(files[0].content)),
				"second.bin": int64(len(files[1].content)),
			}
			for _, att := range attachments {
				wantSize, ok := expectedSizes[att.FileName]
				if !ok {
					t.Fatalf("unexpected attachment %q", att.FileName)
				}
				if att.FileSize != wantSize {
					t.Fatalf("attachment %s size=%d want=%d", att.FileName, att.FileSize, wantSize)
				}
				if _, err := os.Stat(filepath.Join(uploadsRoot, taskID, att.FileName)); err != nil {
					t.Fatalf("expected stored file %s: %v", att.FileName, err)
				}
			}
		})
	}
}

func TestTaskAttachmentUploadsAllowPaddedBoundaryDelimiterWhitespaceAcrossSurfaces(t *testing.T) {
	for _, tcCase := range []struct {
		name    string
		request func(t *testing.T, tc *TestContext, projectID string, files []taskAttachmentTestFile) (*http.Request, func() string)
	}{
		{
			name: "task creation",
			request: func(t *testing.T, tc *TestContext, projectID string, files []taskAttachmentTestFile) (*http.Request, func() string) {
				t.Helper()
				title := "task attachment create padded delimiter"
				req := newTaskAttachmentMultipartRequestWithPaddedDelimiters(t, http.MethodPost, "/tasks?project_id="+projectID, map[string]string{
					"title":    title,
					"category": "backlog",
					"priority": "2",
					"prompt":   "created with padded boundary attachments",
				}, files)
				req.Header.Set("HX-Request", "true")
				return req, func() string {
					task, err := tc.taskRepo.GetByProjectAndTitle(targetOwnerContext(t), projectID, title)
					if err != nil {
						t.Fatalf("get created task: %v", err)
					}
					if task == nil {
						t.Fatalf("created task %q not found", title)
					}
					return task.ID
				}
			},
		},
		{
			name: "task edit",
			request: func(t *testing.T, tc *TestContext, projectID string, files []taskAttachmentTestFile) (*http.Request, func() string) {
				t.Helper()
				task := tc.CreateTask(projectID).
					WithTitle("task attachment edit padded delimiter").
					WithCategory(models.CategoryBacklog).
					WithPriority(2).
					Build()
				req := newTaskAttachmentMultipartRequestWithPaddedDelimiters(t, http.MethodPut, "/tasks/"+task.ID, map[string]string{
					"title":    task.Title,
					"category": "backlog",
					"priority": "2",
					"prompt":   task.Prompt,
				}, files)
				req.Header.Set("HX-Request", "true")
				return req, func() string { return task.ID }
			},
		},
		{
			name: "attachment endpoint",
			request: func(t *testing.T, tc *TestContext, projectID string, files []taskAttachmentTestFile) (*http.Request, func() string) {
				t.Helper()
				task := tc.CreateTask(projectID).
					WithTitle("task attachment endpoint padded delimiter").
					WithCategory(models.CategoryBacklog).
					Build()
				req := newTaskAttachmentMultipartRequestWithPaddedDelimiters(t, http.MethodPost, "/tasks/"+task.ID+"/attachments", nil, files)
				req.Header.Set("HX-Request", "true")
				return req, func() string { return task.ID }
			},
		},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			withTaskAttachmentUploadsDir(t)
			files := []taskAttachmentTestFile{
				{name: "padded-first.bin", contentType: "application/octet-stream", content: bytes.Repeat([]byte("a"), 14<<20)},
				{name: "padded-second.bin", contentType: "application/octet-stream", content: bytes.Repeat([]byte("b"), 14<<20)},
			}
			req, taskIDAfterUpload := tcCase.request(t, tc, project.ID, files)
			if req.ContentLength <= attachmentRequestLimit(maxUploadSize, 1) {
				t.Fatalf("test request length %d should exceed old one-file cap %d", req.ContentLength, attachmentRequestLimit(maxUploadSize, 1))
			}

			rec := httptest.NewRecorder()
			tc.echo.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}

			attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), taskIDAfterUpload())
			if err != nil {
				t.Fatalf("list attachments: %v", err)
			}
			if len(attachments) != len(files) {
				t.Fatalf("expected %d attachments, got %d: %+v", len(files), len(attachments), attachments)
			}
		})
	}
}

func TestTaskAttachmentUploadsRejectOversizedFilesAcrossSurfaces(t *testing.T) {
	for _, surface := range taskAttachmentUploadSurfaces() {
		t.Run(surface.name, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			withTaskAttachmentUploadsDir(t)

			file := taskAttachmentTestFile{
				name:        "too-large.txt",
				contentType: "text/plain",
				content:     bytes.Repeat([]byte("x"), maxUploadSize+1),
			}
			taskID, rec := surface.upload(t, tc, project.ID, file)
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}

			if taskID == "" {
				tasks, err := tc.taskRepo.ListByProject(context.Background(), project.ID, "")
				if err != nil {
					t.Fatalf("list tasks: %v", err)
				}
				if len(tasks) != 0 {
					t.Fatalf("expected no task to be created, got %+v", tasks)
				}
				return
			}

			attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), taskID)
			if err != nil {
				t.Fatalf("list attachments: %v", err)
			}
			if len(attachments) != 0 {
				t.Fatalf("expected no attachments, got %+v", attachments)
			}
		})
	}
}

func TestTaskAttachmentUploadsCleanPartialFilesOnCopyFailureAcrossSurfaces(t *testing.T) {
	origCopy := taskAttachmentCopy
	taskAttachmentCopy = func(dst io.Writer, src io.Reader) (int64, error) {
		if _, err := dst.Write([]byte("partial")); err != nil {
			return 0, err
		}
		return 0, errors.New("forced copy failure")
	}
	t.Cleanup(func() { taskAttachmentCopy = origCopy })

	for _, surface := range taskAttachmentUploadSurfaces() {
		t.Run(surface.name, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			uploadsRoot := withTaskAttachmentUploadsDir(t)

			file := taskAttachmentTestFile{
				name:        "copy-failure.txt",
				contentType: "text/plain",
				content:     []byte("copy should fail"),
			}
			taskID, rec := surface.upload(t, tc, project.ID, file)
			if rec.Code != surface.wantNoUpload {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if taskID == "" {
				t.Fatalf("expected task ID")
			}
			assertNoTaskAttachmentsOrFile(t, tc, taskID, filepath.Join(uploadsRoot, taskID, "copy-failure.txt"))
		})
	}
}

func TestTaskAttachmentUploadsCleanFilesOnRepositoryFailureAcrossSurfaces(t *testing.T) {
	for _, surface := range taskAttachmentUploadSurfaces() {
		t.Run(surface.name, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			uploadsRoot := withTaskAttachmentUploadsDir(t)
			if err := tc.stores.Fixtures.FailTaskAttachmentCreation(targetOwnerContext(t)); err != nil {
				t.Fatalf("create failure trigger: %v", err)
			}

			file := taskAttachmentTestFile{
				name:        "repository-failure.txt",
				contentType: "text/plain",
				content:     []byte("repository should fail"),
			}
			taskID, rec := surface.upload(t, tc, project.ID, file)
			if rec.Code != surface.wantNoUpload {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if taskID == "" {
				t.Fatalf("expected task ID")
			}
			assertNoTaskAttachmentsOrFile(t, tc, taskID, filepath.Join(uploadsRoot, taskID, "repository-failure.txt"))
		})
	}
}

func TestTaskCreateAndEditAttachmentFormsRejectOversizedMultipartBeforeMutation(t *testing.T) {
	for _, tcCase := range []struct {
		name   string
		target func(t *testing.T, tc *TestContext, projectID string) (method string, path string, assertNoMutation func())
	}{
		{
			name: "create",
			target: func(t *testing.T, tc *TestContext, projectID string) (string, string, func()) {
				t.Helper()
				return http.MethodPost, "/tasks?project_id=" + projectID, func() {
					tasks, err := tc.taskRepo.ListByProject(targetOwnerContext(t), projectID, "")
					if err != nil {
						t.Fatalf("list tasks: %v", err)
					}
					if len(tasks) != 0 {
						t.Fatalf("expected no task to be created, got %+v", tasks)
					}
				}
			},
		},
		{
			name: "edit",
			target: func(t *testing.T, tc *TestContext, projectID string) (string, string, func()) {
				t.Helper()
				task := tc.CreateTask(projectID).WithTitle("original title").WithCategory(models.CategoryBacklog).Build()
				return http.MethodPut, "/tasks/" + task.ID, func() {
					updated, err := tc.taskRepo.GetByID(targetOwnerContext(t), task.ID)
					if err != nil {
						t.Fatalf("get task: %v", err)
					}
					if updated.Title != "original title" {
						t.Fatalf("expected task title to remain unchanged, got %q", updated.Title)
					}
					attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), task.ID)
					if err != nil {
						t.Fatalf("list attachments: %v", err)
					}
					if len(attachments) != 0 {
						t.Fatalf("expected no attachments, got %+v", attachments)
					}
				}
			},
		},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			tmpMultipartDir := t.TempDir()
			t.Setenv("TMPDIR", tmpMultipartDir)
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			withTaskAttachmentUploadsDir(t)
			method, target, assertNoMutation := tcCase.target(t, tc, project.ID)
			req, body, totalSize := newSizedMultipartUploadRequestWithFilePrefix(t, method, target, map[string]string{
				"title":    "mutated title",
				"category": "backlog",
				"priority": "2",
				"prompt":   "mutated prompt",
			}, "files", "too-large.txt", "text/plain", 30<<20, invalidMultipartBoundaryPayloadPrefix(), false)
			body.limitReadChunkSize(1)
			req.Header.Set("HX-Request", "true")
			rec := httptest.NewRecorder()
			tc.echo.ServeHTTP(rec, req)

			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("expected 413, got %d; body=%s", rec.Code, rec.Body.String())
			}
			maxRead := attachmentRequestLimit(maxUploadSize, 1) + 1
			if body.bytesRead > maxRead {
				t.Fatalf("read %d bytes, want <= %d", body.bytesRead, maxRead)
			}
			if body.bytesRead >= totalSize {
				t.Fatalf("read full oversized body: read=%d total=%d", body.bytesRead, totalSize)
			}
			assertNoMutation()
			assertDirEmpty(t, tmpMultipartDir)
		})
	}
}

func TestUploadAttachment_OversizedMultipartRequestIsBoundedBeforePersistence(t *testing.T) {
	tmpMultipartDir := t.TempDir()
	t.Setenv("TMPDIR", tmpMultipartDir)
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	uploadsRoot := withTaskAttachmentUploadsDir(t)

	req, body, totalSize := newSizedMultipartUploadRequestWithFilePrefix(t, http.MethodPost, "/tasks/"+task.ID+"/attachments", nil, "files", "too-large.txt", "text/plain", 30<<20, invalidMultipartBoundaryPayloadPrefix(), false)
	body.limitReadChunkSize(1)
	rec := httptest.NewRecorder()
	tc.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d; body=%s", rec.Code, rec.Body.String())
	}
	maxRead := attachmentRequestLimit(maxUploadSize, 1) + 1
	if body.bytesRead > maxRead {
		t.Fatalf("read %d bytes, want <= %d", body.bytesRead, maxRead)
	}
	if body.bytesRead >= totalSize {
		t.Fatalf("read full oversized body: read=%d total=%d", body.bytesRead, totalSize)
	}

	attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), task.ID)
	if err != nil {
		t.Fatalf("list attachments: %v", err)
	}
	if len(attachments) != 0 {
		t.Fatalf("expected no attachments, got %+v", attachments)
	}
	if _, err := os.Stat(filepath.Join(uploadsRoot, task.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no task attachment directory, stat err=%v", err)
	}
	assertDirEmpty(t, tmpMultipartDir)
}

func assertNoTaskAttachmentsOrFile(t *testing.T, tc *TestContext, taskID, path string) {
	t.Helper()
	attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), taskID)
	if err != nil {
		t.Fatalf("list attachments: %v", err)
	}
	if len(attachments) != 0 {
		t.Fatalf("expected no attachments, got %+v", attachments)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected partial file %s to be removed, stat err=%v", path, err)
	}
}

type countingReadCloser struct {
	r         io.Reader
	bytesRead int64
}

func (r *countingReadCloser) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.bytesRead += int64(n)
	return n, err
}

func (r *countingReadCloser) Close() error { return nil }

// limitReadChunkSize splits multipart headers across reads; the bulk payload after
// the leading bytes is read normally so a 30MB body does not take ~30M reads.
func (r *countingReadCloser) limitReadChunkSize(max int) {
	r.r = &maxChunkReader{r: r.r, max: max, remaining: 64 << 10}
}

type maxChunkReader struct {
	r         io.Reader
	max       int
	remaining int64
}

func (r *maxChunkReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return r.r.Read(p)
	}
	if len(p) > r.max {
		p = p[:r.max]
	}
	n, err := r.r.Read(p)
	r.remaining -= int64(n)
	return n, err
}

type repeatedByteReader struct {
	remaining int64
}

func (r *repeatedByteReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	for i := range p {
		p[i] = 'x'
	}
	r.remaining -= int64(len(p))
	return len(p), nil
}

func newSizedMultipartUploadRequest(t *testing.T, method, target string, fields map[string]string, fileField, filename, contentType string, fileSize int64, setContentLength bool) (*http.Request, *countingReadCloser, int64) {
	t.Helper()
	return newSizedMultipartUploadRequestWithFilePrefix(t, method, target, fields, fileField, filename, contentType, fileSize, nil, setContentLength)
}

func newSizedMultipartUploadRequestWithFilePrefix(t *testing.T, method, target string, fields map[string]string, fileField, filename, contentType string, fileSize int64, filePrefix []byte, setContentLength bool) (*http.Request, *countingReadCloser, int64) {
	t.Helper()
	const boundary = "openvibely-issue-748-boundary"
	if int64(len(filePrefix)) > fileSize {
		t.Fatalf("file prefix length %d exceeds file size %d", len(filePrefix), fileSize)
	}
	var prefix bytes.Buffer
	for name, value := range fields {
		fmt.Fprintf(&prefix, "--%s\r\nContent-Disposition: form-data; name=%q\r\n\r\n%s\r\n", boundary, name, value)
	}
	fmt.Fprintf(&prefix, "--%s\r\nContent-Disposition: form-data; name=%q; filename=%q\r\n", boundary, fileField, filename)
	if contentType != "" {
		fmt.Fprintf(&prefix, "Content-Type: %s\r\n", contentType)
	}
	prefix.WriteString("\r\n")
	suffix := []byte("\r\n--" + boundary + "--\r\n")
	totalSize := int64(prefix.Len()) + fileSize + int64(len(suffix))
	body := &countingReadCloser{r: io.MultiReader(bytes.NewReader(prefix.Bytes()), bytes.NewReader(filePrefix), &repeatedByteReader{remaining: fileSize - int64(len(filePrefix))}, bytes.NewReader(suffix))}
	req := httptest.NewRequest(method, target, body)
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	if setContentLength {
		req.ContentLength = totalSize
	}
	return req, body, totalSize
}

func invalidMultipartBoundaryPayloadPrefix() []byte {
	const boundary = "openvibely-issue-748-boundary"
	return []byte("\r\n--" + boundary + "X\r\n\r\n")
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected %s to be empty, found %d entries", dir, len(entries))
	}
}
func uploadTaskAttachmentFilesForTest(t *testing.T, tc *TestContext, method, target string, fields map[string]string, files []taskAttachmentTestFile) *httptest.ResponseRecorder {
	t.Helper()
	req := newTaskAttachmentMultipartRequestWithFiles(t, method, target, fields, files)
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	tc.echo.ServeHTTP(rec, req)
	return rec
}

func assertIndependentTaskAttachments(t *testing.T, tc *TestContext, taskID string, wantContents map[string][]byte) []models.Attachment {
	t.Helper()
	attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), taskID)
	if err != nil {
		t.Fatalf("list attachments: %v", err)
	}
	if len(attachments) != len(wantContents) {
		t.Fatalf("expected %d attachments, got %d: %+v", len(wantContents), len(attachments), attachments)
	}
	seenPaths := make(map[string]bool, len(attachments))
	for _, attachment := range attachments {
		if seenPaths[attachment.FilePath] {
			t.Fatalf("attachments share path: %+v", attachments)
		}
		seenPaths[attachment.FilePath] = true
		want, ok := wantContents[attachment.FileName]
		if !ok {
			t.Fatalf("unexpected attachment filename %q: %+v", attachment.FileName, attachments)
		}
		got, err := os.ReadFile(attachment.FilePath)
		if err != nil {
			t.Fatalf("read %s: %v", attachment.FilePath, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("attachment %s content=%q want=%q", attachment.FileName, got, want)
		}
	}
	return attachments
}

func TestTaskAttachmentDuplicateNamesPersistIndependentlyAcrossSurfaces(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(t *testing.T, tc *TestContext, projectID string) (taskID, method, target string, fields map[string]string)
		getTaskID func(t *testing.T, tc *TestContext, projectID string) string
	}{
		{
			name: "task creation",
			setup: func(t *testing.T, _ *TestContext, projectID string) (string, string, string, map[string]string) {
				t.Helper()
				return "", http.MethodPost, "/tasks?project_id=" + projectID, map[string]string{
					"title":    "duplicate attachment create",
					"category": "backlog",
					"priority": "2",
					"prompt":   "created with duplicate attachments",
				}
			},
			getTaskID: func(t *testing.T, tc *TestContext, projectID string) string {
				t.Helper()
				task, err := tc.taskRepo.GetByProjectAndTitle(targetOwnerContext(t), projectID, "duplicate attachment create")
				if err != nil || task == nil {
					t.Fatalf("get created task: task=%+v err=%v", task, err)
				}
				return task.ID
			},
		},
		{
			name: "task editing",
			setup: func(t *testing.T, tc *TestContext, projectID string) (string, string, string, map[string]string) {
				t.Helper()
				task := tc.CreateTask(projectID).WithTitle("duplicate attachment edit").WithCategory(models.CategoryBacklog).Build()
				return task.ID, http.MethodPut, "/tasks/" + task.ID, map[string]string{
					"title":    task.Title,
					"category": "backlog",
					"priority": "2",
					"prompt":   task.Prompt,
				}
			},
		},
		{
			name: "dedicated attachment endpoint",
			setup: func(t *testing.T, tc *TestContext, projectID string) (string, string, string, map[string]string) {
				t.Helper()
				task := tc.CreateTask(projectID).WithTitle("duplicate attachment endpoint").WithCategory(models.CategoryBacklog).Build()
				return task.ID, http.MethodPost, "/tasks/" + task.ID + "/attachments", nil
			},
		},
	}

	for _, tcCase := range cases {
		t.Run(tcCase.name, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			withTaskAttachmentUploadsDir(t)
			taskID, method, target, fields := tcCase.setup(t, tc, project.ID)
			rec := uploadTaskAttachmentFilesForTest(t, tc, method, target, fields, []taskAttachmentTestFile{
				{name: "same.txt", contentType: "text/plain", content: []byte("content A")},
				{name: "same.txt", contentType: "text/plain", content: []byte("content B")},
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if taskID == "" {
				taskID = tcCase.getTaskID(t, tc, project.ID)
			}
			assertIndependentTaskAttachments(t, tc, taskID, map[string][]byte{
				"same.txt":   []byte("content A"),
				"same-1.txt": []byte("content B"),
			})
		})
	}
}

func TestUploadAttachment_DuplicateNameAcrossRequestsPreservesBothFiles(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).WithCategory(models.CategoryBacklog).Build()
	withTaskAttachmentUploadsDir(t)

	for _, content := range [][]byte{[]byte("content A"), []byte("content B")} {
		rec := uploadTaskAttachmentFilesForTest(t, tc, http.MethodPost, "/tasks/"+task.ID+"/attachments", nil, []taskAttachmentTestFile{{name: "same.txt", contentType: "text/plain", content: content}})
		if rec.Code != http.StatusOK {
			t.Fatalf("upload status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	assertIndependentTaskAttachments(t, tc, task.ID, map[string][]byte{
		"same.txt":   []byte("content A"),
		"same-1.txt": []byte("content B"),
	})
}

func TestTaskAttachmentDuplicateDeletionPreservesSurvivorForExecutionReconciliation(t *testing.T) {
	for _, deleteIndex := range []int{0, 1} {
		t.Run(fmt.Sprintf("delete-%d", deleteIndex), func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			task := tc.CreateTask(project.ID).WithCategory(models.CategoryBacklog).Build()
			withTaskAttachmentUploadsDir(t)
			rec := uploadTaskAttachmentFilesForTest(t, tc, http.MethodPost, "/tasks/"+task.ID+"/attachments", nil, []taskAttachmentTestFile{
				{name: "same.txt", contentType: "text/plain", content: []byte("content A")},
				{name: "same.txt", contentType: "text/plain", content: []byte("content B")},
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("upload status=%d body=%s", rec.Code, rec.Body.String())
			}
			attachments := assertIndependentTaskAttachments(t, tc, task.ID, map[string][]byte{
				"same.txt":   []byte("content A"),
				"same-1.txt": []byte("content B"),
			})
			deleted := attachments[deleteIndex]
			if rec := tc.HTTP().Delete("/attachments/" + deleted.ID + "?project_id=" + url.QueryEscape(project.ID)).Execute(); rec.Code != http.StatusOK {
				t.Fatalf("delete status=%d body=%s", rec.Code, rec.Body.String())
			}

			remaining, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), task.ID)
			if err != nil {
				t.Fatalf("list remaining attachments: %v", err)
			}
			if len(remaining) != 1 {
				t.Fatalf("expected one remaining attachment, got %+v", remaining)
			}
			want := []byte("content A")
			if remaining[0].FileName == "same-1.txt" {
				want = []byte("content B")
			}
			stored, err := os.ReadFile(remaining[0].FilePath)
			if err != nil {
				t.Fatalf("read remaining attachment: %v", err)
			}
			if !bytes.Equal(stored, want) {
				t.Fatalf("remaining content=%q want=%q", stored, want)
			}

			// Execute the real task path so runtime reconciliation and the model-bound
			// attachment set prove that the surviving row remains usable.
			agent := createAgent(t, tc.llmConfigRepo)
			mock := testutil.NewMockLLMCaller()
			mock.Response = "done"
			mock.TextOnly = "done"
			tc.handler.llmSvc.SetLLMCaller(mock)
			if _, err := tc.handler.llmSvc.ExecuteTaskWithAgent(targetOwnerContext(t), *task, *agent); err != nil {
				t.Fatalf("execute task with surviving attachment: %v", err)
			}
			call := mock.LastCall()
			if len(call.Attachments) != 1 {
				t.Fatalf("expected one model-bound attachment, got %+v", call.Attachments)
			}
			if call.Attachments[0].ID != remaining[0].ID || call.Attachments[0].FilePath != remaining[0].FilePath {
				t.Fatalf("model-bound attachment=%+v want surviving row=%+v", call.Attachments[0], remaining[0])
			}
			boundContent, err := os.ReadFile(call.Attachments[0].FilePath)
			if err != nil {
				t.Fatalf("read model-bound attachment: %v", err)
			}
			if !bytes.Equal(boundContent, want) {
				t.Fatalf("model-bound content=%q want=%q", boundContent, want)
			}
		})
	}
}

func TestTaskAttachmentCollidingRepositoryFailurePreservesExistingPublication(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).WithCategory(models.CategoryBacklog).Build()
	uploadsRoot := withTaskAttachmentUploadsDir(t)
	if rec := uploadTaskAttachmentFilesForTest(t, tc, http.MethodPost, "/tasks/"+task.ID+"/attachments", nil, []taskAttachmentTestFile{{name: "same.txt", content: []byte("original")}}); rec.Code != http.StatusOK {
		t.Fatalf("initial upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := tc.stores.Fixtures.FailTaskAttachmentCreation(context.Background()); err != nil {
		t.Fatalf("create failure trigger: %v", err)
	}

	rec := uploadTaskAttachmentFilesForTest(t, tc, http.MethodPost, "/tasks/"+task.ID+"/attachments", nil, []taskAttachmentTestFile{{name: "same.txt", content: []byte("replacement")}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("colliding failure status=%d body=%s", rec.Code, rec.Body.String())
	}
	attachments := assertIndependentTaskAttachments(t, tc, task.ID, map[string][]byte{"same.txt": []byte("original")})
	if len(attachments) != 1 {
		t.Fatalf("expected only original metadata row, got %+v", attachments)
	}
	entries, err := os.ReadDir(filepath.Join(uploadsRoot, task.ID))
	if err != nil {
		t.Fatalf("read task attachment directory: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "same.txt" {
		t.Fatalf("unexpected files after metadata failure: %+v", entries)
	}
}

func TestUploadAttachment_ListFailureDoesNotAllocateCollidingDestination(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).WithCategory(models.CategoryBacklog).Build()
	uploadsRoot := withTaskAttachmentUploadsDir(t)
	stalePath := filepath.Join(uploadsRoot, task.ID, "same.txt")
	if err := os.MkdirAll(filepath.Dir(stalePath), 0755); err != nil {
		t.Fatalf("create task attachment directory: %v", err)
	}
	if err := os.WriteFile(stalePath, []byte("stale bytes"), 0644); err != nil {
		t.Fatalf("write stale attachment: %v", err)
	}
	stale := &models.Attachment{
		TaskID:    task.ID,
		FileName:  "same.txt",
		FilePath:  stalePath,
		MediaType: "text/plain",
		FileSize:  int64(len("stale bytes")),
	}
	if err := tc.attachmentRepo.Create(targetOwnerContext(t), stale); err != nil {
		t.Fatalf("create stale attachment row: %v", err)
	}
	if err := os.Remove(stalePath); err != nil {
		t.Fatalf("remove stale attachment file: %v", err)
	}

	originalList := taskAttachmentListByTask
	taskAttachmentListByTask = func(context.Context, taskAttachmentLister, string) ([]models.Attachment, error) {
		return nil, errors.New("forced attachment list failure")
	}
	t.Cleanup(func() { taskAttachmentListByTask = originalList })

	rec := uploadTaskAttachmentFilesForTest(t, tc, http.MethodPost, "/tasks/"+task.ID+"/attachments", nil, []taskAttachmentTestFile{{name: "same.txt", content: []byte("replacement")}})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("list failure status=%d body=%s", rec.Code, rec.Body.String())
	}
	attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), task.ID)
	if err != nil {
		t.Fatalf("list attachments after failure: %v", err)
	}
	if len(attachments) != 1 || attachments[0].ID != stale.ID || attachments[0].FilePath != stalePath {
		t.Fatalf("unexpected attachment rows after list failure: %+v", attachments)
	}
	entries, err := os.ReadDir(filepath.Join(uploadsRoot, task.ID))
	if err != nil {
		t.Fatalf("read task attachment directory: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected no destination files after list failure, found %+v", entries)
	}
}

func TestTaskAttachmentCollidingCopyFailurePreservesExistingPublication(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).WithCategory(models.CategoryBacklog).Build()
	uploadsRoot := withTaskAttachmentUploadsDir(t)
	if rec := uploadTaskAttachmentFilesForTest(t, tc, http.MethodPost, "/tasks/"+task.ID+"/attachments", nil, []taskAttachmentTestFile{{name: "same.txt", content: []byte("original")}}); rec.Code != http.StatusOK {
		t.Fatalf("initial upload status=%d body=%s", rec.Code, rec.Body.String())
	}

	originalCopy := taskAttachmentCopy
	taskAttachmentCopy = func(dst io.Writer, src io.Reader) (int64, error) {
		if _, err := dst.Write([]byte("partial replacement")); err != nil {
			return 0, err
		}
		return 0, errors.New("forced colliding copy failure")
	}
	t.Cleanup(func() { taskAttachmentCopy = originalCopy })

	rec := uploadTaskAttachmentFilesForTest(t, tc, http.MethodPost, "/tasks/"+task.ID+"/attachments", nil, []taskAttachmentTestFile{{name: "same.txt", content: []byte("replacement")}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("colliding failure status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertIndependentTaskAttachments(t, tc, task.ID, map[string][]byte{"same.txt": []byte("original")})
	entries, err := os.ReadDir(filepath.Join(uploadsRoot, task.ID))
	if err != nil {
		t.Fatalf("read task attachment directory: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "same.txt" {
		t.Fatalf("unexpected files after copy failure: %+v", entries)
	}
}

func TestDeleteAttachment_NotFound(t *testing.T) {
	tc := NewStoreTestContext(t)
	rec := tc.HTTP().Delete("/attachments/nonexistent-attachment").Execute()
	tc.Assert(rec).StatusCode(http.StatusNotFound)
}

func TestDeleteAttachment_Success(t *testing.T) {
	tc := NewStoreTestContext(t)
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).Build()

	tmpDir := t.TempDir()
	attachmentPath := filepath.Join(tmpDir, task.ID, "test.txt")
	if err := os.MkdirAll(filepath.Dir(attachmentPath), 0755); err != nil {
		t.Fatalf("create attachment dir: %v", err)
	}
	if err := os.WriteFile(attachmentPath, []byte("test"), 0644); err != nil {
		t.Fatalf("write attachment file: %v", err)
	}

	attachment := &models.Attachment{
		TaskID:    task.ID,
		FileName:  "test.txt",
		FilePath:  attachmentPath,
		MediaType: "text/plain",
		FileSize:  4,
	}
	if err := tc.attachmentRepo.Create(targetOwnerContext(t), attachment); err != nil {
		t.Fatalf("create attachment: %v", err)
	}

	rec := tc.HTTP().Delete("/attachments/" + attachment.ID + "?project_id=" + url.QueryEscape(p.ID)).Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	if !strings.Contains(rec.Body.String(), `id="attachment-list"`) || !strings.Contains(rec.Body.String(), "No files yet.") {
		t.Fatalf("expected updated empty attachment list, body=%s", rec.Body.String())
	}

	attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), task.ID)
	if err != nil {
		t.Fatalf("list attachments: %v", err)
	}
	if len(attachments) != 0 {
		t.Fatalf("expected attachment row deleted, got %+v", attachments)
	}
	if _, err := os.Stat(attachmentPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected attachment file deleted, stat err=%v", err)
	}
}

func TestDeleteAttachment_RejectsCrossProjectBeforeDeletingRowOrFile(t *testing.T) {
	for _, tcCase := range []struct {
		name               string
		target             func(attachmentID, foreignProjectID string) string
		useSelectedProject bool
	}{
		{
			name: "query project",
			target: func(attachmentID, foreignProjectID string) string {
				return "/attachments/" + attachmentID + "?project_id=" + url.QueryEscape(foreignProjectID)
			},
		},
		{
			name:               "selected project",
			target:             func(attachmentID, foreignProjectID string) string { return "/attachments/" + attachmentID },
			useSelectedProject: true,
		},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			owningProject := tc.CreateProject().WithName("Attachment delete owner").Build()
			foreignProject := tc.CreateProject().WithName("Attachment delete foreign").Build()
			task := tc.CreateTask(owningProject.ID).Build()
			if tcCase.useSelectedProject {
				if err := tc.settingsRepo.Set(targetOwnerContext(t), uiPreferenceSelectedProjectIDKey, foreignProject.ID); err != nil {
					t.Fatalf("set selected project: %v", err)
				}
			}

			tmpDir := t.TempDir()
			attachmentPath := filepath.Join(tmpDir, task.ID, "secret.txt")
			if err := os.MkdirAll(filepath.Dir(attachmentPath), 0755); err != nil {
				t.Fatalf("create attachment dir: %v", err)
			}
			content := []byte("project A secret")
			if err := os.WriteFile(attachmentPath, content, 0644); err != nil {
				t.Fatalf("write attachment file: %v", err)
			}

			attachment := &models.Attachment{
				TaskID:    task.ID,
				FileName:  "secret.txt",
				FilePath:  attachmentPath,
				MediaType: "text/plain",
				FileSize:  int64(len(content)),
			}
			if err := tc.attachmentRepo.Create(targetOwnerContext(t), attachment); err != nil {
				t.Fatalf("create attachment: %v", err)
			}

			rec := tc.HTTP().Delete(tcCase.target(attachment.ID, foreignProject.ID)).Execute()
			tc.Assert(rec).StatusCode(http.StatusNotFound)

			attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), task.ID)
			if err != nil {
				t.Fatalf("list attachments: %v", err)
			}
			if len(attachments) != 1 || attachments[0].ID != attachment.ID {
				t.Fatalf("expected original attachment row to remain, got %+v", attachments)
			}
			stored, err := os.ReadFile(attachmentPath)
			if err != nil {
				t.Fatalf("read attachment file: %v", err)
			}
			if !bytes.Equal(stored, content) {
				t.Fatalf("attachment file content=%q want=%q", stored, content)
			}
		})
	}
}

func TestTaskFilesTabIncludesGeneratedOutputs(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	execution := tc.CreateExecution(task.ID, "").Build()
	file := &models.GeneratedFile{ProjectID: project.ID, ExecutionID: execution.ID, FileName: "report.docx", FilePath: filepath.Join(t.TempDir(), "report.docx"), MediaType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", FileSize: 42}
	if err := tc.attachmentRepo.CreateGeneratedFile(targetOwnerContext(t), file); err != nil {
		t.Fatal(err)
	}
	rec := tc.HTTP().Get("/tasks/" + task.ID + "/attachments?project_id=" + url.QueryEscape(project.ID)).Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	if !strings.Contains(rec.Body.String(), "/files/"+file.ID) || !strings.Contains(rec.Body.String(), "report.docx") {
		t.Fatalf("generated file missing from task Files tab: %s", rec.Body.String())
	}
	other := tc.CreateTask(project.ID).WithTitle("Other task").Build()
	rec = tc.HTTP().Get("/tasks/" + other.ID + "/attachments?project_id=" + url.QueryEscape(project.ID)).Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	if strings.Contains(rec.Body.String(), file.ID) {
		t.Fatal("Files tab included another task's output")
	}
}

func assertTaskAttachmentLimitToast(t *testing.T, rec *httptest.ResponseRecorder, count int) {
	t.Helper()
	var triggers struct {
		Toast struct{ Message, Status string } `json:"openvibelyToast"`
	}
	header := rec.Header().Get("HX-Trigger")
	if err := json.Unmarshal([]byte(header), &triggers); err != nil {
		t.Fatalf("expected toast trigger, got %q: %v", header, err)
	}
	want := fmt.Sprintf("You selected %d files, which exceeds the limit of 10 per upload.", count)
	if triggers.Toast.Status != "failed" || triggers.Toast.Message != want {
		t.Fatalf("unexpected file limit toast: %s", header)
	}
}

func TestTaskAttachmentUploadRejectsTooManyFilesBeforePersistence(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	withTaskAttachmentUploadsDir(t)
	task := tc.CreateTask(project.ID).WithCategory(models.CategoryBacklog).Build()
	var files []taskAttachmentTestFile
	for i := 0; i < maxTaskAttachmentFilesPerRequest+1; i++ {
		files = append(files, taskAttachmentTestFile{name: fmt.Sprintf("file-%02d.txt", i), contentType: "text/plain", content: []byte("x")})
	}
	req := newTaskAttachmentMultipartRequestWithFiles(t, http.MethodPost, "/tasks/"+task.ID+"/attachments", nil, files)
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()

	tc.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for %d files, got %d; body=%s", len(files), rec.Code, rec.Body.String())
	}
	assertTaskAttachmentLimitToast(t, rec, len(files))
	attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), task.ID)
	if err != nil {
		t.Fatalf("list attachments: %v", err)
	}
	if len(attachments) != 0 {
		t.Fatalf("expected no attachments persisted, got %d", len(attachments))
	}
}

func TestTaskAttachmentUploadAcceptsExactlyMaxFilesPerRequest(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	withTaskAttachmentUploadsDir(t)
	task := tc.CreateTask(project.ID).WithCategory(models.CategoryBacklog).Build()
	var files []taskAttachmentTestFile
	for i := 0; i < maxTaskAttachmentFilesPerRequest; i++ {
		files = append(files, taskAttachmentTestFile{name: fmt.Sprintf("file-%02d.txt", i), contentType: "text/plain", content: []byte("x")})
	}
	req := newTaskAttachmentMultipartRequestWithFiles(t, http.MethodPost, "/tasks/"+task.ID+"/attachments", nil, files)
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()

	tc.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for %d files, got %d; body=%s", len(files), rec.Code, rec.Body.String())
	}
	attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), task.ID)
	if err != nil {
		t.Fatalf("list attachments: %v", err)
	}
	if len(attachments) != len(files) {
		t.Fatalf("expected %d attachments persisted, got %d", len(files), len(attachments))
	}
}

func TestTaskCreateAndEditAttachmentFormsEnforceFileCountLimit(t *testing.T) {
	for _, count := range []int{maxTaskAttachmentFilesPerRequest, maxTaskAttachmentFilesPerRequest + 1, maxTaskAttachmentFilesPerRequest + 5} {
		var files []taskAttachmentTestFile
		for i := 0; i < count; i++ {
			files = append(files, taskAttachmentTestFile{name: fmt.Sprintf("file-%02d.txt", i), contentType: "text/plain", content: []byte("x")})
		}
		wantCode := http.StatusOK
		if count > maxTaskAttachmentFilesPerRequest {
			wantCode = http.StatusBadRequest
		}

		t.Run(fmt.Sprintf("create/%d", count), func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			withTaskAttachmentUploadsDir(t)
			title := fmt.Sprintf("file count create %d", count)
			req := newTaskAttachmentMultipartRequestWithFiles(t, http.MethodPost, "/tasks?project_id="+project.ID, map[string]string{
				"title": title, "category": "backlog", "priority": "2", "prompt": "created with files",
			}, files)
			req.Header.Set("HX-Request", "true")
			rec := httptest.NewRecorder()
			tc.echo.ServeHTTP(rec, req)
			if rec.Code != wantCode {
				t.Fatalf("expected %d for %d files, got %d; body=%s", wantCode, count, rec.Code, rec.Body.String())
			}
			task, err := tc.taskRepo.GetByProjectAndTitle(targetOwnerContext(t), project.ID, title)
			if err != nil {
				t.Fatalf("get created task: %v", err)
			}
			if wantCode != http.StatusOK {
				assertTaskAttachmentLimitToast(t, rec, len(files))
				if task != nil {
					t.Fatalf("expected no task created for rejected upload, got %s", task.ID)
				}
				return
			}
			if task == nil {
				t.Fatalf("created task %q not found", title)
			}
			attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), task.ID)
			if err != nil {
				t.Fatalf("list attachments: %v", err)
			}
			if len(attachments) != count {
				t.Fatalf("expected %d attachments, got %d", count, len(attachments))
			}
		})

		t.Run(fmt.Sprintf("edit/%d", count), func(t *testing.T) {
			tc := NewStoreTestContext(t)
			project := tc.CreateProject().Build()
			withTaskAttachmentUploadsDir(t)
			task := tc.CreateTask(project.ID).WithTitle("file count edit").WithCategory(models.CategoryBacklog).WithPriority(2).Build()
			req := newTaskAttachmentMultipartRequestWithFiles(t, http.MethodPut, "/tasks/"+task.ID, map[string]string{
				"title": task.Title, "category": "backlog", "priority": "2", "prompt": task.Prompt,
			}, files)
			req.Header.Set("HX-Request", "true")
			rec := httptest.NewRecorder()
			tc.echo.ServeHTTP(rec, req)
			if rec.Code != wantCode {
				t.Fatalf("expected %d for %d files, got %d; body=%s", wantCode, count, rec.Code, rec.Body.String())
			}
			attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), task.ID)
			if err != nil {
				t.Fatalf("list attachments: %v", err)
			}
			wantAttachments := 0
			if wantCode == http.StatusOK {
				wantAttachments = count
			} else {
				assertTaskAttachmentLimitToast(t, rec, len(files))
			}
			if len(attachments) != wantAttachments {
				t.Fatalf("expected %d attachments, got %d", wantAttachments, len(attachments))
			}
		})
	}
}

func TestTaskAttachmentAggregateByteLimitAppliesWithinFileCount(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	withTaskAttachmentUploadsDir(t)
	task := tc.CreateTask(project.ID).WithCategory(models.CategoryBacklog).Build()
	req := newTaskAttachmentMultipartRequestWithFiles(t, http.MethodPost, "/tasks/"+task.ID+"/attachments", nil, []taskAttachmentTestFile{
		{name: "small.txt", contentType: "text/plain", content: []byte("x")},
	})
	// A single small file within the file-count limit must still be refused when the declared body exceeds the aggregate cap.
	req.ContentLength = attachmentRequestLimit(filecontent.MaxVideoBytes, maxTaskAttachmentFilesPerRequest) + 1
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()

	tc.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized aggregate body, got %d; body=%s", rec.Code, rec.Body.String())
	}
	attachments, err := tc.attachmentRepo.ListByTask(targetOwnerContext(t), task.ID)
	if err != nil {
		t.Fatalf("list attachments: %v", err)
	}
	if len(attachments) != 0 {
		t.Fatalf("expected no attachments persisted, got %d", len(attachments))
	}
}
