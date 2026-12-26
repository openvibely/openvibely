package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openvibely/openvibely/internal/lifecycle"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/memory"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/pkg/toolschema"
)

// The checkout may only be created after PrepareLifecycleTurn. Sample it after
// startup sync, immediately before model execution, for both execution paths.
type hookBaselineKey struct{}
type hookBaseline struct {
	path, base, digest, executionID string
	track                           bool
}

func (w *WorkerService) prepareHookBaseline(ctx context.Context, projectID string) context.Context {
	if w.lifecycleRepo == nil || w.lifecycleRunner == nil {
		return ctx
	}
	b := &hookBaseline{}
	ctx = context.WithValue(ctx, hookBaselineKey{}, b)
	hooks, _ := w.lifecycleRepo.HooksForWhen(ctx, models.LifecycleAfterComplete, projectID)
	for _, h := range hooks {
		if p, err := models.ParseHookPolicy(h.RunPolicyJSON, h.When); err == nil && p.Condition == "changed" {
			if w.agentRepo != nil {
				a, err := w.agentRepo.GetByID(ctx, h.AgentID)
				if err != nil || a == nil || a.ProjectID != "" && a.ProjectID != projectID {
					continue
				}
			}
			b.track = true
			break
		}
	}
	return ctx
}

func CaptureHookBaseline(ctx context.Context, path, executionID string) {
	b, _ := ctx.Value(hookBaselineKey{}).(*hookBaseline)
	if b == nil {
		return
	}
	b.executionID = executionID
	if !b.track || path == "" {
		return
	}
	base, err := gitOutputContext(ctx, path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return
	}
	b.path = path
	b.base = strings.TrimSpace(string(base))
	b.digest = checkoutDigest(ctx, path, b.base)
}

func (b *hookBaseline) changed(ctx context.Context) bool {
	if b == nil || b.digest == "" {
		return false
	}
	d := checkoutDigest(ctx, b.path, b.base)
	return d != "" && d != b.digest
}

// Compare content against a fixed tree so automatic commits and unchanged dirty
// files don't look like edits. Include non-ignored files outside the index.
func checkoutDigest(ctx context.Context, path, base string) string {
	hash := sha256.New()
	tracked, err := gitOutputContext(ctx, path, "diff", "--name-only", "--no-renames", "--no-ext-diff", "--no-textconv", "-z", base, "--")
	if err != nil {
		return ""
	}
	untracked, err := gitOutputContext(ctx, path, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return ""
	}
	names := strings.Split(string(tracked)+string(untracked), "\x00")
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		if name == "" {
			continue
		}
		file := filepath.Join(path, name)
		if !filepath.IsLocal(name) {
			return ""
		}
		info, err := os.Lstat(file)
		if os.IsNotExist(err) {
			fmt.Fprintf(hash, "\x00%s\x00deleted\x00", name)
			continue
		}
		if err != nil {
			return ""
		}
		fmt.Fprintf(hash, "\x00%s\x00%d\x00%d\x00", name, info.Mode(), info.Size())
		if info.Mode()&os.ModeSymlink != 0 {
			dest, err := os.Readlink(file)
			if err != nil {
				return ""
			}
			io.WriteString(hash, dest)
		} else if info.Mode().IsRegular() {
			if memory.AssertPathWithin(path, file) != nil {
				return ""
			}
			f, err := os.Open(file)
			if err != nil {
				return ""
			}
			_, err = io.Copy(hash, f)
			f.Close()
			if err != nil {
				return ""
			}
		}
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

func hookCheckout(ctx context.Context, repo string, t *models.Task) bool {
	if repo == "" || t == nil || t.WorktreePath == "" || t.WorktreeBranch == "" {
		return false
	}
	if id, ok := cleanupWorktreeTaskID(repo, t.WorktreePath); !ok || id != t.ID {
		return false
	}
	if info, err := os.Lstat(filepath.Join(t.WorktreePath, ".git")); err != nil || !info.Mode().IsRegular() {
		return false
	}
	branch, err := gitOutputContext(ctx, t.WorktreePath, "symbolic-ref", "--short", "HEAD")
	return err == nil && strings.TrimSpace(string(branch)) == t.WorktreeBranch
}

func hookWorktreeTools(repo string, t models.Task, a *models.Agent) *llmcontracts.RuntimeTools {
	// A root scope is created only here, for a validated task checkout. Do not
	// allow provider defaults, write operations or arbitrary Git arguments.
	session := &scopedFilesToolSession{scopes: []scopedFilesScope{{directory: ".", absoluteDir: t.WorktreePath, perms: readPerm()}}}
	rt := &llmcontracts.RuntimeTools{SkipDefaultTools: true}
	grants := map[string]string{"read_file": "Read", "list_files": "Glob", "grep_search": "Grep"}
	for _, def := range scopedFileDefinitions {
		if grant, ok := grants[def.Name]; ok && agentExplicitlyAllowsTool(a, grant) {
			def.Access = llmcontracts.RuntimeToolAccessRead
			rt.Definitions = append(rt.Definitions, def)
		}
	}
	if agentExplicitlyAllowsTool(a, "worktree_diff") {
		rt.Definitions = append(rt.Definitions, llmcontracts.RuntimeToolDefinition{Name: "worktree_diff", Description: "Inspect the task diff against its target, including uncommitted and untracked files.", Access: llmcontracts.RuntimeToolAccessRead, Schema: &toolschema.Schema{Type: "object", Properties: map[string]*toolschema.Schema{}, AdditionalProperties: toolschema.Pointer(false)}})
	}
	rt.Executor = func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
		if !rt.HasDefinition(name) {
			return "", false, false, nil
		}
		if name == "worktree_diff" {
			target := t.MergeTargetBranch
			if target == "" {
				target = GetDefaultBranchContext(ctx, repo)
			}
			return GetWorktreeDiffWithUncommitted(repo, t.WorktreeBranch, target, t.WorktreePath), true, false, nil
		}
		return session.execute(ctx, name, input)
	}
	return rt
}

