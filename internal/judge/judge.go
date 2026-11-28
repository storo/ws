// Package judge implements the blind-judge protocol: no task is done until an independent
// reviewer, given only the requirement, the diff and the commands, returns PASS.
package judge

import (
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
	"github.com/storo/ws/internal/integrity"
	"github.com/storo/ws/internal/manifest"
	"github.com/storo/ws/internal/run"
)

// Prompt is the judge prompt, used verbatim. Placeholders are replaced, nothing else.
const Prompt = `You are an independent reviewer. You did not write this code and you have no
information about how or by whom it was produced.

REQUIREMENT:
{{REQUIREMENT}}

CHANGED FILES:
{{CHANGED_FILES}}

BUILD/TEST COMMANDS:
{{COMMANDS}}

Your job is to find reasons this FAILS, not to confirm that it works.

Procedure:
1. Read every changed file and every file it interacts with.
2. Run the build and the full test suite yourself. Trust no claim about their status.
3. Check each acceptance criterion one by one against behavior you personally observed.
4. Hunt specifically for: swallowed errors, silent failures, missing edge cases
   (empty, nil, zero, concurrent, duplicate, unicode), tests that assert nothing or
   mock the very thing under test, requirements quietly dropped, and scope nobody
   asked for.

The default verdict is FAIL. Return PASS only if you observed direct evidence for
every single criterion. Absence of evidence is FAIL. Plausible-looking code is FAIL.

Output exactly this format:
VERDICT: PASS | FAIL
EVIDENCE: <command executed -> observed output, per criterion>
DEFECTS: <numbered list; each with file:line and why it violates the requirement>
`

const (
	PASS = "PASS"
	FAIL = "FAIL"
)

// StateDir holds packets and fingerprints outside anything handed to the judge.
func StateDir(m *manifest.Manifest, id string) string {
	return filepath.Join(m.Root, ".ws", "judge", id)
}

type roundMeta struct {
	Round        int               `json:"round"`
	Created      time.Time         `json:"created"`
	Fingerprints map[string]string `json:"fingerprints"`
	Requirement  string            `json:"requirement_hash"`
	Config       string            `json:"config_hash"`
}

// Verdict binds a judge's decision to the code (fingerprints), the requirement and acceptance
// commands it was judged against, and the protected configuration (ws.yaml, rules, verifier).
type Verdict struct {
	Round        int               `json:"round"`
	Verdict      string            `json:"verdict"`
	Recorded     time.Time         `json:"recorded"`
	Fingerprints map[string]string `json:"fingerprints"`
	Requirement  string            `json:"requirement_hash"`
	Config       string            `json:"config_hash"`
	File         string            `json:"-"`
}

// stateHashes returns the requirement and configuration hashes a verdict is bound to.
func stateHashes(m *manifest.Manifest, in *initiative.Initiative) (string, string, error) {
	req, err := in.RequirementHash()
	if err != nil {
		return "", "", err
	}
	cfg, err := integrity.ConfigHash(m.Root)
	if err != nil {
		return "", "", err
	}
	return req, cfg, nil
}

// Verdicts returns recorded verdicts ordered by round.
func Verdicts(in *initiative.Initiative) ([]Verdict, error) {
	entries, err := os.ReadDir(in.VerdictsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Verdict
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(in.VerdictsDir(), e.Name()))
		if err != nil {
			return nil, err
		}
		var v Verdict
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		v.File = strings.TrimSuffix(filepath.Join(in.VerdictsDir(), e.Name()), ".json") + ".md"
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Round < out[j].Round })
	return out, nil
}

func failCount(vs []Verdict) int {
	n := 0
	for _, v := range vs {
		if v.Verdict == FAIL {
			n++
		}
	}
	return n
}

// Fingerprints of every cloned project in the initiative scope.
func Fingerprints(m *manifest.Manifest, in *initiative.Initiative) (map[string]string, error) {
	out := map[string]string{}
	for _, name := range in.Scope(m) {
		p, _ := m.Project(name)
		dir := m.Dir(p)
		if !gitx.IsRepo(dir) {
			return nil, fmt.Errorf("proyecto %s no clonado (ws sync)", name)
		}
		fp, err := gitx.Fingerprint(dir)
		if err != nil {
			return nil, err
		}
		out[name] = fp
	}
	return out, nil
}

