package handler

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/repokey"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/taskmention"
)

// Transfer archives have a separate limit from ordinary attachments.
var actStageTaskMove = defineAction("task.move.stage", importMoveOwner, func(h *Handler, ctx context.Context, a taskMoveImportArgs) (struct{}, error) {
	unpin, err := h.pinMove(a.reservation())
	if err != nil {
		return struct{}{}, err
	}
	defer unpin()
	return stageUploadChunk(stageUploadArgs{ProjectID: a.ProjectID, Token: a.Token, Name: "move.zip", Offset: a.Offset, Data: a.Data}, taskMoveLimit)
})

type taskMoveArgs struct {
	ConversationTitle  string `remote:"raw" json:",omitempty"`
	ConversationOnly   bool   `json:",omitempty"`
	ImportProjectID    string
	Lease              string `remote:"raw"`
	TaskID             string
	Destination        string   `remote:"raw"`
	TransferID         string   `remote:"raw"`
	TargetTaskID       string   `remote:"raw"`
	DestinationCommits []string `remote:"raw"`
	Offset             int64
}
type taskMoveExport struct {
	Move   *models.TaskMove
	Source remoteProjectSource
	Size   int64
}
type taskMoveImportArgs struct {
	TaskID     string `remote:"raw"`
	Lease      string `remote:"raw"`
	Offset     int64
	Data       []byte `remote:"raw"`
	ProjectID  string
	Token      string
	TransferID string `remote:"raw"`
}

func (a taskMoveImportArgs) reservation() taskMoveArgs {
	return taskMoveArgs{TaskID: a.TaskID, ImportProjectID: a.ProjectID, Lease: a.Lease}
}

func importMoveOwner(h *Handler, ctx context.Context, a taskMoveImportArgs) (string, authz.Permission, error) {
	return editProject(h, ctx, a.ProjectID)
}

type taskMoveResult struct {
	TaskID     string `json:"task_id"`
	TransferID string `json:"transfer_id" remote:"raw"`
}

func taskMoveOwner(h *Handler, ctx context.Context, a taskMoveArgs) (string, authz.Permission, error) {
	if a.ImportProjectID != "" {
		return "", "", statusErr(http.StatusBadRequest, "Expected a source reservation")
	}
	return h.taskActionOwner(ctx, a.TaskID, authz.Edit)
}
func taskMovePath(id string) (string, error) {
	if !isValidPendingAttachmentSessionID(id) {
		return "", fmt.Errorf("Invalid transfer ID")
	}
	return filepath.Join(uploadsDir, "task-moves", id, "move.zip"), nil
}

func removeTaskMoveArchive(id string) {
	path, err := taskMovePath(id)
	if err != nil {
		return
	}
	removeTransferZip(path, id, 0)
}

// A temporary filesystem failure can outlive the task row. Retry using the
// original validated path, independent of the request and other cleanup.
func removeTransferZip(path, id string, attempt int) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		applog.Infof("[task-handoff] archive cleanup failed transfer=%s error=%v", id, err)
		delays := [...]time.Duration{time.Second, 10 * time.Second, time.Minute}
		if attempt < len(delays) {
			time.AfterFunc(delays[attempt], func() { removeTransferZip(path, id, attempt+1) })
		}
		return
	}
	_ = os.Remove(filepath.Dir(path))
}

type taskMoveHistoryArgs struct {
	Branch    string `remote:"raw"`
	ProjectID string
	Offset    int
}

var actTaskMoveKnownCommits = defineAction("task.move.known_commits", func(h *Handler, ctx context.Context, a taskMoveHistoryArgs) (string, authz.Permission, error) {
	return editProject(h, ctx, a.ProjectID)
}, func(h *Handler, ctx context.Context, a taskMoveHistoryArgs) ([]string, error) {
	p, err := h.projectSvc.GetByID(ctx, a.ProjectID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, statusErr(http.StatusNotFound, "Project not found")
	}
	return taskMoveKnownCommits(ctx, p.RepoPath, repokey.RemoteURL(p.RepoURL, p.RepoPath), a.Branch, a.Offset)
})

var actTaskMoveCommonCommits = defineAction("task.move.common_commits", taskMoveOwner, func(h *Handler, ctx context.Context, a taskMoveArgs) ([]string, error) {
	task, err := h.taskRepo.GetByID(ctx, a.TaskID)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, statusErr(http.StatusNotFound, "Task not found")
	}
	if task.WorktreePath == "" {
		return nil, statusErr(http.StatusBadRequest, "Task checkout changed. Refresh the task and retry the transfer")
	}
	if info, e := os.Stat(task.WorktreePath); e != nil || !info.IsDir() {
		return nil, statusErr(http.StatusConflict, "The task checkout is missing or inaccessible. Restore it before moving the task")
	}
	return taskMoveCommonCommits(ctx, task.WorktreePath, a.DestinationCommits)
})

