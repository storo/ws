// Package rules is the deterministic layer of the pyramid: every correction made to an agent
// becomes a rule with fixtures that prove it fires, instead of another line of prose.
package rules

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/voidlab/ws/internal/run"
)

const (
	KindForbid   = "forbid"
	KindBoundary = "boundary"

	maxFileBytes = 2 << 20
)

type Rule struct {
	ID          string   `yaml:"id"`
	Kind        string   `yaml:"kind"`
	Description string   `yaml:"description,omitempty"`
	Projects    []string `yaml:"projects,omitempty"`
	Include     []string `yaml:"include"`
	Exclude     []string `yaml:"exclude,omitempty"`
	// Pattern (forbid): regexp searched in file contents, multi-line mode.
	Pattern string `yaml:"pattern,omitempty"`
	// Imports (boundary): regexps matched against import specifiers (and resolved relative paths).
	Imports []string `yaml:"imports,omitempty"`
	// Message must explain how to fix the root cause; it is what the agent reads.
	Message string `yaml:"message"`

	File      string           `yaml:"-"`
	pattern   *regexp.Regexp   `yaml:"-"`
	importRes []*regexp.Regexp `yaml:"-"`
}

type Violation struct {
	Rule    string `json:"rule"`
	Project string `json:"project,omitempty"`
	File    string `json:"file"`
	Line    int    `json:"line"`
	Col     int    `json:"col"`
	Match   string `json:"match"`
	Message string `json:"message"`
}

