package loop

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/storo/ws/internal/check"
	"github.com/storo/ws/internal/gate"
	"github.com/storo/ws/internal/gitx"
	"github.com/storo/ws/internal/initiative"
	"github.com/storo/ws/internal/judge"
	"github.com/storo/ws/internal/manifest"
	"github.com/storo/ws/internal/run"
	"github.com/storo/ws/internal/verify"
	"github.com/storo/ws/internal/workspace"
)

// maxFixAttempts bounds implementer retries when deterministic checks still fail,
// before spending a judge round.
const maxFixAttempts = 3

type Options struct {
	NoSync     bool
	NoFuzz     bool
	AutoMerge  bool
	DryRunShip bool
	// ExportDir exports approvals for an isolated publish job instead of pushing, so the job
	// running agents never holds the write token.
	ExportDir string
	Only      []string // initiative ids; empty = every auto initiative open/in-progress
}

type Outcome struct {
	ID     string
	Status string
	Detail string
}

// Run executes one pass of the outer loop.
func Run(m *manifest.Manifest, o Options, out io.Writer) ([]Outcome, error) {
	if strings.TrimSpace(m.Agent.Implement) == "" || strings.TrimSpace(m.Agent.Judge) == "" {
		return nil, errors.New("ws.yaml: agent.implement y agent.judge son obligatorios para `ws loop`")
	}
	// Fuzz the released state: projects go back to their base branch (clean) before syncing, and
	// the list is rebuilt after the sync so that projects cloned by it (a fresh CI checkout)
	// are fuzzed too. A project that cannot be put on its base branch (local changes, failed
	// checkout) is skipped with a warning: it must not stop the other fuzzers or the initiatives.
	fuzzTargets := func(announce bool) []string {
		var names []string
		for _, name := range m.Names() {
			p, _ := m.Project(name)
			dir := m.Dir(p)
			if len(p.Fuzz) == 0 || !gitx.IsRepo(dir) {
				continue
			}
			if dirty, err := gitx.Dirty(dir); err != nil {
				if announce {
					fmt.Fprintf(out, "! %s: se omite su fuzz, no se pudo leer el estado git: %v\n", name, err)
				}
				continue
			} else if dirty {
				if announce {
					fmt.Fprintf(out, "! %s: se omite su fuzz, tiene cambios locales (el fuzz post-release corre sobre la rama base limpia)\n", name)
				}
				continue
			}
			if err := gitx.CheckoutBranch(dir, p.Branch, p.Branch); err != nil {
				if announce {
					fmt.Fprintf(out, "! %s: se omite su fuzz: %v\n", name, err)
				}
				continue
			}
			names = append(names, name)
		}
		return names
	}
	if !o.NoFuzz {
		fuzzTargets(false) // put already-cloned projects on their base branch before syncing
	}
	if !o.NoSync {
		// A project that cannot be synced must not stop the others: an initiative that needs it
		// fails its own checks, the rest keep going.
		if err := workspace.Sync(m, nil, out); err != nil {
			fmt.Fprintf(out, "! sync con errores (el loop continúa; cada iniciativa se valida con lo que usa): %v\n", err)
		}
	}
	var fuzzNames []string
	if !o.NoFuzz {
		fuzzNames = fuzzTargets(true)
	}
	var fuzzErr error
	if !o.NoFuzz && len(fuzzNames) > 0 {
		// A broken fuzzer must not starve the initiatives already waiting: report it at the end.
		if _, err := Fuzz(m, fuzzNames, out); err != nil {
			fuzzErr = err
			fmt.Fprintf(out, "! fuzz con errores (el loop continúa): %v\n", err)
		}
	}
	all, err := initiative.List(m)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, id := range o.Only {
		want[id] = true
	}
	var outcomes []Outcome
	for _, in := range all {
		if len(want) > 0 && !want[in.ID] {
			continue
		}
		if len(want) == 0 && (!in.Auto || (in.Status != initiative.StatusOpen && in.Status != initiative.StatusInProgress)) {
			continue
		}
		// Only ws fuzz (this process) or a human who pushed the spec to the meta-repo upstream
		// decides what the loop implements and merges unattended: an initiative created and
		// committed locally (e.g. by an agent) is not enough.
		// Fuzz findings included: a finding is only a proposal until a human merges it.
		if err := in.SpecCommittedAt(m.Root, "@{u}"); err != nil {
			fmt.Fprintf(out, "• %s: se omite, la especificación no está en el upstream del meta-repo (un humano debe pushearla o mergear su PR): %v\n", in.ID, err)
			continue
		}
		fmt.Fprintf(out, "\n=== %s: %s ===\n", in.ID, in.Title)
		oc := process(m, in, o, out)
		outcomes = append(outcomes, oc)
		fmt.Fprintf(out, "→ %s: %s %s\n", oc.ID, oc.Status, oc.Detail)
	}
	if len(outcomes) == 0 {
		fmt.Fprintln(out, "(no hay iniciativas automáticas pendientes)")
	}
	if o.ExportDir != "" {
		// Records of every initiative (new fuzz findings, needs-human) travel to the publish job.
		if err := gate.ExportRecords(m, o.ExportDir); err != nil {
			return outcomes, err
		}
	}
	return outcomes, fuzzErr
}

