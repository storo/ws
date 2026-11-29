package gate

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/storo/ws/internal/gitx"
	"github.com/storo/ws/internal/initiative"
	"github.com/storo/ws/internal/manifest"
	"github.com/storo/ws/internal/run"
)

// ApprovalKeyEnv names the secret that authenticates approvals between the evaluate and the
// publish job. ws reads it from its own environment and never passes it to agents or project
// code (AgentEnviron drops it, and on Linux the process is non-dumpable).
const ApprovalKeyEnv = "WS_APPROVAL_KEY"

func signApproval(raw []byte) (string, bool) {
	key := os.Getenv(ApprovalKeyEnv)
	if key == "" {
		return "", false
	}
	h := hmac.New(sha256.New, []byte(key))
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil)), true
}

// verifyApproval returns (signed, err): unsigned approvals are allowed but never auto-merge;
// a present signature that does not verify (or a signature this job cannot check) is an error.
func verifyApproval(apDir string, raw []byte) (bool, error) {
	sigRaw, err := os.ReadFile(filepath.Join(apDir, "approval.sig"))
	if errors.Is(err, fs.ErrNotExist) {
		if os.Getenv(ApprovalKeyEnv) != "" {
			// This job has the key, so every approval it receives must be signed: a missing
			// signature is a stripped one, not a configuration choice.
			return false, fmt.Errorf("falta approval.sig y este job exige aprobaciones firmadas (%s está definido)", ApprovalKeyEnv)
		}
		if os.Getenv(AllowUnsignedEnv) == "1" {
			return false, nil
		}
		return false, fmt.Errorf("aprobación sin firmar y %s no está definido: el artefacto no está autenticado (define el secreto, o %s=1 para aceptarlo sin auto-merge)", ApprovalKeyEnv, AllowUnsignedEnv)
	}
	if err != nil {
		return false, err
	}
	want, ok := signApproval(raw)
	if !ok {
		return false, fmt.Errorf("la aprobación está firmada pero este job no tiene %s para verificarla", ApprovalKeyEnv)
	}
	if !hmac.Equal([]byte(want), []byte(strings.TrimSpace(string(sigRaw)))) {
		return false, fmt.Errorf("la firma de la aprobación no es válida: el artefacto fue modificado")
	}
	return true, nil
}

// Merge states per project PR.
// AllowUnsignedEnv opts in to publishing unsigned approvals (PRs are then opened without auto-merge).
const AllowUnsignedEnv = "WS_ALLOW_UNSIGNED"

const (
	MergeAuto    = "auto"    // auto-merge enabled, bound to the approved SHA
	MergeWaiting = "waiting" // auto-merge waits until the PRs it depends on are merged
	MergePending = "pending" // PR opened, merge decision not made yet (progress saved before enabling merges)
	MergeManual  = "manual"  // human review: no evidence, no required checks, or auto-merge off
	MergeMerged  = "merged"
	MergeBlocked = "blocked" // a PR it depends on was closed without merging
)

// Target is one project PR of an initiative, pinned to an approved SHA.
type Target struct {
	Name     string   `json:"name"`
	Base     string   `json:"base"`
	Branch   string   `json:"branch"`
	SHA      string   `json:"sha"`
	Deps     []string `json:"depends_on,omitempty"` // initiative projects it depends on
	Evidence bool     `json:"evidence"`             // runtime verify or acceptance commands
	Dir      string   `json:"-"`                    // local checkout (empty in isolated publish)
	Slug     string   `json:"-"`                    // owner/repo on GitHub, from ws.yaml
}

// Approval is what an evaluation job hands to an isolated publish job: SHAs, not code to run.
type Approval struct {
	Initiative string    `json:"initiative"`
	Title      string    `json:"title"`
	AutoMerge  bool      `json:"auto_merge"`
	Approved   time.Time `json:"approved"`
	Targets    []Target  `json:"targets"`
	// Record is the digest of the exported initiative record: the signature of approval.json
	// therefore authenticates the record that travels next to it.
	Record string `json:"record,omitempty"`
	// Spec is the RequirementHash (requirement + acceptance commands) the verdicts were given for.
	// Publish refuses to ship if the committed specification no longer matches it.
	Spec string `json:"spec,omitempty"`
}

func slugOf(repo string) string {
	if mm := githubRe.FindStringSubmatch(strings.TrimSpace(repo)); mm != nil {
		return mm[1] + "/" + mm[2]
	}
	return ""
}

