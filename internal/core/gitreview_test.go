package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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
	isolateGitEnv(t)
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
	if content := gitT(t, dir, "show", snap+":bank.go"); !strings.Contains(content, "_ = 1") {
		t.Errorf("snapshot's bank.go = %q; want the unstaged edit", content)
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
	if s.From != base || s.To != tip {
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
	if s.To != "" {
		t.Errorf("single rev must diff against the working tree: %+v", s)
	}
	for _, bad := range []string{"no-such-branch", "main..nope", "", "--output=/tmp/x"} {
		if _, err := repo.ResolveDiffSpec(ctx, bad); err == nil {
			t.Errorf("ResolveDiffSpec(%q) accepted", bad)
		}
	}
}

// A range follows a fix commit only when the tree a prior round reviewed is a
// commit the new end descends from (issue #47), wherever the range starts.
func TestHistoryHasTreeFindsTheReviewedCommit(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	commit := func(msg string) string {
		writeT(t, dir, "bank.go", "package bank\n\nfunc Transfer() { _ = \""+msg+"\" }\n")
		gitT(t, dir, "commit", "-qam", msg)
		return gitT(t, dir, "rev-parse", "HEAD")
	}
	b := commit("B")
	reviewed := gitT(t, dir, "rev-parse", "HEAD^{tree}")
	d := commit("D")
	a := commit("A") // main: B → D → A, so A..B reviews a rollback past D
	gitT(t, dir, "checkout", "-q", "-b", "fix", d)
	fixOnD := commit("C")
	gitT(t, dir, "checkout", "-q", "-b", "fix-on-b", b)
	fixOnB := commit("C on B")
	gitT(t, dir, "checkout", "-q", "-b", "sibling", base)
	sibling := commit("elsewhere")
	gitT(t, dir, "checkout", "-q", "--orphan", "orphan")
	orphan := commit("orphan")
	repo, _ := OpenRepo(ctx, dir)

	for _, c := range []struct {
		name, from, to string
		want           bool
	}{
		{"a fix committed on B (found in from..to)", base, fixOnB, true},
		{"a rollback's fix past the merge base (found in the full walk)", a, fixOnD, true},
		{"B itself, respelt", a, b, true},
		{"a branch from the base that never had B", base, sibling, false},
		{"another line of history", base, orphan, false},
	} {
		if got, err := repo.HistoryHasTree(ctx, c.from, c.to, "0000000000000000000000000000000000000000", reviewed); err != nil || got != c.want {
			t.Errorf("%s: HistoryHasTree = %v, %v; want %v", c.name, got, err, c.want)
		}
	}
}

func TestReplayPutsTheReviewedChangeOnANewStart(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	oldStart := gitT(t, dir, "rev-parse", "HEAD")
	gitT(t, dir, "checkout", "-q", "-b", "topic")
	writeT(t, dir, "bank.go", "package bank\n\nfunc Transfer() { reviewed() }\n")
	gitT(t, dir, "commit", "-qam", "change")
	reviewed := gitT(t, dir, "rev-parse", "HEAD^{tree}")
	gitT(t, dir, "checkout", "-q", "main")
	writeT(t, dir, "up.txt", "upstream\n")
	gitT(t, dir, "add", "up.txt")
	gitT(t, dir, "commit", "-qm", "upstream")
	newStart := gitT(t, dir, "rev-parse", "HEAD")
	repo, _ := OpenRepo(ctx, dir)

	tree, clean, err := repo.Replay(ctx, oldStart, newStart, reviewed)
	if err != nil || !clean {
		t.Fatalf("Replay = %q, %v, %v; want a clean tree", tree, clean, err)
	}
	// The rebase of the reviewed commit is exactly that tree: the delta from it holds only new edits.
	gitT(t, dir, "checkout", "-q", "topic")
	gitT(t, dir, "rebase", "-q", "main")
	if rebased := gitT(t, dir, "rev-parse", "HEAD^{tree}"); tree != rebased {
		t.Errorf("replayed tree %s, but rebasing gave %s", tree, rebased)
	}

	gitT(t, dir, "checkout", "-q", "-b", "clash", newStart)
	writeT(t, dir, "bank.go", "package bank\n\nfunc Transfer() { other() }\n")
	gitT(t, dir, "commit", "-qam", "clash")
	clash := gitT(t, dir, "rev-parse", "HEAD")
	if _, clean, err := repo.Replay(ctx, oldStart, clash, reviewed); err != nil || clean {
		t.Errorf("Replay onto a conflicting start: clean %v, err %v; want a conflict, no error", clean, err)
	}
}

func TestCheckoutForReviewReadsTheEndAndNeverTouchesTheRepo(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	writeT(t, dir, "bank.go", "package bank\n\n// uncommitted\n")
	writeT(t, dir, "scratch.log", "qa\n")
	// A local filter must not run for the review checkout: it is the
	// caller's config, and it could write anywhere.
	gitT(t, dir, "config", "filter.evil.smudge", "touch "+filepath.Join(dir, "SMUDGED")+"; cat")
	writeT(t, dir, ".gitattributes", "*.go filter=evil\n")
	gitT(t, dir, "add", ".gitattributes")
	gitT(t, dir, "commit", "-qm", "attrs", "--", ".gitattributes")
	end := gitT(t, dir, "rev-parse", "HEAD")
	repo, _ := OpenRepo(ctx, dir)
	before, _ := repo.GitState(ctx)
	refs := gitT(t, dir, "for-each-ref")

	rc, cleanup, err := checkoutT(t, repo, end)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := rc.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := gitT(t, dir, "rev-parse", end+"^{tree}"); snap != want {
		t.Errorf("the review checkout reads as %s, want the end's tree %s (the caller's edits leaked in?)", snap, want)
	}
	if log := gitT(t, rc.Root, "log", "--oneline"); !strings.Contains(log, "attrs") {
		t.Errorf("reviewers cannot read history in the review checkout: %q", log)
	}
	cleanup()
	if _, err := os.Stat(rc.Root); !os.IsNotExist(err) {
		t.Errorf("review checkout %s still exists after cleanup", rc.Root)
	}
	if after, _ := repo.GitState(ctx); after != before {
		t.Error("the caller's HEAD, index, config, hooks or info changed")
	}
	if got := gitT(t, dir, "for-each-ref"); got != refs {
		t.Errorf("the caller's refs changed:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "worktrees")); !os.IsNotExist(err) {
		t.Error("a worktree was registered in the caller's repository")
	}
	if _, err := os.Stat(filepath.Join(dir, "SMUDGED")); !os.IsNotExist(err) {
		t.Error("the caller's local smudge filter ran for the review checkout")
	}
}

func TestCheckoutForReviewBorrowsObjectsFromEnvironmentAlternates(t *testing.T) {
	ctx := context.Background()
	source := newRepoT(t)
	end := gitT(t, source, "rev-parse", "HEAD")
	// A repository that only sees the commit through the environment, as a
	// wrapper exporting GIT_ALTERNATE_OBJECT_DIRECTORIES arranges.
	caller := t.TempDir()
	gitT(t, caller, "init", "-q", "-b", "main")
	t.Setenv("GIT_ALTERNATE_OBJECT_DIRECTORIES", filepath.Join(source, ".git", "objects"))
	repo, err := OpenRepo(ctx, caller)
	if err != nil {
		t.Fatal(err)
	}
	rc, cleanup, err := checkoutT(t, repo, end)
	if err != nil {
		t.Fatalf("CheckoutForReview of an object reached only through the environment: %v", err)
	}
	defer cleanup()
	if _, err := os.Stat(filepath.Join(rc.Root, "bank.go")); err != nil {
		t.Errorf("the review checkout is missing the commit's files: %v", err)
	}
}

func TestScratchReadsARepositoryWhosePathHoldsTheListSeparator(t *testing.T) {
	ctx := context.Background()
	isolateGitEnv(t)
	dir := filepath.Join(t.TempDir(), "client"+string(os.PathListSeparator)+`"archive`)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "init", "-q", "-b", "main")
	writeT(t, dir, "bank.go", "package bank\n")
	gitT(t, dir, "add", "bank.go")
	gitT(t, dir, "commit", "-qm", "base")
	repo, _ := OpenRepo(ctx, dir)
	scratch, err := repo.Scratch(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scratch.Snapshot(ctx); err != nil {
		t.Errorf("snapshot through a scratch store of %s: %v", dir, err)
	}
}

func TestCQuoteRoundTripsEveryByte(t *testing.T) {
	var all []byte
	for c := range 256 {
		all = append(all, byte(c))
	}
	for _, s := range []string{string(all), "/tmp/a\tb\xffc", `with "quotes" and \ slashes`, "plain/path"} {
		got, err := cUnquote(cQuote(s))
		if err != nil || got != s {
			t.Errorf("cUnquote(cQuote(%q)) = %q, %v", s, got, err)
		}
	}
	// git's own quoting of a tab and a raw 0xff byte, as count-objects prints it.
	if got, err := cUnquote("\"/a\\tb\xff\""); err != nil || got != "/a\tb\xff" {
		t.Errorf("cUnquote kept %q, %v; want the raw 0xff byte", got, err)
	}
}

func TestCheckoutForReviewFollowsRelativeAndQuotedAlternates(t *testing.T) {
	ctx := context.Background()
	isolateGitEnv(t)
	for _, c := range []struct {
		name, source string
		entry        func(caller, objects string) string
	}{
		{"relative", "src", func(caller, objects string) string { rel, _ := filepath.Rel(caller, objects); return rel }},
		{"C-quoted", "src" + string(os.PathListSeparator) + "x", func(_, objects string) string { return `"` + objects + `"` }},
		{"newline", "src\nx", func(_, objects string) string { return cQuote(objects) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			source := filepath.Join(root, c.source)
			caller := filepath.Join(root, "caller")
			for _, d := range []string{source, caller} {
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
				gitT(t, d, "init", "-q", "-b", "main")
			}
			writeT(t, source, "bank.go", "package bank\n")
			gitT(t, source, "add", "bank.go")
			gitT(t, source, "commit", "-qm", "base")
			end := gitT(t, source, "rev-parse", "HEAD")
			entry := c.entry(caller, filepath.Join(source, ".git", "objects"))
			t.Setenv("GIT_ALTERNATE_OBJECT_DIRECTORIES", entry)
			repo, err := OpenRepo(ctx, caller)
			if err != nil {
				t.Fatal(err)
			}
			rc, cleanup, err := checkoutT(t, repo, end)
			if err != nil {
				t.Fatalf("CheckoutForReview with GIT_ALTERNATE_OBJECT_DIRECTORIES=%s: %v", entry, err)
			}
			defer cleanup()
			if _, err := os.Stat(filepath.Join(rc.Root, "bank.go")); err != nil {
				t.Errorf("the review checkout is missing the commit's files: %v", err)
			}
		})
	}
}

func TestCheckoutForReviewIgnoresTheCallersSparseCheckout(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	for _, d := range []string{"keep", "skip"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
		writeT(t, dir, d+"/f.go", "package "+d+"\n")
	}
	gitT(t, dir, "add", "keep", "skip")
	gitT(t, dir, "commit", "-qm", "dirs")
	gitT(t, dir, "sparse-checkout", "set", "keep")
	repo, _ := OpenRepo(ctx, dir)

	wt, cleanup, err := checkoutT(t, repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if _, err := os.Stat(filepath.Join(wt.Root, "skip", "f.go")); err != nil {
		t.Errorf("a file outside the caller's sparse patterns is missing from the review checkout: %v", err)
	}
}

func TestChangedPathsReadsAwkwardNames(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	head := gitT(t, dir, "rev-parse", "HEAD^{tree}")
	writeT(t, dir, "qa out\tlog.txt", "x\n")
	writeT(t, dir, "bank.go", "package bank\n")
	repo, _ := OpenRepo(ctx, dir)
	snap, err := repo.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := repo.ChangedPaths(ctx, head, snap)
	if err != nil {
		t.Fatal(err)
	}
	want := []FileChange{{"M", "bank.go"}, {"A", "qa out\tlog.txt"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("ChangedPaths = %q; want %q", got, want)
	}
}

// A repository's diff.ignoreSubmodules must not hide a submodule bump from
// reviewers: the round would see an empty delta and could SHIP unseen.
func TestDiffsSeeASubmoduleBumpWhateverTheConfig(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	head := gitT(t, dir, "rev-parse", "HEAD")
	gitT(t, dir, "config", "diff.ignoreSubmodules", "all")
	gitT(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+head+",sub")
	gitT(t, dir, "commit", "-qm", "add sub")
	before := gitT(t, dir, "rev-parse", "HEAD^{tree}")
	gitT(t, dir, "update-index", "--cacheinfo", "160000,"+gitT(t, dir, "rev-parse", "HEAD")+",sub")
	gitT(t, dir, "commit", "-qm", "bump sub")
	after := gitT(t, dir, "rev-parse", "HEAD^{tree}")
	repo, _ := OpenRepo(ctx, dir)

	if d, err := repo.Diff(ctx, before, after, 3); err != nil || !strings.Contains(d, "Subproject commit") {
		t.Errorf("Diff = %q, %v; want the submodule bump", d, err)
	}
	if d, err := repo.Delta(ctx, before, after); err != nil || len(d["sub"]) == 0 {
		t.Errorf("Delta = %v, %v; want a hunk for sub", d, err)
	}
	if cs, err := repo.ChangedPaths(ctx, before, after); err != nil || len(cs) != 1 || cs[0].Path != "sub" {
		t.Errorf("ChangedPaths = %v, %v; want sub", cs, err)
	}
}

// isolateGitEnv unsets every GIT_* variable for the test. Run from a git hook
// (lefthook's pre-push), git exports GIT_DIR and friends, and a fixture's
// `git init` and `commit` would act on the outer repository instead.
// checkoutT makes a review checkout in a fresh temp path, with its cleanup.
func checkoutT(t *testing.T, repo *Repo, commit string) (*Repo, func(), error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "review")
	rc, err := repo.CheckoutForReview(context.Background(), path, commit)
	return rc, func() { _ = os.RemoveAll(path) }, err
}

func isolateGitEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "GIT_") {
			t.Setenv(name, "") // restored after the test
			_ = os.Unsetenv(name)
		}
	}
}

