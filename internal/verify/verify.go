// Package verify is the runtime layer: it boots each project, drives it through its
// feature map and stores evidence bound to the exact code fingerprint that produced it.
package verify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/storo/ws/internal/gitx"
	"github.com/storo/ws/internal/initiative"
	"github.com/storo/ws/internal/manifest"
	"github.com/storo/ws/internal/run"
)

const (
	EvidenceFile       = "evidence.json"
	defaultReady       = 90 * time.Second
	defaultStepTimeout = 20 * time.Minute
)

type FileRef struct {
	Path   string `json:"path"` // relative to the project evidence dir
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type StepEvidence struct {
	Name       string    `json:"name"`
	Command    string    `json:"command"`
	ExitCode   int       `json:"exit_code"`
	DurationMs int64     `json:"duration_ms"`
	TimedOut   bool      `json:"timed_out,omitempty"`
	Error      string    `json:"error,omitempty"`
	OK         bool      `json:"ok"`
	Files      []FileRef `json:"files"`
}

type Evidence struct {
	Project     string         `json:"project"`
	Initiative  string         `json:"initiative"`
	Head        string         `json:"head"`
	Fingerprint string         `json:"fingerprint"`
	Created     time.Time      `json:"created"`
	Server      string         `json:"server,omitempty"`
	Steps       []StepEvidence `json:"steps"`
	OK          bool           `json:"ok"`
	Problems    []string       `json:"problems,omitempty"`
	// CleanCheckout marks evidence produced by `ws ship` from a fresh worktree of Head.
	CleanCheckout bool `json:"clean_checkout,omitempty"`
}

// Feature map: what a user can do, so agents verify behaviour from the user's point of view.
type FeatureMap struct {
	Features []Feature `yaml:"features" json:"features"`
}

type Feature struct {
	ID          string           `yaml:"id" json:"id"`
	Description string           `yaml:"description" json:"description"`
	Path        string           `yaml:"path" json:"path"`
	Steps       []map[string]any `yaml:"steps,omitempty" json:"steps,omitempty"`
}

func LoadFeatureMap(path string) (*FeatureMap, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var fm FeatureMap
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&fm); err != nil {
		return nil, fmt.Errorf("feature map %s inválido: %w", path, err)
	}
	ids := map[string]bool{}
	for _, f := range fm.Features {
		if f.ID == "" || f.Description == "" {
			return nil, fmt.Errorf("feature map %s: cada feature necesita id y description", path)
		}
		if ids[f.ID] {
			return nil, fmt.Errorf("feature map %s: id %q duplicado", path, f.ID)
		}
		ids[f.ID] = true
	}
	if len(fm.Features) == 0 {
		return nil, fmt.Errorf("feature map %s no tiene features", path)
	}
	return &fm, nil
}

// ProjectEvidenceDir is where the implementer's evidence lives; the gate only trusts this one.
func ProjectEvidenceDir(in *initiative.Initiative, project string) string {
	return filepath.Join(in.EvidenceDir(), project)
}

// runEvidenceDir isolates a judge's own verification run (WS_ROLE=judge) from the
// implementer's evidence, so the judge observes behaviour itself instead of reading claims.
func runEvidenceDir(m *manifest.Manifest, in *initiative.Initiative, project string) string {
	if os.Getenv("WS_ROLE") == "judge" {
		return filepath.Join(m.Root, ".ws", "judge-evidence", in.ID, project)
	}
	return ProjectEvidenceDir(in, project)
}

// Run verifies every project in scope that declares `verify`. Projects without verify are reported.
func Run(m *manifest.Manifest, in *initiative.Initiative, only []string, out io.Writer) ([]*Evidence, error) {
	scope := in.Scope(m)
	if len(only) > 0 {
		scope = m.TopoOrder(only)
	}
	var results []*Evidence
	for _, name := range scope {
		p, ok := m.Project(name)
		if !ok {
			return results, fmt.Errorf("proyecto %q no existe", name)
		}
		if p.Verify == nil {
			fmt.Fprintf(out, "• %s: sin verify en ws.yaml (sin verificación runtime)\n", name)
			continue
		}
		ev := runProject(m, in, p, out)
		results = append(results, ev)
		mark := "✓"
		if !ev.OK {
			mark = "✗"
		}
		fmt.Fprintf(out, "%s %s: evidencia en %s\n", mark, name, rel(m.Root, runEvidenceDir(m, in, name)))
		for _, pr := range ev.Problems {
			fmt.Fprintf(out, "    ✗ %s\n", pr)
		}
	}
	return results, nil
}

