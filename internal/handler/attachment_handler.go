package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/pkg/filecontent"
	"github.com/openvibely/openvibely/web/templates/components"
)

const (
	maxUploadSize                     = 25 << 20 // Ordinary file limit; video is bounded separately.
	maxTaskAttachmentFilesPerRequest  = 10       // Bound browser task attachment batches while preserving existing multi-file uploads.
	multipartRequestOverheadAllowance = 1 << 20  // 1 MB for boundaries and form fields
)

var uploadsDir = "uploads"

var (
	taskAttachmentMkdirAll = os.MkdirAll
	taskAttachmentCreate   = os.Create
	taskAttachmentCopy     = io.Copy
	taskAttachmentRemove   = os.Remove
)

type taskAttachmentLister interface {
	ListByTask(context.Context, string) ([]models.Attachment, error)
}

var taskAttachmentListByTask = func(ctx context.Context, repo taskAttachmentLister, taskID string) ([]models.Attachment, error) {
	return repo.ListByTask(ctx, taskID)
}

func attachmentRequestLimit(maxFileSize int64, maxFiles int) int64 {
	if maxFiles < 1 {
		maxFiles = 1
	}
	return maxFileSize*int64(maxFiles) + multipartRequestOverheadAllowance
}

func isMultipartContentType(contentType string) bool {
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	return strings.HasPrefix(contentType, "multipart/")
}

func parseBoundedMultipartForm(c echo.Context, maxFileSize int64, maxFiles int) (*multipart.Form, error) {
	req := c.Request()
	if req.MultipartForm != nil {
		return req.MultipartForm, nil
	}
	contentType := req.Header.Get("Content-Type")
	if !isMultipartContentType(contentType) {
		return nil, nil
	}
	maxRequestBytes := attachmentRequestLimit(maxFileSize, maxFiles)
	if maxFileSize == filecontent.MaxVideoBytes && maxRequestBytes > 250<<20+multipartRequestOverheadAllowance {
		maxRequestBytes = 250<<20 + multipartRequestOverheadAllowance
	}
	if req.ContentLength > maxRequestBytes {
		return nil, echo.NewHTTPError(http.StatusRequestEntityTooLarge, "request body too large")
	}

	boundedBody := http.MaxBytesReader(c.Response(), req.Body, maxRequestBytes)
	if maxFiles > 1 {
		limitedBody, err := newMultipartFileLimitReadCloser(contentType, boundedBody, maxFileSize)
		if err != nil {
			return nil, err
		}
		req.Body = limitedBody
	} else {
		req.Body = boundedBody
	}

	if err := req.ParseMultipartForm(8 << 20); err != nil {
		if req.MultipartForm != nil {
			_ = req.MultipartForm.RemoveAll()
		}
		if isRequestTooLargeError(err) {
			return nil, echo.NewHTTPError(http.StatusRequestEntityTooLarge, "request body too large")
		}
		return nil, err
	}
	return req.MultipartForm, nil
}

func parseTaskAttachmentForm(c echo.Context, logScope string) (*multipart.Form, error) {
	form, err := parseBoundedMultipartForm(c, filecontent.MaxVideoBytes, maxTaskAttachmentFilesPerRequest)
	if err == nil {
		if form != nil {
			// Only the "files" field is persisted by task attachment handlers, so only it is counted.
			if count := len(form.File["files"]); count > maxTaskAttachmentFilesPerRequest {
				_ = form.RemoveAll()
				if isHTMX(c) {
					setHTMXToast(c, fmt.Sprintf("You selected %d files, which exceeds the limit of %d per upload.", count, maxTaskAttachmentFilesPerRequest), "failed")
				}
				return nil, echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("maximum %d files per upload", maxTaskAttachmentFilesPerRequest))
			}
			for _, files := range form.File {
				for _, file := range files {
					if validationErr := validateFileUpload(file); validationErr != nil {
						return nil, echo.NewHTTPError(http.StatusBadRequest, validationErr.Error())
					}
				}
			}
		}
		return form, nil
	}

	applog.Infof("[handler] %s error parsing form: %v", logScope, err)
	var httpErr *echo.HTTPError
	if errors.As(err, &httpErr) {
		return nil, httpErr
	}
	return nil, echo.NewHTTPError(http.StatusBadRequest, "failed to parse form")
}