// Packet builds the blind packet: requirement verbatim, raw diffs and commands. Nothing else:
// no summaries, no test output, no evidence, no earlier verdicts.
func Packet(m *manifest.Manifest, in *initiative.Initiative) (string, int, error) {
	if err := in.CheckRequirement(); err != nil {
		return "", 0, err
	}
	if err := in.SpecCommitted(m.Root); err != nil {
		return "", 0, err
	}
	vs, err := Verdicts(in)
	if err != nil {
		return "", 0, err
	}
	if f := failCount(vs); f >= m.Agent.MaxJudgeRounds {
		in.Status = initiative.StatusNeedsHuman
		if err := in.Save(); err != nil {
			return "", 0, fmt.Errorf("no se pudo registrar needs-human en %s: %w", in.ID, err)
		}
		return "", 0, fmt.Errorf("la iniciativa %s acumuló %d FAIL (máximo %d): se entrega a un humano con los veredictos en %s", in.ID, f, m.Agent.MaxJudgeRounds, in.VerdictsDir())
	}
	round := len(vs) + 1
	req, err := in.Requirement()
	if err != nil {
		return "", 0, err
	}
	var changed strings.Builder
	var cmds strings.Builder
	fmt.Fprintf(&cmds, "Desde la raíz del workspace (%s):\n", m.Root)
	fmt.Fprintf(&cmds, "  ws check --initiative %s   (incluye los criterios de aceptación deterministas)\n", in.ID)
	hasVerify := false
	anyDiff := false
	for _, name := range in.Scope(m) {
		p, _ := m.Project(name)
		dir := m.Dir(p)
		if !gitx.IsRepo(dir) {
			return "", 0, fmt.Errorf("proyecto %s no clonado (ws sync)", name)
		}
		if dirty, err := gitx.Dirty(dir); err != nil {
			return "", 0, err
		} else if dirty {
			return "", 0, fmt.Errorf("%s tiene cambios sin commitear: lo juzgado debe ser exactamente lo que se mergea (ws initiative commit %s)", name, in.ID)
		}
		// Dependents of the initiative stay on their base branch; its own projects must be on its branch.
		if cur, err := gitx.CurrentBranch(dir); err != nil {
			return "", 0, err
		} else if cur != in.Branch && containsStr(in.Projects, name) {
			return "", 0, fmt.Errorf("%s está en la rama %q y la iniciativa %s es de %q: juzgaría el diff de otro trabajo y gastaría una ronda (ws initiative start %s)", name, cur, in.ID, in.Branch, in.ID)
		}
		base, err := gitx.BaseRef(dir, p.Branch)
		if err != nil {
			return "", 0, err
		}
		diff, err := gitx.Diff(dir, base)
		if err != nil {
			return "", 0, err
		}
		if strings.TrimSpace(diff) != "" {
			anyDiff = true
			fmt.Fprintf(&changed, "### %s — %s (diff contra %s)\n```diff\n%s\n```\n\n", name, p.Path, base, strings.TrimRight(diff, "\n"))
		}
		if len(p.Checks) > 0 {
			fmt.Fprintf(&cmds, "En %s:\n", p.Path)
			for _, c := range p.Checks {
				fmt.Fprintf(&cmds, "  %s\n", c.Run)
			}
		}
		for _, a := range in.Accept {
			if a.Project == name {
				fmt.Fprintf(&cmds, "  %s   (criterio de aceptación: debe terminar con exit 0)\n", a.Run)
			}
		}
		if p.Verify != nil {
			hasVerify = true
		}
	}
	if !anyDiff {
		return "", 0, fmt.Errorf("no hay cambios en el alcance de %s: nada que juzgar", in.ID)
	}
	if hasVerify {
		fmt.Fprintf(&cmds, "Verificación runtime (levanta las apps y guarda capturas/logs):\n  ws verify %s\n", in.ID)
	}
	packet := strings.NewReplacer(
		"{{REQUIREMENT}}", strings.TrimRight(req, "\n"),
		"{{CHANGED_FILES}}", strings.TrimRight(changed.String(), "\n"),
		"{{COMMANDS}}", strings.TrimRight(cmds.String(), "\n"),
	).Replace(Prompt)

	fps, err := Fingerprints(m, in)
	if err != nil {
		return "", 0, err
	}
	reqHash, cfgHash, err := stateHashes(m, in)
	if err != nil {
		return "", 0, err
	}
	sd := StateDir(m, in.ID)
	if err := os.MkdirAll(sd, 0o755); err != nil {
		return "", 0, err
	}
	meta, _ := json.MarshalIndent(roundMeta{Round: round, Created: time.Now().UTC(), Fingerprints: fps, Requirement: reqHash, Config: cfgHash}, "", "  ")
	if err := os.WriteFile(filepath.Join(sd, fmt.Sprintf("round-%d.json", round)), meta, 0o644); err != nil {
		return "", 0, err
	}
	if err := os.WriteFile(filepath.Join(sd, fmt.Sprintf("round-%d.packet.md", round)), []byte(packet), 0o644); err != nil {
		return "", 0, err
	}
	return packet, round, nil
}

