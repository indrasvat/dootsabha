package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeT(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newRepoT makes a repo with one commit on main.
func newRepoT(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitT(t, dir, "init", "-q", "-b", "main")
	writeT(t, dir, ".gitignore", "ignored.txt\n")
	writeT(t, dir, "bank.go", "package bank\n\nfunc Transfer() {}\n")
	gitT(t, dir, "add", ".gitignore", "bank.go")
	gitT(t, dir, "commit", "-q", "-m", "base")
	return dir
}

func TestSnapshotTakesTheDirtyTreeWithoutTouchingTheIndex(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	writeT(t, dir, "bank.go", "package bank\n\nfunc Transfer() { _ = 1 }\n") // unstaged edit
	writeT(t, dir, "new.go", "package bank\n")                               // untracked
	writeT(t, dir, "ignored.txt", "secret\n")                                // ignored
	statusBefore := gitT(t, dir, "status", "--porcelain")
	indexBefore, _ := os.ReadFile(filepath.Join(dir, ".git", "index"))

	repo, err := OpenRepo(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := repo.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if got := gitT(t, dir, "status", "--porcelain"); got != statusBefore {
		t.Errorf("snapshot changed git status:\nbefore %q\nafter  %q", statusBefore, got)
	}
	if indexAfter, _ := os.ReadFile(filepath.Join(dir, ".git", "index")); string(indexAfter) != string(indexBefore) {
		t.Error("snapshot rewrote the repo's index")
	}
	files := gitT(t, dir, "ls-tree", "--name-only", snap)
	if !strings.Contains(files, "new.go") || strings.Contains(files, "ignored.txt") {
		t.Errorf("snapshot tree files = %q; want new.go in, ignored.txt out", files)
	}
	content, ok, err := repo.Show(ctx, snap, "bank.go")
	if err != nil || !ok || !strings.Contains(content, "_ = 1") {
		t.Errorf("Show(snapshot, bank.go) = %q %v %v; want the unstaged edit", content, ok, err)
	}
	if _, ok, err := repo.Show(ctx, snap, "nope.go"); ok || err != nil {
		t.Errorf("Show of a missing file: ok=%v err=%v; want false, nil", ok, err)
	}

	// The next round's delta is only what changed since the snapshot.
	writeT(t, dir, "bank.go", "package bank\n\nfunc Transfer() { _ = 2 }\n")
	snap2, err := repo.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	delta, err := repo.Diff(ctx, snap, snap2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(delta, "+func Transfer() { _ = 2 }") || strings.Contains(delta, "new.go") {
		t.Errorf("delta should hold only the fix:\n%s", delta)
	}
	if !repo.HasObject(ctx, snap) || repo.HasObject(ctx, strings.Repeat("0", 40)) {
		t.Error("HasObject wrong")
	}
}

func TestResolveDiffSpec(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	gitT(t, dir, "checkout", "-q", "-b", "feat")
	writeT(t, dir, "bank.go", "package bank\n\nfunc Transfer() { _ = 3 }\n")
	gitT(t, dir, "commit", "-qam", "feat")
	tip := gitT(t, dir, "rev-parse", "HEAD")
	gitT(t, dir, "checkout", "-q", "main")
	writeT(t, dir, "other.go", "package bank\n")
	gitT(t, dir, "add", "other.go")
	gitT(t, dir, "commit", "-qm", "main moves on")
	gitT(t, dir, "checkout", "-q", "feat")
	repo, _ := OpenRepo(ctx, dir)

	s, err := repo.ResolveDiffSpec(ctx, "main...feat")
	if err != nil {
		t.Fatal(err)
	}
	if s.From != base || s.To != tip || !s.IsRange {
		t.Errorf("A...B = %+v; want merge-base %s → %s", s, base, tip)
	}
	s, err = repo.ResolveDiffSpec(ctx, "main..feat")
	if err != nil {
		t.Fatal(err)
	}
	if s.From != gitT(t, dir, "rev-parse", "main") || s.To != tip {
		t.Errorf("A..B = %+v", s)
	}
	s, err = repo.ResolveDiffSpec(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if s.IsRange || s.To != "" {
		t.Errorf("single rev must diff against the working tree: %+v", s)
	}
	for _, bad := range []string{"no-such-branch", "main..nope", "", "--output=/tmp/x"} {
		if _, err := repo.ResolveDiffSpec(ctx, bad); err == nil {
			t.Errorf("ResolveDiffSpec(%q) accepted", bad)
		}
	}
}

func TestOpenRepoOutsideARepoFails(t *testing.T) {
	if _, err := OpenRepo(context.Background(), t.TempDir()); err == nil {
		t.Fatal("OpenRepo outside a git repo should fail")
	}
}

// TestReviewFilesMustStayOutOfTheTree — a result, brief or progress file inside
// the working tree would become part of the change under review.
func TestReviewFilesMustStayOutOfTheTree(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	repo, _ := OpenRepo(ctx, dir)
	outside := t.TempDir()
	cases := map[string]bool{
		filepath.Join(dir, "r1.json"):           true,  // not yet created, still in the tree
		filepath.Join(dir, "ignored.txt"):       false, // gitignored
		filepath.Join(dir, ".git", "r1.json"):   false, // git's own directory
		filepath.Join(outside, "r1.json"):       false,
		filepath.Join(dir, "sub", "brief.md"):   true,
		filepath.Join(dir, "..", "sibling.txt"): false,
	}
	for p, want := range cases {
		got, err := repo.InWorkingTree(ctx, p)
		if err != nil || got != want {
			t.Errorf("InWorkingTree(%s) = %v, %v; want %v", p, got, err, want)
		}
	}

	f, err := os.Create(filepath.Join(dir, "r1.json")) // what `> r1.json` does first
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if rel, err := repo.UntrackedFile(ctx, f); err != nil || rel != "r1.json" {
		t.Errorf("UntrackedFile(redirect into the tree) = %q, %v; want r1.json", rel, err)
	}
	g, _ := os.Create(filepath.Join(outside, "r1.json"))
	defer func() { _ = g.Close() }()
	if rel, _ := repo.UntrackedFile(ctx, g); rel != "" {
		t.Errorf("UntrackedFile(outside) = %q; want none", rel)
	}
}
