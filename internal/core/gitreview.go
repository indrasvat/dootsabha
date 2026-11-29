package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Repo runs the git plumbing that `review --diff` needs. Every call leaves the
// repository's index and working tree as it found them.
type Repo struct {
	Root string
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

func (r *Repo) git(ctx context.Context, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = r.Root
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return stdout.String(), fmt.Errorf("git %s: %s", args[0], msg)
	}
	return stdout.String(), nil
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
	From    string // commit the diff starts from
	To      string // commit it ends at; "" means the working tree
	IsRange bool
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
		return DiffSpec{From: strings.TrimSpace(from), To: to, IsRange: true}, nil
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
		return DiffSpec{From: from, To: to, IsRange: true}, nil
	}
	from, err := r.commit(ctx, spec)
	if err != nil {
		return DiffSpec{}, fmt.Errorf("--diff %s: %w", spec, err)
	}
	return DiffSpec{From: from}, nil
}

// commitArg defaults an empty side of a range to HEAD, as git does.
func (r *Repo) commitArg(rev string) string {
	if rev == "" {
		return "HEAD"
	}
	return rev
}

// commit resolves rev to a commit sha. --end-of-options keeps a value that
// looks like a flag from ever being read as one.
func (r *Repo) commit(ctx context.Context, rev string) (string, error) {
	out, err := r.git(ctx, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", r.commitArg(rev)+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("unknown revision %q", rev)
	}
	return strings.TrimSpace(out), nil
}

// Diff returns `git diff from to` with the given context lines. from and to are
// any tree-ish: commits or snapshot trees.
func (r *Repo) Diff(ctx context.Context, from, to string, unified int) (string, error) {
	return r.git(ctx, nil, "diff", "--no-color", "--no-ext-diff", "--no-textconv",
		fmt.Sprintf("-U%d", unified), from, to, "--")
}

// TreeOf returns the tree of a commit.
func (r *Repo) TreeOf(ctx context.Context, commit string) (string, error) {
	out, err := r.git(ctx, nil, "rev-parse", "--verify", "--end-of-options", commit+"^{tree}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// Show returns file's content in tree-ish rev. A file that is not there is
// (“”, false, nil); anything else that fails is an error.
func (r *Repo) Show(ctx context.Context, rev, file string) (string, bool, error) {
	spec := rev + ":" + file
	if _, err := r.git(ctx, nil, "cat-file", "-e", spec); err != nil {
		return "", false, nil
	}
	out, err := r.git(ctx, nil, "cat-file", "-p", spec)
	if err != nil {
		return "", false, err
	}
	return out, true, nil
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
	abs = ResolveExisting(abs)
	rel, err := filepath.Rel(ResolveExisting(r.Root), abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false, nil
	}
	if rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator)) {
		return false, nil
	}
	// check-ignore exits 0 when the path is ignored, 1 when it is not.
	cmd := exec.CommandContext(ctx, "git", "check-ignore", "-q", "--", rel)
	cmd.Dir = r.Root
	switch err := cmd.Run(); {
	case err == nil:
		return false, nil
	case cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1:
		return true, nil
	default:
		return false, fmt.Errorf("git check-ignore %s: %w", rel, err)
	}
}

// UntrackedFile returns the untracked, non-ignored file in the working tree
// that is the same file as f (by inode), or "". It finds a shell redirect such
// as `--json > r1.json`: the shell creates r1.json before dootsabha starts.
func (r *Repo) UntrackedFile(ctx context.Context, f *os.File) (string, error) {
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return "", nil //nolint:nilerr // a pipe or terminal is not a file in the tree
	}
	out, err := r.git(ctx, nil, "ls-files", "--others", "--exclude-standard", "-z")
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

// HasObject reports whether sha is in the object store (a snapshot from an
// earlier round may have been pruned).
func (r *Repo) HasObject(ctx context.Context, sha string) bool {
	_, err := r.git(ctx, nil, "cat-file", "-e", "--end-of-options", sha)
	return err == nil
}