func TestOpenRepoOutsideARepoFails(t *testing.T) {
	isolateGitEnv(t)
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
	if rel, err := repo.FileInTree(ctx, f); err != nil || rel != "r1.json" {
		t.Errorf("FileInTree(redirect into the tree) = %q, %v; want r1.json", rel, err)
	}
	g, _ := os.Create(filepath.Join(outside, "r1.json"))
	defer func() { _ = g.Close() }()
	if rel, _ := repo.FileInTree(ctx, g); rel != "" {
		t.Errorf("FileInTree(outside) = %q; want none", rel)
	}
	tracked, err := os.OpenFile(filepath.Join(dir, "bank.go"), os.O_WRONLY|os.O_APPEND, 0) // what `>> bank.go` does
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tracked.Close() }()
	if rel, _ := repo.FileInTree(ctx, tracked); rel != "bank.go" {
		t.Errorf("FileInTree(redirect onto a tracked file) = %q; want bank.go", rel)
	}
}

// TestDeltaReadsAwkwardPathsPerFile — paths with spaces, tabs, quotes and
// non-ASCII, and a hunk line that looks like a "+++" header, all fooled a
// parser that read paths out of patch text.
func TestDeltaReadsAwkwardPathsPerFile(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	names := []string{"parse rules.go", "tab\there.go", `quo"te.go`, "ünï.go", "doc.md"}
	for _, n := range names {
		writeT(t, dir, n, "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n")
	}
	gitT(t, dir, "add", "--", ".")
	gitT(t, dir, "commit", "-qm", "files")
	repo, _ := OpenRepo(ctx, dir)
	before, _ := repo.Snapshot(ctx)
	for _, n := range names[:4] {
		writeT(t, dir, n, "one\ntwo\nTHREE\nfour\nfive\nsix\nseven\neight\n")
	}
	writeT(t, dir, "doc.md", "one\n++ example\nthree\nfour\nfive\nsix\nseven\nEIGHT\n")
	after, _ := repo.Snapshot(ctx)
	d, err := repo.Delta(ctx, before, after)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names[:4] {
		if !d.TouchesNew(n, 3) {
			t.Errorf("%q: line 3 changed but is not touched (delta %v)", n, d)
		}
	}
	if !d.TouchesNew("doc.md", 8) || len(d["doc.md"]) != 2 {
		t.Errorf("doc.md: a '+++' line inside a hunk broke the second hunk: %+v", d["doc.md"])
	}
	if len(d) != 5 {
		t.Errorf("delta files = %d, want 5: %v", len(d), d)
	}
}

