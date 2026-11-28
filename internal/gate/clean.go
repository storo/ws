package gate

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/storo/ws/internal/check"
	"github.com/storo/ws/internal/gitx"
	"github.com/storo/ws/internal/initiative"
	"github.com/storo/ws/internal/manifest"
	"github.com/storo/ws/internal/run"
	"github.com/storo/ws/internal/verify"
)

// Snapshot pins every project in an initiative's scope to the commit that will be verified,
// judged, pushed and merged. Ship captures it once at the start and uses only these SHAs.
type Snapshot map[string]string

// fullSet is everything that takes part in the checks: the scope (initiative projects and
// their dependents) plus the upstream projects they declare in depends_on, because checks
// routinely read `../lib`. Upstream projects are checked out but not themselves checked.
func fullSet(m *manifest.Manifest, in *initiative.Initiative) []string {
	scope := in.Scope(m)
	return m.TopoOrder(manifest.Union(scope, m.Upstream(scope)))
}

// TakeSnapshot records HEAD of every project of the full set (the initiative branch for its own
// projects, the base branch for dependents and upstream projects).
func TakeSnapshot(m *manifest.Manifest, in *initiative.Initiative) (Snapshot, error) {
	s := Snapshot{}
	for _, name := range fullSet(m, in) {
		p, _ := m.Project(name)
		sha, err := gitx.HeadSHA(m.Dir(p))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		s[name] = sha
	}
	return s, nil
}

// Unchanged proves no project moved since the snapshot (e.g. a commit landed during ship).
func (s Snapshot) Unchanged(m *manifest.Manifest) error {
	names := make([]string, 0, len(s))
	for n := range s {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		p, _ := m.Project(name)
		sha, err := gitx.HeadSHA(m.Dir(p))
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if dirty, err := gitx.Dirty(m.Dir(p)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		} else if dirty {
			return fmt.Errorf("%s quedó con cambios sin commitear durante ship (¿lo tocó el juez?): lo juzgado ya no es lo commiteado", name)
		}
		if sha != s[name] {
			return fmt.Errorf("%s avanzó de %s a %s durante ship: lo verificado ya no es lo que se pushearía; vuelve a correr ws ship", name, short(s[name]), short(sha))
		}
	}
	return nil
}

// metaSkip are workspace entries that are not shared configuration of the clean set.
var metaSkip = map[string]bool{".git": true, "projects": true, ".ws": true, "initiatives": true}

