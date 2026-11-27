// Package hook implements Claude Code hooks. Exit code 2 blocks the action and sends
// stderr back to the agent, so feedback arrives deterministically at the moment it matters.
package hook

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/storo/ws/internal/check"
	"github.com/storo/ws/internal/manifest"
	"github.com/storo/ws/internal/rules"
	"github.com/storo/ws/internal/workspace"
)

const (
	ExitAllow = 0
	ExitBlock = 2
)

// MaxStopBlocks bounds how many times the Stop hook sends the agent back to work in one session.
const MaxStopBlocks = 3

type Input struct {
	SessionID      string         `json:"session_id"`
	Cwd            string         `json:"cwd"`
	HookEventName  string         `json:"hook_event_name"`
	ToolName       string         `json:"tool_name"`
	ToolInput      map[string]any `json:"tool_input"`
	StopHookActive bool           `json:"stop_hook_active"`
}

func ReadInput(r io.Reader) (*Input, error) {
	var in Input
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return &in, nil
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, fmt.Errorf("entrada de hook inválida: %w", err)
	}
	return &in, nil
}

// DefaultProtected are workspace paths agents must not edit: the checks themselves,
// the verifier, the agent configuration, the manifest and everything that records verification.
var DefaultProtected = append(append([]string{}, manifest.ProtectedConfig...),
	".ws/**",
	"initiatives/*/verdicts/**",
	"initiatives/*/evidence/**",
	"initiatives/*/initiative.yaml",
)

// protectedTokens are path fragments that, combined with a mutating shell verb, mark a Bash
// command as an attempt to modify protected files. Best effort: the gate re-checks that the
// protected configuration is committed and unmodified, and verdicts/evidence are bound to hashes.
var protectedTokens = []string{"ws.yaml", "rules/", "rules\\", ".claude", "verify/", "verify\\", ".github", ".ws/", ".ws\\",
	"verdicts", "/evidence", "\\evidence", "initiative.yaml", "requirement.md", "agents.md", "claude.md"}

var mutatingRe = regexp.MustCompile(`(?i)(\brm\b|\bmv\b|\bcp\b|\bsed\b[^|;&]*\s-i|\btee\b|>|\btruncate\b|\bchmod\b|\bln\b|\bdd\b|\binstall\b|` +
	`\bgit\s+(checkout|restore|reset|rm|mv|stash|commit|add|clean|apply|am|cherry-pick|revert|merge|rebase|pull)\b|` +
	`\bperl\b|\bpython[0-9.]*\b|\bnode\b|\bruby\b|\bgo\s+run\b|\bawk\b[^|;&]*-i|` +
	`set-content|out-file|add-content|remove-item|move-item|copy-item|new-item|\bdel\b|\berase\b|\bren\b|\bmove\b|\bcopy\b)`)

// privilegedRe are ws commands that certify or ship work. Only a human or the outer loop
// (`ws loop`, outside any agent session) may run them.
var privilegedRe = regexp.MustCompile(`(?i)\bws(\.exe)?["']?\s+(judge\s+record|ship|loop)\b`)

var judgeBashTokens = []string{"verdict", "evidence", ".ws/", ".ws\\", "round-", "packet", "ws-hidden", "pr-body"}

var gitHistoryRe = regexp.MustCompile(`(?i)\bgit\b.*\b(log|show|grep|rev-list|cat-file|reflog|stash|blame|archive|ls-tree|whatchanged)\b`)

func role() string { return os.Getenv("WS_ROLE") }

func filePaths(in *Input) []string {
	var out []string
	for _, k := range []string{"file_path", "notebook_path", "path"} {
		if v, ok := in.ToolInput[k].(string); ok && v != "" {
			out = append(out, v)
		}
	}
	return out
}

func absFrom(cwd, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	return filepath.Clean(filepath.Join(cwd, p))
}

func relToRoot(m *manifest.Manifest, abs string) (string, bool) {
	r, err := filepath.Rel(m.Root, abs)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(r), true
}

// matchAny matches case-insensitively: on Windows and macOS `WS.yaml` and `ws.yaml` are the same file.
func matchAny(globs []string, rel string) (string, bool) {
	low := strings.ToLower(rel)
	for _, g := range globs {
		if rules.GlobMatch(strings.ToLower(g), low) {
			return g, true
		}
	}
	return "", false
}

func protectedFor(m *manifest.Manifest) []string {
	p := append([]string{}, DefaultProtected...)
	p = append(p, m.Protected...)
	if r := role(); r == "implementer" || r == "judge" {
		// Headless agents may not rewrite the requirement they are judged against.
		p = append(p, "initiatives/*/requirement.md")
	}
	return p
}

