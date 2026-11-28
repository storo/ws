// Package check runs the deterministic layers of the pyramid (rules, static) over projects.
package check

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/storo/ws/internal/gitx"
	"github.com/storo/ws/internal/initiative"
	"github.com/storo/ws/internal/manifest"
	"github.com/storo/ws/internal/rules"
	"github.com/storo/ws/internal/run"
	"github.com/storo/ws/internal/verify"
)

const defaultCheckTimeout = 20 * time.Minute

type Options struct {
	Projects []string // in dependency order
	Layers   []string // subset of rules, static; empty = both
	// Accept are an initiative's deterministic acceptance commands (run with the static layer).
	Accept []initiative.Accept
	// Dirs overrides where a project is checked (e.g. a clean worktree of the shipped commit).
	Dirs    map[string]string
	Verbose io.Writer
}

type CheckResult struct {
	Name       string `json:"name"`
	Layer      string `json:"layer"`
	Command    string `json:"command"`
	ExitCode   int    `json:"exit_code"`
	DurationMs int64  `json:"duration_ms"`
	TimedOut   bool   `json:"timed_out,omitempty"`
	Error      string `json:"error,omitempty"`
	OutputTail string `json:"output_tail,omitempty"`
	OK         bool   `json:"ok"`
}

type ProjectReport struct {
	Name       string            `json:"name"`
	Skipped    string            `json:"skipped,omitempty"`
	Violations []rules.Violation `json:"violations,omitempty"`
	RuleFiles  int               `json:"rule_files_scanned"`
	RuleError  string            `json:"rule_error,omitempty"`
	Checks     []CheckResult     `json:"checks"`
	OK         bool              `json:"ok"`
}

type Report struct {
	RuleSelfTest []string        `json:"rule_selftest_failures,omitempty"`
	RuleLoad     string          `json:"rule_load_error,omitempty"`
	Projects     []ProjectReport `json:"projects"`
	OK           bool            `json:"ok"`
}

func wants(layers []string, l string) bool {
	if len(layers) == 0 {
		return true
	}
	for _, x := range layers {
		if x == l {
			return true
		}
	}
	return false
}

// ValidateLayers rejects unknown layer names.
func ValidateLayers(layers []string) error {
	for _, l := range layers {
		if l != manifest.LayerRules && l != manifest.LayerStatic {
			return fmt.Errorf("capa %q inválida para check (usa rules o static; verify tiene su propio comando `ws verify`)", l)
		}
	}
	return nil
}

func RulesDir(m *manifest.Manifest) string { return filepath.Join(m.Root, "rules") }

