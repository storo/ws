// Command ws orchestrates a multi-project workspace for coding agents, enforcing quality
// through a trust pyramid: codebase rules, static checks, runtime verification with evidence,
// a blind judge, and a merge gate. See docs/pyramid.md in a scaffolded workspace.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/storo/ws/internal/check"
	"github.com/storo/ws/internal/gate"
	"github.com/storo/ws/internal/gitx"
	"github.com/storo/ws/internal/hook"
	"github.com/storo/ws/internal/initiative"
	"github.com/storo/ws/internal/integrity"
	"github.com/storo/ws/internal/judge"
	"github.com/storo/ws/internal/loop"
	"github.com/storo/ws/internal/manifest"
	"github.com/storo/ws/internal/rules"
	"github.com/storo/ws/internal/run"
	"github.com/storo/ws/internal/scaffold"
	"github.com/storo/ws/internal/verify"
	"github.com/storo/ws/internal/workspace"
)

var version = "0.1.0"

// errFailed signals a command that ran but whose result is negative (exit 1, already reported).
var errFailed = errors.New("failed")

type usageError struct{ msg string }

func (u usageError) Error() string { return u.msg }

func usagef(format string, a ...any) error { return usageError{fmt.Sprintf(format, a...)} }

const usage = `ws — workspace multi-proyecto para agentes con pirámide de confianza

Uso: ws <comando> [args]

Workspace
  init [dir] [--name N]              crea un workspace (ws.yaml, hooks, agentes, CI)
  project add <name> --repo URL      agrega un proyecto (--stack, --branch, --path,
                                     --depends-on a,b, --check name=cmd ...)
  sync [proyectos...]                clona o actualiza projects/*
  status [--json]                    rama, cambios y ahead/behind por proyecto
  graph                              dependencias entre proyectos
  affected [--json]                  proyectos cambiados + dependientes

Pirámide
  check [--affected|--initiative ID|--project a,b] [--layer rules,static] [--json]
  rule new <id> --kind forbid|boundary --include G [--exclude G] [--projects a,b]
           (--pattern RE | --imports RE) --message M
  rule test                          prueba cada regla contra sus fixtures
  rule list
  verify <id> [--project a,b]        verificación runtime con evidencia

Iniciativas
  initiative new <título> --projects a,b [--requirement-file F] [--accept p=cmd] [--auto]
  initiative list [--json] | show <id> | start <id> | commit <id> [-m msg]
  initiative lock <id>               (humano) fija el requerimiento verbatim tras editarlo
  initiative reopen <id>             (humano) archiva veredictos de una iniciativa needs-human

Juez ciego, gate y ship
  judge packet <id> [--out F]        paquete ciego (requerimiento + diff + comandos)
  judge run <id>                     packet → agent.judge (WS_ROLE=judge) → record
  judge status <id>
  gate <id>                          ¿se puede mergear? (checks, evidencia, PASS)
  ship <id> [--auto-merge] [--dry-run] [--export DIR]
                                     (humano) fija SHAs, verifica un checkout limpio del alcance,
                                     juez nuevo; publica esos SHAs o exporta la aprobación
  publish <dir> [--auto-merge]       (job aislado con token) pushea SHAs aprobados y abre PRs;
                                     el auto-merge lo decide este job, no el artefacto
  publish --continue                 activa auto-merge de PRs cuyas dependencias ya se mergearon

Outer loop
  fuzz [proyectos...]                fuzzing; cada falla nueva abre una iniciativa auto
  loop [--auto-merge] [--export DIR] [--no-sync] [--no-fuzz] [--dry-run-ship] [--initiative ID]

Claude Code
  hook pre-tool | post-edit | stop   (configurados en .claude/settings.json)
  doctor                             revisa herramientas requeridas
  version
`

