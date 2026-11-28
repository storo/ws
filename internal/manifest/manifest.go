// Package manifest loads and validates ws.yaml, the single source of truth of a workspace.
package manifest

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const FileName = "ws.yaml"

// Layers of the trust pyramid, cheapest first.
const (
	LayerRules  = "rules"  // codebase constraints enforced by ws rule engine
	LayerStatic = "static" // lint, types, compiler, unit tests
	LayerVerify = "verify" // runtime verification with evidence
)

var ValidLayers = []string{LayerRules, LayerStatic, LayerVerify}

// ProtectedConfig is the workspace configuration that defines quality: the manifest, the
// rules, the verifier, agent configuration and CI. Agents may not modify it, and the gate
// refuses to merge while any of it has uncommitted changes in the meta-repo.
var ProtectedConfig = []string{
	"/ws.yaml",
	"/rules/**",
	"/verify/**",
	"/.claude/**",
	"/.github/**",
	"/AGENTS.md",
	"/CLAUDE.md",
	"/.gitignore",
	"/.gitattributes",
}

type Manifest struct {
	Version    int       `yaml:"version"`
	Name       string    `yaml:"name"`
	BaseBranch string    `yaml:"base_branch,omitempty"`
	Agent      Agent     `yaml:"agent,omitempty"`
	Protected  []string  `yaml:"protected,omitempty"`
	Projects   []Project `yaml:"projects"`

	// Root is the absolute directory that contains ws.yaml. Not serialized.
	Root string `yaml:"-"`
}

type Agent struct {
	// Implement receives the implementer prompt on stdin and runs from the workspace root.
	Implement string `yaml:"implement,omitempty"`
	// Judge receives the blind judge packet on stdin and must print the verdict to stdout.
	Judge string `yaml:"judge,omitempty"`
	// MaxJudgeRounds caps judge cycles per initiative before escalating to a human.
	MaxJudgeRounds int `yaml:"max_judge_rounds,omitempty"`
	// Timeout per agent invocation (Go duration, e.g. "45m").
	Timeout string `yaml:"timeout,omitempty"`
}

type Project struct {
	Name      string   `yaml:"name"`
	Repo      string   `yaml:"repo"`
	Path      string   `yaml:"path,omitempty"`
	Branch    string   `yaml:"branch,omitempty"`
	Stack     string   `yaml:"stack,omitempty"`
	DependsOn []string `yaml:"depends_on,omitempty"`
	// Setup prepares a fresh checkout before checks run (e.g. `npm ci`). `ws ship` re-runs
	// rules, checks, acceptance and verify on a clean worktree of the exact commit it pushes.
	Setup  string  `yaml:"setup,omitempty"`
	Checks []Check `yaml:"checks,omitempty"`
	Verify *Verify `yaml:"verify,omitempty"`
	Fuzz   []Fuzz  `yaml:"fuzz,omitempty"`
}

type Check struct {
	Name    string `yaml:"name"`
	Layer   string `yaml:"layer,omitempty"`
	Run     string `yaml:"run"`
	Timeout string `yaml:"timeout,omitempty"`
}

type Verify struct {
	// Start launches the app in the background (optional for CLIs/libraries).
	Start        string            `yaml:"start,omitempty"`
	ReadyURL     string            `yaml:"ready_url,omitempty"`
	ReadyTimeout string            `yaml:"ready_timeout,omitempty"`
	BaseURL      string            `yaml:"base_url,omitempty"`
	FeatureMap   string            `yaml:"feature_map,omitempty"`
	Env          map[string]string `yaml:"env,omitempty"`
	Steps        []Check           `yaml:"steps"`
}

type Fuzz struct {
	Name    string `yaml:"name"`
	Run     string `yaml:"run"`
	Timeout string `yaml:"timeout,omitempty"`
	// Server starts the app with the project's verify config (start, ready_url, base_url,
	// feature_map) around the command, for fuzzers that drive the running app like a user.
	Server bool `yaml:"server,omitempty"`
	// FindingExits are the exit codes that mean "found a problem in the app" (e.g. [1], or [101]
	// for cargo test). There is no default: without this list a run is a finding only if it
	// prints a `WS_FINDING:` line. Any other non-zero exit is a failure of the fuzzer itself.
	FindingExits []int `yaml:"finding_exits,omitempty"`
}

// IsFinding classifies a fuzz run that exited non-zero. The contract is explicit, with no
// guessing from the output: the run is a finding only if it printed a `WS_FINDING:` line (and,
// for server fuzzers, exited 1 or a code in finding_exits), or if its exit code is listed in
// finding_exits. Any other non-zero exit is a failure of the fuzzer or its tooling.
func (f Fuzz) IsFinding(code int, output string) bool {
	if code == 0 {
		return false
	}
	listed := false
	for _, c := range f.FindingExits {
		if c == code {
			listed = true
		}
	}
	// Anchored at the start of a line: a crash that quotes the fuzzer's own source (a syntax error
	// echoing a `console.log("WS_FINDING: ...")` line) is a broken fuzzer, not a finding.
	declared := false
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(strings.TrimRight(line, "\r"), "WS_FINDING:") {
			declared = true
			break
		}
	}
	if f.Server {
		return declared && (code == 1 || listed)
	}
	return declared || listed
}

