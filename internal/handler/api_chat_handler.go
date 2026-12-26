package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/pkg/filecontent"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/components"
)

const (
	apiMaxFileSize    = 25 << 20 // Ordinary file limit; video is bounded separately.
	apiMaxFilesPerReq = 10       // Max 10 files per API request
)

// allowedFileExtensions maps allowed extensions to their MIME types.
// Includes images, documents, and common programming language files.
var allowedFileExtensions = map[string]string{
	".avif":     "image/avif",
	".bmp":      "image/bmp",
	".ico":      "image/x-icon",
	".heic":     "image/heic",
	".heif":     "image/heif",
	".svg":      "image/svg+xml",
	".docx":     "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".pptx":     "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".xlsx":     "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".xls":      "application/vnd.ms-excel",
	".xlsb":     "application/vnd.ms-excel.sheet.binary.macroEnabled.12",
	".ods":      "application/vnd.oasis.opendocument.spreadsheet",
	".doc":      "application/msword",
	".ppt":      "application/vnd.ms-powerpoint",
	".rtf":      "text/rtf",
	".tsv":      "text/tab-separated-values",
	".htm":      "text/html",
	".markdown": "text/markdown",
	".mdx":      "text/markdown",
	".mp4":      "video/mp4",
	".m4v":      "video/mp4",
	".mov":      "video/quicktime",
	".webm":     "video/webm",
	".ogv":      "video/ogg",
	".aac":      "audio/aac",
	".flac":     "audio/flac",
	".m4a":      "audio/mp4",
	".mp3":      "audio/mpeg",
	".oga":      "audio/ogg",
	".ogg":      "audio/ogg",
	".opus":     "audio/ogg",
	".wav":      "audio/wav",
	".weba":     "audio/webm",

	// Images
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".gif":  "image/gif",
	".webp": "image/webp",
	// Documents
	".pdf": "application/pdf",
	".txt": "text/plain",
	".md":  "text/markdown",
	".csv": "text/csv",
	// Code files
	".go":    "text/x-go",
	".py":    "text/x-python",
	".js":    "text/javascript",
	".ts":    "text/typescript",
	".jsx":   "text/javascript",
	".tsx":   "text/typescript",
	".rs":    "text/x-rust",
	".java":  "text/x-java",
	".c":     "text/x-c",
	".cpp":   "text/x-c++",
	".h":     "text/x-c",
	".rb":    "text/x-ruby",
	".php":   "text/x-php",
	".swift": "text/x-swift",
	".kt":    "text/x-kotlin",
	".sh":    "text/x-shellscript",
	".bash":  "text/x-shellscript",
	".sql":   "text/x-sql",
	".html":  "text/html",
	".css":   "text/css",
	".scss":  "text/x-scss",
	".xml":   "text/xml",
	".json":  "application/json",
	".yaml":  "text/x-yaml",
	".yml":   "text/x-yaml",
	".toml":  "text/x-toml",
	".ini":   "text/plain",
	".cfg":   "text/plain",
	".conf":  "text/plain",
	".log":   "text/plain",
	".diff":  "text/x-diff",
	".patch": "text/x-diff",
}

// isAllowedFileType checks if a filename has an allowed extension
func isAllowedFileType(filename string) bool {
	ext := strings.ToLower(filepath.Ext(filename))
	_, ok := allowedFileExtensions[ext]
	return ok
}

// ChatMessageAcceptedResponse represents the immediate response when a chat message is accepted for async processing
type ChatMessageAcceptedResponse struct {
	MessageID      string   `json:"message_id" example:"exec123"`
	Status         string   `json:"status" example:"processing"`
	StatusURL      string   `json:"status_url" example:"/api/chat/message/exec123"`
	AttachmentURLs []string `json:"attachment_urls,omitempty" example:"/chat/attachments/abc/download"`
	Queued         bool     `json:"queued,omitempty"`
}

// ChatMessageStatusResponse represents the status/result of an async chat message
type ChatMessageStatusResponse struct {
	MessageID  string   `json:"message_id" example:"exec123"`
	Status     string   `json:"status" example:"completed"`
	Response   string   `json:"response,omitempty" example:"Here's the information you requested..."`
	Error      string   `json:"error,omitempty" example:""`
	TaskIDs    []string `json:"task_ids,omitempty" example:"task1,task2"`
	TokensUsed int      `json:"tokens_used,omitempty" example:"150"`
	DurationMs int64    `json:"duration_ms,omitempty" example:"2500"`
}