func rel(root, p string) string {
	r, err := filepath.Rel(root, p)
	if err != nil {
		return p
	}
	return filepath.ToSlash(r)
}

func runProject(m *manifest.Manifest, in *initiative.Initiative, p *manifest.Project, out io.Writer) *Evidence {
	return runProjectAt(m, in, p, m.Dir(p), runEvidenceDir(m, in, p.Name), false, out)
}

// RunAt verifies a project from another checkout of it (e.g. a clean worktree of the commit
// being shipped), writing throwaway evidence to evDir. Used for pass/fail, not as the record.
func RunAt(m *manifest.Manifest, in *initiative.Initiative, p *manifest.Project, dir, evDir string, out io.Writer) *Evidence {
	return runProjectAt(m, in, p, dir, evDir, false, out)
}

// RunClean verifies a clean worktree of a commit and records the evidence as such: it stays
// valid while the project's working tree is clean and at the same commit.
func RunClean(m *manifest.Manifest, in *initiative.Initiative, p *manifest.Project, dir, evDir string, out io.Writer) *Evidence {
	return runProjectAt(m, in, p, dir, evDir, true, out)
}

func runProjectAt(m *manifest.Manifest, in *initiative.Initiative, p *manifest.Project, dir, evDir string, clean bool, out io.Writer) *Evidence {
	ev := &Evidence{Project: p.Name, Initiative: in.ID, Created: time.Now().UTC(), Steps: []StepEvidence{}, CleanCheckout: clean}
	fail := func(format string, a ...any) {
		ev.Problems = append(ev.Problems, fmt.Sprintf(format, a...))
	}
	defer func() {
		ev.OK = len(ev.Problems) == 0
		if err := writeEvidence(evDir, ev); err != nil {
			ev.OK = false
			ev.Problems = append(ev.Problems, "no se pudo escribir evidence.json: "+err.Error())
		}
	}()
	if !gitx.IsRepo(dir) {
		fail("proyecto no clonado (ws sync)")
		return ev
	}
	var err error
	if ev.Head, err = gitx.HeadSHA(dir); err != nil {
		fail("%v", err)
		return ev
	}
	if ev.Fingerprint, err = gitx.Fingerprint(dir); err != nil {
		fail("%v", err)
		return ev
	}
	if err := os.RemoveAll(evDir); err != nil {
		fail("no se pudo limpiar evidencia previa: %v", err)
		return ev
	}
	if err := os.MkdirAll(evDir, 0o755); err != nil {
		fail("%v", err)
		return ev
	}
	v := p.Verify
	env := map[string]string{"WS_PROJECT": p.Name, "WS_INITIATIVE": in.ID, "WS_ROOT": m.Root, "WS_BASE_URL": v.BaseURL}
	for k, val := range v.Env {
		env[k] = val
	}
	if v.FeatureMap != "" {
		fm, err := LoadFeatureMap(filepath.Join(dir, filepath.FromSlash(v.FeatureMap)))
		if err != nil {
			fail("%v", err)
			return ev
		}
		fmJSON := filepath.Join(evDir, "feature-map.json")
		b, _ := json.MarshalIndent(fm, "", "  ")
		if err := os.WriteFile(fmJSON, b, 0o644); err != nil {
			fail("%v", err)
			return ev
		}
		env["WS_FEATURE_MAP"] = fmJSON
	}
	var srv *server
	if v.Start != "" {
		if v.ReadyURL != "" && responds(v.ReadyURL) {
			fail("otro proceso ya responde en %s antes de arrancar `%s`: la evidencia no vendría del código actual. Detén ese proceso y vuelve a verificar", v.ReadyURL, v.Start)
			return ev
		}
		var err error
		srv, err = startServer(v.Start, dir, env, filepath.Join(evDir, "server.log"))
		if err != nil {
			fail("no arrancó `%s`: %v", v.Start, err)
			return ev
		}
		ev.Server = v.Start
		defer srv.stop()
		if v.ReadyURL != "" {
			if err := srv.waitReady(v.ReadyURL, run.ParseTimeout(v.ReadyTimeout, defaultReady)); err != nil {
				fail("%v (ver server.log)", err)
				return ev
			}
		}
	}
	for _, s := range v.Steps {
		stepDir := filepath.Join(evDir, s.Name)
		if err := os.MkdirAll(stepDir, 0o755); err != nil {
			fail("%v", err)
			return ev
		}
		stepEnv := map[string]string{"WS_EVIDENCE_DIR": stepDir}
		for k, val := range env {
			stepEnv[k] = val
		}
		fmt.Fprintf(out, "· %s: verify %s (%s)\n", p.Name, s.Name, s.Run)
		r := run.Shell(s.Run, run.Opts{Dir: dir, Env: stepEnv, ProjectEnv: true, Timeout: run.ParseTimeout(s.Timeout, defaultStepTimeout)})
		if err := os.WriteFile(filepath.Join(stepDir, "output.log"), []byte(r.Output), 0o644); err != nil {
			fail("no se pudo escribir output.log de %s: %v", s.Name, err)
			return ev
		}
		se := StepEvidence{Name: s.Name, Command: s.Run, ExitCode: r.ExitCode, DurationMs: r.Duration.Milliseconds(), TimedOut: r.TimedOut, OK: r.OK()}
		if r.Err != nil {
			se.Error = r.Err.Error()
		}
		se.Files, err = hashFiles(evDir, stepDir)
		if err != nil {
			fail("%v", err)
		}
		if !se.OK {
			fail("step %s falló (exit %d): %s", s.Name, r.ExitCode, strings.ReplaceAll(run.Tail(r.Output, 15), "\n", "\n      "))
		}
		ev.Steps = append(ev.Steps, se)
	}
	if srv != nil && srv.exited() {
		fail("el servidor `%s` terminó durante la verificación (ver server.log): la evidencia no proviene de él", v.Start)
	}
	after, err := gitx.Fingerprint(dir)
	if err != nil {
		fail("%v", err)
	} else if after != ev.Fingerprint {
		fail("la verificación modificó el árbol del proyecto (fingerprint %s → %s): agrega esos archivos a .gitignore o escríbelos en $WS_EVIDENCE_DIR", ev.Fingerprint, after)
	}
	return ev
}