type multipartFileLimitReadCloser struct {
	currentLimit int64
	src          io.ReadCloser
	boundary     []byte
	maxFileSize  int64
	pending      []byte
	inBody       bool
	currentFile  bool
	fileBytes    int64
}

func newMultipartFileLimitReadCloser(contentType string, src io.ReadCloser, maxFileSize int64) (io.ReadCloser, error) {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, err
	}
	boundary := params["boundary"]
	if boundary == "" {
		return nil, http.ErrMissingBoundary
	}
	return &multipartFileLimitReadCloser{
		src:         src,
		boundary:    []byte("\r\n--" + boundary),
		maxFileSize: maxFileSize,
	}, nil
}

func (r *multipartFileLimitReadCloser) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	if n > 0 {
		if scanErr := r.scan(p[:n]); scanErr != nil {
			return 0, scanErr
		}
	}
	return n, err
}

func (r *multipartFileLimitReadCloser) Close() error {
	return r.src.Close()
}

func (r *multipartFileLimitReadCloser) scan(data []byte) error {
	r.pending = append(r.pending, data...)
	for len(r.pending) > 0 {
		if !r.inBody {
			idx := bytes.Index(r.pending, []byte("\r\n\r\n"))
			if idx < 0 {
				if int64(len(r.pending)) > multipartRequestOverheadAllowance {
					return echo.NewHTTPError(http.StatusRequestEntityTooLarge, "request body too large")
				}
				return nil
			}
			headerBlock := r.pending[:idx+len("\r\n\r\n")]
			r.currentFile = isMultipartFileHeader(headerBlock)
			r.currentLimit = r.maxFileSize
			if r.currentFile && r.maxFileSize == filecontent.MaxVideoBytes {
				for _, line := range strings.Split(string(headerBlock), "\r\n") {
					pair := strings.SplitN(line, ":", 2)
					if len(pair) != 2 || !strings.EqualFold(strings.TrimSpace(pair[0]), "Content-Disposition") {
						continue
					}
					_, params, err := mime.ParseMediaType(strings.TrimSpace(pair[1]))
					if err == nil {
						r.currentLimit = filecontent.UploadLimit(params["filename"])
					}
				}
			}
			r.fileBytes = 0
			r.inBody = true
			r.pending = r.pending[idx+len("\r\n\r\n"):]
			continue
		}

		idx := bytes.Index(r.pending, r.boundary)
		if idx >= 0 {
			if err := r.countFileBytes(int64(idx)); err != nil {
				return err
			}
			r.pending = r.pending[idx:]
			if !r.hasCompleteBoundaryDelimiter() {
				return nil
			}
			if !r.hasValidBoundaryDelimiter() {
				if err := r.countFileBytes(1); err != nil {
					return err
				}
				r.pending = r.pending[1:]
				continue
			}
			r.pending = r.pending[len(r.boundary):]
			r.inBody = false
			r.currentFile = false
			r.fileBytes = 0
			continue
		}

		keep := len(r.boundary) + 1
		if len(r.pending) <= keep {
			return nil
		}
		processLen := len(r.pending) - keep
		if err := r.countFileBytes(int64(processLen)); err != nil {
			return err
		}
		r.pending = r.pending[processLen:]
	}
	return nil
}

func (r *multipartFileLimitReadCloser) hasCompleteBoundaryDelimiter() bool {
	suffix := r.pending[len(r.boundary):]
	if len(suffix) == 0 {
		return false
	}
	if bytes.HasPrefix(suffix, []byte("--")) {
		rest := skipMultipartLWSP(suffix[2:])
		if len(rest) == 0 {
			return len(suffix) > multipartRequestOverheadAllowance
		}
		if rest[0] == '\r' {
			return len(rest) >= len("\r\n")
		}
		return true
	}

	rest := skipMultipartLWSP(suffix)
	if len(rest) == 0 {
		return len(suffix) > multipartRequestOverheadAllowance
	}
	if rest[0] == '\r' {
		return len(rest) >= len("\r\n")
	}
	return true
}