func main() {
	run.HardenProcess()
	os.Exit(runMain(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func runMain(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if args[0] == "hook" {
		return runHook(args[1:], stdin, stdout, stderr)
	}
	err := dispatch(args, stdin, stdout, stderr)
	var ue usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ue):
		fmt.Fprintf(stderr, "ws: %s\n(ver `ws help`)\n", ue.msg)
		return 2
	case errors.Is(err, errFailed):
		return 1
	default:
		fmt.Fprintf(stderr, "ws: %v\n", err)
		return 1
	}
}

func dispatch(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "version":
		fmt.Fprintln(stdout, "ws", version)
		return nil
	case "init":
		return cmdInit(rest, stdout)
	case "doctor":
		return cmdDoctor(stdout)
	}
	switch {
	case cmd == "ship" || cmd == "loop" || cmd == "publish":
		if err := refuseInAgent(cmd); err != nil {
			return err
		}
	}
	m, err := manifest.LoadFrom(".")
	if err != nil {
		return err
	}
	// Claims hidden from an interrupted judge come back before anything reads them.
	// A judge's own ws commands must not undo the hiding.
	if os.Getenv("WS_ROLE") != "judge" {
		if err := integrity.Restore(m.Root); err != nil {
			return err
		}
	}
	switch cmd {
	case "project":
		if len(rest) == 0 || rest[0] != "add" {
			return usagef("uso: ws project add <name> --repo URL")
		}
		return cmdProjectAdd(m, rest[1:], stdout)
	case "sync":
		if err := workspace.ValidateNames(m, rest); err != nil {
			return err
		}
		return workspace.Sync(m, rest, stdout)
	case "status":
		return cmdStatus(m, rest, stdout)
	case "graph":
		return cmdGraph(m, stdout)
	case "affected":
		return cmdAffected(m, rest, stdout)
	case "check":
		return cmdCheck(m, rest, stdout, stderr)
	case "rule":
		return cmdRule(m, rest, stdout)
	case "initiative":
		return cmdInitiative(m, rest, stdout)
	case "verify":
		return cmdVerify(m, rest, stdout)
	case "judge":
		return cmdJudge(m, rest, stdin, stdout, stderr)
	case "gate":
		return cmdGate(m, rest, stdout)
	case "ship":
		return cmdShip(m, rest, stdout)
	case "fuzz":
		return cmdFuzz(m, rest, stdout)
	case "loop":
		return cmdLoop(m, rest, stdout)
	case "publish":
		return cmdPublish(m, rest, stdout)
	}
	return usagef("comando desconocido %q", cmd)
}

// multi is a repeatable string flag that also accepts comma-separated values.
type multi []string

func (s *multi) String() string { return strings.Join(*s, ",") }
func (s *multi) Set(v string) error {
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			*s = append(*s, p)
		}
	}
	return nil
}

// repeat is a repeatable flag that keeps each value whole (commands may contain commas).
type repeat []string

func (s *repeat) String() string     { return strings.Join(*s, ";") }
func (s *repeat) Set(v string) error { *s = append(*s, v); return nil }

// parse lets flags appear before or after positional arguments.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, a)
			continue
		}
		name := strings.TrimLeft(a, "-")
		if j := strings.Index(name, "="); j >= 0 {
			flags = append(flags, a)
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			return nil, usagef("flag desconocida %s", a)
		}
		flags = append(flags, a)
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			continue
		}
		if i+1 >= len(args) {
			return nil, usagef("la flag %s necesita un valor", a)
		}
		flags = append(flags, args[i+1])
		i++
	}
	if err := fs.Parse(flags); err != nil {
		return nil, usagef("%v", err)
	}
	return pos, nil
}

func cmdInit(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	name := fs.String("name", "", "nombre del workspace")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	dir := "."
	if len(pos) > 1 {
		return usagef("uso: ws init [dir] [--name N]")
	}
	if len(pos) == 1 {
		dir = pos[0]
	}
	abs, err := absPath(dir)
	if err != nil {
		return err
	}
	return scaffold.Init(abs, *name, out)
}

func absPath(p string) (string, error) {
	if p == "" {
		p = "."
	}
	return filepath.Abs(p)
}