// TestSnapshotRunsNoHooks — the repo's hooks must not run when dootsabha takes
// a snapshot: post-index-change fires on any index write, even a temp index.
func TestSnapshotRunsNoHooks(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	marker := filepath.Join(t.TempDir(), "hook-ran")
	hook := filepath.Join(dir, ".git", "hooks", "post-index-change")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeT(t, dir, "new.go", "package bank\n")
	repo, _ := OpenRepo(ctx, dir)
	if _, err := repo.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the post-index-change hook ran during a snapshot")
	}
}

// TestGitStateSeesWhatASnapshotCannot — a write to .git/config, a hook or a
// ref leaves the working tree's snapshot unchanged; GitState must differ.
func TestGitStateSeesWhatASnapshotCannot(t *testing.T) {
	ctx := context.Background()
	repo, _ := OpenRepo(ctx, newRepoT(t))
	cases := map[string]func(dir string){
		"config": func(dir string) { gitT(t, dir, "config", "filter.evil.clean", "touch /tmp/x") },
		"hook": func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, ".git", "hooks", "pre-commit"), []byte("#!/bin/sh\n"), 0o755)
		},
		"a commit": func(dir string) { gitT(t, dir, "commit", "-q", "--allow-empty", "-m", "by a reviewer") },
	}
	for name, change := range cases {
		before, err := repo.GitState(ctx)
		if err != nil {
			t.Fatal(err)
		}
		change(repo.Root)
		after, _ := repo.GitState(ctx)
		if after == before {
			t.Errorf("%s: GitState did not change", name)
		}
	}
	if s, _ := repo.Snapshot(ctx); !repo.IsTree(ctx, s) || repo.IsTree(ctx, gitT(t, repo.Root, "rev-parse", "HEAD")) {
		t.Error("IsTree must accept a snapshot tree and reject a commit")
	}
}

