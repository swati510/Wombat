package worktree

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func TestCreateCommitAndApply(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	git(t, repo, "init", "-b", "main")
	git(t, repo, "config", "user.name", "Test")
	git(t, repo, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "a.txt")
	git(t, repo, "commit", "-m", "initial")

	m, err := New(repo, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wt, err := m.Create("writer")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "b.txt"), []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch, err := wt.Commit("writer change")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patch, "b.txt") {
		t.Fatalf("patch missing b.txt: %s", patch)
	}
	if err := m.CheckPatch(patch); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplyPatch(patch); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(repo, "b.txt"))
	if err != nil || string(data) != "two" {
		t.Fatalf("b.txt = %q err=%v", data, err)
	}
	if err := wt.Remove(); err != nil {
		t.Fatal(err)
	}
}

func TestCreateStartsFromUncommittedWork(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	git(t, repo, "init", "-b", "main")
	git(t, repo, "config", "user.name", "Test")
	git(t, repo, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "a.txt")
	git(t, repo, "commit", "-m", "initial")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("dirty"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := New(repo, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := m.Create("writer")
	if err != nil {
		t.Fatalf("a workspace with uncommitted changes must still start writers: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(w.Path, "a.txt"))
	if err != nil || string(got) != "dirty" {
		t.Fatalf("writer must start from the uncommitted state, got %q (%v)", got, err)
	}
	// The user's files, branch and stash list are untouched.
	if got, _ := os.ReadFile(filepath.Join(repo, "a.txt")); string(got) != "dirty" {
		t.Fatalf("workspace file changed: %q", got)
	}
	if out := gitOut(t, repo, "stash", "list"); strings.TrimSpace(out) != "" {
		t.Fatalf("stash list must stay empty, got %q", out)
	}
	if out := gitOut(t, repo, "rev-list", "--count", "HEAD"); strings.TrimSpace(out) != "1" {
		t.Fatalf("branch moved: %s commits", out)
	}
}

func TestWriterMergeKeepsUserStagingWithUncommittedWork(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	git(t, repo, "init", "-b", "main")
	git(t, repo, "config", "user.name", "Test")
	git(t, repo, "config", "user.email", "test@example.com")
	for name, body := range map[string]string{"staged.txt": "s1\n", "edited.txt": "e1\n", "shared.txt": "one\ntwo\nthree\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-m", "initial")
	// The user has one staged change and two unstaged ones, one of them in a
	// file the writer will also change.
	os.WriteFile(filepath.Join(repo, "staged.txt"), []byte("s2\n"), 0o644)
	git(t, repo, "add", "staged.txt")
	os.WriteFile(filepath.Join(repo, "edited.txt"), []byte("e2\n"), 0o644)
	os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("ONE\ntwo\nthree\n"), 0o644)

	m, err := New(repo, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// As the orchestrator does at the start of a write batch.
	base, err := m.WorkingBase()
	if err != nil {
		t.Fatal(err)
	}
	w, err := m.CreateAt("writer", base)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Path, "shared.txt"), []byte("ONE\ntwo\nTHREE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, w.Path, "add", ".")
	git(t, w.Path, "commit", "-m", "writer")
	patch := gitOut(t, w.Path, "diff", "--binary", w.Base, "HEAD")
	if err := m.ApplyPatch3Way(patch); err != nil {
		t.Fatalf("merge onto uncommitted work: %v", err)
	}
	if err := m.Unstage(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "shared.txt")); string(got) != "ONE\ntwo\nTHREE\n" {
		t.Fatalf("shared.txt must hold both the user's and the writer's change, got %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "edited.txt")); string(got) != "e2\n" {
		t.Fatalf("user's unstaged edit lost: %q", got)
	}
	if staged := strings.TrimSpace(gitOut(t, repo, "diff", "--cached", "--name-only")); staged != "staged.txt" {
		t.Fatalf("staging area must be exactly the user's, got %q", staged)
	}
}

func TestApplyPatch3WayRebasesOntoNewerHead(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	git(t, repo, "init", "-b", "main")
	git(t, repo, "config", "user.name", "Test")
	git(t, repo, "config", "user.email", "test@example.com")
	path := filepath.Join(repo, "a.txt")
	if err := os.WriteFile(path, []byte("one\ntwo\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "a.txt")
	git(t, repo, "commit", "-m", "initial")

	m, err := New(repo, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	first, err := m.Create("first")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(first.Path, "a.txt"), []byte("ONE\ntwo\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patchFirst, err := first.Commit("capitalize")
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.Create("second")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(second.Path, "a.txt"), []byte("one\ntwo\nthree\nfour\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patchSecond, err := second.Commit("append")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ApplyPatch3Way(patchFirst); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplyPatch3Way(patchSecond); err != nil {
		t.Fatalf("3-way merge of a non-overlapping hunk failed: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "ONE\ntwo\nthree\nfour\n" {
		t.Fatalf("merged file = %q", data)
	}
}

func TestApplyPatch3WayRefusesOverlappingConflict(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	git(t, repo, "init", "-b", "main")
	git(t, repo, "config", "user.name", "Test")
	git(t, repo, "config", "user.email", "test@example.com")
	path := filepath.Join(repo, "a.txt")
	if err := os.WriteFile(path, []byte("one\ntwo\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "a.txt")
	git(t, repo, "commit", "-m", "initial")

	m, err := New(repo, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	first, _ := m.Create("first")
	os.WriteFile(filepath.Join(first.Path, "a.txt"), []byte("one\nTWO-A\nthree\n"), 0o644)
	patchFirst, err := first.Commit("a")
	if err != nil {
		t.Fatal(err)
	}
	second, _ := m.Create("second")
	os.WriteFile(filepath.Join(second.Path, "a.txt"), []byte("one\nTWO-B\nthree\n"), 0o644)
	patchSecond, err := second.Commit("b")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ApplyPatch3Way(patchFirst); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplyPatch3Way(patchSecond); err == nil {
		t.Fatal("expected a conflict")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "one\nTWO-A\nthree\n" {
		t.Fatalf("a failed merge changed the worktree: %q", data)
	}
}

func TestApplyPatch3WayHandlesBinaryFile(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	git(t, repo, "init", "-b", "main")
	git(t, repo, "config", "user.name", "Test")
	git(t, repo, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "a.txt")
	git(t, repo, "commit", "-m", "initial")
	m, err := New(repo, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wt, err := m.Create("binary")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "blob.bin"), []byte{0, 1, 2, 3, 255}, 0o644); err != nil {
		t.Fatal(err)
	}
	patch, err := wt.Commit("binary")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ApplyPatch3Way(patch); err != nil {
		t.Fatalf("binary 3-way merge: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(repo, "blob.bin"))
	if err != nil || len(data) != 5 || data[4] != 255 {
		t.Fatalf("blob = %v err=%v", data, err)
	}
}

func TestPoolReusesWorktreeAndPreservesIgnoredFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	git(t, repo, "init", "-b", "main")
	git(t, repo, "config", "user.name", "Test")
	git(t, repo, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("node_modules/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-m", "initial")

	m, err := New(repo, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.SetPoolSize(1)
	first, err := m.AcquireAt("first", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(first.Path, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(first.Path, "node_modules", "dep"), []byte("warm"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(first.Path, "scratch.txt"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, first.Path, "add", "a.txt")
	path := first.Path
	m.Release(first)

	second, err := m.AcquireAt("second", "")
	if err != nil {
		t.Fatal(err)
	}
	if second.Path != path {
		t.Fatalf("worktree not reused: got %s want %s", second.Path, path)
	}
	if data, err := os.ReadFile(filepath.Join(second.Path, "node_modules", "dep")); err != nil || string(data) != "warm" {
		t.Fatalf("ignored dependency lost: %q err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(second.Path, "scratch.txt")); err == nil {
		t.Fatal("untracked file survived reset")
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return string(out)
}

func newRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	git(t, repo, "init", "-b", "main")
	git(t, repo, "config", "user.name", "Test")
	git(t, repo, "config", "user.email", "test@example.com")
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-m", "initial")
	return repo
}

// A writer that adds, renames and edits files merges onto a workspace whose
// files have unstaged changes.
func TestWriterAddsAndRenamesOnUncommittedWork(t *testing.T) {
	repo := newRepo(t, map[string]string{"a.txt": "one\ntwo\nthree\n", "r.txt": "rename me\n"})
	os.WriteFile(filepath.Join(repo, "a.txt"), []byte("ONE\ntwo\nthree\n"), 0o644)

	m, err := New(repo, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base, err := m.WorkingBase()
	if err != nil {
		t.Fatal(err)
	}
	w, err := m.CreateAt("writer", base)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(w.Path, "a.txt"), []byte("ONE\ntwo\nTHREE\n"), 0o644)
	os.WriteFile(filepath.Join(w.Path, "new.txt"), []byte("new\n"), 0o644)
	git(t, w.Path, "mv", "r.txt", "r2.txt")
	git(t, w.Path, "add", "-A")
	git(t, w.Path, "commit", "-m", "writer")
	patch := gitOut(t, w.Path, "diff", "--binary", w.Base, "HEAD")
	if err := m.ApplyPatch3Way(patch); err != nil {
		t.Fatalf("merge: %v", err)
	}
	if err := m.Unstage(); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"a.txt": "ONE\ntwo\nTHREE\n", "new.txt": "new\n", "r2.txt": "rename me\n"} {
		if got, _ := os.ReadFile(filepath.Join(repo, name)); string(got) != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, "r.txt")); err == nil {
		t.Error("renamed file still present")
	}
	if staged := strings.TrimSpace(gitOut(t, repo, "diff", "--cached", "--name-only")); staged != "" {
		t.Errorf("nothing should be staged, got %q", staged)
	}
}

// The recorded staging area belongs to one turn. A later turn that starts
// clean must not restore it over newer commits.
func TestStagingRecordDoesNotOutliveTheTurn(t *testing.T) {
	repo := newRepo(t, map[string]string{"s.txt": "s1\n", "b.txt": "b1\n"})
	m, err := New(repo, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Turn 1: staged work in progress.
	os.WriteFile(filepath.Join(repo, "s.txt"), []byte("s2\n"), 0o644)
	git(t, repo, "add", "s.txt")
	if _, err := m.WorkingBase(); err != nil {
		t.Fatal(err)
	}
	// Between turns the user commits a newer version.
	os.WriteFile(filepath.Join(repo, "s.txt"), []byte("s3\n"), 0o644)
	git(t, repo, "commit", "-am", "s3")

	// Turn 2 starts clean, and a writer merges a change to another file.
	m.ForgetUserIndex()
	base, err := m.WorkingBase()
	if err != nil {
		t.Fatal(err)
	}
	w, err := m.CreateAt("writer", base)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(w.Path, "b.txt"), []byte("b2\n"), 0o644)
	git(t, w.Path, "commit", "-am", "writer")
	if err := m.ApplyPatch3Way(gitOut(t, w.Path, "diff", "--binary", w.Base, "HEAD")); err != nil {
		t.Fatal(err)
	}
	if err := m.Unstage(); err != nil {
		t.Fatal(err)
	}
	if staged := strings.TrimSpace(gitOut(t, repo, "diff", "--cached", "--name-only")); staged != "" {
		t.Fatalf("an old staging record was restored over the user's commit: staged %q", staged)
	}
}
