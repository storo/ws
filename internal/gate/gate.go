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

	"github.com/storo/ws/internal/check"
	"github.com/storo/ws/internal/gitx"
	"github.com/storo/ws/internal/initiative"
	"github.com/storo/ws/internal/integrity"
	"github.com/storo/ws/internal/judge"
	"github.com/storo/ws/internal/manifest"
	"github.com/storo/ws/internal/run"
	"github.com/storo/ws/internal/verify"
)

// Evaluate returns every reason the initiative cannot merge. Empty means the gate is open.
func Evaluate(m *manifest.Manifest, in *initiative.Initiative, out io.Writer) []string {
	var problems []string
	add := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	if err := in.RequirementIsFilled(); err != nil {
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
		if dirty, _ := gitx.Dirty(dir); dirty {
			add("%s: hay cambios sin commitear; lo que se juzga y verifica debe ser exactamente lo que se mergea", name)
		}
		if own[name] {
			if base, err := gitx.BaseRef(dir, p.Branch); err == nil {
				if n, err := gitx.CommitsAhead(dir, base); err == nil && n > 0 {
					anyAhead = true
				}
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
	for _, name := range scope {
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

func indent(s string) string {
	return "      " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n      ")
}

type ShipOptions struct {
	AutoMerge bool
	DryRun    bool
}

// Ship opens one PR per changed project (dependencies first) and optionally enables auto-merge.
func Ship(m *manifest.Manifest, in *initiative.Initiative, o ShipOptions, out io.Writer) error {
	if problems := Evaluate(m, in, out); len(problems) > 0 {
		return fmt.Errorf("gate cerrado:\n  - %s", strings.Join(problems, "\n  - "))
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
	for _, name := range m.TopoOrder(in.Projects) {
		p, _ := m.Project(name)
		dir := m.Dir(p)
		base, _ := gitx.BaseRef(dir, p.Branch)
		if n, _ := gitx.CommitsAhead(dir, base); n == 0 {
			fmt.Fprintf(out, "• %s: sin commits nuevos, no se abre PR\n", name)
			continue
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
			if o.AutoMerge {
				fmt.Fprintf(out, "(dry-run) %s: gh pr merge --auto --squash --delete-branch <pr>\n", name)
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
		fmt.Fprintf(out, "✓ %s: %s\n", name, url)
		if o.AutoMerge {
			r := run.Exec(run.Opts{Dir: dir}, "gh", "pr", "merge", url, "--auto", "--squash", "--delete-branch")
			if !r.OK() {
				return fmt.Errorf("%s: gh pr merge --auto: %s (¿auto-merge habilitado en el repo y branch protection con checks requeridos?)", name, strings.TrimSpace(r.Output))
			}
			fmt.Fprintf(out, "  auto-merge activado (mergea cuando pase el CI del repo)\n")
		}
	}
	if o.DryRun {
		return nil
	}
	in.Status = initiative.StatusShipped
	return in.Save()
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
	gitm := func(args ...string) run.Result { return run.Exec(run.Opts{Dir: m.Root}, "git", args...) }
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
