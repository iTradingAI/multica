//go:build windows

package execenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestIsolatedPrepareLocalWorktreeThroughJunction(t *testing.T) {
	repo := newTestRepo(t)
	const subdir = "项目"
	localPath := filepath.Join(repo, subdir)
	if err := os.Mkdir(localPath, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(localPath, "tracked.txt"), "fixture\n")
	gitRun(t, repo, "add", ".")
	gitRun(t, repo, "commit", "-m", "Add project subdirectory")

	target, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve workspaces target: %v", err)
	}
	junction := filepath.Join(t.TempDir(), "workspaces")
	if out, err := exec.Command("cmd", "/d", "/c", "mklink", "/J", junction, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %s: %v", out, err)
	}

	logger := worktreeTestLogger()
	env, err := PrepareIsolated(t.Context(), preparationHelperTestCommand(), PrepareParams{
		WorkspacesRoot: junction,
		WorkspaceID:    testBranchOwner.WorkspaceID,
		TaskID:         turnOneTask,
		Provider:       "claude",
		AgentName:      "test",
		LocalWorktree:  &LocalWorktreeParams{LocalPath: localPath},
	}, logger)
	if err != nil {
		t.Fatalf("prepare local worktree through junction: %v", err)
	}
	wt := env.LocalWorktree
	if wt == nil {
		t.Fatal("prepare returned no local worktree")
	}
	t.Cleanup(func() { wt.Discard(logger) })

	wantRoot := PredictRootDir(RootDirParams{
		WorkspacesRoot: target,
		WorkspaceID:    testBranchOwner.WorkspaceID,
		TaskID:         turnOneTask,
	})
	wantPath := filepath.Join(wantRoot, localWorktreeDirName)
	if wt.Path != wantPath {
		t.Errorf("worktree path = %q, want canonical path %q", wt.Path, wantPath)
	}
	wantWorkDir := filepath.Join(wantPath, subdir)
	if env.WorkDir != wantWorkDir {
		t.Errorf("workdir = %q, want %q", env.WorkDir, wantWorkDir)
	}
	if got := readFile(t, filepath.Join(env.WorkDir, "tracked.txt")); got != "fixture\n" {
		t.Errorf("tracked file in workdir = %q", got)
	}
}