func cmdProjectAdd(m *manifest.Manifest, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("project add", flag.ContinueOnError)
	repo := fs.String("repo", "", "")
	path := fs.String("path", "", "")
	branch := fs.String("branch", "", "")
	stack := fs.String("stack", "", "")
	var deps multi
	var checks repeat
	fs.Var(&deps, "depends-on", "")
	fs.Var(&checks, "check", "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || *repo == "" {
		return usagef("uso: ws project add <name> --repo URL [--stack s] [--depends-on a,b] [--check name=cmd]")
	}
	if _, exists := m.Project(pos[0]); exists {
		return fmt.Errorf("el proyecto %q ya existe", pos[0])
	}
	p := manifest.Project{Name: pos[0], Repo: *repo, Path: *path, Branch: *branch, Stack: *stack, DependsOn: deps}
	for _, c := range checks {
		name, cmdline, ok := strings.Cut(c, "=")
		if !ok || strings.TrimSpace(name) == "" || strings.TrimSpace(cmdline) == "" {
			return usagef("--check espera name=comando (recibido %q)", c)
		}
		p.Checks = append(p.Checks, manifest.Check{Name: strings.TrimSpace(name), Run: strings.TrimSpace(cmdline)})
	}
	if err := manifest.AppendProject(m.Root, p); err != nil {
		return err
	}
	fmt.Fprintf(out, "✓ proyecto %s agregado a ws.yaml (corre `ws sync %s`)\n", p.Name, p.Name)
	return nil
}

func printJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func cmdStatus(m *manifest.Manifest, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	st := workspace.Status(m)
	if *asJSON {
		return printJSON(out, st)
	}
	if len(st) == 0 {
		fmt.Fprintln(out, "(sin proyectos; usa `ws project add`)")
	}
	for _, s := range st {
		if !s.Cloned {
			fmt.Fprintf(out, "%-20s no clonado (ws sync)\n", s.Name)
			continue
		}
		flags := []string{}
		if s.Dirty {
			flags = append(flags, "cambios locales")
		}
		if s.Tracked && (s.Ahead > 0 || s.Behind > 0) {
			flags = append(flags, fmt.Sprintf("↑%d ↓%d", s.Ahead, s.Behind))
		}
		if !s.Tracked {
			flags = append(flags, "sin upstream")
		}
		if s.Error != "" {
			flags = append(flags, "error: "+s.Error)
		}
		fmt.Fprintf(out, "%-20s %-30s %s\n", s.Name, s.Branch, strings.Join(flags, ", "))
	}
	return nil
}

func cmdGraph(m *manifest.Manifest, out io.Writer) error {
	if len(m.Projects) == 0 {
		fmt.Fprintln(out, "(sin proyectos)")
		return nil
	}
	for _, n := range m.TopoOrder(m.Names()) {
		p, _ := m.Project(n)
		deps := "—"
		if len(p.DependsOn) > 0 {
			deps = strings.Join(p.DependsOn, ", ")
		}
		dependents := m.Dependents([]string{n})
		rev := "—"
		if len(dependents) > 0 {
			rev = strings.Join(dependents, ", ")
		}
		fmt.Fprintf(out, "%s\n    depende de: %s\n    afecta a:   %s\n", n, deps, rev)
	}
	return nil
}

