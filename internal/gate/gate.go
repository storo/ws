// Package gate decides whether an initiative may merge, and ships it as pull requests.
package gate

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/storo/ws/internal/check"
	"github.com/storo/ws/internal/gitx"
	"github.com/storo/ws/internal/initiative"
	"github.com/storo/ws/internal/integrity"
	"github.com/storo/ws/internal/judge"
	"github.com/storo/ws/internal/manifest"
	"github.com/storo/ws/internal/run"
	"github.com/storo/ws/internal/verify"
)

// Evaluate returns every reason the initiative cannot merge given the evidence and verdict
// currently recorded. Empty means the gate is open. `ws ship` does not trust those records:
// it re-verifies and re-judges in its own process before calling this.
func Evaluate(m *manifest.Manifest, in *initiative.Initiative, out io.Writer) []string {
	problems := Preconditions(m, in)
	add := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	for _, name := range in.Scope(m) {
		p, _ := m.Project(name)
		if p.Verify == nil || !gitx.IsRepo(m.Dir(p)) {
			continue
		}
		if err := verify.Validate(m, in, p); err != nil {
			add("%s: %v", name, err)
		}
	}
	if err := judge.CurrentPass(m, in); err != nil {
		add("%v", err)
	}
	return problems
}

// Preconditions are the deterministic, re-computed parts of the gate: locked requirement,
// branches, clean trees, committed configuration, rules, static checks and acceptance commands.
func Preconditions(m *manifest.Manifest, in *initiative.Initiative) []string {
	var problems []string
	add := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	if err := in.CheckRequirement(); err != nil {
		add("%v", err)
	}
	if err := in.SpecCommitted(m.Root); err != nil {
		add("%v", err)
	}
	if in.Status == initiative.StatusNeedsHuman {
		add("la iniciativa está en needs-human: un humano debe revisarla")
	}
	scope := in.Scope(m)
	own := map[string]bool{}
	for _, p := range in.Projects {
		own[p] = true
	}
	anyAhead := false
	for _, name := range scope {
		p, _ := m.Project(name)
		dir := m.Dir(p)
		if !gitx.IsRepo(dir) {
			add("%s: no clonado", name)
			continue
		}
		br, err := gitx.CurrentBranch(dir)
		if err != nil {
			add("%s: %v", name, err)
			continue
		}
		if own[name] && br != in.Branch {
			add("%s: está en la rama %q y debe estar en %q (ws initiative start %s)", name, br, in.Branch, in.ID)
		}
		if !own[name] && br != p.Branch {
			add("%s (dependiente): está en la rama %q y debe estar en su rama base %q para verificar la iniciativa contra lo que se va a mergear", name, br, p.Branch)
		}
		if dirty, err := gitx.Dirty(dir); err != nil {
			add("%s: no se pudo comprobar que el árbol esté limpio: %v", name, err)
		} else if dirty {
			add("%s: hay cambios sin commitear; lo que se juzga y verifica debe ser exactamente lo que se mergea", name)
		}
		if own[name] {
			base, err := gitx.BaseRef(dir, p.Branch)
			if err != nil {
				add("%s: %v", name, err)
				continue
			}
			n, err := gitx.CommitsAhead(dir, base)
			if err != nil {
				add("%s: no se pudo contar commits sobre %s: %v", name, base, err)
				continue
			}
			if n > 0 {
				anyAhead = true
			}
		}
	}
	if !anyAhead {
		add("ningún proyecto de la iniciativa tiene commits nuevos sobre su rama base")
	}
	if dirty, err := integrity.UncommittedConfig(m.Root); err != nil {
		add("%v", err)
	} else if len(dirty) > 0 {
		add("configuración protegida con cambios sin commitear en el meta-repo (%s): un humano debe revisarla y commitearla", strings.Join(dirty, ", "))
	}
	rep := check.Run(m, check.Options{Projects: scope, Accept: in.Accept})
	if !rep.OK {
		add("ws check falla:\n%s", indent(rep.Text()))
	}
	return problems
}

func indent(s string) string {
	return "      " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n      ")
}

type ShipOptions struct {
	AutoMerge bool
	DryRun    bool
	// JudgeCommand and JudgeTimeout run the fresh blind judge ship requires.
	JudgeCommand string
	JudgeTimeout time.Duration
	// VerifiedAndJudgedInProcess is set only by `ws loop`, which has just verified and judged
	// in this same process; every other caller re-verifies and re-judges here.
	VerifiedAndJudgedInProcess bool
}

