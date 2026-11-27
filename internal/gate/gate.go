// Package gate decides whether an initiative may merge, and ships it as pull requests.
package gate

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/voidlab/ws/internal/check"
	"github.com/voidlab/ws/internal/gitx"
	"github.com/voidlab/ws/internal/initiative"
	"github.com/voidlab/ws/internal/judge"
	"github.com/voidlab/ws/internal/manifest"
	"github.com/voidlab/ws/internal/run"
	"github.com/voidlab/ws/internal/verify"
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
	rep := check.Run(m, check.Options{Projects: scope})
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
	body, err := prBody(m, in)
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

func prBody(m *manifest.Manifest, in *initiative.Initiative) (string, error) {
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
		for _, s := range ev.Steps {
			fmt.Fprintf(&b, "- %s: exit %d, %d archivo(s) en `initiatives/%s/evidence/%s/%s/`\n", s.Name, s.ExitCode, len(s.Files), in.ID, name, s.Name)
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