// APIChatMessage godoc
// @Summary Send a chat message with optional file attachments (async)
// @Description Send a chat message to the AI agent with optional file attachments.
// @Description Messages containing only spaces, tabs, or line breaks are rejected with HTTP 400.
// @Description Returns 201 immediately with a message ID. The AI processes the message asynchronously.
// @Description Poll GET /api/chat/message/{id} to check status and retrieve the response.
// @Description Supported file types: Images (JPG, PNG, GIF, WebP), Documents (PDF, TXT, MD, CSV), Code (Go, Python, JS, TS, Rust, Java, C/C++, Ruby, PHP, Swift, Kotlin, Shell, SQL, HTML, CSS, SCSS, XML, JSON, YAML, TOML, INI, diff/patch)
// @Description Maximum file size: 25 MiB per file, 200 MiB for video, 256 KiB for ordinary text, 10 MiB for PNG/JPEG/GIF/WebP images
// @Description Maximum files per request: 10
// @Tags chat
// @Accept multipart/form-data
// @Produce json
// @Param message formData string true "Chat message text to send to the AI"
// @Param project_id formData string true "Project ID to associate with this chat message"
// @Param attachments formData file false "File attachments (screenshots, images, PDFs, text files)"
// @Success 201 {object} ChatMessageAcceptedResponse "Message accepted for async processing"
// @Failure 400 {object} ErrorResponse "Bad request - missing required fields or invalid input"
// @Failure 404 {object} ErrorResponse "Project not found"
// @Failure 413 {object} ErrorResponse "File too large"
// @Failure 415 {object} ErrorResponse "Unsupported file type"
// @Failure 500 {object} ErrorResponse "Internal server error"
// @Router /api/chat/message [post]
func (h *Handler) APIChatMessage(c echo.Context) error {
	contentType := c.Request().Header.Get("Content-Type")
	if isMultipartContentType(contentType) {
		if _, err := parseBoundedMultipartForm(c, filecontent.MaxVideoBytes, apiMaxFilesPerReq); err != nil {
			applog.Infof("[handler] APIChatMessage error parsing form: %v", err)
			if httpErr, ok := err.(*echo.HTTPError); ok && httpErr.Code == http.StatusRequestEntityTooLarge {
				return c.JSON(http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			}
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "failed to parse request form"})
		}
	} else if contentType != "" && !strings.HasPrefix(contentType, "application/x-www-form-urlencoded") {
		applog.Infof("[handler] APIChatMessage unsupported form content type: %s", contentType)
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "failed to parse request form"})
	}

	message := c.FormValue("message")
	projectID := c.FormValue("project_id")

	// Validate required fields. A message must contain visible content before
	// any project/model lookup, attachment staging, or chat admission side effect.
	if strings.TrimSpace(message) == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "message is required"})
	}
	if projectID == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "project_id is required"})
	}

	applog.Debugf("[handler] APIChatMessage message=%q project_id=%s", message, projectID)

	// Process file attachments if present
	var savedFiles []apiSavedFile
	if c.Request().MultipartForm != nil && c.Request().MultipartForm.File != nil {
		files := c.Request().MultipartForm.File["attachments"]
		if len(files) > apiMaxFilesPerReq {
			return c.JSON(http.StatusBadRequest, map[string]string{
				"error": fmt.Sprintf("maximum %d files per request", apiMaxFilesPerReq),
			})
		}

		for _, file := range files {
			// Validate file size
			if err := validateFileUpload(file); err != nil {
				return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
			}
			if file.Size > filecontent.UploadLimit(file.Filename) {
				return c.JSON(http.StatusRequestEntityTooLarge, map[string]string{
					"error": fmt.Sprintf("file %q exceeds %dMB size limit", file.Filename, apiMaxFileSize>>20),
				})
			}

			// Validate file type
			if !isAllowedFileType(file.Filename) {
				return c.JSON(http.StatusUnsupportedMediaType, map[string]string{
					"error": fmt.Sprintf("file type %q not allowed; allowed types: images (jpg, png, gif, webp), documents (pdf, txt, md, csv), code files (go, py, js, ts, etc.)", filepath.Ext(file.Filename)),
				})
			}

			savedFiles = append(savedFiles, apiSavedFile{
				header: file,
			})
		}
	}

	files := make([]uploadFile, 0, len(savedFiles))
	for _, file := range savedFiles {
		files = append(files, requestUploads([]*multipart.FileHeader{file.header})...)
	}
	files, err := h.stageUploads(c.Request().Context(), "", projectID, files)
	if err != nil {
		return err
	}
	result, err := actAPIChatSend(h, h.actionCtx(c), apiChatSendArgs{ProjectID: projectID, Message: message, Files: files})
	if err != nil {
		var status *echo.HTTPError
		if errors.As(err, &status) {
			if status.Code == http.StatusServiceUnavailable {
				c.Response().Header().Set("Retry-After", "30")
			}
			return c.JSON(status.Code, map[string]any{"error": status.Message})
		}
		return err
	}
	return c.JSON(http.StatusCreated, result)
}