// Ship opens one PR per changed project (dependencies first) and optionally enables auto-merge.
// Recorded evidence and verdicts are files an agent with a shell could forge, so ship trusts
// neither: it re-runs the deterministic layers, re-verifies and runs a fresh blind judge in its
// own process. The PASS that merges is always produced by the process that merges.
func Ship(m *manifest.Manifest, in *initiative.Initiative, o ShipOptions, out io.Writer) error {
	if problems := Preconditions(m, in); len(problems) > 0 {
		return fmt.Errorf("gate cerrado:\n  - %s", strings.Join(problems, "\n  - "))
	}
	if o.DryRun {
		fmt.Fprintln(out, "(dry-run) ship re-verificaría un checkout limpio del commit, correría ws verify y lanzaría un juez ciego nuevo antes de abrir PRs")
	} else if problems := CleanCheckout(m, in, out); len(problems) > 0 {
		return fmt.Errorf("gate cerrado: el commit que se va a pushear falla en un checkout limpio (¿depende de archivos ignorados, excluidos o locales?):\n  - %s", strings.Join(problems, "\n  - "))
	}
	if !o.DryRun && !o.VerifiedAndJudgedInProcess {
		fmt.Fprintln(out, "· ship: re-verificando en este proceso (no se confía en evidencia registrada)")
		evs, err := verify.Run(m, in, nil, out)
		if err != nil {
			return err
		}
		for _, ev := range evs {
			if !ev.OK {
				return fmt.Errorf("gate cerrado: la verificación de %s falla:\n  - %s", ev.Project, strings.Join(ev.Problems, "\n  - "))
			}
		}
		if strings.TrimSpace(o.JudgeCommand) == "" {
			return fmt.Errorf("ws.yaml: falta agent.judge; ship necesita un juez ciego nuevo")
		}
		fmt.Fprintln(out, "· ship: juez ciego nuevo en este proceso (no se confía en veredictos registrados)")
		v, err := judge.Run(m, in, o.JudgeCommand, o.JudgeTimeout, out)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "  VERDICT: %s (ronda %d)\n", v.Verdict, v.Round)
		if v.Verdict != judge.PASS {
			return fmt.Errorf("gate cerrado: el juez ciego de ship dio FAIL (ronda %d): %s", v.Round, v.File)
		}
	}
	if problems := Evaluate(m, in, out); len(problems) > 0 {
		if !o.DryRun {
			return fmt.Errorf("gate cerrado:\n  - %s", strings.Join(problems, "\n  - "))
		}
		fmt.Fprintf(out, "(dry-run) con la evidencia/veredicto registrados hoy el gate estaría cerrado; ship los regenera:\n  - %s\n", strings.Join(problems, "\n  - "))
	}
	pub, err := publishEvidence(m, in, o.DryRun, out)
	if err != nil {
		return err
	}
	body, err := prBody(m, in, pub)
	if err != nil {
		return err
	}
	bodyFile := filepath.Join(judge.StateDir(m, in.ID), "pr-body.md")
	if err := os.MkdirAll(filepath.Dir(bodyFile), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(bodyFile, []byte(body), 0o644); err != nil {
		return err
	}
	if in.PRs == nil {
		in.PRs = map[string]string{}
	}
	autoMerge := o.AutoMerge
	if autoMerge {
		if missing := withoutEvidence(m, in); len(missing) > 0 {
			// Auto-merge needs evidence beyond the judge: runtime verification or deterministic
			// acceptance commands. Without it the PR is opened for human review only.
			fmt.Fprintf(out, "• sin auto-merge: %s no tiene(n) evidencia runtime (verify) ni criterios de aceptación deterministas (--accept); el PR queda para revisión humana\n", strings.Join(missing, ", "))
			autoMerge = false
		}
	}
	shipped := 0
	for _, name := range m.TopoOrder(in.Projects) {
		p, _ := m.Project(name)
		dir := m.Dir(p)
		base, err := gitx.BaseRef(dir, p.Branch)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		n, err := gitx.CommitsAhead(dir, base)
		if err != nil {
			return fmt.Errorf("%s: no se pudo contar commits sobre %s: %w", name, base, err)
		}
		if n == 0 {
			fmt.Fprintf(out, "• %s: sin commits nuevos, no se abre PR\n", name)
			continue
		}
		head, err := gitx.HeadSHA(dir)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		title := fmt.Sprintf("[%s] %s", in.ID, in.Title)
		steps := [][]string{
			{"git", "push", "-u", "origin", in.Branch},
		}
		if o.DryRun {
			for _, s := range steps {
				fmt.Fprintf(out, "(dry-run) %s: %s\n", name, strings.Join(s, " "))
			}
			fmt.Fprintf(out, "(dry-run) %s: gh pr create --base %s --head %s --title %q --body-file %s\n", name, p.Branch, in.Branch, title, bodyFile)
			if autoMerge {
				fmt.Fprintf(out, "(dry-run) %s: gh pr merge --auto --squash --delete-branch --match-head-commit %s <pr>\n", name, head)
			}
			continue
		}
		if err := gitx.Push(dir, in.Branch); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		url := in.PRs[name]
		if url == "" {
			r := run.Exec(run.Opts{Dir: dir}, "gh", "pr", "view", in.Branch, "--json", "url")
			if r.OK() {
				var v struct{ URL string }
				if json.Unmarshal([]byte(r.Stdout), &v) == nil {
					url = v.URL
				}
			}
		}
		if url == "" {
			r := run.Exec(run.Opts{Dir: dir}, "gh", "pr", "create", "--base", p.Branch, "--head", in.Branch, "--title", title, "--body-file", bodyFile)
			if !r.OK() {
				return fmt.Errorf("%s: gh pr create: %s", name, strings.TrimSpace(r.Output))
			}
			lines := strings.Split(strings.TrimSpace(r.Stdout), "\n")
			url = strings.TrimSpace(lines[len(lines)-1])
		}
		in.PRs[name] = url
		shipped++
		fmt.Fprintf(out, "✓ %s: %s\n", name, url)
		mergeThis := autoMerge
		if mergeThis {
			if ok, why := requiredChecks(dir, p.Branch); !ok {
				fmt.Fprintf(out, "  sin auto-merge en %s: %s en %s; queda para revisión humana\n", name, why, p.Branch)
				mergeThis = false
			}
		}
		if mergeThis {
			// Bound to the exact commit that passed the gate: anything pushed later is not merged.
			r := run.Exec(run.Opts{Dir: dir}, "gh", "pr", "merge", url, "--auto", "--squash", "--delete-branch", "--match-head-commit", head)
			if !r.OK() {
				return fmt.Errorf("%s: gh pr merge --auto: %s (¿auto-merge habilitado en el repo y branch protection con checks requeridos?)", name, strings.TrimSpace(r.Output))
			}
			fmt.Fprintf(out, "  auto-merge activado (mergea cuando pase el CI del repo)\n")
		}
	}
	if o.DryRun {
		return nil
	}
	if shipped == 0 {
		return fmt.Errorf("no se abrió ningún PR: ningún proyecto tiene commits nuevos")
	}
	in.Status = initiative.StatusShipped
	if err := in.Save(); err != nil {
		return err
	}
	return recordShipped(m, in, out)
}