var actPrepareTaskMove = defineAction("task.move.prepare", taskMoveOwner, func(h *Handler, ctx context.Context, a taskMoveArgs) (taskMoveExport, error) {
	unpin, leaseErr := h.pinMove(a)
	if leaseErr != nil {
		return taskMoveExport{}, leaseErr
	}
	defer unpin()
	h.taskMoveMu.Lock()
	defer h.taskMoveMu.Unlock()
	var result taskMoveExport
	task, err := h.taskRepo.GetByID(ctx, a.TaskID)
	if err != nil {
		return result, err
	}
	result.Source, err = actRemoteProjectSource(h, ctx, task.ProjectID)
	if err != nil {
		return result, err
	}
	result.Move, err = h.taskRepo.BeginTaskMove(ctx, a.TaskID, a.Destination)
	if err != nil {
		return result, statusErr(http.StatusConflict, err.Error())
	}
	if result.Move.State == "moved" {
		return result, nil
	}
	path, err := taskMovePath(result.Move.ID)
	if err != nil {
		return result, err
	}
	if info, e := os.Stat(path); e == nil {
		result.Size = info.Size()
		return result, nil
	}
	// No target can import until an archive exists. Preparation failures can
	// safely release the source; later failures retain it for an idempotent retry.
	task, err = h.taskRepo.GetByID(ctx, a.TaskID)
	if err != nil {
		return result, err
	}
	// Recheck the frozen source. Never silently downgrade a checkout move.
	if (task.WorktreePath == "") != a.ConversationOnly {
		err = fmt.Errorf("Task checkout changed. Refresh the task and retry the transfer")
	} else {
		err = h.exportTaskMove(ctx, task, result.Move.ID, result.Source.RepoURL, path, a.DestinationCommits...)
	}
	if err != nil {
		_ = h.taskRepo.AbortTaskMove(context.WithoutCancel(ctx), a.TaskID, result.Move.ID)
		return result, statusErr(http.StatusBadRequest, err.Error())
	}
	info, err := os.Stat(path)
	if err == nil {
		result.Size = info.Size()
	}
	return result, err
})
var actReadTaskMove = defineAction("task.move.read", taskMoveOwner, func(h *Handler, ctx context.Context, a taskMoveArgs) ([]byte, error) {
	unpin, leaseErr := h.pinMove(a)
	if leaseErr != nil {
		return nil, leaseErr
	}
	defer unpin()
	move, err := h.taskRepo.GetTaskMove(ctx, a.TaskID)
	if err != nil {
		return nil, err
	}
	if move == nil || move.ID != a.TransferID || a.Offset < 0 || a.Offset > taskMoveLimit {
		return nil, statusErr(http.StatusBadRequest, "Invalid transfer")
	}
	path, err := taskMovePath(move.ID)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data := make([]byte, 256<<10)
	n, err := f.ReadAt(data, a.Offset)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return data[:n], err
})
var actFinishTaskMove = defineAction("task.move.finish", taskMoveOwner, func(h *Handler, ctx context.Context, a taskMoveArgs) (struct{}, error) {
	unpin, leaseErr := h.pinMove(a)
	if leaseErr != nil {
		return struct{}{}, leaseErr
	}
	defer unpin()
	err := h.taskRepo.FinishTaskMove(ctx, a.TaskID, a.TransferID, a.TargetTaskID)
	if err == nil {
		removeTaskMoveArchive(a.TransferID)
	}
	return struct{}{}, err
})

// Final confirmation removes the source record rather than retaining a hidden
// replica. Until then the frozen source and import receipt permit retries.
var actRetireTaskMove = defineAction("task.move.retire", taskMoveOwner, func(h *Handler, ctx context.Context, a taskMoveArgs) (struct{}, error) {
	task, err := h.taskRepo.GetByID(ctx, a.TaskID)
	if err != nil {
		return struct{}{}, err
	}
	err = h.taskRepo.RetireTaskMove(ctx, a.TaskID, a.TransferID)
	if err == nil && task != nil && remoteid.IsEntityID(task.ID) {
		removeChecklistDir(h.checklistDir(task.ID, ""))
	}
	if err == nil && task != nil && h.broadcaster != nil {
		// A handoff removes the source row, not the conversation. TaskDeleted
		// would close the open thread before Send navigates to its destination.
		h.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskBoardUpdated, TaskID: task.ID, ProjectID: task.ProjectID, TaskMoved: true})
	}
	return struct{}{}, err
})
var actAcknowledgeTaskMove = defineAction("task.move.acknowledge", taskMoveOwner, func(h *Handler, ctx context.Context, a taskMoveArgs) (struct{}, error) {
	return struct{}{}, h.taskRepo.AcknowledgeTaskMoveImport(ctx, a.TaskID, a.TransferID)
})

var actImportTaskMove = defineAction("task.move.import", importMoveOwner, func(h *Handler, ctx context.Context, a taskMoveImportArgs) (taskMoveResult, error) {
	unpin, err := h.pinMove(a.reservation())
	if err != nil {
		return taskMoveResult{}, err
	}
	defer unpin()
	h.taskMoveMu.Lock()
	defer h.taskMoveMu.Unlock()
	result, err := h.importTaskMove(ctx, a)
	if err != nil {
		applog.Infof("[task-handoff] stage=destination-import transfer=%s error=%v", a.TransferID, err)
		return result, statusErr(http.StatusBadRequest, err.Error())
	}
	if h.broadcaster != nil {
		h.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskBoardUpdated, TaskID: result.TaskID, ProjectID: a.ProjectID, TaskMoved: true})
	}
	applog.Infof("[task-handoff] stage=destination-import task=%s transfer=%s completed=true", result.TaskID, a.TransferID)
	return result, nil
})

