package handler

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/attachmentsession"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/pkg/filecontent"
	"github.com/openvibely/openvibely/web/templates/components"
)

const (
	maxChatUploadSize = 25 << 20 // Ordinary files; video has a separate limit.
	maxFilesPerUpload = 3        // Max 3 files per upload
)

func init() {
	// Ensure chat uploads directory exists
	chatUploadsDir := filepath.Join(uploadsDir, "chat")
	if err := os.MkdirAll(chatUploadsDir, 0755); err != nil {
		applog.Infof("[chat-attachment] Failed to create chat uploads directory: %v", err)
	}
}

// UploadChatAttachment handles file uploads for chat messages
func (h *Handler) UploadChatAttachment(c echo.Context) error {
	applog.Infof("[handler] UploadChatAttachment")

	form, err := parseBoundedMultipartForm(c, filecontent.MaxVideoBytes, maxFilesPerUpload)
	if err != nil {
		applog.Infof("[handler] UploadChatAttachment error parsing form: %v", err)
		if httpErr, ok := err.(*echo.HTTPError); ok {
			return httpErr
		}
		return echo.NewHTTPError(http.StatusBadRequest, "failed to parse form")
	}

	if form == nil {
		applog.Infof("[handler] UploadChatAttachment no multipart form provided")
		return echo.NewHTTPError(http.StatusBadRequest, "failed to parse form")
	}

	defer form.RemoveAll()

	// Get the files from request
	files := form.File["files"]
	if len(files) == 0 {
		applog.Infof("[handler] UploadChatAttachment no files provided")
		return echo.NewHTTPError(http.StatusBadRequest, "no files provided")
	}

	// Check max files limit
	if len(files) > maxFilesPerUpload {
		applog.Infof("[handler] UploadChatAttachment too many files: %d (max %d)", len(files), maxFilesPerUpload)
		return echo.NewHTTPError(http.StatusBadRequest, "maximum 3 files per upload")
	}

	for _, file := range files {
		if err := validateFileUpload(file); err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
	}

	// Create or reuse a temporary directory for this upload session.
	// We'll associate these with an execution ID when the message is sent.
	uploadID := c.FormValue("upload_id")
	if uploadID != "" && !isValidPendingAttachmentSessionID(uploadID) {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid upload ID")
	}
	sessionID := strings.TrimSpace(c.FormValue("attachment_session_id"))
	_, localSession, _ := remoteid.Split(sessionID)
	if !isValidPendingAttachmentSessionID(localSession) {
		// A lost first response leaves the browser without a session ID.
		// Its random batch ID gives every retry the same session lock.
		sessionID = uploadID
		if sessionID == "" {
			sessionID = generateSessionID()
		}
	}
	projectID := c.QueryParam("project_id")
	if h.projectSvc != nil {
		projectID, err = h.getCurrentProjectID(c)
		if err != nil {
			return err
		}
	}
	staged, err := h.stageUploads(c.Request().Context(), "", projectID, requestUploads(files))
	if err != nil {
		return actionHTTPError(err)
	}
	args := pendingUploadArgs{ProjectID: projectID, SessionID: sessionID, UploadID: uploadID, Files: staged}
	var out pendingUploadResult
	if projectID == "" || h.projectRepo == nil {
		if _, remote := remoteid.ServerOf(sessionID); remote {
			return echo.NewHTTPError(http.StatusBadRequest, "project_id required")
		}
		out, err = h.publishPendingUpload(h.actionCtx(c), args)
	} else {
		out, err = actPendingUpload(h, h.actionCtx(c), args)
	}
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, out)
}

type pendingUploadArgs struct {
	TaskMove  bool
	UploadID  string `remote:"raw"`
	ProjectID string
	SessionID string
	Files     []uploadFile
}
type pendingUploadInfo struct {
	Filename  string `json:"filename" remote:"raw"`
	Size      int64  `json:"size"`
	MediaType string `json:"media_type"`
	SessionID string `json:"session_id"`
}
type pendingUploadResult struct {
	SessionID   string              `json:"session_id"`
	Attachments []pendingUploadInfo `json:"attachments"`
}