var writeTools = map[string]bool{"Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true}
var readTools = map[string]bool{"Read": true, "Grep": true, "Glob": true, "NotebookRead": true, "LS": true}

// PreTool blocks edits to protected paths and existing rules, privileged ws commands from
// agent sessions, and restricts a judge to the project code and its own observations.
func PreTool(m *manifest.Manifest, in *Input, stderr io.Writer) int {
	if writeTools[in.ToolName] {
		for _, fp := range filePaths(in) {
			rel, ok := relToRoot(m, absFrom(in.Cwd, fp))
			if !ok {
				continue
			}
			if strings.HasPrefix(strings.ToLower(rel), "rules/") {
				// New rules and fixtures may be written (corrections become checks); existing
				// rule definitions may not. The gate still requires a human to commit them.
				if isExistingRuleFile(m, rel) {
					fmt.Fprintf(stderr, "ws: %s es una regla existente. No se debilitan ni se amplían excepciones de reglas: arregla el código que la viola. Solo un humano edita reglas existentes.\n", rel)
					return ExitBlock
				}
				continue
			}
			if g, hit := matchAny(protectedFor(m), rel); hit {
				fmt.Fprintf(stderr, "ws: %s está protegido (%s). Los agentes no modifican los checks, el verificador, la configuración ni la evidencia. Si crees que hay que cambiarlo, explícaselo al humano y detente.\n", rel, g)
				return ExitBlock
			}
		}
	}
	if in.ToolName == "Bash" {
		cmd, _ := in.ToolInput["command"].(string)
		if privilegedRe.MatchString(cmd) {
			fmt.Fprintln(stderr, "ws: `ws judge record`, `ws ship` y `ws loop` no se ejecutan desde una sesión de agente: el veredicto lo emite un juez independiente (`ws judge run`) y el ship lo hace el humano o el outer loop.")
			return ExitBlock
		}
		low := strings.ToLower(cmd)
		if mutatingRe.MatchString(cmd) {
			for _, tok := range protectedTokens {
				if strings.Contains(low, tok) {
					fmt.Fprintf(stderr, "ws: este comando parece modificar una ruta protegida (%q). Los agentes no tocan checks, reglas existentes, verificador, configuración ni evidencia. Si hace falta, explícaselo al humano.\n", tok)
					return ExitBlock
				}
			}
		}
	}
	if role() == "judge" {
		return judgePreTool(m, in, stderr)
	}
	return ExitAllow
}

// judgePreTool confines the judge: file tools only inside project code or its own evidence
// (.ws/judge-evidence), and no shell access to verdicts, evidence or meta-repo history.
func judgePreTool(m *manifest.Manifest, in *Input, stderr io.Writer) int {
	deny := func(what string) int {
		fmt.Fprintf(stderr, "ws: el juez no puede acceder a %s. Revisa el código de los proyectos y observa el comportamiento tú mismo con los comandos indicados.\n", what)
		return ExitBlock
	}
	allowed := func(abs string) bool {
		if _, _, ok := m.ProjectForPath(abs); ok {
			return true
		}
		rel, ok := relToRoot(m, abs)
		if !ok {
			return true // outside the workspace (toolchains, /tmp): not a claim about this work
		}
		low := strings.ToLower(rel)
		return low == ".ws/judge-evidence" || strings.HasPrefix(low, ".ws/judge-evidence/")
	}
	if readTools[in.ToolName] || writeTools[in.ToolName] {
		targets := filePaths(in)
		if len(targets) == 0 && (in.ToolName == "Grep" || in.ToolName == "Glob" || in.ToolName == "LS") {
			targets = []string{"."} // defaults to the session cwd
		}
		base := in.Cwd
		if p, ok := in.ToolInput["path"].(string); ok && p != "" {
			base = absFrom(in.Cwd, p)
		}
		if pat, ok := in.ToolInput["pattern"].(string); ok && in.ToolName == "Glob" {
			targets = append(targets, absFrom(base, strings.SplitN(pat, "*", 2)[0]))
		}
		for _, t := range targets {
			abs := absFrom(in.Cwd, t)
			if !allowed(abs) {
				rel, _ := relToRoot(m, abs)
				if rel == "" {
					rel = abs
				}
				return deny(rel + " (fuera del código de los proyectos)")
			}
		}
	}
	if in.ToolName == "Bash" {
		cmd, _ := in.ToolInput["command"].(string)
		low := strings.ReplaceAll(strings.ToLower(cmd), "judge-evidence", "")
		for _, tok := range judgeBashTokens {
			if strings.Contains(low, tok) {
				return deny(fmt.Sprintf("veredictos, evidencia o estado previo (%q)", tok))
			}
		}
		if _, _, inProject := m.ProjectForPath(absFrom(in.Cwd, ".")); !inProject && gitHistoryRe.MatchString(cmd) {
			return deny("la historia git del meta-repo (corre git dentro de projects/<nombre>)")
		}
	}
	return ExitAllow
}

// isExistingRuleFile reports an existing file under rules/ that is not a fixture.
func isExistingRuleFile(m *manifest.Manifest, rel string) bool {
	if strings.Contains(strings.ToLower(rel), "/fixtures/") {
		return false
	}
	return existsFold(m.Root, rel)
}

// existsFold reports whether rel names an existing regular file, comparing each path
// component case-insensitively (Windows and macOS treat Rules/X.yaml as rules/x.yaml).
func existsFold(root, rel string) bool {
	dir := root
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i, part := range parts {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return false
		}
		found := ""
		for _, e := range entries {
			if strings.EqualFold(e.Name(), part) {
				found = e.Name()
				break
			}
		}
		if found == "" {
			return false
		}
		dir = filepath.Join(dir, found)
		if i == len(parts)-1 {
			st, err := os.Stat(dir)
			return err == nil && st.Mode().IsRegular()
		}
	}
	return false
}