func process(m *manifest.Manifest, in *initiative.Initiative, o Options, out io.Writer) Outcome {
	result := func(status, detail string) Outcome {
		in.Status = status
		if err := in.Save(); err != nil {
			detail += " (¡y no se pudo guardar el estado: " + err.Error() + "!)"
		}
		return Outcome{ID: in.ID, Status: status, Detail: detail}
	}
	if err := in.CheckRequirement(); err != nil {
		return result(initiative.StatusNeedsHuman, err.Error())
	}
	// Setup only for what this initiative touches, upstream included: an unrelated project with
	// a broken setup never blocks it.
	if err := workspace.EnsureSetup(m, workspace.WithUpstream(m, in.Scope(m)), out); err != nil {
		return result(in.Status, "setup falla, la iniciativa se reintenta en el próximo loop: "+err.Error())
	}
	if err := Start(m, in); err != nil {
		return result(initiative.StatusNeedsHuman, err.Error())
	}
	timeout := run.ParseTimeout(m.Agent.Timeout, 45*time.Minute)
	feedback, err := judge.LastDefects(in)
	if err != nil {
		return result(initiative.StatusNeedsHuman, "no se pudieron leer los defectos del último veredicto: "+err.Error())
	}
	for {
		fixed := false
		for attempt := 1; attempt <= maxFixAttempts; attempt++ {
			prompt := implementerPrompt(m, in, feedback)
			fmt.Fprintf(out, "· implementador (intento %d)\n", attempt)
			r := run.Shell(m.Agent.Implement, run.Opts{Dir: m.Root, Stdin: strings.NewReader(prompt), Timeout: timeout, Tee: out,
				AgentEnv: true, Env: map[string]string{"WS_ROLE": "implementer", "WS_INITIATIVE": in.ID}})
			if r.Err != nil || r.ExitCode != 0 {
				return result(initiative.StatusNeedsHuman, fmt.Sprintf("el agente implementador falló: exit %d %v", r.ExitCode, r.Err))
			}
			if err := commitScope(m, in, attempt); err != nil {
				return result(initiative.StatusNeedsHuman, err.Error())
			}
			problems := deterministic(m, in, out)
			if problems == "" {
				fixed = true
				break
			}
			fmt.Fprintf(out, "  ✗ checks deterministas fallan:\n    %s\n", strings.ReplaceAll(strings.TrimRight(problems, "\n"), "\n", "\n    "))
			feedback = "Los checks deterministas siguen fallando. Arregla la causa raíz:\n\n" + problems
		}
		if !fixed {
			return result(initiative.StatusNeedsHuman, fmt.Sprintf("checks/verify siguen fallando tras %d intentos", maxFixAttempts))
		}
		v, err := judge.Run(m, in, m.Agent.Judge, timeout, out)
		if err != nil {
			return result(initiative.StatusNeedsHuman, err.Error())
		}
		fmt.Fprintf(out, "  VERDICT: %s (%s)\n", v.Verdict, rel(m.Root, v.File))
		if v.Verdict == judge.PASS {
			break
		}
		if in.Status == initiative.StatusNeedsHuman {
			return Outcome{ID: in.ID, Status: in.Status, Detail: fmt.Sprintf("%d FAIL del juez: veredictos en %s", m.Agent.MaxJudgeRounds, rel(m.Root, in.VerdictsDir()))}
		}
		if feedback, err = judge.LastDefects(in); err != nil {
			return result(initiative.StatusNeedsHuman, "no se pudieron leer los defectos del último veredicto: "+err.Error())
		}
	}
	// A PASS verdict against a dirty tree is impossible here: commitScope ran before the packet.
	if err := gate.Ship(m, in, gate.ShipOptions{AutoMerge: o.AutoMerge, DryRun: o.DryRunShip, ExportDir: o.ExportDir, VerifiedAndJudgedInProcess: true}, out); err != nil {
		return result(initiative.StatusNeedsHuman, err.Error())
	}
	if o.DryRunShip {
		return Outcome{ID: in.ID, Status: in.Status, Detail: "gate abierto (dry-run, sin PRs)"}
	}
	if o.ExportDir != "" {
		return Outcome{ID: in.ID, Status: initiative.StatusApproved, Detail: "aprobada y exportada en " + o.ExportDir + " (ws publish)"}
	}
	return Outcome{ID: in.ID, Status: initiative.StatusShipped, Detail: fmt.Sprintf("PRs: %v", in.PRs)}
}

func rel(root, p string) string {
	r, err := filepath.Rel(root, p)
	if err != nil {
		return p
	}
	return filepath.ToSlash(r)
}