// depsWithin returns the initiative projects that name depends on, transitively.
func depsWithin(m *manifest.Manifest, name string, set map[string]bool) []string {
	seen := map[string]bool{}
	var walk func(n string)
	walk = func(n string) {
		p, ok := m.Project(n)
		if !ok {
			return
		}
		for _, d := range p.DependsOn {
			if !seen[d] {
				seen[d] = true
				walk(d)
			}
		}
	}
	walk(name)
	var out []string
	for d := range seen {
		if set[d] {
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

func buildTargets(m *manifest.Manifest, in *initiative.Initiative, snap Snapshot) ([]Target, error) {
	set := map[string]bool{}
	for _, n := range in.Projects {
		set[n] = true
	}
	evidence := map[string]bool{}
	for _, n := range in.Projects {
		evidence[n] = true
	}
	for _, n := range withoutEvidence(m, in) {
		evidence[n] = false
	}
	var out []Target
	for _, name := range m.TopoOrder(in.Projects) {
		p, _ := m.Project(name)
		dir := m.Dir(p)
		base, err := gitx.BaseRef(dir, p.Branch)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		n, err := gitx.CommitsAhead(dir, base)
		if err != nil {
			return nil, fmt.Errorf("%s: no se pudo contar commits sobre %s: %w", name, base, err)
		}
		if n == 0 {
			continue
		}
		out = append(out, Target{Name: name, Base: p.Branch, Branch: in.Branch, SHA: snap[name], Deps: depsWithin(m, name, set),
			Evidence: evidence[name], Dir: dir, Slug: slugOf(p.Repo)})
	}
	// a dependency without its own PR (no changes) does not hold anyone back
	shipped := map[string]bool{}
	for _, t := range out {
		shipped[t.Name] = true
	}
	for i := range out {
		var deps []string
		for _, d := range out[i].Deps {
			if shipped[d] {
				deps = append(deps, d)
			}
		}
		out[i].Deps = deps
	}
	return out, nil
}

// gh runs a gh command for a target: `--repo owner/repo` when known (isolated publish has no
// checkout), otherwise from the project's checkout so gh infers the repository.
func gh(t Target, args ...string) run.Result {
	if t.Slug != "" && len(args) > 0 && args[0] == "pr" {
		args = append(args, "--repo", t.Slug)
	}
	return run.Exec(run.Opts{Dir: t.Dir, Timeout: 2 * time.Minute, EnvFilter: run.GHEnviron}, "gh", args...)
}

// requiredChecks reports whether the PR base branch has required status checks, so that
// auto-merge waits for the project's own CI instead of merging immediately.
func requiredChecks(t Target) (bool, string) {
	repo := "{owner}/{repo}"
	if t.Slug != "" {
		repo = t.Slug
	}
	r := run.Exec(run.Opts{Dir: t.Dir, Timeout: time.Minute, EnvFilter: run.GHEnviron}, "gh", "api", "repos/"+repo+"/branches/"+t.Base+"/protection/required_status_checks",
		"--jq", "((.checks // []) | length) + ((.contexts // []) | length)")
	if !r.OK() {
		return false, "sin protección de rama con checks requeridos (o sin permiso para verla)"
	}
	if v := strings.TrimSpace(r.Stdout); v == "0" || v == "" {
		return false, "la protección de rama no exige checks"
	}
	return true, ""
}

// enableAutoMerge turns on auto-merge bound to the approved SHA, or explains why not.
func enableAutoMerge(t Target, url string, out io.Writer) (string, error) {
	if !t.Evidence {
		fmt.Fprintf(out, "  sin auto-merge en %s: sin evidencia runtime (verify) ni criterios de aceptación deterministas; queda para revisión humana\n", t.Name)
		return MergeManual, nil
	}
	if ok, why := requiredChecks(t); !ok {
		fmt.Fprintf(out, "  sin auto-merge en %s: %s en %s; queda para revisión humana\n", t.Name, why, t.Base)
		return MergeManual, nil
	}
	method := "--squash"
	switch strings.ToLower(os.Getenv("WS_MERGE_METHOD")) {
	case "", "squash":
	case "merge":
		method = "--merge"
	case "rebase":
		method = "--rebase"
	default:
		return "", fmt.Errorf("WS_MERGE_METHOD debe ser squash, merge o rebase")
	}
	r := gh(t, "pr", "merge", url, "--auto", method, "--delete-branch", "--match-head-commit", t.SHA)
	if !r.OK() {
		return "", fmt.Errorf("%s: gh pr merge --auto: %s", t.Name, strings.TrimSpace(r.Output))
	}
	fmt.Fprintf(out, "  auto-merge activado en %s, atado a %s (mergea cuando pase el CI del repo)\n", t.Name, short(t.SHA))
	return MergeAuto, nil
}

// openPRs pushes every approved SHA, opens (or reuses) every PR, links them to each other and
// only then enables auto-merge — for projects without pending dependencies. A failure before
// the last step leaves no auto-merge enabled anywhere. Dependents wait (`ws publish --continue`)
// until the PRs they depend on are merged, so merge order follows the dependency graph.
func openPRs(m *manifest.Manifest, in *initiative.Initiative, targets []Target, body string, autoMerge bool, push func(Target) error, out io.Writer) error {
	// What an earlier, interrupted attempt already achieved is reconciled, not discarded: a PR
	// recorded as merged for this very SHA stays merged and is neither pushed nor reopened.
	prevMerged := map[string]bool{}
	for _, t := range targets {
		if in.Merge[t.Name] == MergeMerged && in.SHAs[t.Name] == t.SHA {
			prevMerged[t.Name] = true
			continue
		}
		// GitHub is the source of truth: a PR we recorded may have merged since (or while the
		// previous attempt died). MERGED with the approved SHA into the recorded base counts.
		if url := in.PRs[t.Name]; url != "" {
			if r := gh(t, "pr", "view", url, "--json", "state,headRefOid,baseRefName", "--jq", `.state + " " + .headRefOid + " " + .baseRefName`); r.OK() {
				if f := strings.Fields(r.Stdout); len(f) == 3 && f[0] == "MERGED" && f[1] == t.SHA && f[2] == t.Base {
					prevMerged[t.Name] = true
				}
			}
		}
	}
	for _, t := range targets {
		if prevMerged[t.Name] {
			continue
		}
		if err := push(t); err != nil {
			return fmt.Errorf("%s: push de %s: %w", t.Name, short(t.SHA), err)
		}
	}
	tmpDir, err := os.MkdirTemp("", "ws-pr-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	bodyFile := filepath.Join(tmpDir, "body.md")
	if err := os.WriteFile(bodyFile, []byte(body), 0o644); err != nil {
		return err
	}
	if in.PRs == nil {
		in.PRs = map[string]string{}
	}
	title := fmt.Sprintf("[%s] %s", in.ID, in.Title)
	for _, t := range targets {
		if prevMerged[t.Name] {
			fmt.Fprintf(out, "✓ %s: ya mergeado (%s)\n", t.Name, short(t.SHA))
			continue
		}
		url := ""
		// A PR recorded by an earlier attempt: reuse it if still open for this SHA.
		if prev := in.PRs[t.Name]; prev != "" {
			if r := gh(t, "pr", "view", prev, "--json", "state,headRefOid,baseRefName", "--jq", `.state + " " + .headRefOid + " " + .baseRefName`); r.OK() {
				if f := strings.Fields(r.Stdout); len(f) == 3 && f[0] == "OPEN" && f[1] == t.SHA && f[2] == t.Base {
					url = prev
				}
			}
		}
		// Reuse only an OPEN PR: a closed or merged one for the same branch must not be adopted.
		if r := gh(t, "pr", "view", t.Branch, "--json", "state,url", "--jq", `.state + " " + .url`); url == "" && r.OK() {
			if st, u, ok := strings.Cut(strings.TrimSpace(r.Stdout), " "); ok && st == "OPEN" {
				// the PR must target the recorded base branch of this project
				if b := gh(t, "pr", "view", u, "--json", "baseRefName", "--jq", ".baseRefName"); b.OK() && strings.TrimSpace(b.Stdout) != "" && strings.TrimSpace(b.Stdout) != t.Base {
					return fmt.Errorf("%s: el PR abierto %s apunta a %q y esta publicación va a %q: ciérralo o corrígelo antes de reintentar", t.Name, u, strings.TrimSpace(b.Stdout), t.Base)
				}
				url = u
			}
		}
		if url == "" {
			r := gh(t, "pr", "create", "--base", t.Base, "--head", t.Branch, "--title", title, "--body-file", bodyFile)
			if !r.OK() {
				return fmt.Errorf("%s: gh pr create: %s", t.Name, strings.TrimSpace(r.Output))
			}
			lines := strings.Split(strings.TrimSpace(r.Stdout), "\n")
			url = strings.TrimSpace(lines[len(lines)-1])
		}
		in.PRs[t.Name] = url
		fmt.Fprintf(out, "✓ %s: %s (%s)\n", t.Name, url, short(t.SHA))
		// Each PR is recorded the moment it exists: a failure on the next one loses nothing.
		if err := in.Save(); err != nil {
			return fmt.Errorf("%s: PR creado (%s) pero no se pudo guardar el registro: %w", t.Name, url, err)
		}
	}
	if len(targets) > 1 {
		var b strings.Builder
		b.WriteString(body)
		b.WriteString("\n\n## PRs de esta iniciativa (se mergean en este orden)\n\n")
		for _, t := range targets {
			dep := ""
			if len(t.Deps) > 0 {
				dep = " — espera a " + strings.Join(t.Deps, ", ")
			}
			fmt.Fprintf(&b, "- **%s** `%s`: %s%s\n", t.Name, short(t.SHA), in.PRs[t.Name], dep)
		}
		if err := os.WriteFile(bodyFile, []byte(b.String()), 0o644); err != nil {
			return err
		}
		for _, t := range targets {
			if prevMerged[t.Name] {
				continue
			}
			if r := gh(t, "pr", "edit", in.PRs[t.Name], "--body-file", bodyFile); !r.OK() {
				return fmt.Errorf("%s: gh pr edit (enlaces entre PRs): %s", t.Name, strings.TrimSpace(r.Output))
			}
		}
	}
	if in.SHAs == nil {
		in.SHAs = map[string]string{}
	}
	in.Merge = map[string]string{}
	in.Evidence = map[string]bool{}
	in.Deps = map[string][]string{}
	in.Bases = map[string]string{}
	in.Slugs = map[string]string{}
	for _, t := range targets {
		in.SHAs[t.Name] = t.SHA
		in.Evidence[t.Name] = t.Evidence
		in.Deps[t.Name] = t.Deps
		in.Bases[t.Name] = t.Base
		in.Slugs[t.Name] = t.Slug
		in.Merge[t.Name] = MergePending
		if prevMerged[t.Name] {
			in.Merge[t.Name] = MergeMerged
		}
	}
	// Progress is saved BEFORE any merge is enabled: if enabling fails half way, or the job dies,
	// the record already says which PRs exist, for which SHA and base, so a retry reconciles
	// with GitHub instead of starting blind.
	if err := in.Save(); err != nil {
		return fmt.Errorf("no se pudo guardar el progreso de la publicación: %w", err)
	}
	// ...and committed (and pushed, when the meta-repo has an origin) before any merge is armed:
	// if the job dies after this point, the record already says which PRs exist and for what.
	if err := recordState(m, in, "progreso de publicación", out); err != nil {
		return fmt.Errorf("el progreso de la publicación no quedó registrado en el meta-repo, no se activa ningún merge: %w", err)
	}
	var enabled []Target
	for _, t := range targets {
		if prevMerged[t.Name] {
			continue
		}
		switch {
		case !autoMerge:
			in.Merge[t.Name] = MergeManual
		case len(t.Deps) > 0:
			in.Merge[t.Name] = MergeWaiting
			fmt.Fprintf(out, "  %s: auto-merge en espera hasta que se mergee %s (ws publish --continue)\n", t.Name, strings.Join(t.Deps, ", "))
		default:
			state, err := enableAutoMerge(t, in.PRs[t.Name], out)
			if err != nil {
				// Leave nothing half-armed: switch off auto-merge on PRs already enabled, and keep
				// the record of every PR that exists so a human can see them.
				for _, done := range enabled {
					if r := gh(done, "pr", "merge", in.PRs[done.Name], "--disable-auto"); !r.OK() {
						err = fmt.Errorf("%w; además no se pudo desactivar el auto-merge de %s: %s", err, done.Name, strings.TrimSpace(r.Output))
					}
					in.Merge[done.Name] = MergeManual
				}
				in.Merge[t.Name] = MergeManual
				for _, rest := range targets {
					if st := in.Merge[rest.Name]; st == "" || st == MergePending {
						in.Merge[rest.Name] = MergeManual
					}
				}
				if serr := in.Save(); serr != nil {
					err = fmt.Errorf("%w; y no se pudo guardar el registro: %v", err, serr)
				}
				return err
			}
			if state == MergeAuto {
				enabled = append(enabled, t)
			}
			in.Merge[t.Name] = state
			if serr := in.Save(); serr != nil {
				return fmt.Errorf("%s: auto-merge ya activado pero no se pudo guardar el registro: %w", t.Name, serr)
			}
		}
	}
	return nil
}

// targetsFromRecord rebuilds targets of a shipped initiative from its recorded SHAs.
func targetsFromRecord(m *manifest.Manifest, in *initiative.Initiative) []Target {
	set := map[string]bool{}
	for n := range in.SHAs {
		set[n] = true
	}
	var out []Target
	for _, name := range m.TopoOrder(keysOf(in.SHAs)) {
		p, _ := m.Project(name)
		// Evidence was decided once, by the job that opened the PRs, and recorded; --continue
		// never recomputes it from the initiative's own (artifact-supplied) acceptance list.
		t := Target{Name: name, Base: p.Branch, Branch: in.Branch, SHA: in.SHAs[name], Deps: depsWithin(m, name, set), Evidence: in.Evidence[name], Slug: slugOf(p.Repo)}
		// What was recorded when the PRs were opened wins over today's manifest.
		if b := in.Bases[name]; b != "" {
			t.Base = b
		}
		if sl := in.Slugs[name]; sl != "" {
			t.Slug = sl
		}
		if d, ok := in.Deps[name]; ok {
			t.Deps = d
		}
		if gitx.IsRepo(m.Dir(p)) {
			t.Dir = m.Dir(p)
		}
		out = append(out, t)
	}
	return out
}

func keysOf(mp map[string]string) []string {
	out := make([]string, 0, len(mp))
	for k := range mp {
		out = append(out, k)
	}
	return out
}

// Continue advances merge order: a waiting PR gets auto-merge once every PR it depends on is
// merged; if one of them was closed without merging, it is blocked for a human.
func Continue(m *manifest.Manifest, in *initiative.Initiative, out io.Writer) (bool, error) {
	if len(in.Merge) == 0 {
		return false, nil
	}
	targets := targetsFromRecord(m, in)
	state := func(t Target) string {
		if u := in.PRs[t.Name]; t.Slug != "" && strings.Contains(u, "github.com/") && !strings.Contains(strings.ToLower(u), "github.com/"+strings.ToLower(t.Slug)+"/pull/") {
			fmt.Fprintf(out, "! %s: el PR registrado %s no pertenece al repo %s\n", t.Name, u, t.Slug)
			return "CLOSED"
		}
		r := gh(t, "pr", "view", in.PRs[t.Name], "--json", "state,headRefOid,baseRefName", "--jq", `.state + " " + .headRefOid + " " + .baseRefName`)
		if !r.OK() {
			fmt.Fprintf(out, "! %s: no se pudo leer el estado del PR %s (gh): %s\n", t.Name, in.PRs[t.Name], strings.TrimSpace(r.Output))
			return ""
		}
		f := strings.Fields(r.Stdout)
		if len(f) != 3 {
			fmt.Fprintf(out, "! %s: respuesta inesperada de gh para %s: %q\n", t.Name, in.PRs[t.Name], strings.TrimSpace(r.Stdout))
			return ""
		}
		// Only the PR that carries the approved SHA into the recorded base counts as the
		// prerequisite: something else merged under the same URL (another head, another base)
		// must not unlock its dependents.
		if f[0] == "MERGED" && (f[1] != t.SHA || f[2] != t.Base) {
			fmt.Fprintf(out, "! %s: el PR %s está mergeado pero con %s sobre %s, no con el SHA aprobado %s sobre %s\n", t.Name, in.PRs[t.Name], short(f[1]), f[2], short(t.SHA), t.Base)
			return "CLOSED"
		}
		return f[0]
	}
	changed := false
	byName := map[string]Target{}
	for _, t := range targets {
		byName[t.Name] = t
		if st := state(t); st == "MERGED" && in.Merge[t.Name] != MergeMerged {
			in.Merge[t.Name] = MergeMerged
			changed = true
			fmt.Fprintf(out, "✓ %s: mergeado\n", t.Name)
		}
	}
	for _, t := range targets {
		if in.Merge[t.Name] != MergeWaiting {
			continue
		}
		ready, blocked := true, ""
		for _, d := range t.Deps {
			switch in.Merge[d] {
			case MergeMerged:
			case MergeBlocked:
				blocked = d
			default:
				if st := state(byName[d]); st == "CLOSED" {
					blocked = d
				}
				ready = false
			}
		}
		if blocked != "" {
			in.Merge[t.Name] = MergeBlocked
			changed = true
			fmt.Fprintf(out, "✗ %s: bloqueado, el PR de %s se cerró sin mergear; requiere revisión humana\n", t.Name, blocked)
			continue
		}
		if !ready {
			why := ""
			for _, d := range t.Deps {
				if in.Merge[d] == MergeManual {
					why += fmt.Sprintf(" (%s es de revisión humana: hay que mergearlo a mano)", d)
				}
			}
			fmt.Fprintf(out, "• %s: sigue esperando a %s%s\n", t.Name, strings.Join(t.Deps, ", "), why)
			continue
		}
		st, err := enableAutoMerge(t, in.PRs[t.Name], out)
		if err != nil {
			return changed, err
		}
		in.Merge[t.Name] = st
		changed = true
	}
	if changed {
		if err := in.Save(); err != nil {
			return changed, err
		}
	}
	return changed, nil
}

// HasWaiting reports PRs still waiting for their dependencies to merge.
func HasWaiting(in *initiative.Initiative) bool {
	for _, s := range in.Merge {
		if s == MergeWaiting {
			return true
		}
	}
	return false
}

// Export writes what an isolated publish job needs: one git bundle per project holding its
// approved SHA, approval.json with the SHAs, and the initiative record (requirement, evidence,
// verdicts). Nothing is pushed.
func Export(m *manifest.Manifest, in *initiative.Initiative, targets []Target, autoMerge bool, dir string, out io.Writer) error {
	dst := filepath.Join(dir, in.ID)
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	ref := "refs/ws-export/" + in.ID
	for _, t := range targets {
		if r := run.Git(run.Opts{Dir: t.Dir}, "update-ref", ref, t.SHA); !r.OK() {
			return fmt.Errorf("%s: %s", t.Name, strings.TrimSpace(r.Output))
		}
		r := run.Git(run.Opts{Dir: t.Dir, Timeout: 10 * time.Minute}, "bundle", "create", filepath.Join(dst, t.Name+".bundle"), ref)
		run.Git(run.Opts{Dir: t.Dir}, "update-ref", "-d", ref)
		if !r.OK() {
			return fmt.Errorf("%s: git bundle: %s", t.Name, strings.TrimSpace(r.Output))
		}
	}
	if err := copyTree(in.Dir, filepath.Join(dst, "initiative")); err != nil {
		return err
	}
	digest, err := treeDigest(filepath.Join(dst, "initiative"))
	if err != nil {
		return err
	}
	specHash, err := in.SpecHash()
	if err != nil {
		return err
	}
	ap := Approval{Initiative: in.ID, Title: in.Title, AutoMerge: autoMerge, Approved: time.Now().UTC(), Targets: targets, Record: digest, Spec: specHash}
	b, _ := json.MarshalIndent(ap, "", "  ")
	if err := os.WriteFile(filepath.Join(dst, "approval.json"), b, 0o644); err != nil {
		return err
	}
	if sig, ok := signApproval(b); ok {
		if err := os.WriteFile(filepath.Join(dst, "approval.sig"), []byte(sig), 0o644); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(out, "• %s no está definido: la aprobación sale sin firmar y ws publish no activará auto-merge con ella\n", ApprovalKeyEnv)
	}
	fmt.Fprintf(out, "✓ aprobación exportada en %s (%d proyecto(s)); publícala con `ws publish %s` en un job con el token de escritura\n", dst, len(targets), dir)
	return nil
}

// Publish runs in an isolated job holding the write token: it never executes project code
// nor agents. For each exported approval it fetches the approved SHAs from the bundles,
// pushes exactly those SHAs to the repositories declared in its own committed ws.yaml, records
// the initiative in the meta-repo and opens the PRs (auto-merge only with evidence and required
// checks, in dependency order). The project's own CI, required by branch protection, is the
// deterministic gate for code this job never runs.
func Publish(m *manifest.Manifest, dir string, autoMerge bool, out io.Writer) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	// Nothing is written to the meta-repo before the WHOLE artifact is authenticated: every
	// approval passes the same check (readable, well-formed, signature, signed record digest)
	// before any record is imported. If one fails, no record of the artifact is imported.
	type checked struct {
		dir    string
		ap     Approval
		signed bool
	}
	var approvals []checked
	var failures []error
	authFailed := false
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), "_") {
			continue
		}
		apDir := filepath.Join(dir, e.Name())
		ap, signed, found, aerr := authenticateApproval(apDir, e.Name())
		if !found {
			continue
		}
		if aerr != nil {
			authFailed = true
			failures = append(failures, fmt.Errorf("%s: %w", e.Name(), aerr))
			// e.Name() is attacker-controlled text: nothing in the meta-repo is touched on its account.
			fmt.Fprintf(out, "✗ %s: %v\n", e.Name(), aerr)
			continue
		}
		approvals = append(approvals, checked{apDir, ap, signed})
	}
	if authFailed {
		// An artifact with one approval that fails authentication is not trusted at all: no
		// record is imported, nothing is published and the meta-repo is not touched.
		fmt.Fprintln(out, "• hay aprobaciones que no se pudieron autenticar: no se importan los registros de iniciativas del artefacto ni se publica ninguna aprobación")
		return errors.Join(failures...)
	}
	if err := importRecords(m, dir, out); err != nil {
		return err
	}
	published := 0
	for _, c := range approvals {
		ap, signed := c.ap, c.signed
		// One bad approval must not keep the others from publishing: errors are collected.
		merge := autoMerge
		if autoMerge && !signed {
			fmt.Fprintf(out, "• %s: aprobación sin firmar (o job sin %s): los PRs se abren sin auto-merge, para revisión humana\n", ap.Initiative, ApprovalKeyEnv)
			merge = false
		}
		// The reopen after a failure commits the initiative directory: only allowed when it was
		// clean and committed before this publication, so everything in it was written by publish
		// from authenticated content.
		cleanBefore := false
		if in, lerr := initiative.Load(m, ap.Initiative); lerr == nil {
			cleanBefore = in.SpecCommittedAt(m.Root, "HEAD") == nil && initiativeDirClean(m, in) == nil
		}
		if err := publishOne(m, c.dir, ap, merge, signed, out); err != nil {
			fmt.Fprintf(out, "✗ %s: %v\n", ap.Initiative, err)
			failures = append(failures, fmt.Errorf("%s: %w", ap.Initiative, err))
			if signed && cleanBefore { // only an authenticated approval may change the committed record
				reopenAfterFailedPublish(m, ap.Initiative, out)
			}
			continue
		}
		published++
	}
	if published == 0 && len(failures) == 0 {
		fmt.Fprintln(out, "(no hay aprobaciones que publicar)")
	}
	return errors.Join(failures...)
}