// Find walks up from dir until it finds ws.yaml.
func Find(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		candidate := filepath.Join(abs, FileName)
		if _, err := os.Stat(candidate); err == nil {
			return abs, nil
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return "", fmt.Errorf("no se encontró %s en %s ni en directorios padres (¿falta `ws init`?)", FileName, dir)
		}
		abs = parent
	}
}

// Load reads and validates the manifest located at root/ws.yaml.
func Load(root string) (*Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(root, FileName))
	if err != nil {
		return nil, err
	}
	var m Manifest
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s inválido: %w", FileName, err)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	m.Root = abs
	m.applyDefaults()
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// LoadFrom finds the workspace root from dir and loads it.
func LoadFrom(dir string) (*Manifest, error) {
	root, err := Find(dir)
	if err != nil {
		return nil, err
	}
	return Load(root)
}

func (m *Manifest) applyDefaults() {
	if m.BaseBranch == "" {
		m.BaseBranch = "main"
	}
	if m.Agent.MaxJudgeRounds == 0 {
		m.Agent.MaxJudgeRounds = 3
	}
	if m.Agent.Timeout == "" {
		m.Agent.Timeout = "45m"
	}
	for i := range m.Projects {
		p := &m.Projects[i]
		if p.Path == "" {
			p.Path = filepath.ToSlash(filepath.Join("projects", p.Name))
		}
		if p.Branch == "" {
			p.Branch = m.BaseBranch
		}
		for j := range p.Checks {
			if p.Checks[j].Layer == "" {
				p.Checks[j].Layer = LayerStatic
			}
		}
	}
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// Validate returns every problem found, not just the first one.
func (m *Manifest) Validate() error {
	var errs []string
	if m.Version != 1 {
		errs = append(errs, fmt.Sprintf("version debe ser 1 (es %d)", m.Version))
	}
	if strings.TrimSpace(m.Name) == "" {
		errs = append(errs, "name es obligatorio")
	}
	if _, err := time.ParseDuration(m.Agent.Timeout); err != nil {
		errs = append(errs, fmt.Sprintf("agent.timeout inválido: %q", m.Agent.Timeout))
	}
	if m.Agent.MaxJudgeRounds < 1 {
		errs = append(errs, "agent.max_judge_rounds debe ser >= 1")
	}
	seen := map[string]bool{}
	paths := map[string]string{}
	for _, p := range m.Projects {
		if !nameRe.MatchString(p.Name) {
			errs = append(errs, fmt.Sprintf("proyecto %q: nombre inválido (usa minúsculas, dígitos, . _ -)", p.Name))
		}
		if seen[p.Name] {
			errs = append(errs, fmt.Sprintf("proyecto %q duplicado", p.Name))
		}
		seen[p.Name] = true
		if strings.TrimSpace(p.Repo) == "" {
			errs = append(errs, fmt.Sprintf("proyecto %q: repo es obligatorio", p.Name))
		}
		clean := filepath.ToSlash(filepath.Clean(p.Path))
		if filepath.IsAbs(p.Path) || strings.HasPrefix(clean, "../") || clean == ".." || clean == "." {
			errs = append(errs, fmt.Sprintf("proyecto %q: path debe ser relativo y dentro del workspace", p.Name))
		}
		if other, ok := paths[clean]; ok {
			errs = append(errs, fmt.Sprintf("proyectos %q y %q comparten path %q", other, p.Name, clean))
		}
		paths[clean] = p.Name
		checkNames := map[string]bool{}
		for _, c := range p.Checks {
			if c.Name == "" || strings.TrimSpace(c.Run) == "" {
				errs = append(errs, fmt.Sprintf("proyecto %q: cada check necesita name y run", p.Name))
			}
			if checkNames[c.Name] {
				errs = append(errs, fmt.Sprintf("proyecto %q: check %q duplicado", p.Name, c.Name))
			}
			checkNames[c.Name] = true
			if c.Layer != LayerStatic {
				errs = append(errs, fmt.Sprintf("proyecto %q check %q: layer debe ser %q (rules y verify tienen su propia sección)", p.Name, c.Name, LayerStatic))
			}
			if c.Timeout != "" {
				if _, err := time.ParseDuration(c.Timeout); err != nil {
					errs = append(errs, fmt.Sprintf("proyecto %q check %q: timeout inválido", p.Name, c.Name))
				}
			}
		}
		if p.Verify != nil {
			if len(p.Verify.Steps) == 0 {
				errs = append(errs, fmt.Sprintf("proyecto %q: verify necesita al menos un step", p.Name))
			}
			if p.Verify.ReadyTimeout != "" {
				if _, err := time.ParseDuration(p.Verify.ReadyTimeout); err != nil {
					errs = append(errs, fmt.Sprintf("proyecto %q: verify.ready_timeout inválido", p.Name))
				}
			}
			if p.Verify.ReadyURL != "" && p.Verify.Start == "" {
				errs = append(errs, fmt.Sprintf("proyecto %q: verify.ready_url requiere verify.start", p.Name))
			}
			stepNames := map[string]bool{}
			for _, s := range p.Verify.Steps {
				if s.Name == "" || strings.TrimSpace(s.Run) == "" {
					errs = append(errs, fmt.Sprintf("proyecto %q: cada verify step necesita name y run", p.Name))
				}
				if s.Name != "" && !nameRe.MatchString(s.Name) {
					errs = append(errs, fmt.Sprintf("proyecto %q: verify step %q: nombre inválido (minúsculas, dígitos, . _ -; se usa como carpeta de evidencia)", p.Name, s.Name))
				}
				if stepNames[s.Name] {
					errs = append(errs, fmt.Sprintf("proyecto %q: verify step %q duplicado", p.Name, s.Name))
				}
				stepNames[s.Name] = true
			}
		}
		for _, f := range p.Fuzz {
			if f.Name == "" || strings.TrimSpace(f.Run) == "" {
				errs = append(errs, fmt.Sprintf("proyecto %q: cada fuzz necesita name y run", p.Name))
			}
			for _, c := range f.FindingExits {
				if c <= 0 || c > 255 {
					return fmt.Errorf("proyecto %q: fuzz %q: finding_exits debe tener códigos entre 1 y 255", p.Name, f.Name)
				}
			}
			if f.Server && (p.Verify == nil || p.Verify.Start == "" || p.Verify.BaseURL == "") {
				errs = append(errs, fmt.Sprintf("proyecto %q: fuzz %q con server: true requiere verify.start y verify.base_url", p.Name, f.Name))
			}
		}
	}
	for _, p := range m.Projects {
		for _, d := range p.DependsOn {
			if !seen[d] {
				errs = append(errs, fmt.Sprintf("proyecto %q depende de %q, que no existe", p.Name, d))
			}
			if d == p.Name {
				errs = append(errs, fmt.Sprintf("proyecto %q depende de sí mismo", p.Name))
			}
		}
	}
	if len(errs) == 0 {
		if cyc := m.findCycle(); cyc != nil {
			errs = append(errs, "ciclo de dependencias: "+strings.Join(cyc, " -> "))
		}
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return fmt.Errorf("%s inválido:\n  - %s", FileName, strings.Join(errs, "\n  - "))
	}
	return nil
}

// Project returns the project with the given name.
func (m *Manifest) Project(name string) (*Project, bool) {
	for i := range m.Projects {
		if m.Projects[i].Name == name {
			return &m.Projects[i], true
		}
	}
	return nil, false
}

// Dir returns the absolute directory of a project.
func (m *Manifest) Dir(p *Project) string {
	return filepath.Join(m.Root, filepath.FromSlash(p.Path))
}

// ProjectForPath returns the project that contains the absolute path, if any.
func (m *Manifest) ProjectForPath(abs string) (*Project, string, bool) {
	abs = filepath.Clean(abs)
	var best *Project
	bestRel := ""
	bestLen := -1
	for i := range m.Projects {
		dir := m.Dir(&m.Projects[i])
		rel, err := filepath.Rel(dir, abs)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if len(dir) > bestLen {
			best, bestRel, bestLen = &m.Projects[i], filepath.ToSlash(rel), len(dir)
		}
	}
	return best, bestRel, best != nil
}

// AppendProject adds a project to ws.yaml on disk preserving comments and formatting.
func AppendProject(root string, p Project) error {
	path := filepath.Join(root, FileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return err
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("%s no es un mapa YAML", FileName)
	}
	top := doc.Content[0]
	var seq *yaml.Node
	for i := 0; i+1 < len(top.Content); i += 2 {
		if top.Content[i].Value == "projects" {
			seq = top.Content[i+1]
		}
	}
	if seq == nil {
		top.Content = append(top.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: "projects"},
			&yaml.Node{Kind: yaml.SequenceNode})
		seq = top.Content[len(top.Content)-1]
	}
	if seq.Kind == yaml.ScalarNode && (seq.Tag == "!!null" || seq.Value == "" || seq.Value == "[]") {
		seq.Kind, seq.Tag, seq.Value, seq.Style = yaml.SequenceNode, "", "", 0
	}
	if seq.Kind != yaml.SequenceNode {
		return fmt.Errorf("projects en %s debe ser una lista", FileName)
	}
	seq.Style = 0
	var item yaml.Node
	if err := item.Encode(p); err != nil {
		return err
	}
	seq.Content = append(seq.Content, &item)
	var buf strings.Builder
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	// Validate the result before touching disk.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(buf.String()), 0o644); err != nil {
		return err
	}
	if err := func() error {
		var m Manifest
		dec := yaml.NewDecoder(strings.NewReader(buf.String()))
		dec.KnownFields(true)
		if err := dec.Decode(&m); err != nil {
			return err
		}
		m.Root = root
		m.applyDefaults()
		return m.Validate()
	}(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
