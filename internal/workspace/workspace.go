// Package workspace implements cross-project operations: sync, status and affected detection.
package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/storo/ws/internal/run"
	"sort"
	"strings"

	"github.com/storo/ws/internal/gitx"
	"github.com/storo/ws/internal/manifest"
)

// Sync clones missing projects and fetches/fast-forwards existing ones.
func Sync(m *manifest.Manifest, only []string, out io.Writer) error {
	var failed []string
	for _, name := range selected(m, only) {
		p, _ := m.Project(name)
		dir := m.Dir(p)
		if !gitx.IsRepo(dir) {
			fmt.Fprintf(out, "→ %s: clonando %s\n", p.Name, p.Repo)
			if err := gitx.Clone(p.Repo, dir, p.Branch); err != nil {
				fmt.Fprintf(out, "✗ %s: %v\n", p.Name, err)
				failed = append(failed, p.Name)
			}
			continue
		}
		if origin, oerr := gitx.OriginURL(dir); oerr != nil || normRepo(origin) != normRepo(p.Repo) {
			fmt.Fprintf(out, "✗ %s: el origin del checkout (%s) no es el repo declarado en ws.yaml (%s); corrígelo con `git -C %s remote set-url origin %s`\n", p.Name, origin, p.Repo, dir, p.Repo)
			failed = append(failed, p.Name)
			continue
		}
		if err := gitx.Fetch(dir); err != nil {
			fmt.Fprintf(out, "✗ %s: fetch: %v\n", p.Name, err)
			failed = append(failed, p.Name)
			continue
		}
		dirty, err := gitx.Dirty(dir)
		if err != nil {
			fmt.Fprintf(out, "✗ %s: no se pudo leer el estado git: %v\n", p.Name, err)
			failed = append(failed, p.Name)
			continue
		}
		if dirty {
			fmt.Fprintf(out, "• %s: fetch ok (cambios locales, no se hace pull)\n", p.Name)
			continue
		}
		synced, err := gitx.PullFF(dir)
		if err != nil {
			fmt.Fprintf(out, "✗ %s: pull --ff-only: %v\n", p.Name, err)
			failed = append(failed, p.Name)
			continue
		}
		if !synced {
			fmt.Fprintf(out, "• %s: fetch ok, la rama actual no tiene upstream (nada que sincronizar)\n", p.Name)
			continue
		}
		fmt.Fprintf(out, "✓ %s: al día\n", p.Name)
	}
	if len(failed) > 0 {
		return fmt.Errorf("sync falló en: %s", strings.Join(failed, ", "))
	}
	return EnsureSetup(m, only, out)
}

var lockfiles = []string{"package.json", "go.mod", "pyproject.toml", "Pipfile", "Cargo.toml", "Gemfile", "composer.json", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "pnpm-lock.yaml", "bun.lockb", "go.sum", "Cargo.lock", "poetry.lock", "uv.lock", "Pipfile.lock", "requirements.txt", "Gemfile.lock", "composer.lock"}

// EnsureSetup runs each project's `setup` (e.g. `npm ci`) once per checkout and per setup
// command, so a fresh clone is usable by check, verify, fuzz and the loop and not only by ship's
// clean checkout. A marker inside .git records that it ran.
func EnsureSetup(m *manifest.Manifest, only []string, out io.Writer) error {
	var failed []string
	for _, name := range selected(m, only) {
		p, _ := m.Project(name)
		dir := m.Dir(p)
		if p.Setup == "" || !gitx.IsRepo(dir) {
			continue
		}
		// The marker covers the setup command AND the dependency lockfiles: when a sync pulls a
		// new lockfile, setup runs again instead of checking against stale dependencies.
		h := sha256.New()
		h.Write([]byte(p.Setup))
		for _, lock := range trackedLockfiles(dir) {
			if b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(lock))); err == nil {
				h.Write([]byte("\x00" + lock + "\x00"))
				h.Write(b)
			}
		}
		gd := run.Git(run.Opts{Dir: dir}, "rev-parse", "--absolute-git-dir")
		gitDir := strings.TrimSpace(gd.Stdout)
		if !gd.OK() || gitDir == "" {
			gitDir = filepath.Join(dir, ".git")
		}
		// One marker holding the fingerprint of the LAST SUCCESSFUL setup. Going lockfile A -> B -> A
		// must re-run setup for A: a marker per fingerprint would see A's old marker and skip it
		// while B's dependencies are the ones installed.
		fp := hex.EncodeToString(h.Sum(nil)[:8])
		marker := filepath.Join(gitDir, "ws-setup")
		if cur, err := os.ReadFile(marker); err == nil && strings.TrimSpace(string(cur)) == fp {
			continue
		}
		os.Remove(marker) // a setup that fails half way must not leave the previous fingerprint valid
		fmt.Fprintf(out, "· %s: setup (%s)\n", name, p.Setup)
		r := run.Shell(p.Setup, run.Opts{Dir: dir, ProjectEnv: true, Timeout: 30 * time.Minute, Env: map[string]string{"WS_PROJECT": name}})
		if !r.OK() {
			fmt.Fprintf(out, "✗ %s: setup falla:\n%s\n", name, run.Tail(r.Output, 20))
			failed = append(failed, name)
			continue
		}
		if err := os.WriteFile(marker, []byte(fp+"\n"), 0o644); err != nil {
			fmt.Fprintf(out, "• %s: no se pudo guardar la marca de setup (se repetirá): %v\n", name, err)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("setup falló en: %s", strings.Join(failed, ", "))
	}
	return nil
}