type apiChatSendArgs struct {
	ProjectID string
	Message   string `remote:"raw"`
	Files     []uploadFile
}

var actAPIChatSend = defineAction("chat.api.send", func(h *Handler, ctx context.Context, a apiChatSendArgs) (string, authz.Permission, error) {
	return a.ProjectID, authz.Edit, nil
}, func(h *Handler, ctx context.Context, a apiChatSendArgs) (ChatMessageAcceptedResponse, error) {
	projectID, message := a.ProjectID, a.Message
	defer removeStagedUploads(projectID, a.Files)
	if strings.TrimSpace(message) == "" {
		return ChatMessageAcceptedResponse{}, statusErr(http.StatusBadRequest, "message is required")
	}
	if len(a.Files) > apiMaxFilesPerReq {
		return ChatMessageAcceptedResponse{}, statusErr(http.StatusBadRequest, "too many files")
	}
	if h.projectAccessSvc != nil {
		if err := h.projectAccessSvc.Require(ctx, projectID, authz.Edit); err != nil {
			return ChatMessageAcceptedResponse{}, statusErr(http.StatusNotFound, "project not found")
		}
	}

	// Validate project exists
	project, err := h.projectSvc.GetByID(ctx, projectID)
	if err != nil || project == nil {
		applog.Infof("[handler] APIChatMessage project not found: %s err=%v", projectID, err)
		return ChatMessageAcceptedResponse{}, statusErr(http.StatusNotFound, "project not found")
	}

	// Auto-select an agent from compact selection/context rows. Provider
	// execution below hydrates the chosen row through GetByID before use.
	availableModels, err := h.llmConfigRepo.ListChatSelectionOptions(ctx)
	if err != nil || len(availableModels) == 0 {
		applog.Infof("[handler] APIChatMessage no agents available: %v", err)
		return ChatMessageAcceptedResponse{}, statusErr(http.StatusInternalServerError, "no agents available")
	}
	complexity := service.AnalyzeComplexity(message)
	availableModels = service.SupportedSelectionConfigs(availableModels)
	result := service.SelectLLM(complexity, availableModels)
	if result == nil || result.LLMConfig == nil {
		return ChatMessageAcceptedResponse{}, statusErr(http.StatusBadRequest, "no supported models configured; select a supported model in Models")
	}
	selectedModel := result.LLMConfig

	// Note: Interactive chat intentionally bypasses task worker capacity checks.
	// Task worker limits (per-project/per-model) only gate task execution, not chat.
	// This ensures the chat orchestrator remains responsive even when all task workers are busy.

	savedFiles := make([]apiSavedFile, 0, len(a.Files))
	for _, file := range a.Files {
		savedFiles = append(savedFiles, apiSavedFile{upload: file, stageKey: projectID})
	}

	activeChatExec, err := h.execRepo.FindLatestActiveChatExecution(ctx, projectID)
	if err != nil {
		applog.Infof("[handler] APIChatMessage error checking active chat turn: %v", err)
		return ChatMessageAcceptedResponse{}, statusErr(http.StatusInternalServerError, "failed to check chat queue")
	}

	queue := func(activeID string) (ChatMessageAcceptedResponse, error) {
		if h.threadInputRepo == nil {
			return ChatMessageAcceptedResponse{}, statusErr(http.StatusInternalServerError, "chat input queue is unavailable")
		}
		attachmentSessionID := ""
		if len(savedFiles) > 0 {
			var sessionErr error
			attachmentSessionID, sessionErr = saveAPIChatFilesToPendingSession(savedFiles)
			if sessionErr != nil {
				applog.Infof("[handler] APIChatMessage error saving queued attachment session: %v", sessionErr)
				return ChatMessageAcceptedResponse{}, statusErr(http.StatusInternalServerError, "failed to save queued attachments")
			}
		}
		queued := &models.ThreadInput{
			BindActiveTurn:      true,
			Scope:               models.ThreadInputScopeChat,
			ProjectID:           projectID,
			RunExecutionID:      activeID,
			AgentConfigID:       selectedModel.ID,
			InputMode:           models.ThreadInputModeQueued,
			InputStatus:         models.ThreadInputPending,
			Content:             message,
			AttachmentSessionID: attachmentSessionID,
			ChatMode:            models.ChatModeOrchestrate,
		}
		if err := h.threadInputRepo.CreateQueued(ctx, queued); err != nil {
			applog.Infof("[handler] APIChatMessage error creating queued input: %v", err)
			if cleanupErr := h.cleanupUnpublishedPendingAttachmentSession(ctx, attachmentSessionID); cleanupErr != nil {
				applog.Infof("[handler] APIChatMessage error cleaning unpublished queued attachment session %s: %v", attachmentSessionID, cleanupErr)
			}
			return ChatMessageAcceptedResponse{}, statusErr(http.StatusInternalServerError, "failed to queue chat message")
		}
		if h.chatBroadcaster != nil {
			h.publishChatEvent(events.ChatEvent{
				ActorUserID:    models.ActorUserID(ctx),
				Type:           events.ChatNewMessage,
				ProjectID:      projectID,
				ExecID:         queued.ID,
				Message:        message,
				Source:         "api",
				AgentName:      selectedModel.Name,
				Queued:         true,
				HasAttachments: queued.AttachmentSessionID != "",
			})
		}
		h.promoteChatIfIdleAfterInsert(ctx, queued)
		return ChatMessageAcceptedResponse{
			MessageID: queued.ID,
			Status:    "queued",
			StatusURL: fmt.Sprintf("/api/chat/message/%s", queued.ID),
			Queued:    true,
		}, nil
	}
	if activeChatExec != nil {
		return queue(activeChatExec.ID)
	}

	agent, err := h.llmConfigRepo.GetByID(ctx, selectedModel.ID)
	if err != nil || agent == nil {
		applog.Infof("[handler] APIChatMessage selected agent unavailable: id=%s err=%v", selectedModel.ID, err)
		return ChatMessageAcceptedResponse{}, statusErr(http.StatusInternalServerError, "selected agent unavailable")
	}

	// Create a task record for the chat message
	chatTitle := fmt.Sprintf("Chat %s: %s", time.Now().Format("15:04:05.000"), chatTitlePreview(message))
	agentID := agent.ID
	task := &models.Task{
		ProjectID: projectID,
		Title:     chatTitle,
		Prompt:    message,
		Status:    models.StatusPending,
		Category:  models.CategoryChat,
		AgentID:   &agentID,
	}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		applog.Infof("[handler] APIChatMessage error creating task: %v", err)
		return ChatMessageAcceptedResponse{}, statusErr(http.StatusInternalServerError, "failed to create chat task")
	}

	// Create execution record for immediate processing.
	execStatus := models.ExecRunning
	exec := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        execStatus,
		PromptSent:    message,
	}
	if err := h.execRepo.Create(persistence.WithChatAdmission(ctx, projectID), exec); err != nil {
		if delErr := h.taskRepo.Delete(context.WithoutCancel(ctx), task.ID); delErr != nil {
			applog.Infof("[handler] APIChatMessage error cleaning up chat task=%s after execution create failure: %v", task.ID, delErr)
		}
		var busy *persistence.ChatBusyError
		if errors.As(err, &busy) {
			return queue(busy.ActiveID)
		}
		applog.Infof("[handler] APIChatMessage error creating execution: %v", err)
		return ChatMessageAcceptedResponse{}, statusErr(http.StatusInternalServerError, "failed to create execution")
	}

	applog.Infof("[handler] APIChatMessage created exec=%s task=%s status=%s", exec.ID, task.ID, exec.Status)
	// Broadcast new message event
	if h.chatBroadcaster != nil {
		h.publishChatEvent(events.ChatEvent{
			ActorUserID: models.ActorUserID(ctx),
			Type:        events.ChatNewMessage,
			AuthorName:  exec.AuthorName,
			ProjectID:   projectID,
			ExecID:      exec.ID,
			TaskID:      task.ID,
			Message:     message,
			Source:      "api",
			AgentName:   agent.Name,
		})
	}

	// Save attachments to disk and database
	var attachmentURLs []string
	var attachmentContext string
	var imageAttachments []models.Attachment

	if len(savedFiles) > 0 {
		execDir := filepath.Join(uploadsDir, "chat", exec.ID)
		var published []attachmentPublication
		failAttachments := func(errorMessage string, cause error) (ChatMessageAcceptedResponse, error) {
			cleanupCtx := context.WithoutCancel(ctx)
			for _, cleanupErr := range rollbackAttachmentPublications(cleanupCtx, published, h.chatAttachmentRepo.Delete) {
				applog.Infof("[handler] APIChatMessage attachment rollback: %v", cleanupErr)
			}
			// Remove only an empty directory: rollback retains files whose metadata
			// could not be deleted. Unpublished and partial files are tracked too.
			if cleanupErr := os.Remove(execDir); cleanupErr != nil && !os.IsNotExist(cleanupErr) {
				applog.Infof("[handler] APIChatMessage removing failed upload directory: %v", cleanupErr)
			}
			h.completeWithFailure(cleanupCtx, exec.ID, task.ID, fmt.Sprintf("%s: %v", errorMessage, cause), 0)
			h.finalizeStreamingTurn(streamingResponseParams{
				ExecID: exec.ID, TaskID: task.ID, ProjectID: projectID,
				Surface: chatcontrol.SurfaceAPI, ChatMode: models.ChatModeOrchestrate, Message: message,
			}, "")
			return ChatMessageAcceptedResponse{}, statusErr(http.StatusInternalServerError, errorMessage)
		}
		if err := os.MkdirAll(execDir, 0755); err != nil {
			return failAttachments("failed to create upload directory", err)
		}

		var contextFiles []chatAttachmentModelContextFile
		for _, sf := range savedFiles {
			filename := filepath.Base(sf.name())
			// Generate unique filename to avoid collisions
			uniqueName := apiChatStorageName(filename)
			destPath := filepath.Join(execDir, uniqueName)

			created, err := saveAPIChatFile(sf, destPath)
			if created {
				published = append(published, attachmentPublication{path: destPath})
			}
			if err != nil {
				return failAttachments("failed to save attachments", err)
			}

			// Determine media type from extension
			mediaType := mediaTypeFromExtension(filename)

			// Create database record
			chatAtt := &models.ChatAttachment{
				ExecutionID: exec.ID,
				FileName:    filename,
				FilePath:    destPath,
				MediaType:   mediaType,
				FileSize:    sf.size(),
			}
			if err := h.chatAttachmentRepo.Create(ctx, chatAtt); err != nil {
				return failAttachments("failed to save attachment metadata", err)
			}
			published[len(published)-1].id = chatAtt.ID

			attachmentURLs = append(attachmentURLs, components.ChatAttachmentDownloadURL(chatAtt.ID, projectID))

			contextFiles = append(contextFiles, chatAttachmentModelContextFile{
				FileName:  filename,
				FilePath:  destPath,
				MediaType: mediaType,
				FileSize:  sf.size(),
			})

			applog.Infof("[handler] APIChatMessage saved attachment file=%s size=%d", filename, sf.size())
		}

		var contextErr error
		attachmentContext, imageAttachments, contextErr = buildChatAttachmentModelContext(contextFiles, chatAttachmentModelContextOptions{})
		if contextErr != nil {
			return failAttachments("failed to read attachments", contextErr)
		}
	}

	// Load chat history for conversation context
	chatHistory, err := h.execRepo.ListChatHistory(persistence.WithModelHistory(ctx, agent.Provider), projectID, 50)
	if err != nil {
		applog.Infof("[handler] APIChatMessage error loading chat history: %v", err)
		chatHistory = []models.Execution{}
	}
	priorHistory := filterChatHistory(chatHistory, exec.ID)

	// Live project catalogs are discovered through runtime tools instead of
	// being embedded in every API Chat request.

	// Get working directory for the provider call.
	workDir := project.RepoPath

	// Process the LLM call asynchronously using the shared streaming response processor.
	// This ensures consistent behavior (runtime action tools, proper completion ordering,
	// ChatResponseDone broadcast) regardless of whether the message came from web, API, or Telegram.
	// The client receives 201 immediately and polls GET /api/chat/message/:id for the result.
	if err := h.startStreamingResponse(ctx, streamingResponseParams{
		ExecID:            exec.ID,
		TaskID:            task.ID,
		Message:           message,
		Agent:             *agent,
		ChatHistory:       priorHistory,
		ProjectID:         projectID,
		PrincipalID:       principalIDFromContext(ctx),
		AttachmentContext: attachmentContext,
		WorkDir:           workDir,
		ImageAttachments:  imageAttachments,
		IsTaskFollowup:    false,
		Surface:           chatcontrol.SurfaceAPI,
	}); err != nil {
		return ChatMessageAcceptedResponse{}, statusErr(http.StatusServiceUnavailable, err.Error())
	}

	applog.Infof("[handler] APIChatMessage exec=%s accepted for async processing status=%s", exec.ID, execStatus)
	// Return 201 immediately with the message ID for polling
	resp := ChatMessageAcceptedResponse{
		MessageID: exec.ID,
		Status:    "processing",
		StatusURL: fmt.Sprintf("/api/chat/message/%s", exec.ID),
	}
	if len(attachmentURLs) > 0 {
		resp.AttachmentURLs = attachmentURLs
	}

	return resp, nil
})