func (r *multipartFileLimitReadCloser) hasValidBoundaryDelimiter() bool {
	if !r.hasCompleteBoundaryDelimiter() {
		return false
	}
	suffix := r.pending[len(r.boundary):]
	if bytes.HasPrefix(suffix, []byte("--")) {
		rest := skipMultipartLWSP(suffix[2:])
		return len(rest) == 0 || bytes.HasPrefix(rest, []byte("\r\n")) || bytes.HasPrefix(rest, []byte("\n"))
	}
	rest := skipMultipartLWSP(suffix)
	return bytes.HasPrefix(rest, []byte("\r\n")) || bytes.HasPrefix(rest, []byte("\n"))
}

func skipMultipartLWSP(b []byte) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t') {
		b = b[1:]
	}
	return b
}

func (r *multipartFileLimitReadCloser) countFileBytes(n int64) error {
	if !r.currentFile || n <= 0 {
		return nil
	}
	r.fileBytes += n
	limit := r.currentLimit
	if limit == 0 {
		limit = r.maxFileSize
	}
	if r.fileBytes > limit {
		return echo.NewHTTPError(http.StatusRequestEntityTooLarge, "request body too large")
	}
	return nil
}

func isMultipartFileHeader(header []byte) bool {
	header = bytes.ToLower(header)
	return bytes.Contains(header, []byte("content-disposition:")) && bytes.Contains(header, []byte("filename="))
}

func isRequestTooLargeError(err error) bool {
	var maxBytesErr *http.MaxBytesError
	return errors.As(err, &maxBytesErr) || strings.Contains(err.Error(), "request body too large")
}

func init() {
	SetUploadsDir(uploadsDir)
}

func SetUploadsDir(dir string) {
	if dir == "" {
		return
	}
	// Convert uploadsDir to absolute path so file paths stored in the DB work
	// regardless of the project's configured working directory.
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	uploadsDir = dir
	// Ensure uploads directory exists
	if err := os.MkdirAll(uploadsDir, 0755); err != nil {
		applog.Infof("[attachment] Failed to create uploads directory: %v", err)
	}
}

func (h *Handler) UploadAttachment(c echo.Context) error {
	taskID := c.Param("taskId")
	applog.Infof("[handler] UploadAttachment task=%s", taskID)
	ctx := c.Request().Context()
	ref := TaskRef{TaskID: taskID, ProjectID: h.mutationProjectID(c)}
	// Check the task before parsing or writing files.
	if _, err := actTaskExists(h, ctx, ref); err != nil {
		return err
	}
	form, err := parseTaskAttachmentForm(c, "UploadAttachment")
	if err != nil {
		return err
	}
	if form == nil {
		return echo.NewHTTPError(http.StatusBadRequest, "failed to parse form")
	}
	if len(form.File["files"]) == 0 {
		return echo.NewHTTPError(http.StatusBadRequest, "no files provided")
	}
	files, err := h.stageUploads(ctx, taskID, "", requestUploads(form.File["files"]))
	if err != nil {
		return actionHTTPError(err)
	}
	args := uploadAttachmentsArgs{TaskRef: ref, Files: files}
	if c.QueryParam("checklist") == "1" {
		uploaded, err := actChecklistUpload(h, ctx, args)
		if err != nil {
			return err
		}
		return c.JSON(http.StatusOK, uploaded.Names)
	}
	projectID, err := actUploadAttachments(h, ctx, args)
	if err != nil {
		return err
	}
	return h.renderTaskAttachmentList(c, taskID, projectID)
}

// taskNotFoundRef reports a missing or other-project task as not found.
func (h *Handler) taskNotFoundRef(ctx context.Context, a TaskRef) (string, authz.Permission, error) {
	projectID, permission, err := editTask(h, ctx, a.TaskID)
	if err != nil || (a.ProjectID != "" && a.ProjectID != projectID) {
		return "", "", statusErr(http.StatusNotFound, "task not found")
	}
	return projectID, permission, nil
}

var actTaskExists = defineAction("task.exists", (*Handler).taskNotFoundRef, func(h *Handler, ctx context.Context, a TaskRef) (struct{}, error) {
	return struct{}{}, nil
})