// PostEdit runs the rule engine on the file just edited, so the agent gets the rule's
// fix guidance while it still has the code in front of it.
func PostEdit(m *manifest.Manifest, in *Input, stderr io.Writer) int {
	loaded, err := rules.LoadAll(check.RulesDir(m))
	if err != nil {
		fmt.Fprintf(stderr, "ws: %v\n", err)
		return ExitBlock
	}
	var msgs []string
	for _, fp := range filePaths(in) {
		abs := absFrom(in.Cwd, fp)
		if rel, ok := relToRoot(m, abs); ok && strings.HasPrefix(rel, "rules/") {
			// Editing a rule or its fixtures: prove the rule still works.
			id := strings.SplitN(strings.TrimPrefix(rel, "rules/"), "/", 2)[0]
			id = strings.TrimSuffix(strings.TrimSuffix(id, ".yaml"), ".yml")
			for _, r := range loaded {
				if r.ID == id {
					if err := rules.TestFixtures(r, check.RulesDir(m)); err != nil {
						msgs = append(msgs, err.Error())
					}
				}
			}
			continue
		}
		p, rel, ok := m.ProjectForPath(abs)
		if !ok {
			continue
		}
		res, err := rules.Scan(loaded, p.Name, m.Dir(p), []string{rel})
		if err != nil {
			msgs = append(msgs, err.Error())
			continue
		}
		for _, v := range res.Violations {
			msgs = append(msgs, v.String())
		}
	}
	if len(msgs) > 0 {
		fmt.Fprintf(stderr, "ws: el archivo editado viola reglas del workspace. Corrige la causa raíz (no agregues comentarios justificando ni excepciones):\n%s\n", strings.Join(msgs, "\n"))
		return ExitBlock
	}
	return ExitAllow
}

type stopState struct {
	Blocks int `json:"blocks"`
}

func stopStatePath(m *manifest.Manifest, session string) string {
	if session == "" {
		session = "default"
	}
	safe := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' || r == '.' {
			return '_'
		}
		return r
	}, session)
	return filepath.Join(m.Root, ".ws", "state", "stop-"+safe+".json")
}

// Stop refuses to let the agent finish while affected projects fail the deterministic layers.
// After MaxStopBlocks attempts it lets the session end and tells the human.
func Stop(m *manifest.Manifest, in *Input, stdout, stderr io.Writer) int {
	if role() == "judge" {
		return ExitAllow // the judge reviews; it is not bound to make checks green
	}
	aff := workspace.ComputeAffected(m)
	statePath := stopStatePath(m, in.SessionID)
	if len(aff.All) == 0 {
		os.Remove(statePath)
		return ExitAllow
	}
	rep := check.Run(m, check.Options{Projects: aff.All})
	if rep.OK {
		os.Remove(statePath)
		return ExitAllow
	}
	var st stopState
	if raw, err := os.ReadFile(statePath); err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	st.Blocks++
	_ = os.MkdirAll(filepath.Dir(statePath), 0o755)
	b, _ := json.Marshal(st)
	_ = os.WriteFile(statePath, b, 0o644)
	if st.Blocks > MaxStopBlocks {
		os.Remove(statePath)
		fmt.Fprintf(stdout, `{"systemMessage": %q}`+"\n", fmt.Sprintf("ws: los checks siguen fallando tras %d intentos del agente; se requiere revisión humana (`ws check --affected`).", MaxStopBlocks))
		return ExitAllow
	}
	fmt.Fprintf(stderr, "ws: no puedes terminar todavía (intento %d/%d). `ws check --affected` falla en proyectos afectados (%s):\n\n%s",
		st.Blocks, MaxStopBlocks, strings.Join(aff.All, ", "), rep.Text())
	return ExitBlock
}