// initiativeDirClean fails if the initiative directory has uncommitted or untracked changes:
// the publish job commits that directory, and must never sweep in an edit nobody reviewed.
func initiativeDirClean(m *manifest.Manifest, in *initiative.Initiative) error {
	rel, err := filepath.Rel(m.Root, in.Dir)
	if err != nil {
		return err
	}
	r := run.Git(run.Opts{Dir: m.Root}, "status", "--porcelain", "--untracked-files=all", "--", filepath.ToSlash(rel))
	if !r.OK() {
		return fmt.Errorf("meta-repo: git status: %s", strings.TrimSpace(r.Output))
	}
	if strings.TrimSpace(r.Stdout) != "" {
		return fmt.Errorf("hay cambios locales sin commitear en %s", filepath.ToSlash(rel))
	}
	return nil
}

// authenticateApproval reads and checks one exported approval: found is false only when the
// directory holds no approval.json at all; any other problem (unreadable, malformed, id
// mismatch, bad signature, signed record digest mismatch) is an authentication failure.
func authenticateApproval(apDir, name string) (ap Approval, signed, found bool, err error) {
	raw, rerr := os.ReadFile(filepath.Join(apDir, "approval.json"))
	if errors.Is(rerr, fs.ErrNotExist) {
		return ap, false, false, nil
	}
	if rerr != nil {
		return ap, false, true, fmt.Errorf("aprobación ilegible: %w", rerr)
	}
	if err := json.Unmarshal(raw, &ap); err != nil {
		return ap, false, true, fmt.Errorf("aprobación inválida: %w", err)
	}
	if ap.Initiative != name || !idRe.MatchString(ap.Initiative) || len(ap.Targets) == 0 {
		return ap, false, true, fmt.Errorf("aprobación inválida")
	}
	signed, verr := verifyApproval(apDir, raw)
	if verr != nil {
		return ap, false, true, verr
	}
	if signed {
		if d, derr := treeDigest(filepath.Join(apDir, "initiative")); derr != nil || d != ap.Record {
			return ap, false, true, fmt.Errorf("el registro de la iniciativa no coincide con el firmado en la aprobación")
		}
	}
	return ap, signed, true, nil
}