func (v Violation) String() string {
	loc := v.File
	if v.Project != "" {
		loc = v.Project + "/" + v.File
	}
	return fmt.Sprintf("%s:%d:%d [%s] %q\n    %s", loc, v.Line, v.Col, v.Rule, v.Match, strings.ReplaceAll(strings.TrimSpace(v.Message), "\n", "\n    "))
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// LoadAll loads every rules/<id>.yaml. Files in subdirectories (fixtures) are ignored.
func LoadAll(dir string) ([]*Rule, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*Rule
	var errs []string
	for _, e := range entries {
		if e.IsDir() || !(strings.HasSuffix(e.Name(), ".yaml") || strings.HasSuffix(e.Name(), ".yml")) {
			continue
		}
		r, err := LoadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		out = append(out, r)
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("reglas inválidas:\n  - %s", strings.Join(errs, "\n  - "))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func LoadFile(path string) (*Rule, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var r Rule
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	r.File = path
	if err := r.compile(); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	stem := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(path), ".yaml"), ".yml")
	if stem != r.ID {
		return nil, fmt.Errorf("%s: id %q debe coincidir con el nombre del archivo", filepath.Base(path), r.ID)
	}
	return &r, nil
}

func (r *Rule) compile() error {
	if !idRe.MatchString(r.ID) {
		return fmt.Errorf("id %q inválido (minúsculas, dígitos y guiones)", r.ID)
	}
	if strings.TrimSpace(r.Message) == "" {
		return fmt.Errorf("regla %s: message es obligatorio (explica cómo arreglar la causa raíz)", r.ID)
	}
	if len(r.Include) == 0 {
		return fmt.Errorf("regla %s: include necesita al menos un glob", r.ID)
	}
	for _, g := range append(append([]string{}, r.Include...), r.Exclude...) {
		if err := ValidateGlob(g); err != nil {
			return fmt.Errorf("regla %s: %w", r.ID, err)
		}
	}
	switch r.Kind {
	case KindForbid:
		if r.Pattern == "" || len(r.Imports) > 0 {
			return fmt.Errorf("regla %s: kind forbid requiere pattern (y no imports)", r.ID)
		}
		re, err := regexp.Compile("(?m)" + r.Pattern)
		if err != nil {
			return fmt.Errorf("regla %s: pattern inválido: %w", r.ID, err)
		}
		if re.MatchString("") {
			return fmt.Errorf("regla %s: pattern coincide con texto vacío", r.ID)
		}
		r.pattern = re
	case KindBoundary:
		if len(r.Imports) == 0 || r.Pattern != "" {
			return fmt.Errorf("regla %s: kind boundary requiere imports (y no pattern)", r.ID)
		}
		for _, s := range r.Imports {
			re, err := regexp.Compile(s)
			if err != nil {
				return fmt.Errorf("regla %s: imports %q inválido: %w", r.ID, s, err)
			}
			r.importRes = append(r.importRes, re)
		}
	default:
		return fmt.Errorf("regla %s: kind debe ser %q o %q", r.ID, KindForbid, KindBoundary)
	}
	return nil
}

// AppliesToProject reports whether the rule targets the project.
func (r *Rule) AppliesToProject(project string) bool {
	if len(r.Projects) == 0 {
		return true
	}
	for _, p := range r.Projects {
		if p == project {
			return true
		}
	}
	return false
}

// AppliesToFile reports whether a project-relative path is in scope.
func (r *Rule) AppliesToFile(rel string) bool {
	rel = filepath.ToSlash(rel)
	in := false
	for _, g := range r.Include {
		if GlobMatch(g, rel) {
			in = true
			break
		}
	}
	if !in {
		return false
	}
	for _, g := range r.Exclude {
		if GlobMatch(g, rel) {
			return false
		}
	}
	return true
}

// CheckContent applies the rule to one file's content. Caller must ensure scope.
func (r *Rule) CheckContent(rel, content string) []Violation {
	var out []Violation
	mk := func(off int, match string) Violation {
		line, col := lineCol(content, off)
		return Violation{Rule: r.ID, File: rel, Line: line, Col: col, Match: truncate(match, 120), Message: r.Message}
	}
	switch r.Kind {
	case KindForbid:
		for _, loc := range r.pattern.FindAllStringIndex(content, -1) {
			out = append(out, mk(loc[0], content[loc[0]:loc[1]]))
		}
	case KindBoundary:
		for _, imp := range ExtractImports(rel, content) {
			candidates := []string{imp.Spec}
			if resolved, ok := ResolveRelative(rel, imp.Spec); ok {
				candidates = append(candidates, resolved)
			}
			hit := false
			for _, re := range r.importRes {
				for _, c := range candidates {
					if re.MatchString(c) {
						hit = true
					}
				}
			}
			if hit {
				out = append(out, mk(imp.Offset, imp.Spec))
			}
		}
	}
	return out
}

func lineCol(s string, off int) (int, int) {
	line := 1 + strings.Count(s[:off], "\n")
	col := off - strings.LastIndex(s[:off], "\n")
	return line, col
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// ListFiles returns project-relative files: git-tracked plus untracked non-ignored when
// root is a git repo, otherwise a directory walk skipping well-known build folders.
func ListFiles(root string) ([]string, error) {
	if isGitTop(root) {
		r := run.Exec(run.Opts{Dir: root}, "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
		if r.OK() {
			var out []string
			for _, f := range strings.Split(r.Stdout, "\x00") {
				if f == "" {
					continue
				}
				if st, err := os.Stat(filepath.Join(root, filepath.FromSlash(f))); err == nil && st.Mode().IsRegular() {
					out = append(out, f)
				}
			}
			sort.Strings(out)
			return out, nil
		}
	}
	return walk(root)
}

func isGitTop(root string) bool {
	r := run.Exec(run.Opts{Dir: root}, "git", "rev-parse", "--show-toplevel")
	if !r.OK() {
		return false
	}
	a, _ := filepath.EvalSymlinks(strings.TrimSpace(r.Stdout))
	b, _ := filepath.EvalSymlinks(root)
	return a != "" && strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

var skipDirs = map[string]bool{".git": true, "node_modules": true, "vendor": true, "dist": true, "build": true, ".next": true, "out": true, "target": true, "coverage": true, ".venv": true, "__pycache__": true, ".turbo": true}

func walk(root string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != root && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || d.Name() == ".gitkeep" {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	sort.Strings(out)
	return out, err
}

// readText returns file content, or ok=false for binary/oversized files.
func readText(path string) (string, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	if st.Size() > maxFileBytes {
		return "", false, nil
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return "", false, err
	}
	head := b
	if len(head) > 8000 {
		head = head[:8000]
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return "", false, nil
	}
	return string(b), true, nil
}

type ScanResult struct {
	Violations []Violation
	Files      int // files evaluated by at least one rule
}

// Scan applies rules to the given project-relative files (or all files when files is nil).
func Scan(rules []*Rule, project, root string, files []string) (ScanResult, error) {
	var res ScanResult
	var applicable []*Rule
	for _, r := range rules {
		if r.AppliesToProject(project) {
			applicable = append(applicable, r)
		}
	}
	if len(applicable) == 0 {
		return res, nil
	}
	if files == nil {
		var err error
		if files, err = ListFiles(root); err != nil {
			return res, err
		}
	}
	for _, rel := range files {
		var scoped []*Rule
		for _, r := range applicable {
			if r.AppliesToFile(rel) {
				scoped = append(scoped, r)
			}
		}
		if len(scoped) == 0 {
			continue
		}
		content, ok, err := readText(filepath.Join(root, filepath.FromSlash(rel)))
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the working tree
		}
		if err != nil {
			return res, err
		}
		if !ok {
			continue
		}
		res.Files++
		for _, r := range scoped {
			for _, v := range r.CheckContent(rel, content) {
				v.Project = project
				res.Violations = append(res.Violations, v)
			}
		}
	}
	return res, nil
}

// FixtureDir returns rules/<id>/fixtures.
func FixtureDir(rulesDir, id string) string { return filepath.Join(rulesDir, id, "fixtures") }

// TestFixtures proves the rule works: every file in fixtures/bad must violate it and
// every file in fixtures/good must pass. Both sets are mandatory.
func TestFixtures(r *Rule, rulesDir string) error {
	base := FixtureDir(rulesDir, r.ID)
	var problems []string
	for _, kind := range []string{"bad", "good"} {
		dir := filepath.Join(base, kind)
		files, err := walk(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if len(files) == 0 {
			problems = append(problems, fmt.Sprintf("faltan fixtures en %s (al menos un archivo)", rel(rulesDir, dir)))
			continue
		}
		for _, f := range files {
			if !r.AppliesToFile(f) {
				problems = append(problems, fmt.Sprintf("%s/%s no está cubierto por include/exclude: la regla nunca lo evaluaría", kind, f))
				continue
			}
			content, ok, err := readText(filepath.Join(dir, filepath.FromSlash(f)))
			if err != nil {
				return err
			}
			if !ok {
				problems = append(problems, fmt.Sprintf("%s/%s es binario o muy grande", kind, f))
				continue
			}
			n := len(r.CheckContent(f, content))
			if kind == "bad" && n == 0 {
				problems = append(problems, fmt.Sprintf("bad/%s no produce violaciones: la regla no detecta el caso", f))
			}
			if kind == "good" && n > 0 {
				problems = append(problems, fmt.Sprintf("good/%s produce %d violación(es): falso positivo", f, n))
			}
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("regla %s:\n    - %s", r.ID, strings.Join(problems, "\n    - "))
	}
	return nil
}

func rel(base, p string) string {
	r, err := filepath.Rel(filepath.Dir(base), p)
	if err != nil {
		return p
	}
	return filepath.ToSlash(r)
}

// Scaffold creates rules/<id>.yaml and empty fixture folders. It refuses to overwrite.
func Scaffold(rulesDir string, r Rule) (string, error) {
	if err := r.compile(); err != nil {
		return "", err
	}
	path := filepath.Join(rulesDir, r.ID+".yaml")
	if _, err := os.Stat(path); err == nil {
		return "", fmt.Errorf("la regla %s ya existe (%s)", r.ID, path)
	}
	for _, k := range []string{"bad", "good"} {
		if err := os.MkdirAll(filepath.Join(FixtureDir(rulesDir, r.ID), k), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(FixtureDir(rulesDir, r.ID), k, ".gitkeep"), nil, 0o644); err != nil {
			return "", err
		}
	}
	out, err := yaml.Marshal(r)
	if err != nil {
		return "", err
	}
	header := "# Generada por `ws rule new`. Completa fixtures/bad y fixtures/good y corre `ws rule test`.\n"
	if err := os.WriteFile(path, append([]byte(header), out...), 0o644); err != nil {
		return "", err
	}
	return path, nil
}