func cmdAffected(m *manifest.Manifest, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("affected", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	a := workspace.ComputeAffected(m)
	if *asJSON {
		return printJSON(out, a)
	}
	if len(a.All) == 0 {
		fmt.Fprintln(out, "(ningún proyecto con cambios respecto a su rama base)")
	}
	missing := map[string]bool{}
	for _, n := range a.Missing {
		missing[n] = true
	}
	inScope := map[string]bool{}
	for _, n := range a.All {
		inScope[n] = true
		switch {
		case a.Changed[n] != nil:
			fmt.Fprintf(out, "%s (cambiado, %d archivo(s))\n", n, len(a.Changed[n]))
		case a.Errors[n] != "":
			fmt.Fprintf(out, "%s (sin base para comparar: %s)\n", n, a.Errors[n])
		case missing[n]:
			fmt.Fprintf(out, "%s (dependiente, NO CLONADO: `ws check --affected` fallará hasta `ws sync %s`)\n", n, n)
		default:
			fmt.Fprintf(out, "%s (dependiente)\n", n)
		}
	}
	for _, n := range a.Missing {
		if !inScope[n] {
			fmt.Fprintf(out, "%s (no clonado; sus cambios no se pueden detectar)\n", n)
		}
	}
	return nil
}

func cmdCheck(m *manifest.Manifest, args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	affected := fs.Bool("affected", false, "")
	ini := fs.String("initiative", "", "")
	asJSON := fs.Bool("json", false, "")
	verbose := fs.Bool("v", false, "")
	var projects, layers multi
	fs.Var(&projects, "project", "")
	fs.Var(&layers, "layer", "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usagef("check no recibe argumentos posicionales (¿quisiste --project %s?)", strings.Join(pos, ","))
	}
	modes := 0
	for _, b := range []bool{*affected, *ini != "", len(projects) > 0} {
		if b {
			modes++
		}
	}
	if modes > 1 {
		return usagef("usa solo uno de --affected, --initiative, --project")
	}
	if err := check.ValidateLayers(layers); err != nil {
		return usagef("%v", err)
	}
	var scope []string
	var accept []initiative.Accept
	switch {
	case *affected:
		a := workspace.ComputeAffected(m)
		scope = a.All
		for n, e := range a.Errors {
			fmt.Fprintf(stderr, "ws: %s: %s (se revisa igual)\n", n, e)
		}
	case *ini != "":
		in, err := initiative.Load(m, *ini)
		if err != nil {
			return err
		}
		scope = in.Scope(m)
		accept = in.Accept
	case len(projects) > 0:
		if err := workspace.ValidateNames(m, projects); err != nil {
			return err
		}
		scope = m.TopoOrder(projects)
	default:
		scope = m.TopoOrder(m.Names())
	}
	// Setup only for the projects being checked: another team's broken setup must not block this one.
	if err := workspace.EnsureSetup(m, workspace.WithUpstream(m, scope), out); err != nil {
		return err
	}
	o := check.Options{Projects: scope, Layers: layers, Accept: accept}
	if *verbose {
		o.Verbose = stderr
	}
	rep := check.Run(m, o)
	if *asJSON {
		if err := printJSON(out, rep); err != nil {
			return err
		}
	} else {
		fmt.Fprint(out, rep.Text())
	}
	if !rep.OK {
		return errFailed
	}
	return nil
}

func cmdRule(m *manifest.Manifest, args []string, out io.Writer) error {
	if len(args) == 0 {
		return usagef("uso: ws rule new|test|list")
	}
	dir := check.RulesDir(m)
	switch args[0] {
	case "list":
		rs, err := rules.LoadAll(dir)
		if err != nil {
			return err
		}
		if len(rs) == 0 {
			fmt.Fprintln(out, "(sin reglas; crea una con `ws rule new` o `/correct` en Claude Code)")
		}
		for _, r := range rs {
			scope := "todos"
			if len(r.Projects) > 0 {
				scope = strings.Join(r.Projects, ",")
			}
			fmt.Fprintf(out, "%-32s %-9s proyectos=%s include=%s\n", r.ID, r.Kind, scope, strings.Join(r.Include, ","))
		}
		return nil
	case "test":
		rs, err := rules.LoadAll(dir)
		if err != nil {
			return err
		}
		failed := 0
		for _, r := range rs {
			if err := rules.TestFixtures(r, dir); err != nil {
				fmt.Fprintf(out, "✗ %v\n", err)
				failed++
				continue
			}
			fmt.Fprintf(out, "✓ %s\n", r.ID)
		}
		if len(rs) == 0 {
			fmt.Fprintln(out, "(sin reglas)")
		}
		if failed > 0 {
			fmt.Fprintf(out, "\n%d regla(s) sin prueba válida\n", failed)
			return errFailed
		}
		return nil
	case "new":
		fs := flag.NewFlagSet("rule new", flag.ContinueOnError)
		kind := fs.String("kind", "", "")
		pattern := fs.String("pattern", "", "")
		message := fs.String("message", "", "")
		desc := fs.String("description", "", "")
		var include, exclude, projects multi
		var imports repeat
		fs.Var(&include, "include", "")
		fs.Var(&exclude, "exclude", "")
		fs.Var(&projects, "projects", "")
		fs.Var(&imports, "imports", "")
		pos, err := parse(fs, args[1:])
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return usagef("uso: ws rule new <id> --kind forbid|boundary --include G (--pattern RE | --imports RE) --message M")
		}
		if err := workspace.ValidateNames(m, projects); err != nil {
			return err
		}
		path, err := rules.Scaffold(dir, rules.Rule{ID: pos[0], Kind: *kind, Description: *desc, Projects: projects, Include: include, Exclude: exclude, Pattern: *pattern, Imports: imports, Message: *message})
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "✓ %s\n  ahora agrega al menos un archivo en rules/%s/fixtures/bad/ (debe violarla)\n  y uno en rules/%s/fixtures/good/ (no debe), con rutas que calcen con include; luego `ws rule test`.\n", path, pos[0], pos[0])
		return nil
	}
	return usagef("subcomando de rule desconocido %q", args[0])
}