var (
	verdictLine = regexp.MustCompile(`(?m)^[\s*_#>-]*VERDICT[\s*_]*:(.*)$`)
	evidenceRe  = regexp.MustCompile(`(?m)^[\s*_#>-]*EVIDENCE[\s*_]*:`)
)

// ParseVerdict extracts the verdict. Missing, ambiguous or template-echo verdicts are FAIL.
func ParseVerdict(text string) string {
	ms := verdictLine.FindAllStringSubmatch(text, -1)
	if len(ms) == 0 {
		return FAIL
	}
	verdict := ""
	for _, m := range ms {
		v := strings.Trim(strings.TrimSpace(m[1]), "*_`. ")
		if v != PASS && v != FAIL {
			return FAIL // e.g. "PASS | FAIL" echoed from the template
		}
		if verdict != "" && v != verdict {
			return FAIL
		}
		verdict = v
	}
	if verdict == PASS && !evidenceRe.MatchString(text) {
		return FAIL // a PASS with no evidence section is not a PASS
	}
	return verdict
}

// Record stores the judge output for the latest open round. The verdict is FAIL unless the
// judge process succeeded (judgeOK) and nothing (code, requirement, configuration) changed
// between the packet and the verdict.
func Record(m *manifest.Manifest, in *initiative.Initiative, output string, judgeOK bool) (Verdict, error) {
	vs, err := Verdicts(in)
	if err != nil {
		return Verdict{}, err
	}
	round := len(vs) + 1
	metaRaw, err := os.ReadFile(filepath.Join(StateDir(m, in.ID), fmt.Sprintf("round-%d.json", round)))
	if errors.Is(err, fs.ErrNotExist) {
		return Verdict{}, fmt.Errorf("no hay paquete para la ronda %d: corre `ws judge run %s`", round, in.ID)
	}
	if err != nil {
		return Verdict{}, err
	}
	var meta roundMeta
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		return Verdict{}, err
	}
	v := Verdict{Round: round, Verdict: ParseVerdict(output), Recorded: time.Now().UTC(), Fingerprints: meta.Fingerprints,
		Requirement: meta.Requirement, Config: meta.Config}
	note := ""
	downgrade := func(why string) {
		if v.Verdict == PASS {
			note += "\n\n---\nws: veredicto degradado a FAIL: " + why + "\n"
		}
		v.Verdict = FAIL
	}
	if !judgeOK {
		downgrade("el proceso del juez no terminó correctamente (crash, timeout o exit distinto de 0)")
	}
	cur, err := Fingerprints(m, in)
	if err != nil {
		return Verdict{}, err
	}
	if !equal(cur, meta.Fingerprints) {
		downgrade("el código cambió mientras se juzgaba")
	}
	reqHash, cfgHash, err := stateHashes(m, in)
	if err != nil {
		return Verdict{}, err
	}
	if reqHash != meta.Requirement {
		downgrade("el requerimiento o los criterios de aceptación cambiaron mientras se juzgaba")
	}
	if cfgHash != meta.Config {
		downgrade("la configuración protegida (ws.yaml, reglas, verificador, .claude) cambió mientras se juzgaba")
	}
	if strings.TrimSpace(output) == "" {
		note += "\n\n---\nws: el juez no devolvió salida.\n"
	}
	if err := os.MkdirAll(in.VerdictsDir(), 0o755); err != nil {
		return Verdict{}, err
	}
	base := filepath.Join(in.VerdictsDir(), fmt.Sprintf("round-%d", round))
	if err := os.WriteFile(base+".md", []byte(output+note), 0o644); err != nil {
		return Verdict{}, err
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	if err := os.WriteFile(base+".json", b, 0o644); err != nil {
		return Verdict{}, err
	}
	v.File = base + ".md"
	switch {
	case v.Verdict == PASS:
		in.Status = initiative.StatusVerified
	case failCount(append(vs, v)) >= m.Agent.MaxJudgeRounds:
		in.Status = initiative.StatusNeedsHuman
	default:
		in.Status = initiative.StatusInProgress
	}
	return v, in.Save()
}

