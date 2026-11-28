// Package gitx wraps the git operations ws needs on each project repository.
package gitx

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/storo/ws/internal/run"
)

const timeout = 5 * time.Minute

func git(dir string, args ...string) (string, error) {
	r := run.Git(run.Opts{Dir: dir, Timeout: timeout}, args...)
	if !r.OK() {
		msg := strings.TrimSpace(r.Output)
		if r.Err != nil {
			msg = r.Err.Error() + ": " + msg
		}
		return r.Stdout, fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return r.Stdout, nil
}

// IsRepo reports whether dir is the top level of a git repository (not a subfolder of another one).
func IsRepo(dir string) bool {
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return false
	}
	out, err := git(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return false
	}
	return samePath(strings.TrimSpace(out), dir)
}

func samePath(a, b string) bool {
	ea, err1 := filepath.EvalSymlinks(a)
	eb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return strings.EqualFold(filepath.Clean(ea), filepath.Clean(eb))
}

func Clone(repo, dir, branch string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	args := []string{"clone", repo, dir}
	if branch != "" {
		args = []string{"clone", "--branch", branch, repo, dir}
	}
	_, err := git(filepath.Dir(dir), args...)
	return err
}

func Fetch(dir string) error {
	_, err := git(dir, "fetch", "--prune", "origin")
	return err
}

// PullFF fast-forwards the current branch if it tracks a remote branch. The bool reports
// whether there was an upstream to sync with (a local initiative branch has none).
func PullFF(dir string) (bool, error) {
	if _, err := git(dir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"); err != nil {
		return false, nil
	}
	_, err := git(dir, "merge", "--ff-only", "@{u}")
	return true, err
}

func CurrentBranch(dir string) (string, error) {
	out, err := git(dir, "rev-parse", "--abbrev-ref", "HEAD")
	return strings.TrimSpace(out), err
}

func HeadSHA(dir string) (string, error) {
	out, err := git(dir, "rev-parse", "HEAD")
	return strings.TrimSpace(out), err
}