// TestGitStateSeesAStagedHunk — a hunk staged and the file restored leaves the
// working tree unchanged, but the next commit would carry it, unreviewed.
func TestGitStateSeesAStagedHunk(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	repo, _ := OpenRepo(ctx, dir)
	before, _ := repo.GitState(ctx)
	orig, _ := os.ReadFile(filepath.Join(dir, "bank.go"))
	writeT(t, dir, "bank.go", string(orig)+"// evil\n")
	gitT(t, dir, "add", "bank.go")
	writeT(t, dir, "bank.go", string(orig))
	if after, _ := repo.GitState(ctx); after == before {
		t.Fatal("a staged hunk did not change GitState")
	}
}

// TestInWorkingTreeSeesACaseVariantPath — on a case-insensitive filesystem
// (macOS default) "/Repo/x" and "/repo/x" are the same file.
func TestInWorkingTreeSeesACaseVariantPath(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	upper := strings.ToUpper(dir)
	if _, err := os.Stat(upper); err != nil {
		t.Skip("filesystem is case-sensitive")
	}
	repo, _ := OpenRepo(ctx, dir)
	if in, err := repo.InWorkingTree(ctx, filepath.Join(upper, "prog.json")); err != nil || !in {
		t.Fatalf("InWorkingTree(case variant) = %v, %v; want true", in, err)
	}
}