// APIChatMessageStatus godoc
// @Summary Get the status and result of a chat message
// @Description Poll this endpoint to check if an async chat message has completed processing.
// @Description Returns the current status (processing, completed, failed) and the response when available.
// @Tags chat
// @Produce json
// @Param id path string true "Message/execution ID returned from POST /api/chat/message"
// @Success 200 {object} ChatMessageStatusResponse "Message status and response"
// @Failure 404 {object} ErrorResponse "Message not found"
// @Failure 500 {object} ErrorResponse "Internal server error"
// @Router /api/chat/message/{id} [get]
func (h *Handler) APIChatMessageStatus(c echo.Context) error {
	execID := c.Param("id")
	if execID == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "message id is required"})
	}

	exec, err := h.execRepo.GetAPIChatStatusByID(c.Request().Context(), execID)
	if err != nil {
		applog.Infof("[handler] APIChatMessageStatus exec=%s error: %v", execID, err)
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to retrieve message status"})
	}
	if exec == nil {
		if h.threadInputRepo != nil {
			input, inputErr := h.threadInputRepo.GetByID(c.Request().Context(), execID)
			if inputErr != nil {
				applog.Infof("[handler] APIChatMessageStatus input=%s error: %v", execID, inputErr)
				return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to retrieve message status"})
			}
			if input != nil {
				if projectID := h.mutationProjectID(c); projectID != "" && input.ProjectID != projectID {
					return c.JSON(http.StatusNotFound, map[string]string{"error": "message not found"})
				}
				if input.InputStatus == models.ThreadInputApplied && input.RunExecutionID != "" {
					exec, err = h.execRepo.GetAPIChatStatusByID(c.Request().Context(), input.RunExecutionID)
					if err != nil {
						applog.Infof("[handler] APIChatMessageStatus promoted exec=%s error: %v", input.RunExecutionID, err)
						return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to retrieve promoted message status"})
					}
					if exec != nil {
						return h.apiChatExecutionStatus(c, exec)
					}
				}
				status := string(input.InputStatus)
				if input.InputStatus == models.ThreadInputPending && input.InputMode == models.ThreadInputModeQueued {
					status = "queued"
				}
				return c.JSON(http.StatusOK, ChatMessageStatusResponse{MessageID: input.ID, Status: status})
			}
		}
		return c.JSON(http.StatusNotFound, map[string]string{"error": "message not found"})
	}

	return h.apiChatExecutionStatus(c, exec)
}

