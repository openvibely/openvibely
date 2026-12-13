package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestSquashTaskHistory(t *testing.T) {
	for _, scenario := range []string{"linear", "advanced", "rename", "reverted cherry-pick", "late edit", "other target", "target dirty", "published", "commit rejected", "conflict", "empty", "no checkout", "interrupted"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			stores := teststores.New(t).Stores
			ws := NewWorktreeService(stores.Tasks, stores.Projects, stores.Settings)
			repo := createTestGitRepo(t)
			task := &models.Task{ProjectID: "default", Title: "Feature", Category: models.CategoryCompleted, Status: models.StatusCompleted, MergeTargetBranch: GetCurrentBranch(repo)}
			require.NoError(t, stores.Tasks.Create(ctx, task))
			dir, branch, err := ws.SetupWorktree(ctx, task, repo)
			require.NoError(t, err)
			task.WorktreePath, task.WorktreeBranch = dir, branch
			write := func(dir, name, text string) {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(text), 0644))
			}
			if scenario == "reverted cherry-pick" {
				write(dir, "original", "first")
			} else {
				write(dir, "feature", "first")
			}
			require.NoError(t, CommitWorktreeChanges(dir, "first"))
			write(dir, "feature", "final")
			if scenario == "empty" {
				require.NoError(t, os.Remove(filepath.Join(dir, "feature")))
			}
			if scenario != "linear" {
				require.NoError(t, CommitWorktreeChanges(dir, "second"))
				write(repo, "base", "advanced")
				if scenario == "conflict" {
					write(repo, "feature", "conflicting")
					runGitTest(t, repo, "add", "feature")
				}
				runGitTest(t, repo, "add", "base")
				runGitTest(t, repo, "commit", "-m", "advance")
			}
			switch scenario {
			case "rename":
				runGitTest(t, dir, "mv", "README.md", "renamed.md")
				runGitTest(t, dir, "commit", "-m", "rename")
			case "reverted cherry-pick":
				runGitTest(t, repo, "cherry-pick", branch+"^")
				runGitTest(t, repo, "revert", "--no-edit", "HEAD")
			case "other target":
				runGitTest(t, repo, "branch", "develop")
				task.MergeTargetBranch = "develop"
			case "late edit":
				t.Setenv("TASK_CHECKOUT", dir)
				require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "hooks", "post-commit"), []byte("#!/bin/sh\necho late > \"$TASK_CHECKOUT/feature\"\n"), 0755))
			case "no checkout":
				runGitTest(t, repo, "worktree", "remove", dir)
				task.WorktreePath = ""
			case "interrupted":
				runGitTest(t, repo, "update-ref", squashBackupRef(task), branch+"^")
			case "published":
				runGitTest(t, repo, "update-ref", "refs/remotes/origin/"+branch, branch)
			case "target dirty":
				write(repo, "feature", "preserve me")
			case "commit rejected":
				require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "hooks", "pre-commit"), []byte("#!/bin/sh\nexit 1\n"), 0755))
			}
			target, original := gitRevParseTest(t, repo, "HEAD"), gitRevParseTest(t, repo, branch)
			result, err := ws.MergeBranch(ctx, task, repo, "squash")
			if scenario == "late edit" {
				require.ErrorContains(t, err, "task synchronization failed")
				require.NotEqual(t, target, gitRevParseTest(t, repo, "HEAD"))
				require.Equal(t, original, gitRevParseTest(t, dir, "HEAD"))
				b, readErr := os.ReadFile(filepath.Join(dir, "feature"))
				require.NoError(t, readErr)
				require.Equal(t, "late\n", string(b))
				require.Equal(t, original, gitRevParseTest(t, repo, squashBackupRef(task)))
				return
			}
			if scenario == "other target" {
				require.NoError(t, err)
				require.Equal(t, target, gitRevParseTest(t, repo, "HEAD"))
				require.Equal(t, result.MergeCommit, gitRevParseTest(t, repo, "develop"))
				require.Equal(t, result.MergeCommit, gitRevParseTest(t, dir, "HEAD"))
			} else if scenario == "rename" || scenario == "linear" || scenario == "advanced" || scenario == "no checkout" || scenario == "reverted cherry-pick" {
				require.NoError(t, err)
				require.True(t, result.Success)
				require.Equal(t, target, runGitTest(t, repo, "show", "-s", "--format=%P", "HEAD"))
				require.Equal(t, result.MergeCommit, gitRevParseTest(t, repo, "HEAD"))
				require.Equal(t, result.MergeCommit, gitRevParseTest(t, repo, branch))
				require.Equal(t, "final", runGitTest(t, repo, "show", "HEAD:feature"))
				if scenario == "reverted cherry-pick" {
					require.FileExists(t, filepath.Join(repo, "original"))
				}
				if scenario == "rename" {
					require.NoFileExists(t, filepath.Join(repo, "README.md"))
					require.FileExists(t, filepath.Join(repo, "renamed.md"))
					require.Empty(t, runGitTest(t, repo, "status", "--porcelain", "--", "README.md", "renamed.md"))
				}
				if scenario == "advanced" {
					require.Equal(t, "advanced", runGitTest(t, dir, "show", "HEAD:base"))
				}
			} else {
				require.Error(t, err)
				require.Equal(t, target, gitRevParseTest(t, repo, "HEAD"))
				require.Equal(t, original, gitRevParseTest(t, dir, "HEAD"))
				if scenario == "target dirty" {
					b, err := os.ReadFile(filepath.Join(repo, "feature"))
					require.NoError(t, err)
					require.Equal(t, "preserve me", string(b))
				}
			}
			if scenario == "no checkout" {
				wt, err := findWorktreeForBranch(repo, branch)
				require.NoError(t, err)
				require.Empty(t, wt)
				return
			}
			require.Equal(t, branch, GetCurrentBranch(dir))
			require.Empty(t, runGitTest(t, dir, "status", "--porcelain"))
			if scenario == "interrupted" {
				require.Equal(t, gitRevParseTest(t, repo, original+"^"), gitRevParseTest(t, repo, squashBackupRef(task)))
			} else {
				require.Empty(t, runGitTest(t, repo, "for-each-ref", "refs/openvibely/squash-backup"))
			}
		})
	}
}