// recordShipped commits the final initiative state (status and PR URLs) to the meta-repo.
func recordShipped(m *manifest.Manifest, in *initiative.Initiative, out io.Writer) error {
	relDir := "initiatives/" + in.ID
	gitm := func(args ...string) run.Result { return run.Git(run.Opts{Dir: m.Root}, args...) }
	if r := gitm("add", "--", relDir); !r.OK() {
		return fmt.Errorf("meta-repo: git add %s: %s", relDir, strings.TrimSpace(r.Output))
	}
	if r := gitm("diff", "--cached", "--quiet", "--", relDir); r.ExitCode != 1 {
		return nil
	}
	if r := gitm("commit", "-m", fmt.Sprintf("ws(%s): shipped", in.ID), "--", relDir); !r.OK() {
		return fmt.Errorf("meta-repo: commit del estado shipped: %s", strings.TrimSpace(r.Output))
	}
	if r := gitm("remote", "get-url", "origin"); r.OK() {
		if r := gitm("push", "origin", "HEAD"); !r.OK() {
			return fmt.Errorf("meta-repo: push del estado shipped: %s", strings.TrimSpace(r.Output))
		}
	}
	fmt.Fprintln(out, "✓ estado shipped y URLs de PR registrados en el meta-repo")
	return nil
}