// CleanVerify rebuilds the whole scope in a temporary workspace with the same layout: every
// project in scope (the initiative's projects and their dependents) is a fresh worktree of its
// snapshot SHA at the same relative path, and the meta-repo configuration (ws.yaml, rules,
// verify, ...) is linked next to them, so `../lib` or `../../verify/web.mjs` resolve inside the
// clean set. There it runs each project's setup, then rules, static checks, acceptance commands
// and runtime verification. Files git ignores or excludes, or anything outside the commits,
// cannot make a change pass. With record=true the runtime evidence of the clean run becomes the
// initiative's recorded evidence (marked as produced from a clean checkout of the snapshot).
func CleanVerify(m *manifest.Manifest, in *initiative.Initiative, snap Snapshot, record bool, out io.Writer) []string {
	var problems []string
	add := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	tmp, err := os.MkdirTemp("", "ws-clean-")
	if err != nil {
		return []string{err.Error()}
	}
	var links []string
	var worktrees [][2]string // project dir, worktree path
	defer func() {
		for _, w := range worktrees {
			run.Git(run.Opts{Dir: w[0]}, "worktree", "remove", "--force", w[1])
		}
		for _, l := range links {
			if err := os.Remove(l); err != nil {
				// Never RemoveAll through a link we could not detach: it would delete the real config.
				fmt.Fprintf(out, "• no se pudo quitar el enlace %s; se deja %s sin borrar\n", l, tmp)
				return
			}
		}
		os.RemoveAll(tmp)
	}()

	entries, err := os.ReadDir(m.Root)
	if err != nil {
		return []string{err.Error()}
	}
	// Top-level directories that hold projects (a project may live at apps/app) are not linked
	// from the real workspace: its worktrees are created there instead.
	projectTop := map[string]bool{}
	for _, name := range m.Names() {
		pp, _ := m.Project(name)
		projectTop[strings.Split(filepath.ToSlash(filepath.Clean(pp.Path)), "/")[0]] = true
	}
	for _, e := range entries {
		if metaSkip[e.Name()] || projectTop[e.Name()] {
			continue
		}
		src, dst := filepath.Join(m.Root, e.Name()), filepath.Join(tmp, e.Name())
		if e.IsDir() {
			nested, err := copyMeta(src, dst)
			links = append(links, nested...)
			if err != nil {
				add("no se pudo preparar %s en el checkout limpio: %v", e.Name(), err)
			}
			continue
		}
		if e.Type().IsRegular() {
			if err := copyFile(src, dst); err != nil {
				add("no se pudo copiar %s al checkout limpio: %v", e.Name(), err)
			}
		}
	}
	all := m.TopoOrder(keys(snap))
	for _, name := range all { // metadata left by a crashed earlier run
		pp, _ := m.Project(name)
		run.Git(run.Opts{Dir: m.Dir(pp)}, "worktree", "prune")
	}
	scope := in.Scope(m) // what is checked; upstream projects are only present, not checked
	for _, name := range all {
		p, _ := m.Project(name)
		dst := filepath.Join(tmp, filepath.FromSlash(p.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			add("%s: %v", name, err)
			continue
		}
		if r := run.Git(run.Opts{Dir: m.Dir(p)}, "worktree", "add", "--detach", dst, snap[name]); !r.OK() {
			add("%s: no se pudo crear el checkout limpio de %s: %s", name, short(snap[name]), strings.TrimSpace(r.Output))
			continue
		}
		worktrees = append(worktrees, [2]string{m.Dir(p), dst})
	}
	if len(problems) > 0 {
		return problems
	}
	clean := *m
	clean.Root = tmp
	for _, name := range all {
		p, _ := clean.Project(name)
		if p.Setup == "" {
			continue
		}
		fmt.Fprintf(out, "· %s: setup en checkout limpio (%s)\n", name, p.Setup)
		r := run.Shell(p.Setup, run.Opts{Dir: clean.Dir(p), ProjectEnv: true, Timeout: 30 * time.Minute, Env: map[string]string{"WS_PROJECT": name, "WS_ROOT": tmp}})
		if !r.OK() {
			add("%s: setup `%s` falla en el checkout limpio:\n%s", name, p.Setup, indent(run.Tail(r.Output, 20)))
		}
	}
	if len(problems) > 0 {
		return problems
	}
	fmt.Fprintf(out, "· ship: reglas, checks y aceptación en checkout limpio de %s\n", strings.Join(scope, ", "))
	rep := check.Run(&clean, check.Options{Projects: scope, Accept: in.Accept})
	if !rep.OK {
		add("ws check en checkout limpio:\n%s", indent(rep.Text()))
	}
	for _, name := range scope {
		p, _ := clean.Project(name)
		if p.Verify == nil {
			continue
		}
		evDir := verify.ProjectEvidenceDir(in, name)
		if !record {
			if evDir, err = os.MkdirTemp("", "ws-clean-evidence-"); err != nil {
				add("%v", err)
				continue
			}
		}
		ev := verify.RunClean(&clean, in, p, clean.Dir(p), evDir, out)
		if !record {
			os.RemoveAll(evDir)
		}
		if !ev.OK {
			add("%s: verify en checkout limpio:\n      - %s", name, strings.Join(ev.Problems, "\n      - "))
		}
	}
	return problems
}

func keys(s Snapshot) []string {
	out := make([]string, 0, len(s))
	for k := range s {
		out = append(out, k)
	}
	return out
}

// linkDir exposes src at dst without copying (symlink; a directory junction on Windows,
// which needs no privileges). It falls back to a copy and reports whether dst is a link.
func linkDir(src, dst string) (bool, error) {
	if err := os.Symlink(src, dst); err == nil {
		return true, nil
	}
	if runtime.GOOS == "windows" {
		if err := exec.Command("cmd", "/c", "mklink", "/J", dst, src).Run(); err == nil {
			return true, nil
		}
	}
	return false, copyTree(src, dst)
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		return copyFile(p, target)
	})
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644)
}

// copyMeta copies a meta-repo directory into the clean workspace so that project code running there
// (setup, verify) cannot write through to the real configuration. Only dependency caches
// (node_modules, which holds symlinks and is large) are linked, never rules, verify scripts or
// initiative records. It returns the links it created, for cleanup.
func copyMeta(src, dst string) ([]string, error) {
	var links []string
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			if d.Name() == "node_modules" && rel != "." {
				linked, err := linkDir(p, target)
				if err != nil {
					return err
				}
				if linked {
					links = append(links, target)
				}
				return filepath.SkipDir
			}
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		return copyFile(p, target)
	})
	return links, err
}