type uploadAttachmentsArgs struct {
	TaskRef
	Files []uploadFile
}

type uploadedTaskFiles struct {
	ProjectID string
	Names     []string `remote:"raw"`
}

func uploadTaskOwner(h *Handler, ctx context.Context, a uploadAttachmentsArgs) (string, authz.Permission, error) {
	return h.taskNotFoundRef(ctx, a.TaskRef)
}

// Keep the existing upload action's string response compatible with older peers.
var actUploadAttachments = defineAction("task.attachments.upload", uploadTaskOwner, func(h *Handler, ctx context.Context, a uploadAttachmentsArgs) (string, error) {
	result, err := uploadTaskFiles(h, ctx, a)
	return result.ProjectID, err
})
var actChecklistUpload = defineAction("task.checklist.upload", uploadTaskOwner, uploadTaskFiles)

func uploadTaskFiles(h *Handler, ctx context.Context, a uploadAttachmentsArgs) (uploadedTaskFiles, error) {
	task, err := h.loadTask(ctx, a.TaskID)
	if err != nil {
		removeStagedUploads(a.TaskID, a.Files)
		return uploadedTaskFiles{}, err
	}
	result := h.persistTaskAttachmentFiles(ctx, a.TaskID, a.TaskID, a.Files, "UploadAttachment")
	if result.directoryError != nil {
		return uploadedTaskFiles{}, statusErr(http.StatusInternalServerError, "failed to create directory")
	}
	if result.listError != nil {
		return uploadedTaskFiles{}, statusErr(http.StatusInternalServerError, "failed to inspect existing attachments")
	}
	if result.uploadedCount == 0 {
		return uploadedTaskFiles{}, statusErr(http.StatusBadRequest, "no files could be uploaded")
	}
	return uploadedTaskFiles{task.ProjectID, result.names}, nil
}

// GetTaskAttachments includes files sent in this task's messages without changing ownership.
func (h *Handler) GetTaskAttachments(c echo.Context) error {
	task, err := h.taskSvc.GetByID(c.Request().Context(), c.Param("taskId"))
	if err != nil || task == nil || (h.mutationProjectID(c) != "" && task.ProjectID != h.mutationProjectID(c)) {
		return echo.NewHTTPError(http.StatusNotFound, "task not found")
	}
	return h.renderTaskAttachmentList(c, task.ID, task.ProjectID)
}

func (h *Handler) renderTaskAttachmentList(c echo.Context, taskID, projectID string) error {
	// Return updated attachments list
	attachments, err := h.attachmentRepo.ListByTask(c.Request().Context(), taskID)
	if err != nil {
		return err
	}
	var messages []models.ChatAttachment
	if task, taskErr := h.taskRepo.GetByID(c.Request().Context(), taskID); taskErr == nil && !service.IsTaskThread(task) && h.chatAttachmentRepo != nil {
		// Chat-page conversations keep message files in chat_attachments.
		messages, err = h.chatAttachmentRepo.ListByTask(c.Request().Context(), taskID)
		if err != nil {
			return err
		}
	}
	generated, err := h.attachmentRepo.ListGeneratedFiles(c.Request().Context(), projectID, taskID)
	if err != nil {
		return err
	}
	return render(c, http.StatusOK, components.TaskFilesList(attachments, projectID, [][]models.ChatAttachment{messages}, generated))
}

type taskAttachmentUploadResult struct {
	names          []string
	uploadedCount  int
	directoryError error
	listError      error
}