func cmdInitiative(m *manifest.Manifest, args []string, out io.Writer) error {
	if len(args) == 0 {
		return usagef("uso: ws initiative new|list|show|start|commit|lock|reopen")
	}
	switch args[0] {
	case "new":
		fs := flag.NewFlagSet("initiative new", flag.ContinueOnError)
		var projects multi
		fs.Var(&projects, "projects", "")
		reqFile := fs.String("requirement-file", "", "")
		reqText := fs.String("requirement", "", "")
		auto := fs.Bool("auto", false, "")
		var accepts repeat
		fs.Var(&accepts, "accept", "")
		pos, err := parse(fs, args[1:])
		if err != nil {
			return err
		}
		if len(pos) == 0 {
			return usagef("uso: ws initiative new <título> --projects a,b [--requirement-file F] [--accept proyecto=comando]")
		}
		var acc []initiative.Accept
		for _, a := range accepts {
			proj, cmdline, ok := strings.Cut(a, "=")
			if !ok || strings.TrimSpace(proj) == "" || strings.TrimSpace(cmdline) == "" {
				return usagef("--accept espera proyecto=comando (recibido %q)", a)
			}
			acc = append(acc, initiative.Accept{Project: strings.TrimSpace(proj), Run: strings.TrimSpace(cmdline)})
		}
		if *reqFile != "" && *reqText != "" {
			return usagef("usa --requirement-file o --requirement, no ambos")
		}
		req := *reqText
		if *reqFile != "" {
			b, err := os.ReadFile(*reqFile)
			if err != nil {
				return err
			}
			req = string(b)
		}
		source := initiative.SourceHuman
		if agentSession() {
			if *auto {
				return fmt.Errorf("--auto no se permite desde una sesión de agente: solo un humano habilita el procesamiento automático")
			}
			source = initiative.SourceAgent
		}
		in, err := initiative.New(m, initiative.NewOptions{Title: strings.Join(pos, " "), Projects: projects, Requirement: req, Auto: *auto, Accept: acc,
			Source: source, Commit: !agentSession()})
		if err != nil {
			return err
		}
		if agentSession() {
			fmt.Fprintf(out, "• creada desde una sesión de agente: no se commiteó. El humano la revisa y la commitea (git add initiatives/%s && git commit) antes de que se pueda juzgar o mergear.\n", in.ID)
		}
		fmt.Fprintf(out, "✓ iniciativa %s\n  requerimiento: %s\n  rama: %s\n", in.ID, rel(m, in.RequirementPath()), in.Branch)
		if req == "" {
			fmt.Fprintf(out, "  completa el requerimiento verbatim y los criterios de aceptación, y fíjalo con `ws initiative lock %s`.\n", in.ID)
		}
		return nil
	case "list":
		fs := flag.NewFlagSet("initiative list", flag.ContinueOnError)
		asJSON := fs.Bool("json", false, "")
		if _, err := parse(fs, args[1:]); err != nil {
			return err
		}
		list, err := initiative.List(m)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(out, list)
		}
		if len(list) == 0 {
			fmt.Fprintln(out, "(sin iniciativas)")
		}
		for _, in := range list {
			auto := ""
			if in.Auto {
				auto = " auto"
			}
			fmt.Fprintf(out, "%-44s %-12s %-6s%s %s\n", in.ID, in.Status, in.Source, auto, strings.Join(in.Projects, ","))
		}
		return nil
	}
	if len(args) < 2 {
		return usagef("uso: ws initiative %s <id>", args[0])
	}
	if args[0] == "lock" || args[0] == "reopen" {
		if err := refuseInAgent("initiative " + args[0]); err != nil {
			return err
		}
	}
	in, err := initiative.Load(m, args[1])
	if err != nil {
		return err
	}
	switch args[0] {
	case "show":
		req, err := in.Requirement()
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "id: %s\ntítulo: %s\nestado: %s\norigen: %s\nproyectos: %s\nalcance (con dependientes): %s\nrama: %s\n",
			in.ID, in.Title, in.Status, in.Source, strings.Join(in.Projects, ", "), strings.Join(in.Scope(m), ", "), in.Branch)
		for _, a := range in.Accept {
			fmt.Fprintf(out, "aceptación %s: %s\n", a.Project, a.Run)
		}
		for p, u := range in.PRs {
			fmt.Fprintf(out, "PR %s: %s\n", p, u)
		}
		fmt.Fprintf(out, "\n%s\n", req)
		return nil
	case "lock":
		if err := in.Lock(); err != nil {
			return err
		}
		fmt.Fprintf(out, "✓ requerimiento de %s fijado (%s)\n  revísalo y commitéalo en el meta-repo (git add initiatives/%s && git commit): hasta entonces no se puede juzgar ni mergear\n", in.ID, in.RequirementSHA, in.ID)
		return nil
	case "reopen":
		archived, err := judge.Reopen(in)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "✓ %s reabierta: %d veredicto(s) archivados en %s; el contador de rondas vuelve a 0\n  commitea la reapertura en el meta-repo (git add initiatives/%s && git commit): hasta entonces no se puede juzgar ni mergear\n", in.ID, archived, rel(m, in.VerdictsDir()), in.ID)
		return nil
	case "start":
		if err := loop.Start(m, in); err != nil {
			return err
		}
		fmt.Fprintf(out, "✓ rama %s activa en: %s\n", in.Branch, strings.Join(in.Projects, ", "))
		return nil
	case "commit":
		fs := flag.NewFlagSet("initiative commit", flag.ContinueOnError)
		msg := fs.String("m", "", "")
		if _, err := parse(fs, args[2:]); err != nil {
			return err
		}
		if *msg == "" {
			*msg = fmt.Sprintf("ws(%s): %s", in.ID, in.Title)
		}
		any := false
		for _, name := range in.Projects {
			p, _ := m.Project(name)
			dir := m.Dir(p)
			if br, err := gitx.CurrentBranch(dir); err != nil || br != in.Branch {
				return fmt.Errorf("%s no está en la rama %s (ws initiative start %s)", name, in.Branch, in.ID)
			}
			done, err := gitx.CommitAll(dir, *msg)
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			if done {
				any = true
				fmt.Fprintf(out, "✓ %s: commit\n", name)
			}
		}
		if !any {
			fmt.Fprintln(out, "(nada que commitear)")
		}
		return nil
	}
	return usagef("subcomando de initiative desconocido %q", args[0])
}

