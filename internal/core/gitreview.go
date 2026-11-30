package core

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Repo runs the git plumbing that `review --diff` needs. Every call leaves the
// repository's index and working tree as it found them.
type Repo struct {
	Root string
	// isolated: a review checkout, which ignores GIT_DIR and friends inherited
	// from the caller, so its commands never reach the caller's repository.
	isolated bool
	env      []string // set on every command: Scratch's object store
}

// OpenRepo finds the repository that contains dir.
func OpenRepo(ctx context.Context, dir string) (*Repo, error) {
	r := &Repo{Root: dir}
	out, err := r.git(ctx, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("not inside a git repository: %w", err)
	}
	return &Repo{Root: strings.TrimSpace(out)}, nil
}

// gitBase runs before every subcommand. Hooks are off: a snapshot's `git add`
// would otherwise run the repo's post-index-change hook, so the review itself
// could change the checkout, or run a hook a reviewer planted. Pathspecs are
// literal, so a file named "*.go" or ":(exclude)x" means only itself.
var gitBase = []string{"-c", "core.hooksPath=/dev/null", "-c", "core.quotePath=false", "--literal-pathspecs"}

// gitGrace is how long git (and a clean filter it runs) gets between SIGTERM
// and SIGKILL when its context ends.
const gitGrace = time.Second

// run executes git through the shared SubprocessRunner, never exec directly:
// the runner kills the whole process group when ctx ends and never waits on a
// descendant that still holds the output pipe, which a repo's clean filter
// inside `git add` would otherwise make it do. withBase prepends gitBase.
func (r *Repo) run(ctx context.Context, env []string, withBase bool, args ...string) (*SubprocessResult, error) {
	argv := args
	if withBase {
		argv = append(slices.Clone(gitBase), args...)
	}
	// A later entry wins, so env overrides anything the caller exported
	// (GIT_INDEX_FILE above all).
	base := os.Environ()
	if r.isolated {
		base = slices.DeleteFunc(base, func(kv string) bool {
			name, _, _ := strings.Cut(kv, "=")
			return slices.Contains(GitLocationVars, name)
		})
	}
	return (&SubprocessRunner{}).Run(ctx, "git", argv,
		WithDir(r.Root), WithEnv(append(append(base, r.env...), env...)), WithGracePeriod(gitGrace))
}

func (r *Repo) git(ctx context.Context, env []string, args ...string) (string, error) {
	res, err := r.run(ctx, env, true, args...)
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(string(res.Stderr))
		if msg == "" {
			msg = fmt.Sprintf("exit status %d", res.ExitCode)
		}
		return string(res.Stdout), fmt.Errorf("git %s: %s", args[0], msg)
	}
	return string(res.Stdout), nil
}