// persistTaskAttachmentFiles saves uploaded files to uploads/{taskID}/ and creates task attachment records.
func (h *Handler) persistTaskAttachmentFiles(ctx context.Context, taskID, stageKey string, files []uploadFile, logScope string) taskAttachmentUploadResult {
	result := taskAttachmentUploadResult{}
	taskDir := filepath.Join(uploadsDir, taskID)
	if err := taskAttachmentMkdirAll(taskDir, 0755); err != nil {
		applog.Infof("[handler] %s error creating directory: %v", logScope, err)
		result.directoryError = err
		return result
	}

	usedNames := make(map[string]bool, len(files))
	existing, err := taskAttachmentListByTask(ctx, h.attachmentRepo, taskID)
	if err != nil {
		applog.Infof("[handler] %s error listing existing attachments for task=%s: %v", logScope, taskID, err)
		result.listError = err
		return result
	}
	for _, attachment := range existing {
		usedNames[attachment.FileName] = true
		usedNames[filepath.Base(attachment.FilePath)] = true
	}

	defer removeStagedUploads(stageKey, files)
	for _, file := range files {
		src, size, err := file.open(stageKey)
		if err != nil {
			applog.Infof("[handler] %s error opening file %s: %v", logScope, file.Name, err)
			continue
		}
		if size > filecontent.UploadLimit(file.Name) {
			applog.Infof("[handler] %s file %s too large (%d bytes)", logScope, file.Name, size)
			src.Close()
			continue
		}

		filename := uniqueAttachmentName(taskDir, filepath.Base(file.Name), usedNames)
		destPath := filepath.Join(taskDir, filename)
		dest, err := taskAttachmentCreate(destPath)
		if err != nil {
			applog.Infof("[handler] %s error creating file %s: %v", logScope, filename, err)
			src.Close()
			continue
		}

		if _, err := taskAttachmentCopy(dest, src); err != nil {
			applog.Infof("[handler] %s error copying file %s: %v", logScope, filename, err)
			src.Close()
			dest.Close()
			taskAttachmentRemove(destPath)
			continue
		}
		src.Close()
		dest.Close()

		mediaType := uploadedFileMediaType(filename, file.ContentType)

		attachment := &models.Attachment{
			TaskID:    taskID,
			FileName:  filename,
			FilePath:  destPath,
			MediaType: mediaType,
			FileSize:  size,
		}

		if err := h.attachmentRepo.Create(ctx, attachment); err != nil {
			applog.Infof("[handler] %s error creating attachment for %s: %v", logScope, filename, err)
			taskAttachmentRemove(destPath)
			continue
		}

		applog.Infof("[handler] %s attachment created id=%s file=%s size=%d", logScope, attachment.ID, filename, size)
		result.names = append(result.names, filename)
		result.uploadedCount++
	}

	if result.uploadedCount > 0 {
		applog.Infof("[handler] %s completed: %d/%d attachments uploaded", logScope, result.uploadedCount, len(files))
	}
	return result
}

func (h *Handler) removeTaskAttachmentFileIfUnreferenced(ctx context.Context, taskID, filePath, logScope string) {
	attachments, err := h.attachmentRepo.ListByTask(ctx, taskID)
	if err != nil {
		applog.Infof("[handler] %s preserving attachment file=%s because references could not be checked: %v", logScope, filePath, err)
		return
	}
	for _, attachment := range attachments {
		if attachment.FilePath == filePath {
			applog.Infof("[handler] %s preserving shared attachment file=%s", logScope, filePath)
			return
		}
	}
	if err := taskAttachmentRemove(filePath); err != nil {
		applog.Infof("[handler] %s error deleting file=%s: %v (continuing)", logScope, filePath, err)
	} else {
		filecontent.RemoveVideoThumbnail(filePath)
	}
}

func (h *Handler) DeleteAttachment(c echo.Context) error {
	attachmentID := c.Param("id")
	applog.Infof("[handler] DeleteAttachment id=%s", attachmentID)
	task, err := actDeleteAttachment(h, c.Request().Context(), deleteAttachmentArgs{AttachmentID: attachmentID, ProjectID: h.mutationProjectID(c)})
	if err != nil {
		return err
	}
	return h.renderTaskAttachmentList(c, task.TaskID, task.ProjectID)
}

type deleteAttachmentArgs struct {
	AttachmentID string
	ProjectID    string
}