func hashFiles(base, dir string) ([]FileRef, error) {
	var out []FileRef
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() {
			return err
		}
		sum, n, err := hashFile(p)
		if err != nil {
			return err
		}
		r, _ := filepath.Rel(base, p)
		out = append(out, FileRef{Path: filepath.ToSlash(r), SHA256: sum, Bytes: n})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, err
}

func hashFile(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

func writeEvidence(dir string, ev *Evidence) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(ev, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, EvidenceFile), b, 0o644)
}

// Validate checks that stored evidence passed, matches the current code and was not tampered with.
func Validate(m *manifest.Manifest, in *initiative.Initiative, p *manifest.Project) error {
	evDir := ProjectEvidenceDir(in, p.Name)
	raw, err := os.ReadFile(filepath.Join(evDir, EvidenceFile))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("sin evidencia: corre `ws verify %s`", in.ID)
	}
	if err != nil {
		return err
	}
	var ev Evidence
	if err := json.Unmarshal(raw, &ev); err != nil {
		return fmt.Errorf("evidence.json corrupto: %w", err)
	}
	if !ev.OK {
		return fmt.Errorf("la última verificación falló: %s", strings.Join(ev.Problems, "; "))
	}
	if ev.Initiative != in.ID || ev.Project != p.Name {
		return errors.New("evidence.json pertenece a otra iniciativa/proyecto")
	}
	cur, err := gitx.Fingerprint(m.Dir(p))
	if err != nil {
		return err
	}
	if cur != ev.Fingerprint {
		// Evidence from a clean worktree is bound to the commit: valid while the working tree
		// is exactly that commit with nothing uncommitted.
		head, herr := gitx.HeadSHA(m.Dir(p))
		dirty, derr := gitx.Dirty(m.Dir(p))
		if !ev.CleanCheckout || herr != nil || derr != nil || dirty || head != ev.Head {
			return fmt.Errorf("evidencia obsoleta: el código cambió desde la verificación (%s ≠ %s); corre `ws verify %s`", ev.Fingerprint, cur, in.ID)
		}
	}
	if len(ev.Steps) != len(p.Verify.Steps) {
		return fmt.Errorf("la evidencia tiene %d steps y ws.yaml declara %d: vuelve a verificar", len(ev.Steps), len(p.Verify.Steps))
	}
	for i, s := range ev.Steps {
		if s.Name != p.Verify.Steps[i].Name || s.Command != p.Verify.Steps[i].Run {
			return fmt.Errorf("el step %q no coincide con ws.yaml: vuelve a verificar", s.Name)
		}
		if !s.OK {
			return fmt.Errorf("step %s falló", s.Name)
		}
		// evidence.json is checked against the disk, not trusted: the recorded file list must
		// match exactly what exists, include the step's output.log, and every hash must match.
		onDisk, err := hashFiles(evDir, filepath.Join(evDir, s.Name))
		if err != nil {
			return fmt.Errorf("no se pudo leer la evidencia del step %s: %v", s.Name, err)
		}
		recorded := map[string]FileRef{}
		for _, f := range s.Files {
			recorded[f.Path] = f
		}
		if _, ok := recorded[s.Name+"/output.log"]; !ok {
			return fmt.Errorf("evidence.json del step %s no registra output.log: evidencia alterada, vuelve a verificar", s.Name)
		}
		if len(onDisk) != len(recorded) {
			return fmt.Errorf("los archivos de evidencia del step %s no coinciden con evidence.json (%d en disco, %d registrados): vuelve a verificar", s.Name, len(onDisk), len(recorded))
		}
		for _, f := range onDisk {
			r, ok := recorded[f.Path]
			if !ok {
				return fmt.Errorf("el archivo de evidencia %s no está registrado en evidence.json", f.Path)
			}
			if r.SHA256 != f.SHA256 {
				return fmt.Errorf("el archivo de evidencia %s fue modificado después de la verificación", f.Path)
			}
		}
	}
	return nil
}

