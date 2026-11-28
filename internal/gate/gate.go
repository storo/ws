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

// Preconditions are the deterministic parts of the diagnostic gate: Structural plus rules,
// static checks and acceptance commands on the working tree.
func Preconditions(m *manifest.Manifest, in *initiative.Initiative) []string {
	problems := Structural(m, in)
	rep := check.Run(m, check.Options{Projects: in.Scope(m), Accept: in.Accept})
	if !rep.OK {
		problems = append(problems, "ws check falla:\n"+indent(rep.Text()))
	}
	return problems
}

// evaluateRecorded is what ship requires after verifying and judging: Structural, evidence
// bound to the snapshot and a PASS bound to code, requirement and configuration.
func evaluateRecorded(m *manifest.Manifest, in *initiative.Initiative) []string {
	problems := Structural(m, in)
	for _, name := range in.Scope(m) {
		p, _ := m.Project(name)
		if p.Verify == nil || !gitx.IsRepo(m.Dir(p)) {
			continue
		}
		if err := verify.Validate(m, in, p); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, err))
		}
	}
	if err := judge.CurrentPass(m, in); err != nil {
		problems = append(problems, err.Error())
	}
	return problems
}

// Structural checks what does not depend on running project code: locked and committed
// requirement and spec, branches, clean trees, new commits and committed configuration.
func Structural(m *manifest.Manifest, in *initiative.Initiative) []string {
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
		if msg := originProblem(name, p.Repo, dir); msg != "" {
			add("%s", msg)
		}
		// Fresh remote base for every project of the scope: a verified green must belong to the
		// state that will actually be merged, not to a stale local view.
		if err := gitx.Fetch(dir); err != nil {
			add("%s: no se pudo actualizar desde origin: %v", name, err)
		} else if ref := "origin/" + p.Branch; gitx.RefExists(dir, ref) {
			if own[name] && !gitx.IsAncestor(dir, ref, "HEAD") {
				add("%s: %s avanzó en el remoto y la rama de la iniciativa no lo incluye: rebasea/mergea %s antes de ship", name, ref, p.Branch)
			}
			if !own[name] && !gitx.SameRef(dir, "HEAD", ref) {
				add("%s (dependiente): está atrasado o distinto de %s: corre ws sync", name, ref)
			}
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
	// Upstream projects (depends_on of the scope) are checked out too: they must be what will
	// exist at merge time, i.e. clean and on their base branch.
	inScope := map[string]bool{}
	for _, n := range scope {
		inScope[n] = true
	}
	for _, name := range fullSet(m, in) {
		if inScope[name] {
			continue
		}
		p, _ := m.Project(name)
		dir := m.Dir(p)
		if !gitx.IsRepo(dir) {
			add("%s (upstream): no clonado (ws sync)", name)
			continue
		}
		if msg := originProblem(name+" (upstream)", p.Repo, dir); msg != "" {
			add("%s", msg)
		}
		// A companion repo is verified at the base branch as it is NOW on the remote, not as the
		// last sync left it: otherwise the green belongs to a combination nobody will merge.
		if err := gitx.Fetch(dir); err != nil {
			add("%s (upstream): no se pudo actualizar desde origin: %v", name, err)
		} else if ref := "origin/" + p.Branch; gitx.RefExists(dir, ref) && !gitx.SameRef(dir, "HEAD", ref) {
			add("%s (upstream): está atrasado o distinto de %s: corre ws sync para verificar contra lo que se va a mergear", name, ref)
		}
		if br, err := gitx.CurrentBranch(dir); err != nil {
			add("%s (upstream): %v", name, err)
		} else if br != p.Branch {
			add("%s (upstream): está en la rama %q y debe estar en su rama base %q: se verificaría contra código que no existirá al mergear", name, br, p.Branch)
		}
		if dirty, err := gitx.Dirty(dir); err != nil {
			add("%s (upstream): no se pudo comprobar que el árbol esté limpio: %v", name, err)
		} else if dirty {
			add("%s (upstream): hay cambios sin commitear", name)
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
	return problems
}

func indent(s string) string {
	return "      " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n      ")
}

type ShipOptions struct {
	AutoMerge bool
	DryRun    bool
	// ExportDir writes the approval (bundles + SHAs + record) for an isolated publish job
	// instead of pushing: the evaluating process never needs the write token.
	ExportDir string
	// JudgeCommand and JudgeTimeout run the fresh blind judge ship requires.
	JudgeCommand string
	JudgeTimeout time.Duration
	// VerifiedAndJudgedInProcess is set only by `ws loop`, which has just judged in this same
	// process; every other caller judges here.
	VerifiedAndJudgedInProcess bool
}

// Ship takes a snapshot of the SHAs to merge, re-verifies them on a clean checkout of the
// whole scope (setup first), runs a fresh blind judge, proves nothing moved, and then either
// publishes those exact SHAs or exports them for an isolated publish job. Recorded evidence and
// verdicts are files an agent with a shell could forge, so ship trusts neither.
func Ship(m *manifest.Manifest, in *initiative.Initiative, o ShipOptions, out io.Writer) error {
	if problems := Structural(m, in); len(problems) > 0 {
		return fmt.Errorf("gate cerrado:\n  - %s", strings.Join(problems, "\n  - "))
	}
	snap, err := TakeSnapshot(m, in)
	if err != nil {
		return err
	}
	if o.DryRun {
		targets, err := buildTargets(m, in, snap)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, "(dry-run) ship verificaría un checkout limpio de todo el alcance en estos SHAs, lanzaría un juez ciego nuevo y publicaría exactamente estos commits:")
		for _, t := range targets {
			dep := ""
			if len(t.Deps) > 0 {
				dep = " (auto-merge tras " + strings.Join(t.Deps, ", ") + ")"
			}
			fmt.Fprintf(out, "(dry-run) %s: git push origin %s:refs/heads/%s; gh pr create --base %s%s\n", t.Name, t.SHA, t.Branch, t.Base, dep)
		}
		return nil
	}
	if problems := CleanVerify(m, in, snap, true, out); len(problems) > 0 {
		return fmt.Errorf("gate cerrado: los SHAs a publicar fallan en un checkout limpio del alcance (¿dependen de archivos ignorados, excluidos o locales?):\n  - %s", strings.Join(problems, "\n  - "))
	}
	if !o.VerifiedAndJudgedInProcess {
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
	if err := snap.Unchanged(m); err != nil {
		return fmt.Errorf("gate cerrado: %w", err)
	}
	if problems := evaluateRecorded(m, in); len(problems) > 0 {
		return fmt.Errorf("gate cerrado:\n  - %s", strings.Join(problems, "\n  - "))
	}
	targets, err := buildTargets(m, in, snap)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return fmt.Errorf("no hay nada que publicar: ningún proyecto tiene commits nuevos")
	}
	if o.ExportDir != "" {
		// The exported record carries the approved status, so a failed publish can detect and
		// reopen it; if exporting fails the previous status is restored.
		prev := in.Status
		in.Status = initiative.StatusApproved
		if err := in.Save(); err != nil {
			return err
		}
		if err := Export(m, in, targets, o.AutoMerge, o.ExportDir, out); err != nil {
			in.Status = prev
			if serr := in.Save(); serr != nil {
				return fmt.Errorf("%w; y no se pudo restaurar el estado: %v", err, serr)
			}
			return err
		}
		return nil
	}
	pub, err := publishEvidence(m, in, false, out)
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
	push := func(t Target) error {
		r := run.Git(run.Opts{Dir: t.Dir, Timeout: 10 * time.Minute}, "push", "origin", t.SHA+":refs/heads/"+t.Branch)
		if !r.OK() {
			return fmt.Errorf("%s", strings.TrimSpace(r.Output))
		}
		return nil
	}
	if err := openPRs(m, in, targets, body, o.AutoMerge, push, out); err != nil {
		return err
	}
	in.Status = initiative.StatusShipped
	if err := in.Save(); err != nil {
		return err
	}
	return recordShipped(m, in, out)
}

// recordShipped commits the final initiative state (status and PR URLs) to the meta-repo.
func recordShipped(m *manifest.Manifest, in *initiative.Initiative, out io.Writer) error {
	return recordState(m, in, "shipped", out)
}

// recordState commits the initiative record to the meta-repo (and pushes it when it has an origin).
func recordState(m *manifest.Manifest, in *initiative.Initiative, what string, out io.Writer) error {
	relDir := "initiatives/" + in.ID
	gitm := func(args ...string) run.Result { return run.Git(run.Opts{Dir: m.Root}, args...) }
	if r := gitm("add", "--", relDir); !r.OK() {
		return fmt.Errorf("meta-repo: git add %s: %s", relDir, strings.TrimSpace(r.Output))
	}
	if r := gitm("diff", "--cached", "--quiet", "--", relDir); r.ExitCode != 1 {
		return nil
	}
	if r := gitm("commit", "-m", fmt.Sprintf("ws(%s): %s", in.ID, what), "--", relDir); !r.OK() {
		return fmt.Errorf("meta-repo: commit (%s): %s", what, strings.TrimSpace(r.Output))
	}
	if r := gitm("remote", "get-url", "origin"); r.OK() {
		if r := gitm("push", "origin", "HEAD"); !r.OK() {
			return fmt.Errorf("meta-repo: push (%s): %s", what, strings.TrimSpace(r.Output))
		}
	}
	fmt.Fprintf(out, "✓ %s registrado en el meta-repo\n", what)
	return nil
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
		fmt.Fprintf(out, "(dry-run) meta-repo: git add %s && git commit && git push origin <sha de la evidencia>\n", relDir)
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
	// Push exactly the commit the PR bodies will link, never whatever HEAD points to later.
	branch := gitm("rev-parse", "--abbrev-ref", "HEAD")
	if !branch.OK() || strings.TrimSpace(branch.Stdout) == "HEAD" {
		return pub, fmt.Errorf("meta-repo: HEAD desacoplado; cambia a una rama para publicar la evidencia")
	}
	if r := gitm("push", "origin", pub.SHA+":refs/heads/"+strings.TrimSpace(branch.Stdout)); !r.OK() {
		return pub, fmt.Errorf("meta-repo: no se pudo publicar la evidencia (git push origin %s): %s", short(pub.SHA), strings.TrimSpace(r.Output))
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

// repoKey normalizes a repository reference so ssh and https forms of the same GitHub repo match.
func repoKey(repo string) string {
	repo = strings.TrimSpace(repo)
	if mm := githubRe.FindStringSubmatch(repo); mm != nil {
		return "github:" + strings.ToLower(mm[1]+"/"+mm[2])
	}
	return strings.TrimSuffix(strings.TrimSuffix(repo, "/"), ".git")
}

// originProblem reports a checkout whose origin is not the repository ws.yaml declares: a ship
// would push to, and verify against, a different remote than the one the manifest names.
func originProblem(label, declared, dir string) string {
	origin, err := gitx.OriginURL(dir)
	if err != nil {
		return fmt.Sprintf("%s: no se pudo leer el origin del checkout: %v", label, err)
	}
	if repoKey(origin) != repoKey(declared) {
		return fmt.Sprintf("%s: el origin del checkout (%s) no es el repo declarado en ws.yaml (%s)", label, origin, declared)
	}
	return ""
}
