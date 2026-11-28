// Package workspace implements cross-project operations: sync, status and affected detection.
package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
		sum := sha256.Sum256([]byte(p.Setup))
		marker := filepath.Join(dir, ".git", "ws-setup-"+hex.EncodeToString(sum[:6]))
		if _, err := os.Stat(marker); err == nil {
			continue
		}
		fmt.Fprintf(out, "· %s: setup (%s)\n", name, p.Setup)
		r := run.Shell(p.Setup, run.Opts{Dir: dir, AgentEnv: true, Timeout: 30 * time.Minute, Env: map[string]string{"WS_PROJECT": name}})
		if !r.OK() {
			fmt.Fprintf(out, "✗ %s: setup falla:\n%s\n", name, run.Tail(r.Output, 20))
			failed = append(failed, name)
			continue
		}
		if err := os.WriteFile(marker, nil, 0o644); err != nil {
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