// RunWithApp runs a command with the project's app started from its verify config (used by
// UI fuzzers and their acceptance re-runs). The app must not be running already.
func RunWithApp(m *manifest.Manifest, p *manifest.Project, line string, extra map[string]string, timeout time.Duration) (run.Result, error) {
	return RunWithAppAt(m, p, m.Dir(p), line, extra, timeout)
}

// RunWithAppAt is RunWithApp from another checkout directory of the project.
func RunWithAppAt(m *manifest.Manifest, p *manifest.Project, dir, line string, extra map[string]string, timeout time.Duration) (run.Result, error) {
	v := p.Verify
	if v == nil || v.Start == "" || v.BaseURL == "" {
		return run.Result{}, fmt.Errorf("%s: se necesita verify.start y verify.base_url para levantar la app", p.Name)
	}
	tmp, err := os.MkdirTemp("", "ws-app-")
	if err != nil {
		return run.Result{}, err
	}
	defer os.RemoveAll(tmp)
	env := map[string]string{"WS_PROJECT": p.Name, "WS_ROOT": m.Root, "WS_BASE_URL": v.BaseURL, "WS_EVIDENCE_DIR": tmp}
	for k, val := range v.Env {
		env[k] = val
	}
	if v.FeatureMap != "" {
		fm, err := LoadFeatureMap(filepath.Join(dir, filepath.FromSlash(v.FeatureMap)))
		if err != nil {
			return run.Result{}, err
		}
		b, _ := json.Marshal(fm)
		fmJSON := filepath.Join(tmp, "feature-map.json")
		if err := os.WriteFile(fmJSON, b, 0o644); err != nil {
			return run.Result{}, err
		}
		env["WS_FEATURE_MAP"] = fmJSON
	}
	if v.ReadyURL != "" && responds(v.ReadyURL) {
		return run.Result{}, fmt.Errorf("otro proceso ya responde en %s: deténlo antes de correr contra la app", v.ReadyURL)
	}
	srv, err := startServer(v.Start, dir, env, filepath.Join(tmp, "server.log"))
	if err != nil {
		return run.Result{}, fmt.Errorf("no arrancó `%s`: %w", v.Start, err)
	}
	defer srv.stop()
	if v.ReadyURL != "" {
		if err := srv.waitReady(v.ReadyURL, run.ParseTimeout(v.ReadyTimeout, defaultReady)); err != nil {
			log, _ := os.ReadFile(filepath.Join(tmp, "server.log"))
			return run.Result{}, fmt.Errorf("%v\n%s", err, run.Tail(string(log), 20))
		}
	}
	for k, val := range extra {
		env[k] = val
	}
	r := run.Shell(line, run.Opts{Dir: dir, Env: env, ProjectEnv: true, Timeout: timeout})
	if srv.exited() {
		log, _ := os.ReadFile(filepath.Join(tmp, "server.log"))
		r.Output += "\n\nws: la app terminó durante la ejecución (server.log):\n" + run.Tail(string(log), 30)
		if r.ExitCode == 0 {
			r.ExitCode = 1
		}
	}
	return r, nil
}