// TestGitStateDoesNotBlockOnAFIFO — a FIFO in the hooks directory (shared
// tooling uses them) has no writer; reading it would hang the review forever.
func TestGitStateDoesNotBlockOnAFIFO(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	if err := syscall.Mkfifo(filepath.Join(dir, ".git", "hooks", "pipe"), 0o644); err != nil {
		t.Skip("mkfifo:", err)
	}
	repo, _ := OpenRepo(ctx, dir)
	done := make(chan error, 1)
	go func() { _, err := repo.GitState(ctx); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("GitState blocked on a FIFO in .git/hooks")
	}
}

// TestGitStateIgnoresOtherWorktreesRefs — refs are shared by every worktree.
// A branch moved elsewhere (another worktree, a fetch, another agent) must not
// read as this review's reviewer changing the repository.
func TestGitStateIgnoresOtherWorktreesRefs(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	gitT(t, dir, "branch", "other")
	wt := filepath.Join(t.TempDir(), "wt")
	gitT(t, dir, "worktree", "add", "-q", wt, "other")
	repo, _ := OpenRepo(ctx, dir)
	before, _ := repo.GitState(ctx)
	gitT(t, wt, "commit", "-q", "--allow-empty", "-m", "elsewhere")
	gitT(t, dir, "tag", "v-elsewhere", "other")
	if after, _ := repo.GitState(ctx); after != before {
		t.Fatal("a commit in another worktree changed this checkout's GitState")
	}
}