var actPendingUpload = defineAction("chat.upload", func(h *Handler, ctx context.Context, a pendingUploadArgs) (string, authz.Permission, error) {
	return editProject(h, ctx, a.ProjectID)
}, (*Handler).publishPendingUpload)

func (h *Handler) publishPendingUpload(ctx context.Context, a pendingUploadArgs) (pendingUploadResult, error) {
	defer removeStagedUploads(a.ProjectID, a.Files)
	sessionID, files := a.SessionID, a.Files
	if !isValidPendingAttachmentSessionID(sessionID) || (a.UploadID != "" && !isValidPendingAttachmentSessionID(a.UploadID)) {
		return pendingUploadResult{}, statusErr(http.StatusBadRequest, "invalid attachment session ID")
	}
	if len(files) == 0 || len(files) > maxFilesPerUpload {
		return pendingUploadResult{}, statusErr(http.StatusBadRequest, "maximum 3 files per upload")
	}
	if h.threadInputRepo == nil {
		return pendingUploadResult{}, echo.NewHTTPError(http.StatusInternalServerError, "attachment session storage is unavailable")
	}

	// Retirement and pending-file publication are coordinated per session. This
	// prevents a stale upload from recreating a directory after cleanup commits,
	// without holding SQLite or blocking unrelated attachment sessions during I/O.
	unlockSession := attachmentsession.Lock(sessionID)
	defer unlockSession()
	retired, err := h.threadInputRepo.IsAttachmentSessionRetired(ctx, sessionID)
	if err != nil {
		applog.Infof("[handler] UploadChatAttachment error checking session retirement: %v", err)
		return pendingUploadResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to validate attachment session")
	}
	if retired {
		return pendingUploadResult{}, echo.NewHTTPError(http.StatusConflict, "attachment upload session has expired")
	}
	if h.pendingPublicationHook != nil {
		h.pendingPublicationHook(sessionID)
	}

	if err := bindPendingProject(sessionID, a.ProjectID); err != nil {
		return pendingUploadResult{}, err
	}
	sessionDir := filepath.Join(uploadsDir, "chat", "pending", sessionID)
	if err := os.MkdirAll(sessionDir, 0755); err != nil {
		applog.Infof("[handler] UploadChatAttachment error creating directory: %v", err)
		return pendingUploadResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to create directory")
	}
	// Receipts live and expire with the pending session. Check after ownership
	// and retirement, but before counting files already committed by this batch.
	var receiptPath string
	if a.UploadID != "" {
		dir := filepath.Join(sessionDir, uploadReceiptDir)
		if err := os.MkdirAll(dir, 0700); err != nil {
			return pendingUploadResult{}, err
		}
		receiptPath = filepath.Join(dir, a.UploadID)
		if data, err := os.ReadFile(receiptPath); err == nil {
			return replayPendingUpload(data, a)
		} else if !os.IsNotExist(err) {
			return pendingUploadResult{}, err
		}
	}
	existingCount, err := countPendingAttachmentFiles(sessionDir)
	if err != nil {
		applog.Infof("[handler] UploadChatAttachment error reading pending session: %v", err)
		return pendingUploadResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to read pending attachments")
	}
	if existingCount+len(files) > maxFilesPerUpload {
		applog.Infof("[handler] UploadChatAttachment too many files in session: existing=%d new=%d max=%d", existingCount, len(files), maxFilesPerUpload)
		return pendingUploadResult{}, echo.NewHTTPError(http.StatusBadRequest, "maximum 3 files per message")
	}

	// Roll back only files created by this request, while still holding the
	// session lock. Existing attachments must survive a failed later upload.
	var createdPaths []string
	filesSaved := false
	defer func() {
		if filesSaved {
			return
		}
		for _, path := range createdPaths {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				applog.Infof("[handler] UploadChatAttachment error rolling back file %s: %v", path, err)
			}
		}
	}()

	// Process each file
	var attachmentInfos []pendingUploadInfo
	var inputs []uploadFingerprint
	for _, file := range files {
		// Check file size
		if file.Size > filecontent.UploadLimit(file.Name) {
			applog.Infof("[handler] UploadChatAttachment file %s too large (%d bytes)", file.Name, file.Size)
			return pendingUploadResult{}, echo.NewHTTPError(http.StatusBadRequest, "file size exceeds upload limit (25 MiB, or 200 MiB for video)")
		}

		// Open the uploaded file
		src, _, err := file.open(a.ProjectID)
		if err != nil {
			applog.Infof("[handler] UploadChatAttachment error opening file %s: %v", file.Name, err)
			return pendingUploadResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to process file")
		}
		defer src.Close()

		// Save file without overwriting an earlier drop in the same pending session.
		filename := uniquePendingAttachmentFilename(sessionDir, filepath.Base(file.Name))
		destPath := filepath.Join(sessionDir, filename)
		dest, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err != nil {
			applog.Infof("[handler] UploadChatAttachment error creating file %s: %v", filename, err)
			return pendingUploadResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to save file")
		}
		createdPaths = append(createdPaths, destPath)

		var sink io.Writer = dest
		digest := sha256.New()
		if receiptPath != "" {
			sink = io.MultiWriter(dest, digest)
		}
		_, copyErr := io.Copy(sink, src)
		if receiptPath != "" {
			inputs = append(inputs, uploadFingerprint{file.Name, file.ContentType, fmt.Sprintf("%x", digest.Sum(nil))})
		}
		closeErr := dest.Close()
		if err := errors.Join(copyErr, closeErr); err != nil {
			applog.Infof("[handler] UploadChatAttachment error copying file %s: %v", filename, err)
			return pendingUploadResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to save file")
		}

		// Detect media type
		mediaType := uploadedFileMediaType(filename, file.ContentType)

		applog.Infof("[handler] UploadChatAttachment success file=%s size=%d session=%s", filename, file.Size, sessionID)

		attachmentInfos = append(attachmentInfos, pendingUploadInfo{Filename: filename, Size: file.Size, MediaType: mediaType, SessionID: sessionID})
	}

	result := pendingUploadResult{SessionID: sessionID, Attachments: attachmentInfos}
	if receiptPath != "" {
		data, err := json.Marshal(uploadReceipt{inputs, result})
		if err != nil {
			return pendingUploadResult{}, err
		}
		if err := os.WriteFile(receiptPath, data, 0600); err != nil {
			_ = os.Remove(receiptPath)
			return pendingUploadResult{}, err
		}
	}
	if a.TaskMove {
		dir := filepath.Join(sessionDir, uploadReceiptDir)
		if err := os.MkdirAll(dir, 0700); err != nil {
			return pendingUploadResult{}, err
		}
		if err := os.WriteFile(filepath.Join(dir, moveDraftReceipt), nil, 0600); err != nil {
			return pendingUploadResult{}, err
		}
	}
	filesSaved = true
	return result, nil
}