// attachmentTask resolves an attachment's task, scoped to the request's project.
func (h *Handler) attachmentTask(ctx context.Context, a deleteAttachmentArgs) (*models.Attachment, *models.Task, error) {
	notFound := statusErr(http.StatusNotFound, "attachment not found")
	var (
		attachment *models.Attachment
		err        error
	)
	if a.ProjectID != "" {
		attachment, err = h.attachmentRepo.GetByIDForProject(ctx, a.AttachmentID, a.ProjectID)
	} else {
		attachment, err = h.attachmentRepo.GetByID(ctx, a.AttachmentID)
	}
	if err != nil || attachment == nil {
		return nil, nil, notFound
	}
	task, err := h.taskSvc.GetByID(ctx, attachment.TaskID)
	if err != nil || task == nil || (a.ProjectID != "" && task.ProjectID != a.ProjectID) {
		return nil, nil, notFound
	}
	return attachment, task, nil
}

var actDeleteAttachment = defineAction("task.attachments.delete", func(h *Handler, ctx context.Context, a deleteAttachmentArgs) (string, authz.Permission, error) {
	_, task, err := h.attachmentTask(ctx, a)
	if err != nil {
		return "", "", err
	}
	return task.ProjectID, authz.Edit, nil
}, func(h *Handler, ctx context.Context, a deleteAttachmentArgs) (TaskRef, error) {
	attachment, task, err := h.attachmentTask(ctx, a)
	if err != nil {
		return TaskRef{}, err
	}
	if err := h.attachmentRepo.DeleteByIDForProject(ctx, a.AttachmentID, task.ProjectID); err != nil {
		applog.Infof("[handler] DeleteAttachment error deleting from db: %v", err)
		return TaskRef{}, statusErr(http.StatusInternalServerError, "failed to delete attachment")
	}
	// Delete the file only when no remaining metadata row references it.
	h.removeTaskAttachmentFileIfUnreferenced(ctx, attachment.TaskID, attachment.FilePath, "DeleteAttachment")
	return TaskRef{TaskID: task.ID, ProjectID: task.ProjectID}, nil
})

// DownloadTaskAttachment resolves the attachment through its owning project.
func (h *Handler) DownloadTaskAttachment(c echo.Context) error {
	projectID, err := h.getCurrentProjectID(c)
	if err != nil || projectID == "" {
		return echo.NewHTTPError(http.StatusNotFound, "attachment not found")
	}
	attachment, err := h.attachmentRepo.GetByIDForProject(c.Request().Context(), c.Param("id"), projectID)
	if err != nil || attachment == nil {
		return echo.NewHTTPError(http.StatusNotFound, "attachment not found")
	}
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")
	c.Response().Header().Set("Content-Security-Policy", "sandbox")
	return h.serveStoredFile(c, fileReadArgs{Kind: fileKindAttachment, ID: attachment.ID, ProjectID: projectID}, storedFile{path: attachment.FilePath, name: attachment.FileName, media: attachment.MediaType, task: attachment.TaskID})
}

// saveDeferredTaskUploads publishes draft files before returning a non-running task.
// Such tasks have no execution to own message attachments yet.
func (h *Handler) saveDeferredTaskUploads(ctx context.Context, taskID, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	if !isValidPendingAttachmentSessionID(sessionID) {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid attachment session")
	}
	source := filepath.Join(uploadsDir, "chat", "pending", sessionID)
	files, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	dest := filepath.Join(uploadsDir, "tasks", taskID)
	if err := os.MkdirAll(dest, 0755); err != nil {
		return err
	}
	var staged []attachmentPublication
	rollback := func() { rollbackAttachmentPublications(ctx, staged, h.attachmentRepo.Delete) }
	for _, file := range files {
		if file.IsDir() {
			continue
		}
		path := filepath.Join(dest, persistence.NewID()+"-"+file.Name())
		if err := copyFileAtomically(filepath.Join(source, file.Name()), path); err != nil {
			rollback()
			return err
		}
		info, err := os.Stat(path)
		if err != nil {
			os.Remove(path)
			rollback()
			return err
		}
		attachment := &models.Attachment{TaskID: taskID, FileName: file.Name(), FilePath: path, FileSize: info.Size(), MediaType: mediaTypeFromExtension(file.Name())}
		if err := h.attachmentRepo.Create(ctx, attachment); err != nil {
			os.Remove(path)
			rollback()
			return err
		}
		staged = append(staged, attachmentPublication{id: attachment.ID, path: path})
	}
	return nil
}