func RefExists(dir, ref string) bool {
	_, err := git(dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	return err == nil
}

// BaseRef prefers origin/<branch> and falls back to the local branch.
func BaseRef(dir, branch string) (string, error) {
	for _, ref := range []string{"origin/" + branch, branch} {
		if RefExists(dir, ref) {
			return ref, nil
		}
	}
	return "", fmt.Errorf("no existe la rama base %q (ni origin/%s) en %s", branch, branch, dir)
}

// MergeBase returns the merge base between HEAD and ref, or ref itself if unrelated.
func MergeBase(dir, ref string) (string, error) {
	out, err := git(dir, "merge-base", "HEAD", ref)
	if err != nil {
		if RefExists(dir, ref) {
			return ref, nil
		}
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// Untracked lists untracked, non-ignored files.
func Untracked(dir string) ([]string, error) {
	out, err := git(dir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	return splitZ(out), nil
}

func splitZ(s string) []string {
	var out []string
	for _, p := range strings.Split(s, "\x00") {
		if p != "" {
			out = append(out, filepath.ToSlash(p))
		}
	}
	return out
}

// ChangedFiles returns files changed relative to the merge base with baseRef,
// including committed, staged, unstaged and untracked changes. Paths are repo-relative.
func ChangedFiles(dir, baseRef string) ([]string, error) {
	mb, err := MergeBase(dir, baseRef)
	if err != nil {
		return nil, err
	}
	out, err := git(dir, "diff", "--name-only", "-z", mb)
	if err != nil {
		return nil, err
	}
	files := splitZ(out)
	un, err := Untracked(dir)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var res []string
	for _, f := range append(files, un...) {
		if !seen[f] {
			seen[f] = true
			res = append(res, f)
		}
	}
	sort.Strings(res)
	return res, nil
}

// Diff renders the full change set vs the merge base (working tree included, untracked files as additions).
func Diff(dir, baseRef string) (string, error) {
	mb, err := MergeBase(dir, baseRef)
	if err != nil {
		return "", err
	}
	out, err := git(dir, "diff", "--no-color", "--no-ext-diff", mb)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(out)
	un, err := Untracked(dir)
	if err != nil {
		return "", err
	}
	for _, f := range un {
		r := run.Git(run.Opts{Dir: dir, Timeout: timeout}, "diff", "--no-color", "--no-index", "--", nullDevice(), f)
		// --no-index exits 1 when files differ: that is the expected case.
		if r.Err != nil {
			return "", fmt.Errorf("git diff --no-index %s: %v", f, r.Err)
		}
		b.WriteString(r.Stdout)
	}
	return b.String(), nil
}

func nullDevice() string {
	if os.PathSeparator == '\\' {
		return "NUL"
	}
	return "/dev/null"
}

// Fingerprint identifies the exact state of the working tree: HEAD plus every uncommitted change.
// Evidence and judge verdicts are bound to it so they go stale when code changes.
func Fingerprint(dir string) (string, error) {
	head, err := HeadSHA(dir)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	io.WriteString(h, head+"\n")
	diff, err := git(dir, "diff", "--no-color", "--no-ext-diff", "--binary", "HEAD")
	if err != nil {
		return "", err
	}
	io.WriteString(h, diff)
	un, err := Untracked(dir)
	if err != nil {
		return "", err
	}
	for _, f := range un {
		io.WriteString(h, "\x00untracked:"+f+"\x00")
		fh, err := os.Open(filepath.Join(dir, filepath.FromSlash(f)))
		if err != nil {
			return "", err
		}
		_, err = io.Copy(h, fh)
		fh.Close()
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// Dirty reports uncommitted changes (including untracked files).
func Dirty(dir string) (bool, error) {
	out, err := git(dir, "status", "--porcelain")
	return strings.TrimSpace(out) != "", err
}

// AheadBehind returns commits ahead/behind of the upstream, or ok=false without upstream.
func AheadBehind(dir string) (ahead, behind int, ok bool) {
	out, err := git(dir, "rev-list", "--left-right", "--count", "HEAD...@{u}")
	if err != nil {
		return 0, 0, false
	}
	if _, err := fmt.Sscanf(strings.TrimSpace(out), "%d\t%d", &ahead, &behind); err != nil {
		return 0, 0, false
	}
	return ahead, behind, true
}

// CheckoutBranch switches to branch, creating it from startRef if missing.
func CheckoutBranch(dir, branch, startRef string) error {
	if RefExists(dir, "refs/heads/"+branch) {
		_, err := git(dir, "checkout", branch)
		return err
	}
	_, err := git(dir, "checkout", "--no-track", "-b", branch, startRef)
	return err
}

func Push(dir, branch string) error {
	_, err := git(dir, "push", "-u", "origin", branch)
	return err
}

// CommitAll stages everything and commits; returns false if there was nothing to commit.
func CommitAll(dir, msg string) (bool, error) {
	dirty, err := Dirty(dir)
	if err != nil || !dirty {
		return false, err
	}
	if _, err := git(dir, "add", "-A"); err != nil {
		return false, err
	}
	_, err = git(dir, "commit", "-m", msg)
	return err == nil, err
}

// CommitsAhead counts commits in HEAD not in ref.
func CommitsAhead(dir, ref string) (int, error) {
	out, err := git(dir, "rev-list", "--count", ref+"..HEAD")
	if err != nil {
		return 0, err
	}
	var n int
	_, err = fmt.Sscanf(strings.TrimSpace(out), "%d", &n)
	return n, err
}

// OriginURL returns the configured URL of origin exactly as written in the repository config
// (url.<base>.insteadOf rewrites are not applied).
func OriginURL(dir string) (string, error) {
	out, err := git(dir, "config", "--get", "remote.origin.url")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// SameRef reports whether two refs resolve to the same commit.
func SameRef(dir, a, b string) bool {
	x, err1 := git(dir, "rev-parse", a)
	y, err2 := git(dir, "rev-parse", b)
	return err1 == nil && err2 == nil && strings.TrimSpace(x) == strings.TrimSpace(y)
}

// IsAncestor reports whether a is an ancestor of (or equal to) b.
func IsAncestor(dir, a, b string) bool {
	_, err := git(dir, "merge-base", "--is-ancestor", a, b)
	return err == nil
}