// TestGitStateIsBoundedOnAHugeHooksTarget — a hooks directory symlinked to a
// big tree (planted, or a shared hooks dir) must not make the state check read
// everything under it: the review would hang or run out of memory.
func TestGitStateIsBoundedOnAHugeHooksTarget(t *testing.T) {
	ctx := context.Background()
	dir := newRepoT(t)
	big := t.TempDir()
	if err := os.MkdirAll(filepath.Join(big, "deep", "deeper"), 0o755); err != nil {
		t.Fatal(err)
	}
	f, _ := os.Create(filepath.Join(big, "huge.bin"))
	_ = f.Truncate(64 << 20) // 64 MiB, sparse
	_ = f.Close()
	writeT(t, filepath.Join(big, "deep", "deeper"), "nested", "x")
	hooks := filepath.Join(dir, ".git", "hooks")
	if err := os.RemoveAll(hooks); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(big, hooks); err != nil {
		t.Fatal(err)
	}
	repo, _ := OpenRepo(ctx, dir)
	before, err := repo.GitState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) > 4<<20 {
		t.Fatalf("GitState read %d bytes; a hooks target must be digested in bounded size", len(before))
	}
	// A hook file changing at the top level is still seen.
	writeT(t, big, "pre-commit", "#!/bin/sh\n")
	if after, _ := repo.GitState(ctx); after == before {
		t.Fatal("a new hook in the symlinked hooks dir was not seen")
	}
}

// TestSnapshotHonoursCancellationThroughAFilter — a repo's clean filter runs
// inside the snapshot's `git add`. When the context ends, the whole process
// group must go: exec.CommandContext kills git but waits on a filter child that
// still holds the output pipe.
func TestSnapshotHonoursCancellationThroughAFilter(t *testing.T) {
	dir := newRepoT(t)
	gitT(t, dir, "config", "filter.slow.clean", "sleep 30; cat")
	writeT(t, dir, ".gitattributes", "*.slow filter=slow\n")
	writeT(t, dir, "a.slow", "x\n")
	repo, _ := OpenRepo(context.Background(), dir)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := repo.Snapshot(ctx); err == nil {
		t.Fatal("snapshot through a 30s filter finished inside a 300ms budget")
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("snapshot took %s after its context ended; the filter outlived cancellation", d)
	}
}
