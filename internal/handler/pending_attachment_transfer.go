package handler

import (
	"context"
	"io"
	"os"
	"path/filepath"

	"github.com/openvibely/openvibely/internal/attachmentsession"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service/authz"
)

// Pending files remain at their source until Send has successfully prepared its
// destination. Only sessions owned by an accessible project may be enumerated.
func pendingSessionOwner(h *Handler, ctx context.Context, sessionID string) (string, authz.Permission, error) {
	if !isValidPendingAttachmentSessionID(sessionID) {
		return "", "", statusErr(400, "Invalid attachment session")
	}
	owner, err := os.ReadFile(filepath.Join(uploadsDir, "chat", "pending-owners", sessionID))
	if err != nil {
		return "", "", statusErr(404, "Attachment session not found")
	}
	if err := h.requireActionProject(ctx, string(owner), authz.Edit); err != nil {
		return "", "", err
	}
	return string(owner), authz.Edit, nil
}

var actDiscardMoveDraft = defineAction("task.move.discard_draft", pendingSessionOwner, func(h *Handler, ctx context.Context, sessionID string) (struct{}, error) {
	return struct{}{}, h.cleanupUnpublishedPendingAttachmentSession(ctx, sessionID)
})

var actPendingManifest = defineAction("chat.pending_manifest", pendingSessionOwner, func(h *Handler, ctx context.Context, sessionID string) ([]uploadFile, error) {
	unlock := attachmentsession.Lock(sessionID)
	defer unlock()
	entries, err := os.ReadDir(filepath.Join(uploadsDir, "chat", "pending", sessionID))
	if err != nil {
		return nil, err
	}
	var files []uploadFile
	for _, entry := range entries {
		if entry.IsDir() && entry.Name() == uploadReceiptDir {
			continue
		}
		if !entry.Type().IsRegular() {
			return nil, statusErr(400, "Invalid pending attachment")
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		files = append(files, uploadFile{Name: entry.Name(), Size: info.Size()})
	}
	if len(files) > maxFilesPerUpload {
		return nil, statusErr(400, "Too many attachments")
	}
	return files, nil
})

// The first handoff and later ordinary retries use different request paths.
// Keep the marker with the pending session so it expires with the draft.
const moveDraftReceipt = "task-move"

func isMoveDraft(session string) bool {
	if !isValidPendingAttachmentSessionID(session) {
		return false
	}
	_, err := os.Stat(filepath.Join(uploadsDir, "chat", "pending", session, uploadReceiptDir, moveDraftReceipt))
	return err == nil
}

func (h *Handler) transferPendingAttachments(ctx context.Context, sessionID, projectID string, taskMove bool) (string, error) {
	files, err := actPendingManifest(h, ctx, sessionID)
	if err != nil {
		return "", err
	}
	if len(files) == 0 {
		return "", nil
	}
	token := generateSessionID()
	_, localSession, _ := remoteid.Split(sessionID)
	for i, file := range files {
		source, err := h.sourceFor(fileKindPending, sessionID+"/"+file.Name, "", filepath.Join(uploadsDir, "chat", "pending", localSession, file.Name))(ctx)
		if err != nil {
			return "", err
		}
		err = func() error {
			defer source.Close()
			buf := make([]byte, remoteFileChunk)
			var offset int64
			for {
				n, readErr := io.ReadFull(source, buf)
				if n > 0 || offset == 0 {
					if _, err := actStageUpload(h, ctx, stageUploadArgs{ProjectID: projectID, Token: token, Name: file.Name, Offset: offset, Data: buf[:n]}); err != nil {
						return err
					}
					offset += int64(n)
				}
				if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
					return nil
				}
				if readErr != nil {
					return readErr
				}
			}
		}()
		if err != nil {
			return "", err
		}
		files[i].Token = token
	}
	out, err := actPendingUpload(h, ctx, pendingUploadArgs{ProjectID: projectID, SessionID: generateSessionID(), Files: files, TaskMove: taskMove})
	return out.SessionID, err
}