func rel(m *manifest.Manifest, p string) string {
	r := strings.TrimPrefix(p, m.Root)
	return strings.TrimLeft(strings.ReplaceAll(r, "\\", "/"), "/")
}

func loadInitiativeArg(m *manifest.Manifest, pos []string, cmd string) (*initiative.Initiative, error) {
	if len(pos) != 1 {
		return nil, usagef("uso: ws %s <id de iniciativa>", cmd)
	}
	return initiative.Load(m, pos[0])
}

func cmdVerify(m *manifest.Manifest, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	var projects multi
	fs.Var(&projects, "project", "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	in, err := loadInitiativeArg(m, pos, "verify")
	if err != nil {
		return err
	}
	if err := workspace.ValidateNames(m, projects); err != nil {
		return err
	}
	setupScope := projects
	if len(setupScope) == 0 && in != nil {
		setupScope = in.Scope(m)
	}
	if err := workspace.EnsureSetup(m, workspace.WithUpstream(m, setupScope), out); err != nil {
		return err
	}
	evs, err := verify.Run(m, in, projects, out)
	if err != nil {
		return err
	}
	if len(evs) == 0 {
		fmt.Fprintln(out, "(ningún proyecto del alcance declara verify en ws.yaml)")
	}
	for _, ev := range evs {
		if !ev.OK {
			return errFailed
		}
	}
	return nil
}

func cmdJudge(m *manifest.Manifest, args []string, stdin io.Reader, out, stderr io.Writer) error {
	if len(args) == 0 {
		return usagef("uso: ws judge packet|run|status <id>")
	}
	sub := args[0]
	switch sub {
	case "packet", "run", "status":
	default:
		return usagef("subcomando de judge desconocido %q (packet|run|status; los veredictos solo los registra `ws judge run`)", sub)
	}
	fs := flag.NewFlagSet("judge "+sub, flag.ContinueOnError)
	outFile := fs.String("out", "", "")
	pos, err := parse(fs, args[1:])
	if err != nil {
		return err
	}
	in, err := loadInitiativeArg(m, pos, "judge "+sub)
	if err != nil {
		return err
	}
	switch sub {
	case "packet":
		packet, round, err := judge.Packet(m, in)
		if err != nil {
			return err
		}
		if *outFile != "" {
			if err := os.WriteFile(*outFile, []byte(packet), 0o644); err != nil {
				return err
			}
			fmt.Fprintf(stderr, "ronda %d: paquete en %s\n", round, *outFile)
			return nil
		}
		fmt.Fprint(out, packet)
		return nil
	case "run":
		if strings.TrimSpace(m.Agent.Judge) == "" {
			return errors.New("ws.yaml: falta agent.judge")
		}
		v, err := judge.Run(m, in, m.Agent.Judge, run.ParseTimeout(m.Agent.Timeout, 45*time.Minute), stderr)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "VERDICT: %s (ronda %d) → %s\nestado: %s\n", v.Verdict, v.Round, rel(m, v.File), in.Status)
		if v.Verdict != judge.PASS {
			return errFailed
		}
		return nil
	case "status":
		vs, err := judge.Verdicts(in)
		if err != nil {
			return err
		}
		if len(vs) == 0 {
			fmt.Fprintln(out, "(sin veredictos)")
		}
		for _, v := range vs {
			fmt.Fprintf(out, "ronda %d: %s (%s) %s\n", v.Round, v.Verdict, v.Recorded.Format(time.RFC3339), rel(m, v.File))
		}
		if err := judge.CurrentPass(m, in); err != nil {
			fmt.Fprintf(out, "vigente: no — %v\n", err)
		} else {
			fmt.Fprintln(out, "vigente: PASS para el código actual")
		}
		return nil
	}
	return usagef("subcomando de judge desconocido %q", sub)
}

