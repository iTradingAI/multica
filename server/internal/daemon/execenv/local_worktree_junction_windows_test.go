//go:build windows

package execenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A local_directory may be a directory junction to the repository. Git reports
// the repository root at the junction's target, so the configured path has to be
// resolved the same way before it can be placed inside the repository (#12301).
func TestPrepareLocalWorktreeThroughJunction(t *testing.T) {
	repo := newTestRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, "services", "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "services", "api", "main.txt"), []byte("api\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-m", "add services")

	linkParent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	junction := filepath.Join(linkParent, "repo")
	if out, err := exec.Command("cmd", "/d", "/c", "mklink", "/J", junction, repo).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %s: %v", out, err)
	}

	for _, tc := range []struct{ name, sub, file string }{
		{"repository root", "", "tracked.txt"},
		{"subdirectory", filepath.Join("services", "api"), "main.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envRoot := t.TempDir()
			wt, err := PrepareLocalWorktree(LocalWorktreeParams{
				LocalPath: filepath.Join(junction, tc.sub),
				EnvRoot:   envRoot,
				AgentName: "J",
				TaskID:    turnOneTask,
			}, worktreeTestLogger())
			if err != nil {
				t.Fatalf("PrepareLocalWorktree through a junction: %v", err)
			}
			defer wt.Discard(worktreeTestLogger())

			assertSameJunctionTestDirectory(t, wt.WorkDir, filepath.Join(envRoot, LocalWorktreeDirName, tc.sub))
			if _, err := os.Stat(filepath.Join(wt.WorkDir, tc.file)); err != nil {
				t.Errorf("worktree is missing the repository's files: %v", err)
			}
			assertSameJunctionTestDirectory(t, wt.SourcePath, filepath.Join(repo, tc.sub))
		})
	}
}

func assertSameJunctionTestDirectory(t *testing.T, actual, expected string) {
	t.Helper()
	got, err := os.Stat(actual)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.Stat(expected)
	if err != nil {
		t.Fatal(err)
	}
	// The runner's temp path may have an 8.3 component that preparation expands.
	if !got.IsDir() || !os.SameFile(got, want) {
		t.Errorf("%q and %q must resolve to the same directory", actual, expected)
	}
}
