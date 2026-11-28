// Package loop is the outer loop: fuzz after a release, turn failures into initiatives,
// let an implementer agent fix them, a blind judge review them, and the gate ship them.
package loop

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/storo/ws/internal/gitx"
	"github.com/storo/ws/internal/initiative"
	"github.com/storo/ws/internal/manifest"
	"github.com/storo/ws/internal/run"
	"github.com/storo/ws/internal/verify"
)

const defaultFuzzTimeout = 15 * time.Minute

type FuzzFinding struct {
	Project    string
	Target     string
	Command    string
	ExitCode   int
	Output     string
	Key        string
	Initiative *initiative.Initiative // nil when deduplicated
	Duplicate  string                 // id of the open initiative already tracking it
}

var signalRe = regexp.MustCompile(`(?i)(panic:|fatal error|--- FAIL|FAIL:|Error:|AssertionError|Traceback|failing input|Falsifiable|counterexample)`)
var noiseRe = regexp.MustCompile(`0x[0-9a-f]+|\d+(\.\d+)?(ms|s|µs|ns)\b|\b\d{2,}\b`)

// dedupeKey identifies a failure independent of timings, addresses and counters.
func dedupeKey(project, target, output string) string {
	sig := ""
	// A fuzzer can declare its own stable signature (WS_FINDING: <what failed>); it wins over
	// any heuristic, because the last lines of a fuzz run usually depend on the seed.
	for _, line := range strings.Split(output, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "WS_FINDING:"); ok {
			sig = strings.TrimSpace(rest)
			break
		}
	}
	for _, line := range strings.Split(output, "\n") {
		if sig != "" {
			break
		}
		if signalRe.MatchString(line) {
			sig = strings.TrimSpace(line)
			break
		}
	}
	if sig == "" {
		sig = strings.TrimSpace(run.Tail(output, 1))
	}
	sig = noiseRe.ReplaceAllString(sig, "#")
	h := sha256.Sum256([]byte(project + "\x00" + target + "\x00" + sig))
	return hex.EncodeToString(h[:])[:16]
}

// toolingFailureRe matches output of a command that failed before it could test anything
// (missing script or module, failed build, command not found); the pattern is deliberately narrow so that app failures mentioning files or errors are never discarded. Exit 1 alone cannot
// tell a finding from these: node and go both exit 1 for them.
var toolingFailureRe = regexp.MustCompile(`(?i)(\[build failed\]|\[setup failed\]|cannot find module|MODULE_NOT_FOUND|command not found|is not recognized as an internal or external command)`)

// fuzzerBroke reports an exit 1 that is the fuzzer's or its environment's failure, not the
// app's. UI fuzzers (server: true, the verify/fuzz.mjs convention) must declare their finding
// with a WS_FINDING line; any other command is a finding unless its output is a tooling failure.
func fuzzerBroke(f manifest.Fuzz, output string) bool {
	if f.Server {
		return !strings.Contains(output, "WS_FINDING:")
	}
	if strings.Contains(output, "WS_FINDING:") {
		return false
	}
	return toolingFailureRe.MatchString(output)
}