func (w *WorkerService) customizeHookTools(ctx context.Context, h models.AgentLifecycleHook, in lifecycle.HookInput) lifecycle.HookInput {
	if w.agentRepo == nil {
		return in
	}
	p, _ := models.ParseHookPolicy(h.RunPolicyJSON, h.When)
	a, err := w.agentRepo.GetByID(ctx, h.AgentID)
	if err != nil || a == nil || (a.ProjectID != "" && a.ProjectID != in.ProjectID) {
		in.Skip = true
		return in
	}
	if a.SystemKind != "" {
		in.Skip = p.WorkingDirectory == "worktree"
		return in
	}
	policy := a.PermissionDefaults
	if h.PermissionsJSON != "" && json.Unmarshal([]byte(h.PermissionsJSON), &policy) != nil {
		in.Skip = true
		return in
	}
	repo := in.WorkDir
	task := models.Task{ID: in.TaskID, ProjectID: in.ProjectID}
	if p.WorkingDirectory == "worktree" {
		if !policy.ReadRepositoryFiles || w.taskRepo == nil {
			in.Skip = true
			return in
		}
		t, err := w.taskRepo.GetByID(ctx, in.TaskID)
		if err != nil || t == nil || t.ProjectID != in.ProjectID || !hookCheckout(ctx, repo, t) {
			in.Skip = true
			return in
		}
		task = *t
		in.WorkDir = t.WorktreePath
		in.ReadOnlyCheckout = true
		in.Tools = hookWorktreeTools(repo, task, a)
	}
	var actions *llmcontracts.RuntimeTools
	if w.hookToolProvider != nil {
		actions = w.hookToolProvider(ctx, task, a, h.When)
	}
	read := policy.ReadProjectMemory && agentExplicitlyAllowsTool(a, "memory_view")
	write := policy.WriteProjectMemory && !in.ReadOnlyCheckout && h.When == models.LifecycleAfterComplete && (agentExplicitlyAllowsTool(a, "memory_save") || agentExplicitlyAllowsTool(a, "memory_delete"))
	var mem *llmcontracts.RuntimeTools
	if read || write {
		perms := projectManagedPermissions(ctx, w.projectRepo, in.ProjectID)
		if read && perms.ReadMemories && h.When != models.LifecycleRouteTask {
			in.Extras = withHookExtra(copyExtras(in.Extras), "available_memories", w.availableMemoryIndex(ctx, task))
		}
		mem = memory.RuntimeToolsForDir(projectMemoryDir(ctx, repo), read && perms.ReadMemories, write && perms.WriteMemories)
	}
	if mem != nil {
		mem = guardManagedTools(ctx, mem, w.projectRepo, task, false, a)
	}
	in.Tools = llmcontracts.CompositeRuntimeTools(in.Tools, actions, mem)
	return in
}