const uploadReceiptDir = ".upload-receipts"

type uploadFingerprint struct{ Name, ContentType, SHA256 string }
type uploadReceipt struct {
	Inputs []uploadFingerprint
	Result pendingUploadResult
}

// Only replay a confirmation for the exact same ordered batch. Deliberate
// uploads with identical filenames have different IDs and still append.
func replayPendingUpload(data []byte, a pendingUploadArgs) (pendingUploadResult, error) {
	var receipt uploadReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return pendingUploadResult{}, err
	}
	conflict := echo.NewHTTPError(http.StatusConflict, "upload ID already used for a different batch")
	if len(receipt.Inputs) != len(a.Files) {
		return pendingUploadResult{}, conflict
	}
	for i, file := range a.Files {
		src, _, err := file.open(a.ProjectID)
		if err != nil {
			return pendingUploadResult{}, err
		}
		digest := sha256.New()
		_, err = io.Copy(digest, src)
		src.Close()
		if err != nil {
			return pendingUploadResult{}, err
		}
		if receipt.Inputs[i] != (uploadFingerprint{file.Name, file.ContentType, fmt.Sprintf("%x", digest.Sum(nil))}) {
			return pendingUploadResult{}, conflict
		}
	}
	return receipt.Result, nil
}

// DownloadChatAttachment handles downloading a chat attachment
func (h *Handler) DownloadChatAttachment(c echo.Context) error {
	attachmentID := c.Param("id")
	applog.Infof("[handler] DownloadChatAttachment id=%s", attachmentID)

	currentProjectID, err := h.getCurrentProjectID(c)
	if err != nil || currentProjectID == "" {
		applog.Infof("[handler] DownloadChatAttachment project resolution failed: %v", err)
		return echo.NewHTTPError(http.StatusNotFound, "attachment not found")
	}

	// Get attachment scoped to the current project.
	attachment, err := h.chatAttachmentRepo.GetByIDForProject(c.Request().Context(), attachmentID, currentProjectID)
	if err != nil || attachment == nil {
		applog.Infof("[handler] DownloadChatAttachment not found or forbidden project=%s: %v", currentProjectID, err)
		return echo.NewHTTPError(http.StatusNotFound, "attachment not found")
	}

	applog.Infof("[handler] DownloadChatAttachment serving file=%s", attachment.FileName)
	return h.serveStoredFile(c, fileReadArgs{Kind: fileKindChatAttachment, ID: attachment.ID, ProjectID: currentProjectID}, storedFile{path: attachment.FilePath, name: attachment.FileName, media: attachment.MediaType, execution: attachment.ExecutionID})
}

