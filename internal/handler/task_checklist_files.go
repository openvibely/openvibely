package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/attachmentsession"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/pkg/filecontent"
)

// Never use a display name as a storage key. A list saved in one operation
// shares immutable bytes until the last item referencing that group is gone.
func checklistGroups(s *models.TaskChecklist) map[string][]string {
	groups := map[string][]string{}
	if s != nil {
		for _, item := range s.Items {
			if item.FileGroup != "" {
				groups[item.FileGroup] = item.Attachments
			}
		}
	}
	return groups
}

func validChecklistName(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= 240 && !strings.ContainsAny(name, "/\\\x00\r\n")
}

func (h *Handler) checklistDir(taskID, group string) string {
	return filepath.Join(h.taskSvc.ChecklistDirectory(taskID), group)
}

func removeChecklistDir(dir string) {
	if err := os.RemoveAll(dir); err != nil {
		applog.Infof("[checklist] file cleanup: %v", err)
	}
}

// The caller holds the per-task file lock from revision check through commit.
// An upload never becomes a task_attachment just by entering the checklist.
func (h *Handler) prepareChecklistFiles(a checklistArgs, previous models.TaskChecklist, projectID string) (func(bool), error) {
	before, after := checklistGroups(&previous), checklistGroups(&a.State)
	if len(before)+len(after) > 0 && !remoteid.IsEntityID(a.TaskID) {
		return nil, statusErr(400, "Invalid checklist task")
	}
	var added string
	for key, names := range after {
		if old, ok := before[key]; ok {
			if !slices.Equal(names, old) {
				return nil, statusErr(400, "Cannot replace checklist files")
			}
			continue
		}
		if added != "" || (a.SessionID == "" && len(names) != len(a.Files)) {
			return nil, statusErr(400, "Missing checklist upload")
		}
		added = key
	}
	if added == "" && (len(a.Files) > 0 || a.SessionID != "") {
		return nil, statusErr(400, "Unexpected checklist upload")
	}
	if added != "" {
		dir := h.checklistDir(a.TaskID, added)
		if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
			return nil, err
		}
		if err := os.Mkdir(dir, 0700); err != nil {
			return nil, err
		}
		if a.SessionID != "" {
			if err := copyChecklistUpload(projectID, a.SessionID, after[added], dir); err != nil {
				removeChecklistDir(dir)
				return nil, err
			}
		}
		for i, f := range a.Files {
			if err := saveChecklistFile(f, a.TaskID, after[added][i], filepath.Join(dir, strconv.Itoa(i))); err != nil {
				removeChecklistDir(dir)
				return nil, err
			}
		}
	}
	return func(committed bool) {
		if !committed {
			if added != "" {
				removeChecklistDir(h.checklistDir(a.TaskID, added))
			}
			return
		}
		for key := range before {
			if _, ok := after[key]; !ok && isValidPendingAttachmentSessionID(key) {
				removeChecklistDir(h.checklistDir(a.TaskID, key))
			}
		}
	}, nil
}

// The popup starts a fresh session with a single batch. Only copy files
// recorded in that project's upload receipt, in their original order.
func copyChecklistUpload(projectID, session string, names []string, dir string) error {
	invalid := statusErr(400, "Invalid checklist upload")
	if !isValidPendingAttachmentSessionID(session) {
		return invalid
	}
	unlock := attachmentsession.Lock(session)
	defer unlock()
	owner, err := os.ReadFile(filepath.Join(uploadsDir, "chat", "pending-owners", session))
	if err != nil || string(owner) != projectID {
		return invalid
	}
	src := filepath.Join(uploadsDir, "chat", "pending", session)
	data, err := os.ReadFile(filepath.Join(src, uploadReceiptDir, session))
	var receipt uploadReceipt
	if err != nil || json.Unmarshal(data, &receipt) != nil || len(receipt.Result.Attachments) != len(names) {
		return invalid
	}
	for i, file := range receipt.Result.Attachments {
		if file.Filename != names[i] || file.SessionID != session {
			return invalid
		}
		if err := copyFileAtomically(filepath.Join(src, file.Filename), filepath.Join(dir, strconv.Itoa(i))); err != nil {
			return err
		}
	}
	return nil
}