// CleanCheckout re-runs rules, the project's setup, static checks, acceptance commands and
// runtime verification on a fresh worktree of exactly the commit that will be pushed, so
// files that git ignores or excludes (and anything else outside the commit) cannot make a
// change pass. Worktrees live next to the project (projects/.ws-clean-<name>) so relative
// paths in ws.yaml keep working.
func CleanCheckout(m *manifest.Manifest, in *initiative.Initiative, out io.Writer) []string {
	var problems []string
	dirs := map[string]string{}
	var cleanups []func()
	defer func() {
		for _, c := range cleanups {
			c()
		}
	}()
	for _, name := range in.Projects {
		p, _ := m.Project(name)
		dir := m.Dir(p)
		wt := filepath.Join(filepath.Dir(dir), ".ws-clean-"+name)
		run.Git(run.Opts{Dir: dir}, "worktree", "remove", "--force", wt)
		os.RemoveAll(wt)
		run.Git(run.Opts{Dir: dir}, "worktree", "prune")
		if r := run.Git(run.Opts{Dir: dir}, "worktree", "add", "--detach", wt, "HEAD"); !r.OK() {
			problems = append(problems, fmt.Sprintf("%s: no se pudo crear el checkout limpio: %s", name, strings.TrimSpace(r.Output)))
			continue
		}
		cleanups = append(cleanups, func() {
			run.Git(run.Opts{Dir: dir}, "worktree", "remove", "--force", wt)
			os.RemoveAll(wt)
		})
		dirs[name] = wt
		if p.Setup != "" {
			fmt.Fprintf(out, "· %s: setup en checkout limpio (%s)\n", name, p.Setup)
			r := run.Shell(p.Setup, run.Opts{Dir: wt, AgentEnv: true, Timeout: 30 * time.Minute, Env: map[string]string{"WS_PROJECT": name, "WS_ROOT": m.Root}})
			if !r.OK() {
				problems = append(problems, fmt.Sprintf("%s: setup `%s` falla en el checkout limpio:\n%s", name, p.Setup, indent(run.Tail(r.Output, 20))))
			}
		}
	}
	if len(problems) > 0 {
		return problems
	}
	fmt.Fprintln(out, "· ship: reglas, checks y aceptación en checkout limpio del commit")
	rep := check.Run(m, check.Options{Projects: in.Projects, Accept: in.Accept, Dirs: dirs})
	if !rep.OK {
		problems = append(problems, "ws check en checkout limpio:\n"+indent(rep.Text()))
	}
	for _, name := range in.Projects {
		p, _ := m.Project(name)
		if p.Verify == nil {
			continue
		}
		evDir, err := os.MkdirTemp("", "ws-clean-evidence-")
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		ev := verify.RunAt(m, in, p, dirs[name], evDir, out)
		os.RemoveAll(evDir)
		if !ev.OK {
			problems = append(problems, fmt.Sprintf("%s: verify en checkout limpio:\n      - %s", name, strings.Join(ev.Problems, "\n      - ")))
		}
	}
	return problems
}

// requiredChecks reports whether the PR base branch has required status checks, so that
// auto-merge waits for the project's own CI instead of merging immediately.
func requiredChecks(dir, branch string) (bool, string) {
	r := run.Exec(run.Opts{Dir: dir, Timeout: time.Minute}, "gh", "api", "repos/{owner}/{repo}/branches/"+branch+"/protection/required_status_checks",
		"--jq", "((.checks // []) | length) + ((.contexts // []) | length)")
	if !r.OK() {
		return false, "sin protección de rama con checks requeridos (o sin permiso para verla)"
	}
	if strings.TrimSpace(r.Stdout) == "0" || strings.TrimSpace(r.Stdout) == "" {
		return false, "la protección de rama no exige checks"
	}
	return true, ""
}

// withoutEvidence lists changed projects with neither runtime verification nor acceptance commands.
func withoutEvidence(m *manifest.Manifest, in *initiative.Initiative) []string {
	var out []string
	for _, name := range in.Projects {
		p, _ := m.Project(name)
		if p.Verify != nil {
			continue
		}
		covered := false
		for _, a := range in.Accept {
			if a.Project == name {
				covered = true
			}
		}
		if !covered {
			out = append(out, name)
		}
	}
	return out
}

// published tells the PR body where reviewers can open the evidence.
type published struct {
	WebBase string // e.g. https://github.com/owner/repo (empty if the meta-repo has no GitHub origin)
	SHA     string // meta-repo commit holding initiatives/<id>
}

func (p published) link(rel string) string {
	if p.WebBase == "" || p.SHA == "" {
		return "`" + rel + "`"
	}
	return fmt.Sprintf("[%s](%s/blob/%s/%s)", path.Base(rel), p.WebBase, p.SHA, rel)
}

func (p published) image(rel string) string {
	if p.WebBase == "" || p.SHA == "" {
		return ""
	}
	return fmt.Sprintf("![%s](%s/blob/%s/%s?raw=true)", path.Base(rel), p.WebBase, p.SHA, rel)
}

var githubRe = regexp.MustCompile(`^(?:https://(?:[^@/]+@)?github\.com/|git@github\.com:|ssh://git@github\.com/)([^/]+)/([^/]+?)(?:\.git)?/?$`)

