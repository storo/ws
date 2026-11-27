// Package initiative models a unit of work that can span several projects:
// a verbatim requirement with acceptance criteria, a shared branch, evidence and verdicts.
package initiative

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/storo/ws/internal/manifest"
)

const (
	StatusOpen       = "open"
	StatusInProgress = "in-progress"
	StatusVerified   = "verified"
	StatusShipped    = "shipped"
	StatusNeedsHuman = "needs-human"

	SourceHuman = "human"
	SourceFuzz  = "fuzz"

	RequirementFile = "requirement.md"
	MetaFile        = "initiative.yaml"
)

var ValidStatuses = []string{StatusOpen, StatusInProgress, StatusVerified, StatusShipped, StatusNeedsHuman}

// Accept is a deterministic acceptance command: it must exit 0 in the project before the
// gate opens. Fuzz findings get their reproduction here, so a fix is proven, not claimed.
type Accept struct {
	Project string `yaml:"project" json:"project"`
	Run     string `yaml:"run" json:"run"`
	Timeout string `yaml:"timeout,omitempty" json:"timeout,omitempty"`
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
	RequirementSHA string            `yaml:"requirement_sha,omitempty" json:"requirement_sha,omitempty"`
	Created        time.Time         `yaml:"created" json:"created"`
	PRs            map[string]string `yaml:"prs,omitempty" json:"prs,omitempty"`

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
	Now         time.Time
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
	return in, in.Save()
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
	dir := filepath.Join(Root(m), id)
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

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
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
	io.WriteString(h, req)
	for _, a := range i.Accept {
		io.WriteString(h, "\x00"+a.Project+"\x00"+a.Run+"\x00"+a.Timeout)
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}