func selected(m *manifest.Manifest, only []string) []string {
	if len(only) == 0 {
		return m.TopoOrder(m.Names())
	}
	return m.TopoOrder(only)
}

// ValidateNames returns an error listing unknown project names.
func ValidateNames(m *manifest.Manifest, names []string) error {
	var bad []string
	for _, n := range names {
		if _, ok := m.Project(n); !ok {
			bad = append(bad, n)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("proyectos desconocidos: %s (disponibles: %s)", strings.Join(bad, ", "), strings.Join(m.Names(), ", "))
	}
	return nil
}

type ProjectStatus struct {
	Name    string `json:"name"`
	Cloned  bool   `json:"cloned"`
	Branch  string `json:"branch,omitempty"`
	Dirty   bool   `json:"dirty"`
	Ahead   int    `json:"ahead"`
	Behind  int    `json:"behind"`
	Tracked bool   `json:"has_upstream"`
	Error   string `json:"error,omitempty"`
}

func Status(m *manifest.Manifest) []ProjectStatus {
	var out []ProjectStatus
	for _, name := range m.TopoOrder(m.Names()) {
		p, _ := m.Project(name)
		dir := m.Dir(p)
		st := ProjectStatus{Name: name}
		if !gitx.IsRepo(dir) {
			out = append(out, st)
			continue
		}
		st.Cloned = true
		var err error
		if st.Branch, err = gitx.CurrentBranch(dir); err != nil {
			st.Error = err.Error()
		}
		if st.Dirty, err = gitx.Dirty(dir); err != nil {
			st.Error = err.Error()
		}
		st.Ahead, st.Behind, st.Tracked = gitx.AheadBehind(dir)
		out = append(out, st)
	}
	return out
}

type Affected struct {
	// Changed maps project -> repo-relative files changed vs its base branch.
	Changed map[string][]string `json:"changed"`
	// Dependents are projects not changed themselves but depending on a changed one.
	Dependents []string `json:"dependents"`
	// All = changed ∪ dependents (cloned or not), in dependency order.
	All []string `json:"all"`
	// Missing are declared projects that are not cloned (run `ws sync`).
	Missing []string `json:"missing,omitempty"`
	// Errors per project when git could not compute changes.
	Errors map[string]string `json:"errors,omitempty"`
}

// ComputeAffected detects changed projects (committed + uncommitted vs base) and their dependents.
func ComputeAffected(m *manifest.Manifest) *Affected {
	a := &Affected{Changed: map[string][]string{}, Errors: map[string]string{}}
	var changed []string
	for _, name := range m.Names() {
		p, _ := m.Project(name)
		dir := m.Dir(p)
		if !gitx.IsRepo(dir) {
			a.Missing = append(a.Missing, name)
			continue
		}
		base, err := gitx.BaseRef(dir, p.Branch)
		if err != nil {
			a.Errors[name] = err.Error()
			// Without a base we cannot prove the project is unchanged: treat it as changed.
			changed = append(changed, name)
			continue
		}
		files, err := gitx.ChangedFiles(dir, base)
		if err != nil {
			a.Errors[name] = err.Error()
			changed = append(changed, name)
			continue
		}
		if len(files) > 0 {
			a.Changed[name] = files
			changed = append(changed, name)
		}
	}
	sort.Strings(changed)
	isChanged := map[string]bool{}
	for _, c := range changed {
		isChanged[c] = true
	}
	for _, d := range m.Dependents(changed) {
		if !isChanged[d] {
			a.Dependents = append(a.Dependents, d)
		}
	}
	// Dependents that are not cloned stay in scope: checking them fails with "no clonado"
	// instead of silently passing (absence of evidence never counts as passing).
	a.All = m.TopoOrder(manifest.Union(changed, a.Dependents))
	if len(a.Errors) == 0 {
		a.Errors = nil
	}
	return a
}

var githubRepo = regexp.MustCompile(`^(?:https://(?:[^@/]+@)?github\.com/|git@github\.com:|ssh://git@github\.com/)([^/]+)/([^/]+?)(?:\.git)?/?$`)

// normRepo makes ssh and https spellings of the same GitHub repository compare equal.
func normRepo(repo string) string {
	repo = strings.TrimSpace(repo)
	if mm := githubRepo.FindStringSubmatch(repo); mm != nil {
		return "github:" + strings.ToLower(mm[1]+"/"+mm[2])
	}
	return strings.TrimSuffix(strings.TrimSuffix(repo, "/"), ".git")
}

// trackedLockfiles lists lockfiles anywhere in the checkout (web/package-lock.json too), sorted.
func trackedLockfiles(dir string) []string {
	known := map[string]bool{}
	for _, l := range lockfiles {
		known[l] = true
	}
	r := run.Git(run.Opts{Dir: dir}, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	var out []string
	for _, f := range strings.Split(r.Stdout, "\x00") {
		if f != "" && known[filepath.Base(f)] {
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}

// WithUpstream returns names plus everything they depend on (their checkout needs those built
// too: a check may read ../lib). Empty input stays empty, meaning "all projects".
func WithUpstream(m *manifest.Manifest, names []string) []string {
	if len(names) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, n := range append(append([]string{}, names...), m.Upstream(names)...) {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}