// publishEvidence commits initiatives/<id> (requirement, evidence, verdicts) to the meta-repo
// and pushes it, so reviewers of every project PR can open screenshots, videos and logs.
func publishEvidence(m *manifest.Manifest, in *initiative.Initiative, dryRun bool, out io.Writer) (published, error) {
	var pub published
	relDir := "initiatives/" + in.ID
	if dryRun {
		fmt.Fprintf(out, "(dry-run) meta-repo: git add %s && git commit && git push origin HEAD\n", relDir)
		return pub, nil
	}
	gitm := func(args ...string) run.Result { return run.Git(run.Opts{Dir: m.Root}, args...) }
	if r := gitm("add", "--", relDir); !r.OK() {
		return pub, fmt.Errorf("meta-repo: git add %s: %s", relDir, strings.TrimSpace(r.Output))
	}
	if r := gitm("diff", "--cached", "--quiet", "--", relDir); r.ExitCode == 1 {
		if r := gitm("commit", "-m", fmt.Sprintf("ws(%s): requerimiento, evidencia y veredicto", in.ID), "--", relDir); !r.OK() {
			return pub, fmt.Errorf("meta-repo: commit de la evidencia: %s", strings.TrimSpace(r.Output))
		}
	} else if !r.OK() {
		return pub, fmt.Errorf("meta-repo: git diff --cached: %s", strings.TrimSpace(r.Output))
	}
	head := gitm("rev-parse", "HEAD")
	if !head.OK() {
		return pub, fmt.Errorf("meta-repo: %s", strings.TrimSpace(head.Output))
	}
	pub.SHA = strings.TrimSpace(head.Stdout)
	origin := gitm("remote", "get-url", "origin")
	if !origin.OK() {
		fmt.Fprintf(out, "• meta-repo sin remote origin: evidencia commiteada localmente (%s); los PRs la referencian por ruta\n", short(pub.SHA))
		return pub, nil
	}
	if r := gitm("push", "origin", "HEAD"); !r.OK() {
		return pub, fmt.Errorf("meta-repo: no se pudo publicar la evidencia (git push origin HEAD): %s", strings.TrimSpace(r.Output))
	}
	if mm := githubRe.FindStringSubmatch(strings.TrimSpace(origin.Stdout)); mm != nil {
		pub.WebBase = "https://github.com/" + mm[1] + "/" + mm[2]
	}
	fmt.Fprintf(out, "✓ evidencia publicada en el meta-repo (%s)\n", short(pub.SHA))
	return pub, nil
}

func prBody(m *manifest.Manifest, in *initiative.Initiative, pub published) (string, error) {
	req, err := in.Requirement()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Iniciativa `%s` — rama `%s` en: %s\n\n", in.ID, in.Branch, strings.Join(in.Projects, ", "))
	b.WriteString("## Requerimiento\n\n")
	b.WriteString(req)
	b.WriteString("\n\n## Evidencia (runtime)\n\n")
	any := false
	for _, name := range in.Scope(m) {
		p, _ := m.Project(name)
		if p.Verify == nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(verify.ProjectEvidenceDir(in, name), verify.EvidenceFile))
		if err != nil {
			continue
		}
		var ev verify.Evidence
		if json.Unmarshal(raw, &ev) != nil {
			continue
		}
		any = true
		fmt.Fprintf(&b, "**%s** @ `%s` (fingerprint `%s`)\n", name, short(ev.Head), ev.Fingerprint)
		images := 0
		for _, s := range ev.Steps {
			fmt.Fprintf(&b, "- **%s**: exit %d\n", s.Name, s.ExitCode)
			for _, f := range s.Files {
				rel := fmt.Sprintf("initiatives/%s/evidence/%s/%s", in.ID, name, f.Path)
				fmt.Fprintf(&b, "  - %s\n", pub.link(rel))
				if strings.HasSuffix(strings.ToLower(f.Path), ".png") && images < 12 {
					if img := pub.image(rel); img != "" {
						fmt.Fprintf(&b, "\n    %s\n\n", img)
						images++
					}
				}
			}
		}
	}
	if !any {
		b.WriteString("_Sin proyectos con verificación runtime en el alcance._\n")
	}
	vs, err := judge.Verdicts(in)
	if err == nil && len(vs) > 0 {
		last := vs[len(vs)-1]
		if raw, err := os.ReadFile(last.File); err == nil {
			fmt.Fprintf(&b, "\n## Juez ciego (ronda %d)\n\n```\n%s\n```\n", last.Round, strings.TrimSpace(string(raw)))
		}
	}
	b.WriteString("\n_Generado por `ws ship`._\n")
	return b.String(), nil
}

func short(s string) string {
	if len(s) > 10 {
		return s[:10]
	}
	return s
}