// Start checks out the initiative branch in every project it owns.
func Start(m *manifest.Manifest, in *initiative.Initiative) error {
	for _, name := range in.Projects {
		p, _ := m.Project(name)
		dir := m.Dir(p)
		if !gitx.IsRepo(dir) {
			return fmt.Errorf("%s no está clonado (ws sync)", name)
		}
		cur, err := gitx.CurrentBranch(dir)
		if err != nil {
			return err
		}
		if cur == in.Branch {
			continue
		}
		base, err := gitx.BaseRef(dir, p.Branch)
		if err != nil {
			return err
		}
		if err := gitx.CheckoutBranch(dir, in.Branch, base); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	// Dependents are verified against what will be merged: their clean base branch.
	for _, name := range in.PureDependents(m) {
		p, _ := m.Project(name)
		dir := m.Dir(p)
		if !gitx.IsRepo(dir) {
			continue // reported as "no clonado" by check/gate
		}
		cur, err := gitx.CurrentBranch(dir)
		if err != nil {
			return err
		}
		if cur == p.Branch {
			continue
		}
		if dirty, err := gitx.Dirty(dir); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		} else if dirty {
			return fmt.Errorf("%s (dependiente) está en %q con cambios locales: debe volver a %q para verificar la iniciativa", name, cur, p.Branch)
		}
		if err := gitx.CheckoutBranch(dir, p.Branch, p.Branch); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if in.Status == initiative.StatusOpen {
		in.Status = initiative.StatusInProgress
		return in.Save()
	}
	return nil
}

func commitScope(m *manifest.Manifest, in *initiative.Initiative, attempt int) error {
	for _, name := range in.Projects {
		p, _ := m.Project(name)
		if _, err := gitx.CommitAll(m.Dir(p), fmt.Sprintf("ws(%s): %s [intento %d]", in.ID, in.Title, attempt)); err != nil {
			return fmt.Errorf("%s: commit: %w", name, err)
		}
	}
	return nil
}

// deterministic runs the cheap layers (rules, static, runtime verify) and returns a
// failure description, or "" when everything passes.
func deterministic(m *manifest.Manifest, in *initiative.Initiative, out io.Writer) string {
	scope := in.Scope(m)
	// The implementer may have changed a lockfile: reinstall before checking against it.
	if err := workspace.EnsureSetup(m, workspace.WithUpstream(m, scope), out); err != nil {
		return "setup falla tras los cambios del implementador: " + err.Error()
	}
	rep := check.Run(m, check.Options{Projects: scope, Accept: in.Accept})
	if !rep.OK {
		return rep.Text()
	}
	evs, err := verify.Run(m, in, nil, out)
	if err != nil {
		return err.Error()
	}
	var b strings.Builder
	for _, ev := range evs {
		if !ev.OK {
			fmt.Fprintf(&b, "verify %s:\n  - %s\n", ev.Project, strings.Join(ev.Problems, "\n  - "))
		}
	}
	for _, name := range scope {
		p, _ := m.Project(name)
		if dirty, err := gitx.Dirty(m.Dir(p)); err != nil {
			fmt.Fprintf(&b, "%s: %v\n", name, err)
		} else if dirty {
			fmt.Fprintf(&b, "%s quedó con cambios sin commitear fuera del alcance de la iniciativa\n", name)
		}
	}
	return b.String()
}

func implementerPrompt(m *manifest.Manifest, in *initiative.Initiative, feedback string) string {
	var b strings.Builder
	guide, err := os.ReadFile(filepath.Join(m.Root, ".claude", "agents", "implementer.md"))
	if err == nil {
		b.WriteString(stripFrontMatter(string(guide)))
		b.WriteString("\n\n---\n\n")
	}
	fmt.Fprintf(&b, "Iniciativa: %s — %s\n", in.ID, in.Title)
	fmt.Fprintf(&b, "Requerimiento verbatim: %s\n", rel(m.Root, in.RequirementPath()))
	fmt.Fprintf(&b, "Proyectos (rama %s ya creada): %s\n", in.Branch, strings.Join(in.Projects, ", "))
	if deps := in.PureDependents(m); len(deps) > 0 {
		fmt.Fprintf(&b, "Dependientes que no debes romper: %s\n", strings.Join(deps, ", "))
	}
	fmt.Fprintf(&b, "\nAntes de terminar deben pasar: `ws check --initiative %s` y `ws verify %s`.\n", in.ID, in.ID)
	b.WriteString("No hagas commit ni push: ws commitea. No declares el trabajo como correcto: lo decide un juez independiente.\n")
	if strings.TrimSpace(feedback) != "" {
		b.WriteString("\nDefectos a corregir:\n\n")
		b.WriteString(feedback)
		b.WriteString("\n")
	}
	return b.String()
}

func stripFrontMatter(s string) string {
	if strings.HasPrefix(s, "---\n") {
		if i := strings.Index(s[4:], "\n---"); i >= 0 {
			return strings.TrimSpace(s[4+i+4:])
		}
	}
	return s
}