func (h *Handler) exportTaskMove(ctx context.Context, task *models.Task, id, repoURL, path string, destinationCommits ...string) error {
	dir, err := os.MkdirTemp("", "ov-task-move-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	s := models.TaskMoveSnapshot{TransferID: id, Task: *task, RepoURL: repoURL}
	checklist, err := h.taskRepo.GetTaskChecklist(ctx, task.ID)
	if err != nil {
		return err
	}
	if checklist.Revision > 0 {
		s.Checklist = &checklist
	}
	if h.taskPullRequestRepo != nil {
		s.PullRequest, err = h.taskPullRequestRepo.GetByTaskID(ctx, task.ID)
		if err != nil {
			return err
		}
	}
	move, err := h.taskRepo.GetTaskMove(ctx, task.ID)
	if err != nil {
		return err
	}
	if move != nil {
		s.Lineage = append(s.Lineage, move.Lineage...)
		s.Lineage = append(s.Lineage, move.ID)
	}
	// Remote model IDs, command-line sessions and installation identities are
	// not portable. The destination chooses its own configured default model.
	s.Task.AgentID = nil
	s.Task.ModelSelection = models.TaskModelDefault
	s.Task.AgentDefinitionID = nil
	s.Mode = models.TaskMoveCheckout
	if task.WorktreePath == "" {
		s.Mode = models.TaskMoveConversation
		if err := validateConversationMove(s); err != nil {
			return err
		}
	} else {
		project, err := h.projectRepo.GetByID(ctx, task.ProjectID)
		if err != nil {
			return err
		}
		if project == nil {
			return fmt.Errorf("Source project no longer exists")
		}
		err = service.WithRepositoryMutation(project.RepoPath, func() error {
			// Without its .git file, a task directory can resolve to the parent checkout.
			if err := verifyTaskCheckout(ctx, project.RepoPath, task.WorktreePath); err != nil {
				applog.Infof("[task-handoff] source checkout verification failed task=%s error=%v", task.ID, err)
				return fmt.Errorf("Could not verify the source task checkout. Restore it before moving the task")
			}
			if task.WorktreeBranch == "" {
				return fmt.Errorf("No source branch is recorded for this task. Restore the task checkout before moving it")
			}
			head, err := moveGit(ctx, task.WorktreePath, nil, "symbolic-ref", "HEAD")
			if err != nil || head != "refs/heads/"+task.WorktreeBranch {
				return fmt.Errorf("Switch the source task worktree back to %q before moving the task", task.WorktreeBranch)
			}
			return snapshotTaskGit(ctx, task.WorktreePath, dir, &s, destinationCommits...)
		})
		if err != nil {
			return err
		}
	}
	var historyBytes int
	for offset := 0; ; {
		turns, err := h.execRepo.ListByTaskChronologicalPage(ctx, task.ID, offset, 100)
		if err != nil {
			return err
		}
		if len(turns) == 0 {
			break
		}
		ids := make([]string, len(turns))
		for i := range turns {
			ids[i] = turns[i].ID
		}
		replay, err := h.execRepo.ReplayMessagesByExecutionIDs(ctx, ids)
		if err != nil {
			return err
		}
		for _, turn := range turns {
			turn.AgentConfigID = ""
			turn.CliSessionID = ""
			turn.DispatchID = ""
			turn.AuthorUserID = ""
			portable := models.TaskMoveExecution{Execution: turn, Replay: replay[turn.ID]}
			encoded, err := json.Marshal(portable)
			if err != nil {
				return err
			}
			historyBytes += len(encoded)
			if historyBytes > taskMoveLimit {
				return fmt.Errorf("Task conversation exceeds the 100 MB transfer limit")
			}
			s.Executions = append(s.Executions, portable)
		}
		offset += len(turns)
	}
	s.Attachments, err = h.attachmentRepo.ListByTask(ctx, task.ID)
	if err != nil {
		return err
	}
	if h.chatAttachmentRepo != nil {
		attachments, e := h.chatAttachmentRepo.ListByTask(ctx, task.ID)
		if e != nil {
			return e
		}
		for _, a := range attachments {
			s.Attachments = append(s.Attachments, models.Attachment{ID: a.ID, TaskID: task.ID, ExecutionID: a.ExecutionID, FileName: a.FileName, FilePath: a.FilePath, FileSize: a.FileSize, MediaType: a.MediaType})
		}
	}
	f, err := os.Create(filepath.Join(dir, "move.zip"))
	if err != nil {
		return err
	}
	defer f.Close()
	z := zip.NewWriter(f)
	var total int64
	add := func(name string, r io.Reader) error {
		w, e := z.Create(name)
		if e != nil {
			return e
		}
		n, e := io.Copy(w, io.LimitReader(r, int64(taskMoveLimit)+1-total))
		total += n
		if total > taskMoveLimit {
			return fmt.Errorf("Task transfer exceeds 100 MB; reduce large files or history before switching servers")
		}
		return e
	}
	addFile := func(name, path string) error {
		f, e := os.Open(path)
		if e != nil {
			return e
		}
		defer f.Close()
		info, e := f.Stat()
		if e != nil {
			return e
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("Cannot transfer non-regular attachment")
		}
		return add(name, f)
	}
	if s.Mode == models.TaskMoveCheckout {
		if err = addFile("code.bundle", filepath.Join(dir, "code.bundle")); err != nil {
			return err
		}
	}
	for i, a := range s.Attachments {
		if err = addFile(fmt.Sprintf("attachments/%d", i), a.FilePath); err != nil {
			return fmt.Errorf("Transfer attachment %s: %w", a.FileName, err)
		}
	}
	for key, names := range checklistGroups(s.Checklist) {
		if !isValidPendingAttachmentSessionID(key) || !remoteid.IsEntityID(task.ID) {
			return fmt.Errorf("Invalid checklist file group")
		}
		for i := range names {
			if err = addFile(fmt.Sprintf("checklist/%s/%d", key, i), filepath.Join(h.checklistDir(task.ID, key), fmt.Sprint(i))); err != nil {
				return err
			}
		}
	}
	metadata, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if int64(len(metadata))+total > taskMoveLimit {
		return fmt.Errorf("Task conversation exceeds the 100 MB transfer limit")
	}
	w, err := z.Create("metadata.json")
	if err != nil {
		return err
	}
	if _, err = w.Write(metadata); err != nil {
		return err
	}
	if err = z.Close(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	info, err := os.Stat(filepath.Join(dir, "move.zip"))
	if err != nil {
		return err
	}
	if info.Size() > taskMoveLimit {
		return fmt.Errorf("Task transfer exceeds 100 MB")
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	// Copy to the destination filesystem, then publish atomically.
	src, err := os.Open(filepath.Join(dir, "move.zip"))
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	closeErr := dst.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(path+".tmp", path); err != nil {
		return err
	}
	return nil
}

func validateConversationMove(s models.TaskMoveSnapshot) error {
	t := s.Task
	unmerged := t.MergeStatus != models.MergeStatusNone && t.MergeStatus != models.MergeStatusMerged
	unpublished := s.PullRequest != nil && s.PullRequest.NeedsRepublish
	if t.WorktreePath != "" || t.WorktreeBranch != "" || unmerged || unpublished {
		return fmt.Errorf("Task has Git state but no usable checkout. Restore the checkout before moving the task")
	}
	if s.Head != "" || s.Index != "" || s.Worktree != "" {
		return fmt.Errorf("Unexpected Git data in conversation transfer")
	}
	return nil
}

func validateTaskMoveArchive(s models.TaskMoveSnapshot, hasBundle bool) error {
	switch s.Mode {
	case "", models.TaskMoveCheckout: // Older archives always included code.
		if !hasBundle || !validMoveCommit(s.Head) || !validMoveCommit(s.Index) || !validMoveCommit(s.Worktree) {
			return fmt.Errorf("Missing or invalid Git snapshot in task transfer")
		}
	case models.TaskMoveConversation:
		if hasBundle {
			return fmt.Errorf("Unexpected Git bundle in conversation transfer")
		}
		return validateConversationMove(s)
	default:
		return fmt.Errorf("Unsupported task transfer mode")
	}
	return nil
}

func checkConversationDestination(ctx context.Context, repoRoot, worktree, branch string) error {
	// Follow-up setup reuses the standard path or branch if present. Never
	// attach an abandoned checkout to an incoming conversation.
	if _, e := os.Lstat(worktree); !os.IsNotExist(e) {
		return fmt.Errorf("Destination task worktree already exists or is inaccessible")
	}
	refs, e := moveGit(ctx, repoRoot, nil, "for-each-ref", "--format=%(refname)", "refs/heads/"+branch)
	if e != nil {
		return e
	}
	if refs != "" {
		return fmt.Errorf("Destination task branch already exists. Resolve it before continuing the transfer")
	}
	return nil
}

func (h *Handler) importTaskMove(ctx context.Context, a taskMoveImportArgs) (taskMoveResult, error) {
	var result taskMoveResult
	if _, err := taskMovePath(a.TransferID); err != nil {
		return result, err
	}
	if h.localServicesAllowed != nil && !h.localServicesAllowed() {
		return result, statusErr(http.StatusConflict, "Local services are disabled on the destination")
	}
	path, err := stagedUploadPath(a.ProjectID, a.Token, "move.zip")
	if err != nil {
		return result, err
	}
	defer removeStagedUploads(a.ProjectID, []uploadFile{{Name: "move.zip", Token: a.Token}})
	z, err := zip.OpenReader(path)
	if err != nil {
		return result, err
	}
	defer z.Close()
	entries := map[string]*zip.File{}
	var total uint64
	for _, f := range z.File {
		total += f.UncompressedSize64
		if total > taskMoveLimit || f.UncompressedSize64 > taskMoveLimit {
			return result, fmt.Errorf("Task transfer exceeds 100 MB")
		}
		if entries[f.Name] != nil {
			return result, fmt.Errorf("Duplicate archive entry")
		}
		entries[f.Name] = f
	}
	read := func(name string) ([]byte, error) {
		f := entries[name]
		if f == nil {
			return nil, fmt.Errorf("Missing transfer file %s", name)
		}
		r, e := f.Open()
		if e != nil {
			return nil, e
		}
		defer r.Close()
		return io.ReadAll(io.LimitReader(r, taskMoveLimit+1))
	}
	metadata, err := read("metadata.json")
	if err != nil {
		return result, err
	}
	var s models.TaskMoveSnapshot
	if err = json.Unmarshal(metadata, &s); err != nil {
		return result, err
	}
	if err = validateTaskMoveArchive(s, entries["code.bundle"] != nil); err != nil {
		return result, err
	}
	if s.Checklist != nil && !validChecklist(*s.Checklist) {
		return result, fmt.Errorf("Invalid task checklist")
	}
	if !remoteid.IsEntityID(s.Task.ID) || s.Task.ID != a.TaskID {
		return result, fmt.Errorf("Invalid task identity")
	}
	if s.TransferID != a.TransferID {
		return result, fmt.Errorf("Transfer identity mismatch")
	}
	project, err := h.projectRepo.GetByID(ctx, a.ProjectID)
	if err != nil {
		return result, err
	}
	if project == nil || project.RepoPath == "" {
		return result, fmt.Errorf("Destination has no repository checkout")
	}
	if repokey.Normalize(s.RepoURL) == "" || repokey.Normalize(s.RepoURL) != repokey.For(project.RepoURL, project.RepoPath) {
		return result, fmt.Errorf("Transfer repository does not match the destination project")
	}
	h.remapMovedMentions(ctx, a.ProjectID, &s)
	s.Task.ProjectID = a.ProjectID
	destDir, err := filepath.Abs(filepath.Join(uploadsDir, "task-move-files", s.TransferID))
	if err != nil {
		return result, err
	}
	for i := range s.Attachments {
		s.Attachments[i].ID = ""
		s.Attachments[i].FilePath = filepath.Join(destDir, fmt.Sprint(i))
	}
	existing, err := h.taskRepo.GetByID(ctx, s.Task.ID)
	if err != nil {
		return result, err
	}
	repoRoot, err := filepath.Abs(project.RepoPath)
	if err != nil {
		return result, err
	}
	worktree := service.TaskWorktreePath(repoRoot, s.Task.ID)
	branch := s.Task.WorktreeBranch
	if branch == "" {
		branch = service.TaskWorktreeBranch(&s.Task)
	}
	existingBranch := branch
	if existing != nil && existing.WorktreePath != "" {
		worktree = existing.WorktreePath
	}
	if existing != nil {
		state, e := h.taskRepo.GetTaskMove(ctx, existing.ID)
		if e != nil {
			return result, e
		}
		if state == nil {
			// An already completed import is an acknowledgement, not another
			// checkout restore. It may have started work since a reply was lost.
			imported, e := h.taskRepo.ImportTaskMove(ctx, s)
			if e != nil {
				return result, e
			}
			result.TaskID = imported.TaskID
			return result, nil
		}
	}
	if s.Mode == models.TaskMoveConversation {
		if err = checkConversationDestination(ctx, repoRoot, worktree, branch); err != nil {
			return result, err
		}
	} else {
		// A retired task may have left its branch checked out in a follow-up
		// directory. Locate that checkout before falling back to the initial path.
		if found, e := findTaskMoveCheckout(ctx, repoRoot, s.Task.ID, branch); e != nil {
			return result, e
		} else if found != "" {
			worktree = found
		}
		// Reuse only a checkout belonging to this task and repository. Its file
		// contents are deliberately replaced by the incoming state.
		if _, e := os.Stat(worktree); e == nil {
			got, e := moveGit(ctx, worktree, nil, "symbolic-ref", "--short", "HEAD")
			if e != nil {
				return result, e
			}
			if existing != nil && existing.WorktreeBranch != "" {
				if got != existing.WorktreeBranch {
					return result, fmt.Errorf("Transfer checkout belongs to another branch")
				}
			} else if !strings.HasPrefix(got, "task/"+s.Task.ID[:8]+"-") {
				return result, fmt.Errorf("Transfer checkout belongs to another task")
			}
			checkoutRoot, pathErr := filepath.EvalSymlinks(worktree)
			repositoryRoot, repoErr := filepath.EvalSymlinks(repoRoot)
			if pathErr != nil || repoErr != nil || checkoutRoot == repositoryRoot {
				return result, fmt.Errorf("Transfer destination must be a task worktree, not the project checkout")
			}
			if err = verifyTaskCheckout(ctx, repoRoot, worktree); err != nil {
				return result, err
			}
			existingBranch = got
		} else if !os.IsNotExist(e) {
			return result, e
		}
	}
	imported, err := h.taskRepo.ImportTaskMove(ctx, s)
	if err != nil {
		return result, err
	}
	result.TaskID = imported.TaskID
	if imported.Ready {
		return result, nil
	}
	if err = os.MkdirAll(destDir, 0700); err != nil {
		return result, err
	}
	for i := range s.Attachments {
		data, e := read(fmt.Sprintf("attachments/%d", i))
		if e != nil {
			return result, e
		}
		if err = os.WriteFile(s.Attachments[i].FilePath, data, 0600); err != nil {
			return result, err
		}
	}
	for key, names := range checklistGroups(s.Checklist) {
		dir := h.checklistDir(s.Task.ID, key)
		if err = os.MkdirAll(dir, 0700); err != nil {
			return result, err
		}
		for i := range names {
			data, e := read(fmt.Sprintf("checklist/%s/%d", key, i))
			if e != nil {
				return result, e
			}
			if err = os.WriteFile(filepath.Join(dir, fmt.Sprint(i)), data, 0600); err != nil {
				return result, err
			}
		}
	}
	if s.Mode == models.TaskMoveConversation {
		return result, h.taskRepo.FinishTaskMoveImport(ctx, imported.TaskID, a.TransferID, "", "")
	}
	bundle, err := read("code.bundle")
	if err != nil {
		return result, err
	}
	temp, err := os.CreateTemp("", "ov-task-bundle-")
	if err != nil {
		return result, err
	}
	defer os.Remove(temp.Name())
	_, err = temp.Write(bundle)
	closeErr := temp.Close()
	if err != nil {
		return result, err
	}
	if closeErr != nil {
		return result, closeErr
	}
	err = service.WithRepositoryMutation(project.RepoPath, func() error { return restoreTaskGit(ctx, repoRoot, temp.Name(), worktree, branch, s, existingBranch) })
	if err != nil {
		return result, err
	}
	return result, h.taskRepo.FinishTaskMoveImport(ctx, imported.TaskID, a.TransferID, worktree, branch)
}

var errMoveMentions = errors.New("Check task mentions and people before switching computers. Remove any unavailable references on the destination. Your draft is unchanged.")

// Only MessageSession is submitted. UnsentSession belongs to a separate composer draft.
type moveDraft struct{ MessageSession, UnsentSession, Text string }

// moveTask keeps the destination reserved until follow-up submission returns.
func (h *Handler) moveTask(ctx context.Context, taskID, serverID string, draft moveDraft, submit func(context.Context, taskMoveSendArgs, string)) (result taskMoveResult, moveErr error) {
	var staged moveDraft
	defer func(ctx context.Context) {
		if moveErr != nil {
			for _, session := range []string{staged.MessageSession, staged.UnsentSession} {
				if session != "" {
					h.discardMoveDraft(ctx, session)
				}
			}
		}
	}(remote.WithServer(ctx, ""))
	prepareDraft := func(run context.Context, projectID string) error {
		transfer := func(session string) (string, error) {
			if session == "" {
				return "", nil
			}
			id, err := h.transferPendingAttachments(run, session, projectID, true)
			if err != nil {
				return "", actionHTTPError(err)
			}
			if id == "" {
				return "", echo.NewHTTPError(http.StatusConflict, "Draft attachments are unavailable. Reattach the files and retry.")
			}
			return id, nil
		}
		var err error
		staged.MessageSession, err = transfer(draft.MessageSession)
		if err != nil {
			return err
		}
		staged.UnsentSession, err = transfer(draft.UnsentSession)
		return err
	}
	finish := func(run context.Context, moved taskMoveResult, projectID, lease string) (taskMoveResult, error) {
		if submit != nil {
			submit(run, taskMoveSendArgs{
				Send:       threadSendArgs{TaskRef: TaskRef{TaskID: moved.TaskID, ProjectID: projectID}, SessionID: staged.MessageSession, Message: draft.Text},
				TransferID: moved.TransferID, Lease: lease,
			}, staged.UnsentSession)
		}
		return moved, nil
	}
	stage, transferID := "validate", ""
	defer func() {
		if moveErr != nil {
			applog.Infof("[task-handoff] stage=%s task=%s transfer=%s destination=%s error=%v context_error=%v", stage, taskID, transferID, serverID, moveErr, ctx.Err())
		}
	}()
	ctx = remote.WithServer(ctx, "")
	task, err := h.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		return taskMoveResult{}, actionHTTPError(err)
	}
	if task == nil {
		return taskMoveResult{}, echo.NewHTTPError(404, "Task not found")
	}
	if err = h.requireActionProject(ctx, task.ProjectID, authz.Edit); err != nil {
		return taskMoveResult{}, err
	}
	owner, _ := remoteid.ServerOf(taskID)
	ctx, sourceGrant, release, err := h.reserveMove(ctx, taskID, owner != "")
	if err != nil {
		return taskMoveResult{}, actionHTTPError(err)
	}
	defer release()
	lease := sourceGrant.LeaseID
	move, err := h.taskRepo.GetTaskMove(ctx, taskID)
	if err != nil {
		return taskMoveResult{}, actionHTTPError(err)
	}
	found := owner != "" && serverID == "local"
	for _, server := range h.remoteServerGroups(ctx) {
		if server.ID != owner && server.ID == serverID {
			found = true
		}
	}
	if !found {
		return taskMoveResult{}, echo.NewHTTPError(400, "Select a connected destination server")
	}
	if move != nil && move.Destination != serverID {
		return taskMoveResult{}, echo.NewHTTPError(http.StatusConflict, "Resume the current server switch before selecting another server")
	}
	if move != nil && move.State == "moved" {
		// A retry after source finalization skips import, so reserve the existing task.
		grant, err := actReserveMoveRetry(h, ctx, taskMoveArgs{TaskID: move.TargetTaskID})
		if err != nil {
			return taskMoveResult{}, actionHTTPError(err)
		}
		run, releaseTarget := h.maintainMove(ctx, taskMoveArgs{TaskID: move.TargetTaskID, ImportProjectID: grant.ProjectID, Lease: grant.LeaseID})
		defer releaseTarget()
		if err := prepareDraft(run, grant.ProjectID); err != nil {
			return taskMoveResult{}, err
		}
		return finish(run, taskMoveResult{TaskID: move.TargetTaskID, TransferID: move.ID}, grant.ProjectID, grant.LeaseID)
	}

	if !models.IsTerminalStatus(task.Status) {
		return taskMoveResult{}, echo.NewHTTPError(http.StatusConflict, "Wait for this task to finish or stop it before switching servers")
	}
	_, localID, _ := remoteid.Split(taskID)
	var destinationGrant moveGrant
	incoming := taskMoveImportArgs{TaskID: localID, Token: generateSessionID()}
	if move != nil && move.State == "preparing" {
		stage = "retry-reservation"
		targetID := localID
		if serverID != "local" {
			targetID = remoteid.ID(serverID, localID)
		}
		grant, reserveErr := actReserveMoveRetry(h, ctx, taskMoveArgs{TaskID: targetID})
		var httpErr *echo.HTTPError
		if reserveErr == nil {
			destinationGrant = grant
			incoming.ProjectID, incoming.Lease = grant.ProjectID, grant.LeaseID
			var releaseRetry func()
			ctx, releaseRetry = h.maintainMove(ctx, incoming.reservation())
			defer releaseRetry()
		} else if !errors.As(reserveErr, &httpErr) || httpErr.Code != http.StatusNotFound {
			return taskMoveResult{}, reserveErr
		}
		// A failed upload may have left no destination row to reserve.
	}
	source, err := actRemoteProjectSource(h, ctx, task.ProjectID)
	if err != nil {
		return taskMoveResult{}, actionHTTPError(err)
	}
	stage = "destination-project"
	// Only the moving task can exist in a fresh clone. Other references
	// require a read-only lookup so a rejected send leaves no project behind.
	parts, malformed := taskmention.Parse(draft.Text)
	if malformed {
		return taskMoveResult{}, errMoveMentions
	}
	action := source.copyAction(parts, localID)
	resolve := h.cloneRemoteProject
	if action == "project.lookup_copy" {
		resolve = h.lookupRemoteProjectCopy
	}
	var copied remoteProjectCopyResult
	// Clone before freezing the source so missing Git credentials do not leave
	// an otherwise usable local conversation locked.
	if serverID == "local" {
		if _, _, err = remoteProjectCopyOwner(h, ctx, source); err != nil {
			return taskMoveResult{}, actionHTTPError(err)
		}
		copied, err = resolve(ctx, source)
	} else {
		err = h.remoteHub().Act(ctx, serverID, action, source, &copied)
	}
	if err != nil {
		return taskMoveResult{}, actionHTTPError(err)
	}
	if copied.ProjectID == "" {
		return taskMoveResult{}, errMoveMentions
	}
	conversationOnly := task.WorktreePath == ""
	if incoming.Lease == "" {
		stage = "destination-reservation"
		incoming.ProjectID = copied.ProjectID
		var releaseDestination func()
		reservation := incoming.reservation()
		if conversationOnly {
			reservation.ConversationOnly = true
			reservation.ConversationTitle = task.Title
		}
		ctx, destinationGrant, releaseDestination, err = h.reserveExpiringMove(ctx, reservation)
		incoming.Lease = destinationGrant.LeaseID
		if err != nil {
			return taskMoveResult{}, actionHTTPError(err)
		}
		defer releaseDestination()
	} else if incoming.ProjectID != copied.ProjectID {
		return taskMoveResult{}, echo.NewHTTPError(http.StatusConflict, "Destination project changed during retry")
	}
	if conversationOnly && (!sourceGrant.ConversationMoves || !destinationGrant.ConversationMoves) {
		return taskMoveResult{}, echo.NewHTTPError(http.StatusConflict, "Update OpenVibely on the connected computer to move tasks without a checkout")
	}
	// Check the destination before freezing the source. The normal send still
	// canonicalizes all mentions after import, including self-references.
	if _, err := h.resolveTaskMentions(ctx, copied.ProjectID, draft.Text, localID); err != nil {
		return taskMoveResult{}, errMoveMentions
	}
	// Stage files before freezing the task. A failed move leaves the original draft intact.
	stage = "draft-attachments"
	if err := prepareDraft(ctx, copied.ProjectID); err != nil {
		return taskMoveResult{}, err
	}
	var known []string
	if !conversationOnly {
		stage = "destination-history"
		known, err = negotiateTaskMoveHistory(ctx, func(offset int) ([]string, error) {
			return actTaskMoveKnownCommits(h, ctx, taskMoveHistoryArgs{ProjectID: copied.ProjectID, Branch: task.WorktreeBranch, Offset: offset})
		}, func(commits []string) ([]string, error) {
			return actTaskMoveCommonCommits(h, ctx, taskMoveArgs{TaskID: taskID, DestinationCommits: commits})
		})
		if err != nil {
			return taskMoveResult{}, actionHTTPError(err)
		}
	}
	stage = "prepare"
	exported, err := actPrepareTaskMove(h, ctx, taskMoveArgs{ConversationOnly: conversationOnly, TaskID: taskID, Lease: lease, Destination: serverID, DestinationCommits: known})
	if err != nil {
		return taskMoveResult{}, actionHTTPError(err)
	}
	if exported.Move.State == "moved" {
		return finish(ctx, taskMoveResult{TaskID: exported.Move.TargetTaskID, TransferID: exported.Move.ID}, copied.ProjectID, incoming.Lease)
	}
	transferID = exported.Move.ID
	stage = "upload"
	incoming.TransferID = transferID
	for offset := int64(0); offset < exported.Size; {
		data, e := actReadTaskMove(h, ctx, taskMoveArgs{TaskID: taskID, Lease: lease, TransferID: exported.Move.ID, Offset: offset})
		if e != nil {
			return taskMoveResult{}, actionHTTPError(e)
		}
		if len(data) == 0 {
			return taskMoveResult{}, echo.NewHTTPError(502, "Transfer interrupted; retry the server switch")
		}
		chunk := incoming
		chunk.Offset, chunk.Data = offset, data
		_, e = actStageTaskMove(h, ctx, chunk)
		if e != nil {
			return taskMoveResult{}, actionHTTPError(e)
		}
		offset += int64(len(data))
	}
	stage = "import-acknowledgement"
	imported, err := actImportTaskMove(h, ctx, incoming)
	if err != nil {
		return taskMoveResult{}, actionHTTPError(err)
	}
	applog.Infof("[task-handoff] stage=import-acknowledgement task=%s transfer=%s target=%s completed=true", taskID, transferID, imported.TaskID)
	stage = "source-finalization"
	_, err = actFinishTaskMove(h, ctx, taskMoveArgs{TaskID: taskID, Lease: lease, TransferID: exported.Move.ID, TargetTaskID: imported.TaskID})
	if err != nil {
		return taskMoveResult{}, actionHTTPError(err)
	}
	applog.Infof("[task-handoff] stage=source-finalization task=%s transfer=%s completed=true", taskID, transferID)
	if serverID != "local" {
		h.remoteSessions.serverChanged(remote.SessionOwner(ctx), serverID)
	}
	imported.TransferID = exported.Move.ID
	return finish(ctx, imported, copied.ProjectID, incoming.Lease)
}

func (h *Handler) taskMoveBoundary(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		method := c.Request().Method
		// The delete action checks the transfer state on the owning server.
		if method == http.MethodDelete && c.Path() == "/tasks/:taskId" {
			return next(c)
		}
		if id := c.Param("taskId"); id != "" && method != http.MethodGet && method != http.MethodHead && !(c.Path() == "/tasks/:taskId/thread" && c.FormValue("server_id") != "") && c.Path() != "/tasks/:taskId/changes/live" {
			move, err := h.taskRepo.GetTaskMove(c.Request().Context(), id)
			if err != nil {
				return actionHTTPError(err)
			}
			if move != nil {
				if _, _, err := editTask(h, c.Request().Context(), id); err != nil {
					return actionHTTPError(err)
				}
			}
		}
		return next(c)
	}
}

// The destination consumes the handoff's initial prompt at most once. A lost
// response must not turn a retry of the source Send into a second execution.
type taskMoveSendArgs struct {
	Send       threadSendArgs
	Lease      string `remote:"raw"`
	TransferID string `remote:"raw"`
}
type taskMoveSendResult struct{ Accepted bool }

var actSendTaskMove = defineAction("task.move.send", func(h *Handler, ctx context.Context, a taskMoveSendArgs) (string, authz.Permission, error) {
	return h.taskActionOwner(ctx, a.Send.TaskID, authz.Edit)
}, func(h *Handler, ctx context.Context, a taskMoveSendArgs) (taskMoveSendResult, error) {
	unpin, err := h.pinMove(taskMoveArgs{TaskID: a.Send.TaskID, ImportProjectID: a.Send.ProjectID, Lease: a.Lease})
	if err != nil {
		return taskMoveSendResult{}, err
	}
	defer unpin()
	claimed, err := h.taskRepo.ClaimTaskMoveFollowup(ctx, a.Send.TaskID, a.TransferID)
	if err != nil || !claimed {
		return taskMoveSendResult{}, err
	}
	// The picker cannot autosave on the destination before import. Persist Auto
	// here so the model resolved for this turn stays specific to the message.
	if a.Send.AgentID == models.TaskModelAuto {
		if err := h.taskRepo.UpdateAgentID(ctx, a.Send.TaskID, models.TaskModelAuto); err != nil {
			return taskMoveSendResult{}, fmt.Errorf("saving Auto on transferred task: %w", err)
		}
	}
	result, err := actThreadSend(h, ctx, a.Send)
	return taskMoveSendResult{Accepted: err == nil && (result.Execution != nil || result.Queued != nil || result.Swarm)}, err
})

func (h *Handler) discardMoveDraft(ctx context.Context, session string) {
	if _, err := actDiscardMoveDraft(h, ctx, session); err != nil {
		applog.Infof("[task-handoff] draft cleanup: %v", err)
	}
}

func (h *Handler) sendTaskOnServer(c echo.Context) error {
	if strings.TrimSpace(c.FormValue("message")) == "" {
		return echo.NewHTTPError(400, "Message is required")
	}
	session := c.FormValue("attachment_session_id")
	unsent := c.FormValue("draft_attachment_session_id")
	if unsent != "" && session == unsent {
		return echo.NewHTTPError(400, "Draft and message attachments must be separate")
	}
	ctx := remote.WithServer(h.actionCtx(c), "")
	var result taskMoveSendResult
	var destinationProject string
	var lookupErr, sendErr error
	moved, err := h.moveTask(ctx, c.Param("taskId"), c.FormValue("server_id"), moveDraft{MessageSession: session, UnsentSession: unsent, Text: c.FormValue("message")}, func(run context.Context, a taskMoveSendArgs, movedDraft string) {
		destinationProject = a.Send.ProjectID
		if destinationProject == "" {
			// Retry uses a task-only lease. Resolve the project for the UI
			// without changing the lease identity passed to actSendTaskMove.
			destinationProject, _, lookupErr = h.taskActionOwner(run, a.Send.TaskID, authz.Edit)
			if lookupErr != nil {
				return
			}
		}
		a.Send.Checklist = checklistSelection(c)
		a.Send.AgentID = c.FormValue("agent_id")
		a.Send.Effort = parseEffortForm(c)
		result, sendErr = actSendTaskMove(h, run, a)
		if movedDraft != "" {
			c.Response().Header().Set("X-Task-Handoff-Draft-Session", movedDraft)
			c.Response().Header().Set("X-Task-Handoff-Project", a.Send.ProjectID)
			h.discardMoveDraft(run, unsent)
		}
		if session != "" {
			if result.Accepted {
				h.discardMoveDraft(run, session)
			} else {
				c.Response().Header().Set("X-Task-Handoff-Session", a.Send.SessionID)
				c.Response().Header().Set("X-Task-Handoff-Project", a.Send.ProjectID)
			}
		}
	})
	if err == nil && lookupErr != nil {
		// Keep the source receipt until the destination can be resolved.
		err = actionHTTPError(lookupErr)
	}
	if err != nil {
		c.Response().Header().Set("HX-Reswap", "none")
		if errors.Is(err, errMoveMentions) {
			setHTMXToast(c, err.Error(), "failed")
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
		message := err.Error()
		var httpErr *echo.HTTPError
		if errors.As(err, &httpErr) {
			message = fmt.Sprint(httpErr.Message)
		}
		setHTMXToast(c, "Task transfer failed. Your message was kept. "+message, "failed")
		return err
	}
	// Render no old-server fragments: navigation loads controls with the existing
	// destination-qualified IDs, while the current conversation remains visible.
	c.Response().Header().Set("HX-Reswap", "none")
	c.Response().Header().Set("X-Task-Handoff-Project", destinationProject)
	c.Response().Header().Set("X-Task-Handoff-URL", "/tasks/"+url.PathEscape(moved.TaskID)+"?tab=chat")
	if err := h.settingsRepo.Set(remote.WithServer(ctx, ""), taskServerKey(ctx, c.Param("taskId")), ""); err != nil {
		applog.Infof("[task-handoff] clearing destination preference: %v", err)
	}
	applog.Infof("[task-handoff] stage=followup-submission task=%s transfer=%s accepted=%t error=%v context_error=%v", moved.TaskID, moved.TransferID, result.Accepted, sendErr, ctx.Err())
	// Import completion was confirmed before submitting the prompt. Even if
	// prompt admission fails, the destination owns the task and the source can
	// relinquish it. A late retry at the old address cannot execute it again.
	if _, retireErr := actRetireTaskMove(h, ctx, taskMoveArgs{TaskID: c.Param("taskId"), TransferID: moved.TransferID}); retireErr == nil {
		// A lost final acknowledgement leaves only a temporary import receipt,
		// never a second task record on the source.
		_, ackErr := actAcknowledgeTaskMove(h, ctx, taskMoveArgs{TaskID: moved.TaskID, TransferID: moved.TransferID})
		applog.Infof("[task-handoff] stage=source-retirement task=%s transfer=%s completed=true acknowledgement_error=%v", c.Param("taskId"), moved.TransferID, ackErr)
	} else {
		applog.Infof("[task-handoff] stage=source-retirement task=%s transfer=%s error=%v context_error=%v", c.Param("taskId"), moved.TransferID, retireErr, ctx.Err())
		setHTMXToast(c, "The task reached its destination, but source cleanup failed. Check the destination conversation before sending again.", "failed")
	}
	if sendErr != nil || !result.Accepted {
		setHTMXToast(c, "The task has moved. Check its conversation before sending again; your draft is kept.", "failed")
	} else {
		c.Response().Header().Set("X-Task-Handoff-Accepted", "true")
	}
	return c.NoContent(http.StatusOK)
}