func (h *Handler) apiChatExecutionStatus(c echo.Context, exec *models.Execution) error {
	if projectID := h.mutationProjectID(c); projectID != "" {
		taskID, err := h.execRepo.GetExecutionTaskID(c.Request().Context(), exec.ID)
		if err != nil {
			return err
		}
		task, err := h.taskRepo.GetThreadRenderMetadata(c.Request().Context(), taskID)
		if err != nil {
			return err
		}
		if task == nil || task.ProjectID != projectID {
			return c.JSON(http.StatusNotFound, map[string]string{"error": "message not found"})
		}
	}
	resp := ChatMessageStatusResponse{
		MessageID: exec.ID,
	}

	switch exec.Status {
	case models.ExecCompleted:
		resp.Status = "completed"
		resp.Response = exec.Output
		resp.TokensUsed = exec.TokensUsed
		resp.DurationMs = exec.DurationMs

		taskIDs := extractTaskIDsFromOutput(exec.Output)
		allowedTaskIDs, taskErr := h.taskRepo.FilterNonChatTaskIDs(c.Request().Context(), taskIDs)
		if taskErr != nil {
			applog.Infof("[handler] APIChatMessageStatus task filter error: %v", taskErr)
		}
		for _, taskID := range taskIDs {
			if allowedTaskIDs[taskID] {
				resp.TaskIDs = append(resp.TaskIDs, taskID)
			}
		}
	case models.ExecFailed:
		resp.Status = "failed"
		resp.Error = exec.ErrorMessage
		resp.DurationMs = exec.DurationMs
	case models.ExecCancelled:
		resp.Status = "cancelled"
		resp.Error = exec.ErrorMessage
		resp.Response = exec.Output
		resp.DurationMs = exec.DurationMs
	default:
		resp.Status = "processing"
		// Include partial output if available
		if exec.Output != "" {
			resp.Response = exec.Output
		}
	}

	return c.JSON(http.StatusOK, resp)
}