func saveChecklistFile(f uploadFile, taskID, name, path string) error {
	if f.Name != name {
		return statusErr(400, "Checklist filename mismatch")
	}
	src, size, err := f.open(taskID)
	if err != nil {
		return err
	}
	defer src.Close()
	if size > filecontent.UploadLimit(name) {
		return statusErr(400, "Checklist attachment too large")
	}
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	return errors.Join(err, dst.Close())
}

// Use a fresh session per send. A failed admission never modifies the draft
// or the saved item, and deleting the item cannot break a queued message.
func (h *Handler) checklistMessageSession(ctx context.Context, task *models.Task, itemID, group, draft string) (string, error) {
	if !remoteid.IsEntityID(task.ID) || !isValidPendingAttachmentSessionID(group) || (draft != "" && !isValidPendingAttachmentSessionID(draft)) {
		return "", statusErr(400, "Invalid checklist attachment")
	}
	unlock := attachmentsession.Lock("checklist:" + task.ID)
	defer unlock()
	s, err := h.taskRepo.GetTaskChecklist(ctx, task.ID)
	if err != nil {
		return "", err
	}
	var names []string
	for _, item := range s.Items {
		if item.ID == itemID && item.FileGroup == group {
			names = item.Attachments
			break
		}
	}
	if len(names) == 0 {
		return "", statusErr(409, "Checklist files are not saved or the item was removed")
	}
	session := generateSessionID()
	if !isValidPendingAttachmentSessionID(session) {
		return "", errors.New("failed to allocate attachment session")
	}
	root := filepath.Join(uploadsDir, "chat", "pending")
	dir := filepath.Join(root, session)
	if err := bindPendingProject(session, task.ProjectID); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	ok := false
	defer func() {
		if !ok {
			removeChecklistDir(dir)
			_ = os.Remove(filepath.Join(uploadsDir, "chat", "pending-owners", session))
		}
	}()
	used := map[string]bool{}
	if draft != "" {
		release := attachmentsession.Lock(draft)
		defer release()
		owner, err := os.ReadFile(filepath.Join(uploadsDir, "chat", "pending-owners", draft))
		if err != nil || string(owner) != task.ProjectID {
			return "", statusErr(400, "Invalid draft attachments")
		}
		entries, err := os.ReadDir(filepath.Join(root, draft))
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			used[name] = true
			if err := copyFileAtomically(filepath.Join(root, draft, name), filepath.Join(dir, name)); err != nil {
				return "", err
			}
		}
	}
	if len(used)+len(names) > maxFilesPerUpload {
		return "", statusErr(400, fmt.Sprintf("Maximum %d files per message including checklist files", maxFilesPerUpload))
	}
	for i, name := range names {
		if !validChecklistName(name) {
			return "", statusErr(400, "Invalid checklist filename")
		}
		dest := uniqueAttachmentName(dir, name, used)
		if err := copyFileAtomically(filepath.Join(h.checklistDir(task.ID, group), strconv.Itoa(i)), filepath.Join(dir, dest)); err != nil {
			return "", err
		}
	}
	ok = true
	return session, nil
}

type checklistSendFiles struct{ Item, Group string }

func checklistSelection(c echo.Context) checklistSendFiles {
	return checklistSendFiles{Item: c.FormValue("checklist_item"), Group: c.FormValue("checklist_group")}
}

func (h *Handler) finishChecklistSession(ctx context.Context, session, draft string, accepted bool) {
	// Queued/steered sessions remain owned by their pending thread input.
	if accepted {
		session = draft
	}
	h.discardChecklistSession(ctx, session)
}

func (h *Handler) discardChecklistSession(ctx context.Context, session string) {
	if session != "" {
		if err := h.cleanupUnpublishedPendingAttachmentSession(ctx, session); err != nil {
			applog.Infof("[checklist] pending cleanup: %v", err)
		}
	}
}