// Fuzz runs every fuzz target and opens one auto initiative per new failure.
func Fuzz(m *manifest.Manifest, only []string, out io.Writer) ([]FuzzFinding, error) {
	names := m.TopoOrder(m.Names())
	if len(only) > 0 {
		names = m.TopoOrder(only)
	}
	existing, err := initiative.List(m)
	if err != nil {
		return nil, err
	}
	// A failure is already tracked while its initiative is unfinished, and also after "shipped"
	// until every PR is actually merged: otherwise each run would open another fix PR while
	// auto-merge is still pending. A merged fix that fails again is a regression: new initiative.
	open := map[string]string{}
	for _, in := range existing {
		if in.DedupeKey == "" {
			continue
		}
		if in.Status != initiative.StatusShipped || !allMerged(m, in) {
			open[in.DedupeKey] = in.ID
		}
	}
	var findings []FuzzFinding
	var broken []error // fuzzers that broke: reported, but they never stop the others
	ran := 0
	for _, name := range names {
		p, _ := m.Project(name)
		if len(p.Fuzz) == 0 {
			continue
		}
		dir := m.Dir(p)
		if !gitx.IsRepo(dir) {
			broken = append(broken, fmt.Errorf("%s no está clonado (ws sync)", name))
			continue
		}
		for _, f := range p.Fuzz {
			ran++
			fmt.Fprintf(out, "· fuzz %s/%s: %s\n", name, f.Name, f.Run)
			timeout := run.ParseTimeout(f.Timeout, defaultFuzzTimeout)
			var r run.Result
			if f.Server {
				var err error
				if r, err = verify.RunWithApp(m, p, f.Run, nil, timeout); err != nil {
					broken = append(broken, fmt.Errorf("fuzz %s/%s: %w", name, f.Name, err))
					continue
				}
			} else {
				r = run.Shell(f.Run, run.Opts{Dir: dir, Timeout: timeout, AgentEnv: true, Env: map[string]string{"WS_PROJECT": name}})
			}
			if r.OK() {
				fmt.Fprintf(out, "  ✓ sin fallas\n")
				continue
			}
			// Only exit 1 is a finding about the app. Anything else (exit 2 by the verify/fuzz.mjs
			// convention, command not found, killed, timeout, spawn error) means the fuzzer
			// itself or its environment broke: no initiative, but the other fuzzers still run.
			if r.TimedOut || r.Err != nil || r.ExitCode == 0 || !f.IsFindingExit(r.ExitCode) || fuzzerBroke(f, r.Output) {
				broken = append(broken, fmt.Errorf("fuzz %s/%s: el fuzzer falló por un error propio o del entorno (exit %d, timeout=%v), no se abre iniciativa:\n%s", name, f.Name, r.ExitCode, r.TimedOut, run.Tail(r.Output, 20)))
				fmt.Fprintf(out, "  ! error del fuzzer (exit %d), sin iniciativa\n", r.ExitCode)
				continue
			}
			fd := FuzzFinding{Project: name, Target: f.Name, Command: f.Run, ExitCode: r.ExitCode, Output: r.Output}
			if r.TimedOut {
				fd.Output += "\n(timeout: el fuzzer excedió " + run.ParseTimeout(f.Timeout, defaultFuzzTimeout).String() + ")"
			}
			fd.Key = dedupeKey(name, f.Name, fd.Output)
			if id, ok := open[fd.Key]; ok {
				fd.Duplicate = id
				fmt.Fprintf(out, "  ✗ falla ya registrada en %s (sin iniciativa nueva mientras no esté mergeada)\n", id)
				findings = append(findings, fd)
				continue
			}
			in, err := initiative.New(m, initiative.NewOptions{
				Title:       fmt.Sprintf("fuzz %s %s", name, f.Name),
				Projects:    []string{name},
				Requirement: fuzzRequirement(p, f, fd),
				Source:      initiative.SourceFuzz,
				Auto:        true,
				Commit:      true,
				DedupeKey:   fd.Key,
				// The reproduction becomes a deterministic acceptance check: the gate re-runs it.
				Accept: []initiative.Accept{{Project: name, Run: f.Run, Timeout: f.Timeout, Server: f.Server, Env: reproEnv(fd.Output)}},
			})
			if err != nil {
				broken = append(broken, fmt.Errorf("fuzz %s/%s: no se pudo abrir la iniciativa: %w", name, f.Name, err))
				continue
			}
			open[fd.Key] = in.ID
			fd.Initiative = in
			fmt.Fprintf(out, "  ✗ falla → iniciativa %s\n", in.ID)
			findings = append(findings, fd)
		}
	}
	if ran == 0 {
		fmt.Fprintln(out, "(ningún proyecto declara fuzz en ws.yaml)")
	}
	return findings, errors.Join(broken...)
}

func fuzzRequirement(p *manifest.Project, f manifest.Fuzz, fd FuzzFinding) string {
	tail := run.Tail(fd.Output, 40)
	return fmt.Sprintf(`# fuzz: %[1]s/%[2]s encontró una falla

## Requerimiento (verbatim, generado por `+"`ws fuzz`"+`)

El fuzzer `+"`%[2]s`"+` del proyecto `+"`%[1]s`"+` terminó con exit %[4]d. Corregir la causa raíz del defecto (no el fuzzer, no el test).

Reproducción, desde `+"`%[3]s`"+`:

    %[5]s

Salida del fuzzer (final):

`+"```"+`
%[6]s
`+"```"+`

## Criterios de aceptación

- [ ] AC1: `+"`%[5]s`"+` termina con exit 0 en `+"`%[3]s`"+` (ws lo re-ejecuta como criterio de aceptación determinista antes de abrir el gate).
- [ ] AC2: existe un test de regresión determinista que ejercita el input que fallaba, falla sin el fix y pasa con él.
- [ ] AC3: `+"`ws check`"+` pasa para `+"`%[1]s`"+` y sus dependientes, sin desactivar reglas ni checks.
`, p.Name, f.Name, p.Path, fd.ExitCode, f.Run, tail)
}

// allMerged asks gh for the state of every PR of a shipped initiative. Unknown counts as not
// merged, so a failure is never duplicated just because gh is unavailable.
func allMerged(m *manifest.Manifest, in *initiative.Initiative) bool {
	if len(in.PRs) == 0 {
		return false
	}
	for name, url := range in.PRs {
		p, ok := m.Project(name)
		if !ok {
			return false
		}
		r := run.Exec(run.Opts{Dir: m.Dir(p), Timeout: time.Minute}, "gh", "pr", "view", url, "--json", "state", "--jq", ".state")
		if !r.OK() || strings.TrimSpace(r.Stdout) != "MERGED" {
			return false
		}
	}
	return true
}

// reproEnvRe lets a fuzzer pin its reproduction: a line `WS_REPRO_ENV: KEY=VALUE` (e.g. the
// random seed) is replayed in the acceptance check, so the gate re-runs the same failing case.
var reproEnvRe = regexp.MustCompile(`(?m)^WS_REPRO_ENV:\s*([A-Z][A-Z0-9_]*)=(\S*)\s*$`)

func reproEnv(output string) map[string]string {
	ms := reproEnvRe.FindAllStringSubmatch(output, -1)
	if len(ms) == 0 {
		return nil
	}
	env := map[string]string{}
	for _, mm := range ms {
		env[mm[1]] = mm[2]
	}
	return env
}