func cmdGate(m *manifest.Manifest, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("gate", flag.ContinueOnError)
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	in, err := loadInitiativeArg(m, pos, "gate")
	if err != nil {
		return err
	}
	if err := workspace.EnsureSetup(m, workspace.WithUpstream(m, in.Scope(m)), out); err != nil {
		return err
	}
	problems := gate.Evaluate(m, in, out)
	if len(problems) > 0 {
		fmt.Fprintf(out, "✗ gate cerrado para %s:\n", in.ID)
		for _, p := range problems {
			fmt.Fprintf(out, "  - %s\n", p)
		}
		return errFailed
	}
	fmt.Fprintf(out, "✓ gate abierto para %s: checks en verde, evidencia vigente y PASS del juez sobre el código actual\n", in.ID)
	return nil
}

// agentSession reports that ws runs inside a coding-agent session (Claude Code sets
// CLAUDECODE=1 for every command it runs) or as a headless agent launched by ws.
func agentSession() bool {
	return os.Getenv("CLAUDECODE") != "" || os.Getenv("WS_ROLE") != ""
}

// refuseInAgent blocks commands that certify or ship work from being run by an agent.
func refuseInAgent(cmd string) error {
	if agentSession() {
		return fmt.Errorf("`ws %s` no se puede ejecutar desde una sesión de agente (CLAUDECODE/WS_ROLE presentes): lo ejecuta el humano en su terminal o el outer loop en CI", cmd)
	}
	return nil
}