func publishOne(m *manifest.Manifest, apDir string, ap Approval, autoMerge, signed bool, out io.Writer) error {
	// The initiative record travels with the approval; the repositories, branches and the
	// dependency graph come from this job's own committed ws.yaml, never from the approval.
	// Neither a signed nor an unsigned approval can create an initiative: it must already be
	// committed in the meta-repo (a human creates it, or merges the proposal PR).
	in, err := initiative.Load(m, ap.Initiative)
	if err != nil {
		return fmt.Errorf("la iniciativa %s no está commiteada en el meta-repo: una aprobación no puede crearla (un humano la crea, o mergea el PR de propuesta): %w", ap.Initiative, err)
	}
	// What a human decided in the meta-repo while evaluate ran wins over any artifact.
	if in.Status == initiative.StatusNeedsHuman || in.Status == initiative.StatusShipped {
		return fmt.Errorf("la iniciativa está en %s en el meta-repo: un humano debe reabrirla antes de publicar", in.Status)
	}
	if err := in.SpecCommittedAt(m.Root, "HEAD"); err != nil {
		return fmt.Errorf("la especificación de %s no está commiteada tal cual en el meta-repo: %w", in.ID, err)
	}
	if err := initiativeDirClean(m, in); err != nil {
		return fmt.Errorf("%w: publish no los commitea; commitéalos o descártalos antes de publicar", err)
	}
	cur, herr := in.SpecHash()
	if herr != nil {
		return herr
	}
	if ap.Spec == "" || ap.Spec != cur {
		return fmt.Errorf("la especificación commiteada (requerimiento o criterios de aceptación) cambió desde que se evaluó: los veredictos no corresponden a ella; hay que volver a evaluar")
	}
	if signed {
		// Even a signed approval cannot rewrite a specification: only verdicts, evidence and a
		// bounded status are taken.
		if _, err := mergeRecordState(m, filepath.Join(apDir, "initiative"), in); err != nil {
			return err
		}
		// The evaluate job may report needs-human (3 FAILs): that is a stop, not something to
		// publish over.
		if in.Status == initiative.StatusNeedsHuman {
			return fmt.Errorf("la evaluación dejó la iniciativa en needs-human: un humano debe revisarla, no se publica")
		}
	} else if rec, rerr := initiative.LoadAt(m, filepath.Join(apDir, "initiative"), in.ID); rerr != nil || rec.Status == initiative.StatusNeedsHuman {
		// Unsigned content is never imported, but a stop it reports is honoured (fail-safe).
		return fmt.Errorf("la evaluación dejó la iniciativa en needs-human (o su registro es ilegible): no se publica")
	}
	// Nothing about where to push comes from the artifact: the branch is always ws/<id>.
	if in.Branch != "ws/"+in.ID {
		return fmt.Errorf("la rama de la iniciativa es %q y debe ser %q: la aprobación no decide dónde se pushea", in.Branch, "ws/"+in.ID)
	}
	tmp, err := os.MkdirTemp("", "ws-publish-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	set := map[string]bool{}
	for _, t := range ap.Targets {
		set[t.Name] = true
	}
	var targets []Target
	for _, a := range ap.Targets {
		p, ok := m.Project(a.Name)
		if !ok || !contains(in.Projects, a.Name) {
			return fmt.Errorf("la aprobación incluye %q, que no es un proyecto de la iniciativa en ws.yaml", a.Name)
		}
		if in.Branch == p.Branch {
			return fmt.Errorf("%s: la rama de la iniciativa coincide con la rama base %q", a.Name, p.Branch)
		}
		repoDir := filepath.Join(tmp, a.Name+".git")
		if r := run.Git(run.Opts{}, "init", "-q", "--bare", repoDir); !r.OK() {
			return fmt.Errorf("%s: %s", a.Name, strings.TrimSpace(r.Output))
		}
		bundle := filepath.Join(apDir, a.Name+".bundle")
		if r := run.Git(run.Opts{Dir: repoDir, Timeout: 10 * time.Minute}, "fetch", "-q", bundle, "refs/ws-export/"+ap.Initiative+":refs/ws/approved"); !r.OK() {
			return fmt.Errorf("%s: el bundle no contiene la aprobación: %s", a.Name, strings.TrimSpace(r.Output))
		}
		got := run.Git(run.Opts{Dir: repoDir}, "rev-parse", "refs/ws/approved")
		if !got.OK() || strings.TrimSpace(got.Stdout) != a.SHA {
			return fmt.Errorf("%s: el bundle apunta a %s y la aprobación a %s", a.Name, strings.TrimSpace(got.Stdout), a.SHA)
		}
		// The approved SHA must descend from the real base branch of this repo (fetched here) and
		// add commits to it: it can never be the base itself or unrelated history.
		if r := run.Git(run.Opts{Dir: repoDir, Timeout: 10 * time.Minute}, "fetch", "-q", p.Repo, p.Branch+":refs/ws/base"); !r.OK() {
			return fmt.Errorf("%s: no se pudo leer la rama base %s de %s: %s", a.Name, p.Branch, p.Repo, strings.TrimSpace(r.Output))
		}
		if r := run.Git(run.Opts{Dir: repoDir}, "merge-base", "--is-ancestor", "refs/ws/base", "refs/ws/approved"); !r.OK() {
			return fmt.Errorf("%s: el SHA aprobado %s no desciende de la rama base %s (¿cambió la base? vuelve a evaluar)", a.Name, short(a.SHA), p.Branch)
		}
		if r := run.Git(run.Opts{Dir: repoDir}, "rev-parse", "refs/ws/base"); strings.TrimSpace(r.Stdout) == a.SHA {
			return fmt.Errorf("%s: el SHA aprobado es la propia rama base: no hay nada que publicar", a.Name)
		}
		// Changes to CI/automation definitions never travel through an unattended publish: with the
		// write token they could widen their own permissions. A human reviews them.
		if r := run.Git(run.Opts{Dir: repoDir}, "diff", "-z", "--name-only", "--no-renames", "refs/ws/base...refs/ws/approved"); !r.OK() {
			return fmt.Errorf("%s: no se pudo leer el diff del SHA aprobado: %s", a.Name, strings.TrimSpace(r.Output))
		} else {
			for _, f := range strings.Split(r.Stdout, "\x00") {
				low := strings.ToLower(strings.TrimSpace(f))
				// ".github" itself (a file or a symlink) counts too, not only paths below it.
				if low == ".github" || strings.HasPrefix(low, ".github/") || strings.HasPrefix(low, ".gitlab") {
					return fmt.Errorf("%s: el SHA aprobado modifica %s; los cambios de CI/automatización no se publican sin revisión humana (hazlo con ws ship local)", a.Name, f)
				}
			}
		}
		// Evidence for auto-merge is decided by this job's own ws.yaml, not by the artifact:
		// only a project with runtime verification configured here qualifies.
		targets = append(targets, Target{Name: a.Name, Base: p.Branch, Branch: in.Branch, SHA: a.SHA, Deps: depsWithin(m, a.Name, set),
			Evidence: p.Verify != nil, Dir: repoDir, Slug: slugOf(p.Repo)})
		targets[len(targets)-1].Dir = "" // gh runs with --repo; the bare repo is only for pushing
		if targets[len(targets)-1].Slug == "" {
			return fmt.Errorf("%s: la publicación aislada necesita un repo de GitHub en ws.yaml (repo: %s)", a.Name, p.Repo)
		}
	}
	pushFrom := func(t Target) error {
		p, _ := m.Project(t.Name)
		bare := filepath.Join(tmp, t.Name+".git")
		// ws/<id> belongs to ws. A re-evaluation after a failed publication rebuilds the branch from
		// the base, so its approved SHA need not descend from what an earlier attempt pushed: the
		// branch is replaced, but only from the value read just now (lease), never blindly.
		ref := "refs/heads/" + t.Branch
		ls := run.Git(run.Opts{Dir: bare, Timeout: 2 * time.Minute}, "ls-remote", p.Repo, ref)
		if !ls.OK() {
			return fmt.Errorf("ls-remote: %s", strings.TrimSpace(ls.Output))
		}
		seen := ""
		if f := strings.Fields(ls.Stdout); len(f) >= 2 && f[1] == ref {
			seen = f[0]
		}
		if seen == t.SHA {
			return nil
		}
		r := run.Git(run.Opts{Dir: bare, Timeout: 10 * time.Minute}, "push", "-q", "--force-with-lease="+ref+":"+seen, p.Repo, t.SHA+":"+ref)
		if !r.OK() {
			return errors.New(strings.TrimSpace(r.Output))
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
	if err := openPRs(m, in, m2Order(m, targets), body, autoMerge && ap.AutoMerge, pushFrom, out); err != nil {
		return err
	}
	in.Status = initiative.StatusShipped
	if err := in.Save(); err != nil {
		return err
	}
	return recordShipped(m, in, out)
}

func m2Order(m *manifest.Manifest, ts []Target) []Target {
	by := map[string]Target{}
	var names []string
	for _, t := range ts {
		by[t.Name] = t
		names = append(names, t.Name)
	}
	var out []Target
	for _, n := range m.TopoOrder(names) {
		out = append(out, by[n])
	}
	return out
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,100}$`)

// ExportRecords copies every initiative record to dir/_initiatives for the publish job.
func ExportRecords(m *manifest.Manifest, dir string) error {
	src := initiative.Root(m)
	if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	dst := filepath.Join(dir, "_initiatives")
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if err := copyTree(src, dst); err != nil {
		return err
	}
	digest, err := treeDigest(dst)
	if err != nil {
		return err
	}
	sigPath := filepath.Join(dir, "_initiatives.sig")
	os.Remove(sigPath)
	if sig, ok := signApproval([]byte(digest)); ok {
		return os.WriteFile(sigPath, []byte(sig), 0o644)
	}
	fmt.Fprintf(os.Stderr, "• %s no está definido: _initiatives sale sin firmar y ws publish no importará sus registros\n", ApprovalKeyEnv)
	return nil
}

// treeDigest is a content digest of the regular files under dir (relative names included).
func treeDigest(dir string) (string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			rel, _ := filepath.Rel(dir, p)
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(files)
	h := sha256.New()
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s\x00%d\x00", f, len(b))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// importRecords brings exported initiative records into the meta-repo and commits them.
func importRecords(m *manifest.Manifest, dir string, out io.Writer) error {
	src := filepath.Join(dir, "_initiatives")
	if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	// The records come from the job that ran agents and project code: they are imported only if
	// their digest carries a valid signature, and checked before anything is written.
	digest, err := treeDigest(src)
	if err != nil {
		return err
	}
	sigRaw, serr := os.ReadFile(filepath.Join(dir, "_initiatives.sig"))
	want, ok := signApproval([]byte(digest))
	switch {
	case !ok:
		fmt.Fprintf(out, "• registros de iniciativas sin autenticar (%s no está definido): no se importan\n", ApprovalKeyEnv)
		return nil
	case serr != nil || !hmac.Equal([]byte(want), []byte(strings.TrimSpace(string(sigRaw)))):
		return fmt.Errorf("los registros de iniciativas del artefacto no tienen una firma válida: no se importa nada")
	}
	ents, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	var imported []string // only these paths are committed, never other local changes
	for _, e := range ents {
		if !e.IsDir() || !idRe.MatchString(e.Name()) {
			fmt.Fprintf(out, "• registro ignorado en la aprobación: %q\n", e.Name())
			continue
		}
		recDir := filepath.Join(src, e.Name())
		prev, perr := initiative.Load(m, e.Name())
		if perr != nil {
			// The artifact never creates an initiative: a new one is only PROPOSED, as a pull
			// request to the meta-repo that a human reviews and merges.
			if err := proposeInitiative(m, recDir, e.Name(), out); err != nil {
				fmt.Fprintf(out, "• %s: propuesta no publicada: %v\n", e.Name(), err)
			}
			continue
		}
		applied, err := mergeRecordState(m, recDir, prev)
		if err != nil {
			return fmt.Errorf("%s: %w", e.Name(), err)
		}
		if !applied {
			continue
		}
		// only what the merge may have written: never requirement.md or anything else
		for _, f := range []string{"initiative.yaml", "verdicts", "evidence"} {
			if _, serr := os.Stat(filepath.Join(prev.Dir, f)); serr == nil {
				imported = append(imported, filepath.ToSlash(filepath.Join("initiatives", e.Name(), f)))
			}
		}
	}
	if len(imported) == 0 {
		return nil
	}
	gitm := func(args ...string) run.Result { return run.Git(run.Opts{Dir: m.Root}, args...) }
	if r := gitm(append([]string{"add", "--"}, imported...)...); !r.OK() {
		return fmt.Errorf("meta-repo: git add initiatives: %s", strings.TrimSpace(r.Output))
	}
	if r := gitm(append([]string{"diff", "--cached", "--quiet", "--"}, imported...)...); r.ExitCode != 1 {
		return nil
	}
	if r := gitm(append([]string{"commit", "-m", "ws loop: estado de iniciativas", "--"}, imported...)...); !r.OK() {
		return fmt.Errorf("meta-repo: commit de iniciativas: %s", strings.TrimSpace(r.Output))
	}
	fmt.Fprintln(out, "✓ registros de iniciativas del loop commiteados en el meta-repo")
	return nil
}

// ContinueAll advances merge order for every shipped initiative with waiting PRs.
func ContinueAll(m *manifest.Manifest, out io.Writer) error {
	list, err := initiative.List(m)
	if err != nil {
		return err
	}
	for _, in := range list {
		if in.Status != initiative.StatusShipped || !HasWaiting(in) {
			continue
		}
		fmt.Fprintf(out, "· %s\n", in.ID)
		changed, err := Continue(m, in, out)
		if err != nil {
			return fmt.Errorf("%s: %w", in.ID, err)
		}
		if changed {
			if err := recordShipped(m, in, out); err != nil {
				return err
			}
		}
	}
	return nil
}

// reopenAfterFailedPublish returns an initiative that was exported as approved to in-progress
// when its publish fails (e.g. the base moved while evaluating), so the loop evaluates it again
// instead of skipping an `approved` initiative forever.
func reopenAfterFailedPublish(m *manifest.Manifest, id string, out io.Writer) {
	in, err := initiative.Load(m, id)
	if err != nil || in.Status != initiative.StatusApproved {
		return
	}
	in.Status = initiative.StatusInProgress
	if err := in.Save(); err != nil {
		fmt.Fprintf(out, "! %s: no se pudo devolver la iniciativa a in-progress: %v\n", id, err)
		return
	}
	if err := recordState(m, in, "publicación fallida, vuelve a in-progress", out); err != nil {
		fmt.Fprintf(out, "! %s: no se pudo devolver la iniciativa a in-progress: %v\n", id, err)
		return
	}
	fmt.Fprintf(out, "• %s: la publicación falló; la iniciativa vuelve a in-progress y el loop la evaluará de nuevo\n", id)
}

// artifactStatuses are the states the evaluate job may report for an initiative that already
// exists. Never "shipped" (only the publish job decides that) and never an exit from
// needs-human (only a human reopens).
var artifactStatuses = map[string]bool{
	initiative.StatusInProgress: true, initiative.StatusVerified: true,
	initiative.StatusApproved: true, initiative.StatusNeedsHuman: true,
}

// mergeRecordState takes from an artifact record ONLY what the evaluate job legitimately
// produces for an initiative already committed in the meta-repo: its verdicts, its evidence and
// a status inside artifactStatuses. The specification (requirement, accept, projects, source,
// auto, dedupe key...) and the publication state stay exactly as committed.
func mergeRecordState(m *manifest.Manifest, recDir string, prev *initiative.Initiative) (bool, error) {
	// Nothing at all is taken for an initiative a human decided on (needs-human) or that already
	// shipped, nor for a record whose specification is not the committed one.
	if prev.Status == initiative.StatusShipped || prev.Status == initiative.StatusNeedsHuman {
		return false, nil
	}
	if err := prev.SpecCommittedAt(m.Root, "HEAD"); err != nil {
		fmt.Fprintf(os.Stderr, "! %s: la especificación local no está commiteada, se ignora el registro del artefacto: %v\n", prev.ID, err)
		return false, nil
	}
	// Only a clean initiative directory receives the record: then everything committed
	// afterwards under it was written from the authenticated record, never a local edit.
	if err := initiativeDirClean(m, prev); err != nil {
		fmt.Fprintf(os.Stderr, "! %s: %v, se ignora el registro del artefacto\n", prev.ID, err)
		return false, nil
	}
	art, err := initiative.LoadAt(m, recDir, prev.ID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "! %s: el registro del artefacto es ilegible, se ignora: %v\n", prev.ID, err)
		return false, nil
	}
	if ah, e1 := art.SpecHash(); e1 != nil {
		fmt.Fprintf(os.Stderr, "! %s: el registro del artefacto no tiene requerimiento legible, se ignora: %v\n", prev.ID, e1)
		return false, nil
	} else if ph, e2 := prev.SpecHash(); e2 != nil || ah != ph {
		fmt.Fprintf(os.Stderr, "! %s: la especificación del artefacto no es la commiteada, se ignora su registro\n", prev.ID)
		return false, nil
	}
	for _, sub := range []string{"verdicts", "evidence"} {
		from := filepath.Join(recDir, sub)
		if st, err := os.Stat(from); err != nil || !st.IsDir() {
			continue
		}
		if err := copyTree(from, filepath.Join(prev.Dir, sub)); err != nil {
			return false, err
		}
	}
	if artifactStatuses[art.Status] && art.Status != prev.Status {
		prev.Status = art.Status
		return true, prev.Save()
	}
	return true, nil
}

// proposeInitiative turns an initiative that exists only in the artifact (a fuzz finding) into
// a pull request against the meta-repo, with the specification sanitized: nothing is committed
// to the base branch, and the loop will only run it after a human merges that PR.
func proposeInitiative(m *manifest.Manifest, recDir, id string, out io.Writer) error {
	art, err := initiative.LoadAt(m, recDir, id)
	if err != nil {
		return fmt.Errorf("registro inválido: %w", err)
	}
	if art.Source != initiative.SourceFuzz {
		return fmt.Errorf("solo se proponen hallazgos del fuzzer desde un artefacto (source=%q)", art.Source)
	}
	req, err := os.ReadFile(filepath.Join(recDir, "requirement.md"))
	if err != nil {
		return fmt.Errorf("sin requirement.md: %w", err)
	}
	if list, err := initiative.List(m); err == nil && art.DedupeKey != "" {
		for _, in := range list {
			if in.DedupeKey == art.DedupeKey && in.Status != initiative.StatusShipped {
				return fmt.Errorf("ya existe %s para el mismo hallazgo", in.ID)
			}
		}
	}
	if r := run.Git(run.Opts{Dir: m.Root}, "remote", "get-url", "origin"); !r.OK() {
		return fmt.Errorf("el meta-repo no tiene origin: no hay dónde abrir el PR de revisión")
	}
	key := art.DedupeKey
	if key == "" {
		key = id
	}
	sum := sha256.Sum256([]byte(key))
	branch := "ws/finding-" + hex.EncodeToString(sum[:6])
	baseBranch := strings.TrimSpace(run.Git(run.Opts{Dir: m.Root}, "rev-parse", "--abbrev-ref", "HEAD").Stdout)
	ghm := func(args ...string) run.Result {
		return run.Exec(run.Opts{Dir: m.Root, Timeout: 2 * time.Minute, EnvFilter: run.GHEnviron}, "gh", args...)
	}
	if r := ghm("pr", "view", branch, "--json", "state", "--jq", ".state"); r.OK() && strings.TrimSpace(r.Stdout) == "OPEN" {
		return fmt.Errorf("ya hay un PR abierto para este hallazgo (%s)", branch)
	}
	tmp, err := os.MkdirTemp("", "ws-propose-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	wt := filepath.Join(tmp, "wt")
	if r := run.Git(run.Opts{Dir: m.Root}, "worktree", "add", "-q", "--detach", wt, "HEAD"); !r.OK() {
		return fmt.Errorf("git worktree: %s", strings.TrimSpace(r.Output))
	}
	defer func() {
		run.Git(run.Opts{Dir: m.Root}, "worktree", "remove", "--force", wt)
		run.Git(run.Opts{Dir: m.Root}, "worktree", "prune")
	}()
	// Sanitized: only the fields a finding needs; no publication state, always open.
	clean := &initiative.Initiative{ID: art.ID, Title: art.Title, Projects: art.Projects, Branch: "ws/" + art.ID,
		Status: initiative.StatusOpen, Source: initiative.SourceFuzz, Auto: art.Auto, DedupeKey: art.DedupeKey,
		Accept: art.Accept, RequirementSHA: art.RequirementSHA, Created: art.Created}
	dst := filepath.Join(wt, "initiatives", id)
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	clean.Dir = dst
	if err := clean.Save(); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dst, "requirement.md"), req, 0o644); err != nil {
		return err
	}
	gw := func(args ...string) run.Result { return run.Git(run.Opts{Dir: wt}, args...) }
	if r := gw("add", "--", "initiatives/"+id); !r.OK() {
		return fmt.Errorf("git add: %s", strings.TrimSpace(r.Output))
	}
	if r := gw("-c", "user.name=ws-bot", "-c", "user.email=ws-bot@users.noreply.github.com", "commit", "-q", "-m", "ws: propuesta de iniciativa "+id); !r.OK() {
		return fmt.Errorf("git commit: %s", strings.TrimSpace(r.Output))
	}
	if r := gw("push", "-q", "--force", "origin", "HEAD:refs/heads/"+branch); !r.OK() {
		return fmt.Errorf("git push: %s", strings.TrimSpace(r.Output))
	}
	body := "Hallazgo del fuzzer propuesto por el loop. **Revisa el requerimiento y los criterios `accept` (comandos que el loop ejecutará sin supervisión) antes de mergear.** " +
		"El loop solo trabajará esta iniciativa cuando este PR esté mergeado.\n"
	r := ghm("pr", "create", "--base", baseBranch, "--head", branch, "--title", "[ws] "+art.Title, "--body", body)
	if !r.OK() {
		return fmt.Errorf("gh pr create: %s", strings.TrimSpace(r.Output))
	}
	fmt.Fprintf(out, "✓ %s: propuesta abierta para revisión humana: %s\n", id, strings.TrimSpace(r.Stdout))
	return nil
}