// DeleteChatAttachment handles deleting a chat attachment
func (h *Handler) DeleteChatAttachment(c echo.Context) error {
	attachmentID := c.Param("id")
	applog.Infof("[handler] DeleteChatAttachment id=%s", attachmentID)

	currentProjectID, err := h.getCurrentProjectID(c)
	if err != nil || currentProjectID == "" {
		applog.Infof("[handler] DeleteChatAttachment project resolution failed: %v", err)
		return echo.NewHTTPError(http.StatusNotFound, "attachment not found")
	}

	attachments, err := actDeleteChatAttachment(h, h.actionCtx(c), deleteChatAttachmentArgs{AttachmentID: attachmentID, ProjectID: currentProjectID})
	if err != nil {
		return err
	}
	return render(c, http.StatusOK, components.ChatAttachmentListOnly(attachments, currentProjectID))
}

type deleteChatAttachmentArgs struct{ AttachmentID, ProjectID string }

var actDeleteChatAttachment = defineAction("chat.attachment.delete", func(h *Handler, ctx context.Context, a deleteChatAttachmentArgs) (string, authz.Permission, error) {
	row, err := h.chatAttachmentRepo.GetByIDForProject(ctx, a.AttachmentID, a.ProjectID)
	if err != nil || row == nil {
		return "", "", statusErr(http.StatusNotFound, "attachment not found")
	}
	return a.ProjectID, authz.Edit, nil
}, func(h *Handler, ctx context.Context, a deleteChatAttachmentArgs) ([]models.ChatAttachment, error) {
	attachmentID, currentProjectID := a.AttachmentID, a.ProjectID
	// Get attachment to find the file path and execution ID, scoped to the current project.
	attachment, err := h.chatAttachmentRepo.GetByIDForProject(ctx, attachmentID, currentProjectID)
	if err != nil || attachment == nil {
		applog.Infof("[handler] DeleteChatAttachment not found or forbidden project=%s: %v", currentProjectID, err)
		return nil, echo.NewHTTPError(http.StatusNotFound, "attachment not found")
	}

	executionID := attachment.ExecutionID

	// Delete from database with the same project guard used for lookup.
	if err := h.chatAttachmentRepo.DeleteByIDForProject(ctx, attachmentID, currentProjectID); err != nil {
		applog.Infof("[handler] DeleteChatAttachment error deleting from db: %v", err)
		return nil, echo.NewHTTPError(http.StatusInternalServerError, "failed to delete attachment")
	}

	// Delete file from disk
	if err := os.Remove(attachment.FilePath); err != nil {
		applog.Infof("[handler] DeleteChatAttachment error deleting file: %v (continuing)", err)
	} else {
		filecontent.RemoveVideoThumbnail(attachment.FilePath)
	}

	applog.Infof("[handler] DeleteChatAttachment success id=%s", attachmentID)

	// Return updated attachments list for this execution
	attachments, _ := h.chatAttachmentRepo.ListByExecution(ctx, executionID)
	return attachments, nil
})

