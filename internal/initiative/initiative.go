// Package initiative models a unit of work that can span several projects:
// a verbatim requirement with acceptance criteria, a shared branch, evidence and verdicts.
package initiative

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/storo/ws/internal/manifest"
	"github.com/storo/ws/internal/run"
)

const (
	StatusOpen       = "open"
	StatusInProgress = "in-progress"
	StatusVerified   = "verified"
	StatusShipped    = "shipped"
	StatusApproved   = "approved" // verified and judged; exported for an isolated publish job
	StatusNeedsHuman = "needs-human"

	SourceHuman = "human"
	SourceFuzz  = "fuzz"
	SourceAgent = "agent"

	RequirementFile = "requirement.md"
	MetaFile        = "initiative.yaml"
)

var ValidStatuses = []string{StatusOpen, StatusInProgress, StatusVerified, StatusApproved, StatusShipped, StatusNeedsHuman}

// Accept is a deterministic acceptance command: it must exit 0 in the project before the
// gate opens. Fuzz findings get their reproduction here, so a fix is proven, not claimed.
type Accept struct {
	Project string            `yaml:"project" json:"project"`
	Run     string            `yaml:"run" json:"run"`
	Timeout string            `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Env     map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	// Server runs the command with the app started from the project's verify config.
	Server bool `yaml:"server,omitempty" json:"server,omitempty"`
}

type Initiative struct {
	ID        string   `yaml:"id" json:"id"`
	Title     string   `yaml:"title" json:"title"`
	Projects  []string `yaml:"projects" json:"projects"`
	Branch    string   `yaml:"branch" json:"branch"`
	Status    string   `yaml:"status" json:"status"`
	Source    string   `yaml:"source" json:"source"`
	Auto      bool     `yaml:"auto,omitempty" json:"auto"`
	DedupeKey string   `yaml:"dedupe_key,omitempty" json:"dedupe_key,omitempty"`
	Accept    []Accept `yaml:"accept,omitempty" json:"accept,omitempty"`
	// RequirementSHA locks requirement.md: set when the requirement is given at creation or by
	// a human with `ws initiative lock`. Any later change blocks judging and the gate.
	RequirementSHA string `yaml:"requirement_sha,omitempty" json:"requirement_sha,omitempty"`
	// Reopened counts human reopenings after needs-human. It is part of the spec, so a reopen
	// keeps the gate closed until a human commits it.
	Reopened int               `yaml:"reopened,omitempty" json:"reopened,omitempty"`
	Created  time.Time         `yaml:"created" json:"created"`
	PRs      map[string]string `yaml:"prs,omitempty" json:"prs,omitempty"`
	// SHAs are the approved commits pushed per project; Merge is each PR's merge state.
	SHAs  map[string]string `yaml:"shas,omitempty" json:"shas,omitempty"`
	Merge map[string]string `yaml:"merge,omitempty" json:"merge,omitempty"`
	// Evidence records, per project, whether its auto-merge was backed by runtime verification
	// as decided by the job that published it (not by the artifact).
	Evidence map[string]bool `yaml:"evidence,omitempty" json:"evidence,omitempty"`
	// Deps, Bases and Slugs freeze, at publish time, the identity of each PR: which repo, which
	// base branch and which PRs it waits for. --continue uses these, not the manifest of the day.
	Deps  map[string][]string `yaml:"deps,omitempty" json:"deps,omitempty"`
	Bases map[string]string   `yaml:"bases,omitempty" json:"bases,omitempty"`
	Slugs map[string]string   `yaml:"slugs,omitempty" json:"slugs,omitempty"`

	Dir string `yaml:"-" json:"-"`
}

func Root(m *manifest.Manifest) string { return filepath.Join(m.Root, "initiatives") }

func (i *Initiative) RequirementPath() string { return filepath.Join(i.Dir, RequirementFile) }
func (i *Initiative) EvidenceDir() string     { return filepath.Join(i.Dir, "evidence") }
func (i *Initiative) VerdictsDir() string     { return filepath.Join(i.Dir, "verdicts") }

// Requirement returns requirement.md verbatim.
func (i *Initiative) Requirement() (string, error) {
	b, err := os.ReadFile(i.RequirementPath())
	return string(b), err
}

var nonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

func Slug(s string) string {
	r := strings.NewReplacer("á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u", "ü", "u", "ñ", "n", "Á", "a", "É", "e", "Í", "i", "Ó", "o", "Ú", "u", "Ñ", "n")
	s = nonAlnum.ReplaceAllString(strings.ToLower(r.Replace(s)), "-")
	s = strings.Trim(s, "-")
	if len(s) > 48 {
		s = strings.Trim(s[:48], "-")
	}
	if s == "" {
		s = "iniciativa"
	}
	return s
}

type NewOptions struct {
	Title       string
	Projects    []string
	Requirement string // verbatim; empty creates a template to fill in
	Source      string
	Auto        bool
	DedupeKey   string
	Accept      []Accept
	// Commit records the spec in the meta-repo right away. Initiatives created from an agent
	// session are not committed: a human reviews and commits them before they can be judged.
	Commit bool
	Now    time.Time
}

func New(m *manifest.Manifest, o NewOptions) (*Initiative, error) {
	if strings.TrimSpace(o.Title) == "" {
		return nil, errors.New("la iniciativa necesita un título")
	}
	if len(o.Projects) == 0 {
		return nil, errors.New("la iniciativa necesita al menos un proyecto (--projects a,b)")
	}
	for _, p := range o.Projects {
		if _, ok := m.Project(p); !ok {
			return nil, fmt.Errorf("proyecto %q no existe en ws.yaml", p)
		}
	}
	if err := validateAccept(m, o.Projects, o.Accept); err != nil {
		return nil, err
	}
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	if o.Source == "" {
		o.Source = SourceHuman
	}
	base := o.Now.Format("20060102") + "-" + Slug(o.Title)
	id := base
	for n := 2; ; n++ {
		if _, err := os.Stat(filepath.Join(Root(m), id)); errors.Is(err, fs.ErrNotExist) {
			break
		}
		id = fmt.Sprintf("%s-%d", base, n)
	}
	in := &Initiative{
		ID: id, Title: o.Title, Projects: manifest.Union(o.Projects), Branch: "ws/" + id,
		Status: StatusOpen, Source: o.Source, Auto: o.Auto, DedupeKey: o.DedupeKey, Accept: o.Accept,
		Created: o.Now.UTC().Truncate(time.Second), Dir: filepath.Join(Root(m), id),
	}
	if err := os.MkdirAll(in.Dir, 0o755); err != nil {
		return nil, err
	}
	req := o.Requirement
	if strings.TrimSpace(req) == "" {
		req = fmt.Sprintf(`# %s

## Requerimiento (verbatim, tal como lo escribió quien lo pide)

TODO: pega aquí el requerimiento exacto. El juez ciego recibe este archivo tal cual.

## Criterios de aceptación

Cada criterio debe ser observable (un comando, una pantalla, un dato). El juez los verifica uno por uno.

- [ ] AC1: TODO
`, o.Title)
	}
	if err := os.WriteFile(in.RequirementPath(), []byte(req), 0o644); err != nil {
		return nil, err
	}
	if strings.TrimSpace(o.Requirement) != "" {
		if err := in.CheckFilled(); err != nil {
			return nil, err
		}
		in.RequirementSHA = sha(req)
	}
	if err := in.Save(); err != nil {
		return nil, err
	}
	// The spec is committed at birth: from then on, any change to the requirement, acceptance
	// commands, projects or lock shows up as uncommitted and closes the gate.
	if !o.Commit {
		return in, nil
	}
	return in, in.CommitSpec(m.Root, fmt.Sprintf("ws(%s): nueva iniciativa", in.ID))
}

func (i *Initiative) specPaths() []string {
	return []string{"initiatives/" + i.ID + "/" + MetaFile, "initiatives/" + i.ID + "/" + RequirementFile}
}

// CommitSpec commits initiative.yaml and requirement.md to the meta-repo.
func (i *Initiative) CommitSpec(root, msg string) error {
	paths := i.specPaths()
	add := run.Git(run.Opts{Dir: root}, append([]string{"add", "--"}, paths...)...)
	if !add.OK() {
		return fmt.Errorf("meta-repo: git add de la iniciativa: %s", strings.TrimSpace(add.Output))
	}
	if r := run.Git(run.Opts{Dir: root}, append([]string{"diff", "--cached", "--quiet", "--"}, paths...)...); r.ExitCode != 1 {
		return nil
	}
	c := run.Git(run.Opts{Dir: root}, append([]string{"commit", "-m", msg, "--"}, paths...)...)
	if !c.OK() {
		return fmt.Errorf("meta-repo: no se pudo commitear la iniciativa (%s): %s", i.ID, strings.TrimSpace(c.Output))
	}
	return nil
}

// spec is the part of an initiative that defines what is judged; status and PR URLs are not.
type spec struct {
	ID, Title, Branch, Source, DedupeKey, RequirementSHA string
	Projects                                             []string
	Accept                                               []Accept
	Auto                                                 bool
	Reopened                                             int
}

func (i *Initiative) spec() spec {
	return spec{i.ID, i.Title, i.Branch, i.Source, i.DedupeKey, i.RequirementSHA, i.Projects, i.Accept, i.Auto, i.Reopened}
}

// SpecCommitted proves that requirement.md and the spec fields of initiative.yaml are exactly
// what is committed in the meta-repo (HEAD). Editing them through any tool, or a reopen/lock
// a human has not committed, keeps the gate closed.
func (i *Initiative) SpecCommitted(root string) error {
	return i.SpecCommittedAt(root, "HEAD")
}

// SpecCommittedAt is SpecCommitted against any revision of the meta-repo (e.g. "@{u}").
func (i *Initiative) SpecCommittedAt(root, rev string) error {
	show := func(rel string) (string, bool) {
		r := run.Git(run.Opts{Dir: root}, "show", rev+":"+rel)
		return r.Stdout, r.OK()
	}
	paths := i.specPaths()
	committedReq, ok := show(paths[1])
	if !ok {
		return fmt.Errorf("%s no está commiteado en el meta-repo: commitéalo (git add/commit) tras revisarlo", paths[1])
	}
	req, err := i.Requirement()
	if err != nil {
		return err
	}
	if normalizeEOL(committedReq) != normalizeEOL(req) {
		return fmt.Errorf("%s difiere de lo commiteado en el meta-repo: el requerimiento no se reescribe sin que un humano lo revise y commitee", paths[1])
	}
	committedMeta, ok := show(paths[0])
	if !ok {
		return fmt.Errorf("%s no está commiteado en el meta-repo", paths[0])
	}
	var c Initiative
	if err := yaml.Unmarshal([]byte(committedMeta), &c); err != nil {
		return fmt.Errorf("%s commiteado es inválido: %w", paths[0], err)
	}
	if !reflect.DeepEqual(c.spec(), i.spec()) {
		return fmt.Errorf("%s difiere de lo commiteado (proyectos, criterios de aceptación, lock del requerimiento o reapertura): un humano debe revisarlo y commitearlo", paths[0])
	}
	return nil
}

func (i *Initiative) Save() error {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(i); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(i.Dir, MetaFile), buf.Bytes(), 0o644)
}

func Load(m *manifest.Manifest, id string) (*Initiative, error) {
	if id == "" || strings.ContainsAny(id, `/\`) || id == "." || id == ".." {
		return nil, fmt.Errorf("id de iniciativa inválido: %q", id)
	}
	return LoadAt(m, filepath.Join(Root(m), id), id)
}

// LoadAt reads and validates the initiative record stored in dir (which need not be under the
// meta-repo's initiatives directory, e.g. a record that travels in an artifact).
func LoadAt(m *manifest.Manifest, dir, id string) (*Initiative, error) {
	raw, err := os.ReadFile(filepath.Join(dir, MetaFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("no existe la iniciativa %q (ver `ws initiative list`)", id)
	}
	if err != nil {
		return nil, err
	}
	var in Initiative
	if err := yaml.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("%s/%s inválido: %w", id, MetaFile, err)
	}
	in.Dir = dir
	if in.ID != id {
		return nil, fmt.Errorf("%s/%s declara id %q", id, MetaFile, in.ID)
	}
	for _, p := range in.Projects {
		if _, ok := m.Project(p); !ok {
			return nil, fmt.Errorf("iniciativa %s referencia el proyecto %q, que no está en ws.yaml", id, p)
		}
	}
	if err := validateAccept(m, in.Projects, in.Accept); err != nil {
		return nil, fmt.Errorf("iniciativa %s: %w", id, err)
	}
	return &in, nil
}

func List(m *manifest.Manifest) ([]*Initiative, error) {
	entries, err := os.ReadDir(Root(m))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*Initiative
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(Root(m), e.Name(), MetaFile)); err != nil {
			continue
		}
		in, err := Load(m, e.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

// Scope returns the initiative projects plus every project that depends on them,
// in dependency order: what must be checked and verified before shipping.
func (i *Initiative) Scope(m *manifest.Manifest) []string {
	return m.TopoOrder(manifest.Union(i.Projects, m.Dependents(i.Projects)))
}

// PureDependents are the projects affected by the initiative that it does not change itself:
// they stay on their base branch. A project that depends on another changed one but is also in
// the initiative (a compatible change across two repos) is not a pure dependent.
func (i *Initiative) PureDependents(m *manifest.Manifest) []string {
	own := map[string]bool{}
	for _, n := range i.Projects {
		own[n] = true
	}
	var out []string
	for _, d := range m.Dependents(i.Projects) {
		if !own[d] {
			out = append(out, d)
		}
	}
	return out
}

// CheckFilled rejects untouched templates so a judge never reviews a TODO.
func (i *Initiative) CheckFilled() error {
	req, err := i.Requirement()
	if err != nil {
		return err
	}
	if strings.Contains(req, "TODO: pega aquí el requerimiento") || strings.Contains(req, "AC1: TODO") {
		return fmt.Errorf("%s todavía es la plantilla: escribe el requerimiento verbatim y criterios de aceptación", i.RequirementPath())
	}
	if strings.TrimSpace(req) == "" {
		return fmt.Errorf("%s está vacío", i.RequirementPath())
	}
	return nil
}

// Lock records the current requirement as the one the initiative will be judged against.
func (i *Initiative) Lock() error {
	if err := i.CheckFilled(); err != nil {
		return err
	}
	req, err := i.Requirement()
	if err != nil {
		return err
	}
	i.RequirementSHA = sha(req)
	return i.Save()
}

// CheckRequirement proves the requirement is filled, locked and unchanged since it was locked.
func (i *Initiative) CheckRequirement() error {
	if err := i.CheckFilled(); err != nil {
		return err
	}
	if i.RequirementSHA == "" {
		return fmt.Errorf("el requerimiento de %s no está fijado: un humano debe revisarlo y correr `ws initiative lock %s`", i.ID, i.ID)
	}
	req, err := i.Requirement()
	if err != nil {
		return err
	}
	if sha(req) != i.RequirementSHA {
		return fmt.Errorf("%s cambió desde que se fijó: el requerimiento verbatim no se reescribe. Si el cambio es del humano, que corra `ws initiative lock %s`", i.RequirementPath(), i.ID)
	}
	return nil
}

// normalizeEOL makes requirement comparisons and hashes independent of CRLF/LF, which git
// rewrites on Windows (core.autocrlf) on checkout.
func normalizeEOL(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

func sha(s string) string {
	h := sha256.Sum256([]byte(normalizeEOL(s)))
	return hex.EncodeToString(h[:])[:16]
}

func validateAccept(m *manifest.Manifest, projects []string, acc []Accept) error {
	in := map[string]bool{}
	for _, p := range projects {
		in[p] = true
	}
	for _, a := range acc {
		if _, ok := m.Project(a.Project); !ok {
			return fmt.Errorf("criterio de aceptación para el proyecto %q, que no existe", a.Project)
		}
		if !in[a.Project] {
			return fmt.Errorf("criterio de aceptación para %q, que no es un proyecto de la iniciativa", a.Project)
		}
		if strings.TrimSpace(a.Run) == "" {
			return fmt.Errorf("criterio de aceptación de %s sin comando", a.Project)
		}
		if a.Server {
			p, _ := m.Project(a.Project)
			if p.Verify == nil || p.Verify.Start == "" || p.Verify.BaseURL == "" {
				return fmt.Errorf("criterio de aceptación con server para %s requiere verify.start y verify.base_url", a.Project)
			}
		}
		if a.Timeout != "" {
			if _, err := time.ParseDuration(a.Timeout); err != nil {
				return fmt.Errorf("criterio de aceptación de %s: timeout inválido %q", a.Project, a.Timeout)
			}
		}
	}
	return nil
}

// RequirementHash identifies the exact requirement and acceptance commands a verdict was given for.
func (i *Initiative) RequirementHash() (string, error) {
	req, err := i.Requirement()
	if err != nil {
		return "", err
	}
	h := sha256.New()
	io.WriteString(h, normalizeEOL(req))
	for _, a := range i.Accept {
		io.WriteString(h, fmt.Sprintf("\x00%s\x00%s\x00%s\x00%v\x00%v", a.Project, a.Run, a.Timeout, a.Server, sortedEnv(a.Env)))
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// SpecHash covers the whole specification a verdict is given for: the requirement and the
// acceptance commands (RequirementHash) plus every spec field of initiative.yaml (projects,
// title, auto, source, branch, lock, reopen...). Any change to them after an evaluation makes
// its approval stale.
func (i *Initiative) SpecHash() (string, error) {
	req, err := i.RequirementHash()
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(i.spec())
	if err != nil {
		return "", err
	}
	h := sha256.New()
	io.WriteString(h, req)
	h.Write([]byte{0})
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

func sortedEnv(env map[string]string) []string {
	var out []string
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}