// Run executes the requested layers. A project that is not cloned is a failure, not a skip:
// absence of evidence never counts as passing.
func Run(m *manifest.Manifest, o Options) *Report {
	rep := &Report{OK: true}
	var loaded []*rules.Rule
	if wants(o.Layers, manifest.LayerRules) {
		var err error
		loaded, err = rules.LoadAll(RulesDir(m))
		if err != nil {
			rep.RuleLoad = err.Error()
			rep.OK = false
		}
		for _, r := range loaded {
			if err := rules.TestFixtures(r, RulesDir(m)); err != nil {
				rep.RuleSelfTest = append(rep.RuleSelfTest, err.Error())
				rep.OK = false
			}
		}
	}
	for _, name := range o.Projects {
		p, ok := m.Project(name)
		if !ok {
			rep.Projects = append(rep.Projects, ProjectReport{Name: name, Skipped: "no existe en ws.yaml"})
			rep.OK = false
			continue
		}
		pr := ProjectReport{Name: name, OK: true, Checks: []CheckResult{}}
		dir := m.Dir(p)
		if d := o.Dirs[name]; d != "" {
			dir = d
		}
		if !gitx.IsRepo(dir) {
			pr.Skipped = "no clonado (corre `ws sync`)"
			pr.OK = false
			rep.Projects = append(rep.Projects, pr)
			rep.OK = false
			continue
		}
		if wants(o.Layers, manifest.LayerRules) && rep.RuleLoad == "" {
			if o.Verbose != nil {
				fmt.Fprintf(o.Verbose, "· %s: reglas\n", name)
			}
			res, err := rules.Scan(loaded, name, dir, nil)
			if err != nil {
				pr.RuleError = err.Error()
				pr.OK = false
			}
			pr.Violations = res.Violations
			pr.RuleFiles = res.Files
			if len(res.Violations) > 0 {
				pr.OK = false
			}
		}
		if wants(o.Layers, manifest.LayerStatic) {
			for _, c := range p.Checks {
				if o.Verbose != nil {
					fmt.Fprintf(o.Verbose, "· %s: %s (%s)\n", name, c.Name, c.Run)
				}
				r := run.Shell(c.Run, run.Opts{Dir: dir, Timeout: run.ParseTimeout(c.Timeout, defaultCheckTimeout), ProjectEnv: true, Env: map[string]string{"WS_PROJECT": name, "WS_ROOT": m.Root}})
				cr := CheckResult{Name: c.Name, Layer: c.Layer, Command: c.Run, ExitCode: r.ExitCode, DurationMs: r.Duration.Milliseconds(), TimedOut: r.TimedOut, OK: r.OK()}
				if r.Err != nil {
					cr.Error = r.Err.Error()
				}
				if !cr.OK {
					cr.OutputTail = run.Tail(r.Output, 60)
					pr.OK = false
				}
				pr.Checks = append(pr.Checks, cr)
			}
			for _, a := range o.Accept {
				if a.Project != name {
					continue
				}
				if o.Verbose != nil {
					fmt.Fprintf(o.Verbose, "· %s: aceptación (%s)\n", name, a.Run)
				}
				env := map[string]string{"WS_PROJECT": name, "WS_ROOT": m.Root}
				for k, v := range a.Env {
					env[k] = v
				}
				timeout := run.ParseTimeout(a.Timeout, defaultCheckTimeout)
				var r run.Result
				var startErr error
				if a.Server {
					r, startErr = verify.RunWithAppAt(m, p, dir, a.Run, env, timeout)
				} else {
					r = run.Shell(a.Run, run.Opts{Dir: dir, Timeout: timeout, ProjectEnv: true, Env: env})
				}
				cr := CheckResult{Name: "aceptación", Layer: "accept", Command: a.Run, ExitCode: r.ExitCode, DurationMs: r.Duration.Milliseconds(), TimedOut: r.TimedOut, OK: r.OK() && startErr == nil}
				if r.Err != nil {
					cr.Error = r.Err.Error()
				}
				if startErr != nil {
					cr.Error = startErr.Error()
					cr.ExitCode = -1
				}
				if !cr.OK {
					cr.OutputTail = run.Tail(r.Output, 60)
					pr.OK = false
				}
				pr.Checks = append(pr.Checks, cr)
			}
		}
		if !pr.OK {
			rep.OK = false
		}
		rep.Projects = append(rep.Projects, pr)
	}
	return rep
}

// Text renders a report for humans and agents. Failures carry the guidance needed to fix them.
func (r *Report) Text() string {
	var b strings.Builder
	if r.RuleLoad != "" {
		fmt.Fprintf(&b, "✗ reglas no cargan:\n%s\n\n", r.RuleLoad)
	}
	for _, f := range r.RuleSelfTest {
		fmt.Fprintf(&b, "✗ autotest de %s\n", f)
	}
	if len(r.RuleSelfTest) > 0 {
		b.WriteString("\n")
	}
	for _, p := range r.Projects {
		mark := "✓"
		if !p.OK {
			mark = "✗"
		}
		fmt.Fprintf(&b, "%s %s\n", mark, p.Name)
		if p.Skipped != "" {
			fmt.Fprintf(&b, "    ✗ %s\n", p.Skipped)
			continue
		}
		if p.RuleError != "" {
			fmt.Fprintf(&b, "    ✗ reglas: %s\n", p.RuleError)
		}
		if len(p.Violations) > 0 {
			fmt.Fprintf(&b, "    ✗ reglas: %d violación(es)\n", len(p.Violations))
			for _, v := range p.Violations {
				fmt.Fprintf(&b, "      %s\n", strings.ReplaceAll(v.String(), "\n", "\n      "))
			}
		}
		for _, c := range p.Checks {
			if c.OK {
				fmt.Fprintf(&b, "    ✓ %s (%dms)\n", c.Name, c.DurationMs)
				continue
			}
			why := fmt.Sprintf("exit %d", c.ExitCode)
			if c.Error != "" {
				why = c.Error
			}
			fmt.Fprintf(&b, "    ✗ %s: %s — `%s`\n", c.Name, why, c.Command)
			for _, line := range strings.Split(c.OutputTail, "\n") {
				fmt.Fprintf(&b, "        %s\n", line)
			}
		}
	}
	if len(r.Projects) == 0 && r.RuleLoad == "" && len(r.RuleSelfTest) == 0 {
		b.WriteString("(nada que revisar)\n")
	}
	if r.OK {
		b.WriteString("\nRESULTADO: OK\n")
	} else {
		b.WriteString("\nRESULTADO: FALLA — arregla la causa raíz; no desactives reglas ni checks.\n")
	}
	return b.String()
}