func (h *Handler) cleanupUnpublishedPendingAttachmentSession(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	if !isValidPendingAttachmentSessionID(sessionID) {
		return fmt.Errorf("invalid pending attachment session: %q", sessionID)
	}
	if h.threadInputRepo == nil {
		return errors.New("thread input repository is unavailable")
	}
	unlockSession := attachmentsession.Lock(sessionID)
	defer unlockSession()
	retired, err := h.threadInputRepo.RetireAttachmentSessionIfUnowned(context.WithoutCancel(ctx), sessionID)
	if err != nil {
		return err
	}
	if !retired {
		return nil
	}
	if h.pendingRemovalHook != nil {
		h.pendingRemovalHook(sessionID)
	}
	if err := os.RemoveAll(filepath.Join(uploadsDir, "chat", "pending", sessionID)); err != nil {
		return fmt.Errorf("removing unpublished pending attachment session %s: %w", sessionID, err)
	}
	return nil
}

func isValidPendingAttachmentSessionID(sessionID string) bool {
	if len(sessionID) != 32 {
		return false
	}
	for _, ch := range sessionID {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

func uniquePendingAttachmentFilename(sessionDir, filename string) string {
	if filename == "" || filename == "." || filename == string(filepath.Separator) {
		filename = "attachment"
	}
	candidate := filename
	ext := filepath.Ext(filename)
	base := strings.TrimSuffix(filename, ext)
	if base == "" {
		base = "attachment"
	}
	for i := 1; ; i++ {
		if _, err := os.Stat(filepath.Join(sessionDir, candidate)); os.IsNotExist(err) {
			return candidate
		}
		candidate = fmt.Sprintf("%s-%d%s", base, i, ext)
	}
}

func countPendingAttachmentFiles(sessionDir string) (int, error) {
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			count++
		}
	}
	return count, nil
}

// generateSessionID generates a session ID for temporary file storage
func generateSessionID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		applog.Infof("[chat-attachment] error generating session ID: %v", err)
		return "fallback"
	}
	return fmt.Sprintf("%x", b)
}

// Pending upload sessions are unguessable capabilities, also used by the composer
// when publishing its draft. Do not accept paths outside the named session.
func (h *Handler) PreviewPendingAttachment(c echo.Context) error {
	sessionID, name := c.Param("session"), c.Param("name")
	_, localSession, _ := remoteid.Split(sessionID)
	if !isValidPendingAttachmentSessionID(localSession) || name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return echo.NewHTTPError(http.StatusNotFound, "attachment not found")
	}
	c.Response().Header().Set("Cache-Control", "private, no-store")
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")
	c.Response().Header().Set("Content-Security-Policy", "sandbox")
	if _, remote := remoteid.ServerOf(sessionID); remote {
		return serveFile(c, h.sourceFor(fileKindPending, sessionID+"/"+name, "", ""), name)
	}
	unlock := attachmentsession.Lock(sessionID)
	defer unlock()
	return serveFileContent(c, filepath.Join(uploadsDir, "chat", "pending", sessionID, name), name)
}

// Keep ownership outside the upload directory so file enumeration never treats
// metadata as an attachment. The session lock serializes binding and publication.
func bindPendingProject(sessionID, projectID string) error {
	dir := filepath.Join(uploadsDir, "chat", "pending-owners")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, sessionID)
	existing, err := os.ReadFile(path)
	if err == nil {
		if string(existing) != projectID {
			return statusErr(http.StatusNotFound, "attachment not found")
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	return os.WriteFile(path, []byte(projectID), 0600)
}