func equal(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// CurrentPass checks that the latest verdict is PASS and still matches the code.
func CurrentPass(m *manifest.Manifest, in *initiative.Initiative) error {
	vs, err := Verdicts(in)
	if err != nil {
		return err
	}
	if len(vs) == 0 {
		return fmt.Errorf("sin veredicto del juez: corre `ws judge run %s`", in.ID)
	}
	last := vs[len(vs)-1]
	if last.Verdict != PASS {
		return fmt.Errorf("el último veredicto (ronda %d) es FAIL: %s", last.Round, last.File)
	}
	cur, err := Fingerprints(m, in)
	if err != nil {
		return err
	}
	if !equal(cur, last.Fingerprints) {
		return fmt.Errorf("el código cambió después del PASS de la ronda %d: requiere un juez nuevo", last.Round)
	}
	reqHash, cfgHash, err := stateHashes(m, in)
	if err != nil {
		return err
	}
	if last.Requirement == "" || reqHash != last.Requirement {
		return fmt.Errorf("el requerimiento o los criterios de aceptación cambiaron después del PASS de la ronda %d: requiere un juez nuevo", last.Round)
	}
	if last.Config == "" || cfgHash != last.Config {
		return fmt.Errorf("la configuración protegida (ws.yaml, reglas, verificador, .claude) cambió después del PASS de la ronda %d: requiere un juez nuevo", last.Round)
	}
	return nil
}

// Run executes one blind judge round: builds the packet, hides every earlier claim from the
// workspace, runs the judge command with WS_ROLE=judge and records the verdict.
func Run(m *manifest.Manifest, in *initiative.Initiative, command string, timeout time.Duration, stderr io.Writer) (Verdict, error) {
	packet, round, err := Packet(m, in)
	if err != nil {
		return Verdict{}, err
	}
	fmt.Fprintf(stderr, "· juez ciego ronda %d (proceso nuevo, WS_ROLE=judge, veredictos y evidencia previos ocultos)…\n", round)
	// Each round observes for itself: a previous judge's runtime evidence must not be readable.
	if err := os.RemoveAll(filepath.Join(m.Root, ".ws", "judge-evidence")); err != nil {
		return Verdict{}, err
	}
	restore, err := integrity.Hide(m.Root)
	if err != nil {
		return Verdict{}, err
	}
	r := run.Shell(command, run.Opts{Dir: m.Root, Stdin: strings.NewReader(packet), Timeout: timeout,
		AgentEnv: true, Env: map[string]string{"WS_ROLE": "judge", "WS_INITIATIVE": in.ID}})
	if err := restore(); err != nil {
		return Verdict{}, err
	}
	output := r.Stdout
	if !r.OK() {
		output += fmt.Sprintf("\n\nws: el comando del juez terminó con exit %d %v\n%s", r.ExitCode, r.Err, run.Tail(r.Output, 20))
	}
	return Record(m, in, output, r.OK())
}

// LastDefects returns the DEFECTS section of the latest FAIL verdict (for the implementer only).
func LastDefects(in *initiative.Initiative) (string, error) {
	vs, err := Verdicts(in)
	if err != nil || len(vs) == 0 {
		return "", err
	}
	last := vs[len(vs)-1]
	if last.Verdict != FAIL {
		return "", nil
	}
	b, err := os.ReadFile(last.File)
	if err != nil {
		return "", err
	}
	s := string(b)
	if i := strings.Index(s, "DEFECTS"); i >= 0 {
		return strings.TrimSpace(s[i:]), nil
	}
	return strings.TrimSpace(s), nil
}

// Reopen archives every verdict of an initiative (after a human intervened on a needs-human
// initiative) so judging can start again from round 1. History is kept, never deleted.
func Reopen(in *initiative.Initiative) (int, error) {
	vs, err := Verdicts(in)
	if err != nil {
		return 0, err
	}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	archive := filepath.Join(in.VerdictsDir(), "archive-"+stamp)
	if len(vs) > 0 {
		if err := os.MkdirAll(archive, 0o755); err != nil {
			return 0, err
		}
		entries, err := os.ReadDir(in.VerdictsDir())
		if err != nil {
			return 0, err
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if err := os.Rename(filepath.Join(in.VerdictsDir(), e.Name()), filepath.Join(archive, e.Name())); err != nil {
				return 0, err
			}
		}
	}
	in.Status = initiative.StatusInProgress
	in.Reopened++ // spec change: the gate stays closed until a human commits the reopen
	return len(vs), in.Save()
}

func containsStr(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