func cmdShip(m *manifest.Manifest, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("ship", flag.ContinueOnError)
	auto := fs.Bool("auto-merge", false, "")
	dry := fs.Bool("dry-run", false, "")
	export := fs.String("export", "", "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	in, err := loadInitiativeArg(m, pos, "ship")
	if err != nil {
		return err
	}
	return gate.Ship(m, in, gate.ShipOptions{AutoMerge: *auto, DryRun: *dry, ExportDir: *export, JudgeCommand: m.Agent.Judge,
		JudgeTimeout: run.ParseTimeout(m.Agent.Timeout, 45*time.Minute)}, out)
}

func cmdPublish(m *manifest.Manifest, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	cont := fs.Bool("continue", false, "")
	auto := fs.Bool("auto-merge", false, "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if *cont {
		if len(pos) > 0 {
			return usagef("uso: ws publish --continue")
		}
		return gate.ContinueAll(m, out)
	}
	if len(pos) != 1 {
		return usagef("uso: ws publish <dir de aprobaciones> [--auto-merge] | ws publish --continue")
	}
	return gate.Publish(m, pos[0], *auto, out)
}

func cmdFuzz(m *manifest.Manifest, args []string, out io.Writer) error {
	if err := workspace.ValidateNames(m, args); err != nil {
		return err
	}
	findings, err := loop.Fuzz(m, args, out)
	if err != nil {
		return err
	}
	if len(findings) > 0 {
		return errFailed
	}
	return nil
}

func cmdLoop(m *manifest.Manifest, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("loop", flag.ContinueOnError)
	auto := fs.Bool("auto-merge", false, "")
	noSync := fs.Bool("no-sync", false, "")
	noFuzz := fs.Bool("no-fuzz", false, "")
	dry := fs.Bool("dry-run-ship", false, "")
	export := fs.String("export", "", "")
	var only multi
	fs.Var(&only, "initiative", "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usagef("loop no recibe argumentos posicionales")
	}
	outcomes, runErr := loop.Run(m, loop.Options{NoSync: *noSync, NoFuzz: *noFuzz, AutoMerge: *auto, DryRunShip: *dry, ExportDir: *export, Only: only}, out)
	if runErr != nil && outcomes == nil {
		return runErr
	}
	fmt.Fprintln(out, "\nResumen:")
	failed := false
	for _, o := range outcomes {
		fmt.Fprintf(out, "  %-44s %-12s %s\n", o.ID, o.Status, o.Detail)
		if o.Status == initiative.StatusNeedsHuman {
			failed = true
		}
	}
	if runErr != nil {
		return runErr // e.g. a broken fuzzer: reported after the rest of the loop ran
	}
	if failed {
		return errFailed
	}
	return nil
}

func runHook(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "uso: ws hook pre-tool|post-edit|stop")
		return 1
	}
	in, err := hook.ReadInput(stdin)
	if err != nil {
		fmt.Fprintf(stderr, "ws: %v\n", err)
		return 1
	}
	var m *manifest.Manifest
	for _, dir := range []string{in.Cwd, os.Getenv("CLAUDE_PROJECT_DIR"), "."} {
		if dir == "" {
			continue
		}
		if m, err = manifest.LoadFrom(dir); err == nil {
			break
		}
	}
	if m == nil {
		// A broken ws.yaml must not silently disable every guard.
		if _, ferr := manifest.Find(firstNonEmpty(in.Cwd, os.Getenv("CLAUDE_PROJECT_DIR"), ".")); ferr == nil {
			fmt.Fprintf(stderr, "ws: %v\n", err)
			return hook.ExitBlock
		}
		return hook.ExitAllow // not inside a workspace
	}
	switch args[0] {
	case "pre-tool":
		return hook.PreTool(m, in, stderr)
	case "post-edit":
		return hook.PostEdit(m, in, stderr)
	case "stop":
		return hook.Stop(m, in, stdout, stderr)
	}
	fmt.Fprintf(stderr, "ws: hook desconocido %q\n", args[0])
	return 1
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func cmdDoctor(out io.Writer) error {
	type tool struct{ name, why string }
	tools := []tool{
		{"git", "obligatorio"},
		{"gh", "ws ship (PRs y auto-merge)"},
		{"claude", "hooks, agentes y ws loop"},
		{"node", "verificación web (verify/web.mjs)"},
	}
	missing := false
	for _, t := range tools {
		if p, err := exec.LookPath(t.name); err == nil {
			fmt.Fprintf(out, "✓ %-7s %s\n", t.name, p)
		} else {
			fmt.Fprintf(out, "✗ %-7s no encontrado — %s\n", t.name, t.why)
			if t.name == "git" {
				missing = true
			}
		}
	}
	if p, err := exec.LookPath("ws"); err == nil {
		fmt.Fprintf(out, "✓ %-7s %s (los hooks de Claude Code lo invocan desde el PATH)\n", "ws", p)
	} else {
		fmt.Fprintf(out, "✗ %-7s no está en el PATH — los hooks de .claude/settings.json no funcionarán (go install ./cmd/ws)\n", "ws")
		missing = true
	}
	if m, err := manifest.LoadFrom("."); err == nil {
		fmt.Fprintf(out, "✓ ws.yaml %s (%d proyectos)\n", m.Root, len(m.Projects))
		if _, err := rules.LoadAll(check.RulesDir(m)); err != nil {
			fmt.Fprintf(out, "✗ reglas: %v\n", err)
			missing = true
		}
	} else {
		fmt.Fprintf(out, "• %v\n", err)
	}
	if missing {
		return errFailed
	}
	return nil
}