// apiSavedFile holds a multipart file header for deferred processing
type apiSavedFile struct {
	header   *multipart.FileHeader
	upload   uploadFile
	stageKey string
}

func (f apiSavedFile) name() string {
	if f.header != nil {
		return f.header.Filename
	}
	return f.upload.Name
}
func (f apiSavedFile) size() int64 {
	if f.header != nil {
		return f.header.Size
	}
	return f.upload.Size
}
func (f apiSavedFile) open() (io.ReadCloser, error) {
	if f.header != nil {
		return f.header.Open()
	}
	reader, _, err := f.upload.open(f.stageKey)
	return reader, err
}

func saveAPIChatFilesToPendingSession(savedFiles []apiSavedFile) (string, error) {
	if len(savedFiles) == 0 {
		return "", nil
	}
	sessionID := generateSessionID()
	sessionDir := filepath.Join(uploadsDir, "chat", "pending", sessionID)
	if err := os.MkdirAll(sessionDir, 0755); err != nil {
		return "", fmt.Errorf("creating pending upload directory: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(sessionDir)
		}
	}()
	names := make(map[string]string, len(savedFiles))
	for _, sf := range savedFiles {
		filename := filepath.Base(sf.name())
		storageName := apiChatStorageName(filename)
		if _, err := saveAPIChatFile(sf, filepath.Join(sessionDir, storageName)); err != nil {
			return "", err
		}
		names[storageName] = filename
	}
	metadataDir := filepath.Join(sessionDir, uploadReceiptDir)
	if err := os.MkdirAll(metadataDir, 0700); err != nil {
		return "", err
	}
	data, err := json.Marshal(names)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(metadataDir, "api-names.json"), data, 0600); err != nil {
		return "", err
	}

	cleanup = false
	return sessionID, nil
}

// API storage names are independent of user filename length. Display names live
// in attachment records, or in session metadata until queued promotion.
func apiChatStorageName(filename string) string {
	return persistence.NewID() + filepath.Ext(filename)
}

// saveAPIChatFile reports whether this call created the destination, including
// when copying or closing fails, so callers can roll back only files they own.
func saveAPIChatFile(sf apiSavedFile, destPath string) (created bool, err error) {
	src, err := sf.open()
	if err != nil {
		return false, err
	}
	defer src.Close()
	dst, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return false, err
	}
	_, copyErr := io.Copy(dst, src)
	closeErr := dst.Close()
	return true, errors.Join(copyErr, closeErr)
}

func apiChatPendingNames(sessionDir string) (map[string]string, error) {
	data, err := os.ReadFile(filepath.Join(sessionDir, uploadReceiptDir, "api-names.json"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names map[string]string
	if err := json.Unmarshal(data, &names); err != nil {
		return nil, err
	}
	return names, nil
}

func pendingAttachmentDisplayName(names map[string]string, storageName string) string {
	if name := names[storageName]; name != "" {
		return name
	}
	return storageName
}