type server struct {
	done chan error
	stop func()
}

// exited reports whether the server process already ended (without consuming the result).
func (s *server) exited() bool {
	select {
	case err := <-s.done:
		s.done <- err
		return true
	default:
		return false
	}
}

func responds(url string) bool {
	client := &http.Client{Timeout: 1500 * time.Millisecond, Transport: &http.Transport{Proxy: nil}}
	resp, err := client.Get(url)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}

func startServer(line, dir string, env map[string]string, logPath string) (*server, error) {
	logf, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	c := run.ShellCommand(context.Background(), line)
	c.Dir = dir
	c.Env = run.ProjectMergeEnv(env) // the app is code an agent may have written: no credentials
	c.Stdout = logf
	c.Stderr = logf
	run.Detach(c)
	if err := c.Start(); err != nil {
		logf.Close()
		return nil, err
	}
	s := &server{done: make(chan error, 1)}
	go func() { s.done <- c.Wait(); logf.Close() }()
	stopped := false
	s.stop = func() {
		if stopped {
			return
		}
		stopped = true
		run.KillTree(c)
		reaped := false
		select {
		case <-s.done:
			reaped = true
		case <-time.After(5 * time.Second):
		}
		// The shell may exit before its children (e.g. `go run` and the binary it built):
		// wait until the whole process group is gone so the port is free, then force it.
		deadline := time.Now().Add(5 * time.Second)
		for run.GroupAlive(c) && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if run.GroupAlive(c) {
			run.ForceKillTree(c)
			deadline = time.Now().Add(5 * time.Second)
			for run.GroupAlive(c) && time.Now().Before(deadline) {
				time.Sleep(50 * time.Millisecond)
			}
		}
		if !reaped {
			select {
			case <-s.done:
			case <-time.After(2 * time.Second):
			}
		}
	}
	return s, nil
}

func (s *server) waitReady(url string, timeout time.Duration) error {
	// Local readiness probes must never go through a corporate/agent proxy.
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-s.done:
			s.done <- err
			return fmt.Errorf("el servidor terminó antes de estar listo (%v)", err)
		default:
		}
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode < 400 {
				return nil
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("%s no respondió en %s", url, timeout)
}