// Snapshot records the working tree as a git tree object: tracked files as
// they are on disk, plus untracked files that are not ignored. It builds the
// tree in a throwaway copy of the index, so the real index is never written.
//
// The objects it creates are unreferenced; git prunes them on its normal
// schedule (two weeks by default).
func (r *Repo) Snapshot(ctx context.Context) (string, error) {
	indexPath, err := r.git(ctx, nil, "rev-parse", "--git-path", "index")
	if err != nil {
		return "", err
	}
	indexPath = strings.TrimSpace(indexPath)
	if !filepath.IsAbs(indexPath) {
		indexPath = filepath.Join(r.Root, indexPath)
	}
	tmp, err := os.CreateTemp("", "dootsabha-index-")
	if err != nil {
		return "", fmt.Errorf("snapshot: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath) //nolint:errcheck
	// Copying the index keeps its stat cache, so `add -A` rehashes only what
	// changed. A repo with no commits yet has no index: start from empty.
	if src, err := os.Open(indexPath); err == nil {
		_, cpErr := io.Copy(tmp, src)
		_ = src.Close()
		if cpErr != nil {
			_ = tmp.Close()
			return "", fmt.Errorf("snapshot: copy index: %w", cpErr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		_ = tmp.Close()
		return "", fmt.Errorf("snapshot: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("snapshot: %w", err)
	}
	if fi, err := os.Stat(tmpPath); err == nil && fi.Size() == 0 {
		// git rejects an empty file as a corrupt index; a missing one is empty.
		_ = os.Remove(tmpPath)
	}
	env := []string{"GIT_INDEX_FILE=" + tmpPath}
	if _, err := r.git(ctx, env, "add", "-A", "--", "."); err != nil {
		return "", fmt.Errorf("snapshot: %w", err)
	}
	tree, err := r.git(ctx, env, "write-tree")
	if err != nil {
		return "", fmt.Errorf("snapshot: %w", err)
	}
	return strings.TrimSpace(tree), nil
}

// DiffSpec is a resolved --diff argument.
type DiffSpec struct {
	From string // commit the diff starts from
	To   string // commit it ends at; "" means the working tree
}

// ResolveDiffSpec reads a --diff value the way `git diff` does: "A...B" from
// the merge base of A and B to B, "A..B" from A to B, and a single revision
// from that revision to the working tree.
func (r *Repo) ResolveDiffSpec(ctx context.Context, spec string) (DiffSpec, error) {
	if strings.TrimSpace(spec) == "" {
		return DiffSpec{}, fmt.Errorf("--diff needs a revision or range")
	}
	if a, b, ok := strings.Cut(spec, "..."); ok {
		left, err := r.commit(ctx, a)
		if err != nil {
			return DiffSpec{}, fmt.Errorf("--diff %s: %w", spec, err)
		}
		to, err := r.commit(ctx, b)
		if err != nil {
			return DiffSpec{}, fmt.Errorf("--diff %s: %w", spec, err)
		}
		from, err := r.git(ctx, nil, "merge-base", left, to)
		if err != nil {
			return DiffSpec{}, fmt.Errorf("--diff %s: no merge base: %w", spec, err)
		}
		return DiffSpec{From: strings.TrimSpace(from), To: to}, nil
	}
	if a, b, ok := strings.Cut(spec, ".."); ok {
		from, err := r.commit(ctx, a)
		if err != nil {
			return DiffSpec{}, fmt.Errorf("--diff %s: %w", spec, err)
		}
		to, err := r.commit(ctx, b)
		if err != nil {
			return DiffSpec{}, fmt.Errorf("--diff %s: %w", spec, err)
		}
		return DiffSpec{From: from, To: to}, nil
	}
	from, err := r.commit(ctx, spec)
	if err != nil {
		return DiffSpec{}, fmt.Errorf("--diff %s: %w", spec, err)
	}
	return DiffSpec{From: from}, nil
}

// commit resolves rev to a commit sha; an empty side of a range is HEAD, as
// in git. --end-of-options keeps a value that looks like a flag from ever
// being read as one.
func (r *Repo) commit(ctx context.Context, rev string) (string, error) {
	if rev == "" {
		rev = "HEAD"
	}
	out, err := r.git(ctx, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("unknown revision %q", rev)
	}
	return strings.TrimSpace(out), nil
}

// These override a repository's diff.ignoreSubmodules and diff.submodule:
// either could empty a submodule bump out of the change reviewers see, so a
// round could pass on what nobody looked at.
const (
	allSubmodules  = "--ignore-submodules=none"
	submoduleShort = "--submodule=short"
)

// Diff returns `git diff from to` with the given context lines. from and to are
// any tree-ish: commits or snapshot trees.
//
// Renames are off: a renamed file is a deletion plus an addition, so a finding
// on the old path counts as touched rather than following a guessed rename.
func (r *Repo) Diff(ctx context.Context, from, to string, unified int) (string, error) {
	return r.git(ctx, nil, "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", allSubmodules, submoduleShort,
		fmt.Sprintf("-U%d", unified), from, to, "--")
}

// Delta returns what changed between two tree-ish, per file: the hunks, read
// one file at a time so no path is ever parsed out of patch text (quoting,
// tabs and a "+++" line inside a hunk all fooled that).
func (r *Repo) Delta(ctx context.Context, from, to string) (Delta, error) {
	out, err := r.git(ctx, nil, "diff", "--no-renames", allSubmodules, "--name-only", "-z", from, to, "--")
	if err != nil {
		return nil, err
	}
	d := Delta{}
	for file := range strings.SplitSeq(out, "\x00") {
		if file == "" {
			continue
		}
		patch, err := r.git(ctx, nil, "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", allSubmodules, submoduleShort,
			"-U0", from, to, "--", file)
		if err != nil {
			return nil, err
		}
		d[file] = parseHunks(patch)
	}
	return d, nil
}

var hunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// parseHunks reads the @@ headers of a single-file -U0 patch.
func parseHunks(patch string) []Hunk {
	var hs []Hunk
	for line := range strings.SplitSeq(patch, "\n") {
		m := hunkHeader.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		n := func(s string) int {
			if s == "" {
				return 1
			}
			v, _ := strconv.Atoi(s)
			return v
		}
		hs = append(hs, Hunk{OldStart: n(m[1]), OldCount: n(m[2]), NewStart: n(m[3]), NewCount: n(m[4])})
	}
	return hs
}

// IsTree reports whether sha names a tree object.
func (r *Repo) IsTree(ctx context.Context, sha string) bool {
	out, err := r.git(ctx, nil, "cat-file", "-t", "--end-of-options", sha)
	return err == nil && strings.TrimSpace(out) == "tree"
}

// GitState digests what a working-tree snapshot cannot see but a reviewer
// could still change to harm this checkout: its HEAD (the commit and the branch
// it is on), its index, and the config, hooks and info files git reads.
// Compared before and after a review.
//
// Not every ref: refs are shared by every worktree of the repository, so a
// commit in another worktree, a fetch or another agent would read as the
// reviewer's doing (seen live: a 21-minute review blamed for this branch's
// own commits made elsewhere).
func (r *Repo) GitState(ctx context.Context) (string, error) {
	var b strings.Builder
	head, _ := r.git(ctx, nil, "rev-parse", "--verify", "--quiet", "HEAD") // empty in a repo with no commits
	branch, _ := r.git(ctx, nil, "symbolic-ref", "--quiet", "HEAD")        // empty when detached
	b.WriteString("HEAD " + head + branch)
	// The real index: a staged hunk is in the next commit, unreviewed. Reading
	// it with ls-files writes nothing (write-tree would fail mid-merge).
	// -t -v add each entry's tag: skip-worktree (S) and assume-unchanged
	// (lowercase) hide a file's changes from status without touching its blob.
	index, err := r.git(ctx, nil, "ls-files", "--stage", "-t", "-v", "-z")
	if err != nil {
		return "", err
	}
	b.WriteString(index)
	if err := r.digestGitPaths(ctx, &b, "config", "config.worktree", "info/attributes", "info/exclude", "hooks"); err != nil {
		return "", err
	}
	return b.String(), nil
}

// digestGitPaths writes a digest of each named file under this checkout's git
// directory (as `git rev-parse --git-path` resolves it) into b.
func (r *Repo) digestGitPaths(ctx context.Context, b *strings.Builder, names ...string) error {
	for _, p := range names {
		// Resolved without gitBase: its core.hooksPath=/dev/null would make
		// --git-path hooks answer /dev/null, hiding the real hooks directory.
		res, err := r.run(ctx, nil, false, "rev-parse", "--git-path", p)
		if err == nil && res.ExitCode != 0 {
			err = fmt.Errorf("%s", strings.TrimSpace(string(res.Stderr)))
		}
		if err != nil {
			return fmt.Errorf("git rev-parse --git-path %s: %w", p, err)
		}
		path := strings.TrimSpace(string(res.Stdout))
		if !filepath.IsAbs(path) {
			path = filepath.Join(r.Root, path)
		}
		// A shared hooks directory is often a symlink; digest what it points to.
		if real, err := filepath.EvalSymlinks(path); err == nil {
			path = real
		}
		if err := digestPath(b, path, 0); err != nil {
			return err
		}
	}
	return nil
}

// digestMaxRead caps the bytes read from one file; a larger file is identified
// by size and modification time. Hooks, config and info files are small; a
// hooks dir symlinked at a big tree must not make the check read all of it.
const digestMaxRead = 1 << 20

// digestPath writes a bounded digest of path into b: a file's mode and the hash
// of its content, a symlink's target (never followed), and a directory's
// immediate entries (hooks are a flat directory; nothing deeper is read).
// A missing path is recorded as missing.
func digestPath(b *strings.Builder, path string, depth int) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(b, "\n%s missing", path)
		return nil
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(b, "\n%s %v %d", path, fi.Mode(), fi.Size())
	switch mode := fi.Mode(); {
	case mode.IsDir():
		if depth > 0 {
			return nil // listed above; its contents are not read
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := digestPath(b, filepath.Join(path, e.Name()), depth+1); err != nil {
				return err
			}
		}
	case mode&os.ModeSymlink != 0:
		target, _ := os.Readlink(path)
		b.WriteString(" -> " + target)
	case mode.IsRegular() && fi.Size() <= digestMaxRead:
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		fmt.Fprintf(b, " %x", sha256.Sum256(data))
	case mode.IsRegular():
		fmt.Fprintf(b, " mtime %d", fi.ModTime().UnixNano())
	}
	// Anything else (a FIFO, a socket, a device) is recorded by mode alone:
	// reading a FIFO with no writer would block the review forever.
	return nil
}

// HistoryHasTree reports whether any of trees is the tree of a commit to
// descends from (to included): whether a change already reviewed as that tree
// is now history under to. from and to are resolved revisions.
//
// A miss in from..to, usually a few commits, walks the rest of to's history: a
// range that rolls back, or starts on another line of history, leaves the
// reviewed commit outside from..to.
func (r *Repo) HistoryHasTree(ctx context.Context, from, to string, trees ...string) (bool, error) {
	for _, revs := range [][]string{{to, "--not", from}, {to}} {
		// Each commit prints as "commit <sha>" then its tree; a tree never
		// equals a commit's sha, so the header lines cannot match.
		out, err := r.git(ctx, nil, append(append([]string{"rev-list", "--format=%T"}, revs...), "--")...)
		if err != nil {
			return false, err
		}
		walked := strings.Fields(out)
		if slices.ContainsFunc(trees, func(t string) bool { return slices.Contains(walked, t) }) {
			return true, nil
		}
	}
	return false, nil
}

// FileChange is one path that differs between two trees.
type FileChange struct {
	Status string // git's letter: A added, D deleted, M modified, T type changed
	Path   string
}

// Renames maps each path git detects as renamed between two tree-ish to its
// new path.
func (r *Repo) Renames(ctx context.Context, from, to string) (map[string]string, error) {
	out, err := r.git(ctx, nil, "diff", "-M", "--diff-filter=R", "--name-status", "-z", from, to, "--")
	if err != nil {
		return nil, err
	}
	f := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	moved := map[string]string{}
	for i := 0; i+2 < len(f); i += 3 { // R<score>, old, new
		moved[f[i+1]] = f[i+2]
	}
	return moved, nil
}

// TrackedChanges lists tracked paths whose staged or working-tree content
// differs from HEAD: uncommitted edits, untracked files left out.
func (r *Repo) TrackedChanges(ctx context.Context) ([]FileChange, error) {
	out, err := r.git(ctx, nil, "diff", "--no-renames", allSubmodules, "--name-status", "-z", "HEAD", "--")
	if err != nil {
		return nil, err
	}
	return parseNameStatus(out), nil
}

// ChangedPaths lists the paths that differ between two tree-ish.
func (r *Repo) ChangedPaths(ctx context.Context, from, to string) ([]FileChange, error) {
	out, err := r.git(ctx, nil, "diff", "--no-renames", allSubmodules, "--name-status", "-z", from, to, "--")
	if err != nil {
		return nil, err
	}
	return parseNameStatus(out), nil
}

func parseNameStatus(out string) []FileChange {
	f := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	var cs []FileChange
	for i := 0; i+1 < len(f); i += 2 {
		cs = append(cs, FileChange{Status: f[i], Path: f[i+1]})
	}
	return cs
}

// CheckoutForReview checks commit out in a new, throwaway repository at path,
// which must not exist yet; the caller deletes it. Reviewers of a range read
// files there, so the caller's checkout (another branch, untracked files,
// edits made while the review runs) never has to match the range's end.
//
// It writes nothing to this repository: no worktree registration, ref, index
// or config. The new repository borrows this one's objects read-only through
// git alternates, so reviewers can still run git log or blame in it. None of
// this repository's local config, hooks, filters or sparse patterns apply
// there. dir must be outside temp directories, where grok's read-only sandbox
// can still write.
func (r *Repo) CheckoutForReview(ctx context.Context, path, commit string) (*Repo, error) {
	// Resolved here: in the new repository a name like HEAD means its own.
	commit, err := r.commit(ctx, commit)
	if err != nil {
		return nil, fmt.Errorf("review checkout: %w", err)
	}
	stores, err := r.objectStores(ctx)
	if err != nil {
		return nil, fmt.Errorf("review checkout: %w", err)
	}
	format, err := r.git(ctx, nil, "rev-parse", "--show-object-format")
	if err != nil {
		return nil, fmt.Errorf("review checkout: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("review checkout: %w", err)
	}
	if err := os.Mkdir(path, 0o700); err != nil { // never an existing directory
		return nil, fmt.Errorf("review checkout: %w", err)
	}
	fail := func(err error) (*Repo, error) {
		_ = os.RemoveAll(path)
		return nil, fmt.Errorf("review checkout: %w", err)
	}
	rc := &Repo{Root: path, isolated: true}
	// --template= copies no hooks from a template directory; the object format
	// must match, or a SHA-256 repository's objects cannot be borrowed.
	if _, err := rc.git(ctx, nil, "init", "--quiet", "--template=", "--object-format="+strings.TrimSpace(format)); err != nil {
		return fail(err)
	}
	alt := filepath.Join(path, ".git", "objects", "info", "alternates")
	lines := make([]string, len(stores))
	for i, s := range stores {
		lines[i] = s
		if strings.ContainsAny(s, "\n\"\\") { // git reads a quoted line C-style
			lines[i] = cQuote(s)
		}
	}
	if err := os.WriteFile(alt, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return fail(err)
	}
	// LFS files stay pointers: the borrowed store has no LFS objects to fetch.
	if _, err := rc.git(ctx, []string{"GIT_LFS_SKIP_SMUDGE=1"}, "checkout", "--quiet", "--detach", commit); err != nil {
		return fail(err)
	}
	return rc, nil
}

// objectStores returns the primary object store and every alternate as git
// resolved it (count-objects -v): exported entries, relative or quoted, and
// objects/info/alternates alike.
func (r *Repo) objectStores(ctx context.Context) ([]string, error) {
	objects, err := r.git(ctx, nil, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return nil, err
	}
	stores := []string{strings.TrimSpace(objects)}
	out, err := r.git(ctx, nil, "count-objects", "-v")
	if err != nil {
		return nil, err
	}
	for line := range strings.SplitSeq(out, "\n") {
		alt, ok := strings.CutPrefix(line, "alternate: ")
		if !ok {
			continue
		}
		if strings.HasPrefix(alt, `"`) { // git C-quotes an awkward path
			if alt, err = cUnquote(alt); err != nil {
				return nil, fmt.Errorf("alternate store %s: %w", line, err)
			}
		}
		stores = append(stores, alt)
	}
	return stores, nil
}

// Scratch returns this repository with every object it writes sent to dir, a
// throwaway store, while still reading its own: snapshots taken only to compare
// leave nothing in the repository's object store.
func (r *Repo) Scratch(ctx context.Context, dir string) (*Repo, error) {
	stores, err := r.objectStores(ctx)
	if err != nil {
		return nil, err
	}
	// An entry holding the list separator or a quote is C-quoted, as git reads it.
	quoted := make([]string, len(stores))
	for i, s := range stores {
		quoted[i] = s
		if strings.ContainsAny(s, string(os.PathListSeparator)+`"`) {
			quoted[i] = cQuote(s)
		}
	}
	env := []string{"GIT_OBJECT_DIRECTORY=" + dir, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + strings.Join(quoted, string(os.PathListSeparator))}
	return &Repo{Root: r.Root, isolated: r.isolated, env: env}, nil
}

// Index maps each path in this checkout's index to its staged entry (mode,
// object, stage and skip-worktree/assume-unchanged tag). It writes nothing.
func (r *Repo) Index(ctx context.Context) (map[string]string, error) {
	out, err := r.git(ctx, nil, "ls-files", "--stage", "-t", "-v", "-z")
	if err != nil {
		return nil, err
	}
	entries := map[string]string{}
	for e := range strings.SplitSeq(out, "\x00") {
		if meta, path, ok := strings.Cut(e, "\t"); ok {
			entries[path] += meta + "\n" // every stage of a conflicted path
		}
	}
	return entries, nil
}

// cUnquote reverses git's C quoting byte for byte: unlike strconv.Unquote it
// keeps bytes that are not UTF-8 as they are.
func cUnquote(s string) (string, error) {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return "", fmt.Errorf("not a quoted path: %s", s)
	}
	s = s[1 : len(s)-1]
	esc := map[byte]byte{'a': '\a', 'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v', '\\': '\\', '"': '"'}
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b = append(b, s[i])
			continue
		}
		if i+1 >= len(s) {
			return "", fmt.Errorf("quoted path ends in a backslash: %s", s)
		}
		if c, ok := esc[s[i+1]]; ok {
			b = append(b, c)
			i++
			continue
		}
		if i+4 > len(s) {
			return "", fmt.Errorf("bad escape in quoted path: %s", s)
		}
		n, err := strconv.ParseUint(s[i+1:i+4], 8, 8)
		if err != nil {
			return "", fmt.Errorf("bad escape in quoted path: %s", s)
		}
		b = append(b, byte(n))
		i += 3
	}
	return string(b), nil
}

// cQuote quotes s the way git reads a quoted path: backslash before a quote
// or backslash, and control bytes as octal escapes.
func cQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := range len(s) {
		switch c := s[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, "\\%03o", c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// PointerState digests what of this checkout's .git a reviewer must never
// change, while the caller is free to keep working in it: the HEAD file (where
// the next commit goes) and the config, hooks and info files git runs or reads.
// Unlike GitState it ignores the index, the files and the commit HEAD names.
func (r *Repo) PointerState(ctx context.Context) (string, error) {
	var b strings.Builder
	if err := r.digestGitPaths(ctx, &b, "HEAD", "config", "config.worktree", "info/attributes", "info/exclude", "hooks"); err != nil {
		return "", err
	}
	return b.String(), nil
}

// Replay applies the change from..tree onto newFrom, as a rebase would, and
// returns the resulting tree. clean is false when it does not apply without a
// conflict. It writes objects only: no checkout, index or ref changes.
func (r *Repo) Replay(ctx context.Context, from, newFrom, tree string) (result string, clean bool, err error) {
	// merge-tree wants commits; wrap the tree in an unreferenced one, with a
	// fixed identity so it works where no user.name is set.
	env := []string{
		"GIT_AUTHOR_NAME=dootsabha", "GIT_AUTHOR_EMAIL=dootsabha@localhost", "GIT_AUTHOR_DATE=1700000000 +0000",
		"GIT_COMMITTER_NAME=dootsabha", "GIT_COMMITTER_EMAIL=dootsabha@localhost", "GIT_COMMITTER_DATE=1700000000 +0000",
	}
	c, err := r.git(ctx, env, "commit-tree", tree, "-p", from, "-m", "reviewed")
	if err != nil {
		return "", false, fmt.Errorf("replay: %w", err)
	}
	// No rename guessing: a file moved by the new start, or a directory it
	// renamed, would carry the reviewed change to paths no reviewer saw it at.
	res, err := r.run(ctx, nil, true, "-c", "merge.renames=false", "merge-tree", "--write-tree", "--no-messages",
		"--merge-base="+from, newFrom, strings.TrimSpace(c))
	switch {
	case err != nil:
		return "", false, fmt.Errorf("replay: git merge-tree: %w", err)
	case res.ExitCode == 1: // conflicts
		return "", false, nil
	case res.ExitCode != 0:
		return "", false, fmt.Errorf("replay: git merge-tree: %s", strings.TrimSpace(string(res.Stderr)))
	}
	out := strings.Fields(string(res.Stdout))
	if len(out) == 0 {
		return "", false, fmt.Errorf("replay: git merge-tree printed no tree")
	}
	return out[0], true, nil
}

// IsCommit reports whether sha names a commit in this repository.
func (r *Repo) IsCommit(ctx context.Context, sha string) bool {
	out, err := r.git(ctx, nil, "cat-file", "-t", "--end-of-options", sha)
	return err == nil && strings.TrimSpace(out) == "commit"
}

// TreeOf returns the tree of a commit.
func (r *Repo) TreeOf(ctx context.Context, commit string) (string, error) {
	out, err := r.git(ctx, nil, "rev-parse", "--verify", "--end-of-options", commit+"^{tree}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// InWorkingTree reports whether path lies inside the working tree and is not
// ignored by git, so a snapshot would pick it up. A review's own files (its
// result, brief, prior result or progress file) must not, or they become part
// of the change under review.
func (r *Repo) InWorkingTree(ctx context.Context, path string) (bool, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return false, err
	}
	rootInfo, err := os.Stat(r.Root)
	if err != nil {
		return false, err
	}
	// Walk up from the path, comparing each existing ancestor with the root by
	// inode rather than by name: a case-insensitive filesystem, a symlink or
	// a ".." in the path all spell the same directory differently.
	abs = ResolveExisting(abs)
	var below []string // components between the root and the path
	inside := false
	for dir := abs; ; {
		if fi, err := os.Stat(dir); err == nil && os.SameFile(fi, rootInfo) {
			inside = true
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		below = append([]string{filepath.Base(dir)}, below...)
		dir = parent
	}
	if !inside || len(below) == 0 {
		return false, nil
	}
	// The repository's own .git, compared as a file: ".Git" is that same
	// directory on a case-insensitive filesystem and a work-tree file elsewhere.
	if gitInfo, err := os.Lstat(filepath.Join(r.Root, ".git")); err == nil {
		if fi, err := os.Lstat(filepath.Join(r.Root, below[0])); err == nil && os.SameFile(fi, gitInfo) {
			return false, nil
		}
	}
	rel := filepath.Join(below...)
	// check-ignore exits 0 when the path is ignored, 1 when it is not.
	res, err := r.run(ctx, nil, false, "check-ignore", "-q", "--", rel)
	switch {
	case err != nil:
		return false, fmt.Errorf("git check-ignore %s: %w", rel, err)
	case res.ExitCode == 0:
		return false, nil
	case res.ExitCode == 1:
		return true, nil
	default:
		return false, fmt.Errorf("git check-ignore %s: %s", rel, strings.TrimSpace(string(res.Stderr)))
	}
}

// FileInTree returns the tracked or untracked, non-ignored file in the working
// tree that is the same file as f (by inode), or "". It finds a shell redirect
// such as `--json > r1.json` (or `>> notes.txt`): the shell opens the file
// before dootsabha starts, and the result would land in the tree under review.
func (r *Repo) FileInTree(ctx context.Context, f *os.File) (string, error) {
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return "", nil //nolint:nilerr // a pipe or terminal is not a file in the tree
	}
	out, err := r.git(ctx, nil, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", err
	}
	for p := range strings.SplitSeq(out, "\x00") {
		if p == "" {
			continue
		}
		if pi, err := os.Stat(filepath.Join(r.Root, p)); err == nil && os.SameFile(fi, pi) {
			return p, nil
		}
	}
	return "", nil
}

// ResolveExisting resolves symlinks in the longest existing prefix of path, so
// /tmp and /private/tmp (macOS) compare equal even for a file not yet created.
func ResolveExisting(path string) string {
	dir, rest := path, ""
	for {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(real, rest)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return path
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
}
