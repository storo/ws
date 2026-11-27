// Package hook implements Claude Code hooks. Exit code 2 blocks the action and sends
// stderr back to the agent, so feedback arrives deterministically at the moment it matters.
package hook

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/voidlab/ws/internal/check"
	"github.com/voidlab/ws/internal/manifest"
	"github.com/voidlab/ws/internal/rules"
	"github.com/voidlab/ws/internal/workspace"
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
// the agent configuration, the manifest and everything that records verification.
var DefaultProtected = []string{
	".claude/**",
	"ws.yaml",
	"CLAUDE.md",
	"AGENTS.md",
	".github/**",
	".ws/**",
	"initiatives/*/verdicts/**",
	"initiatives/*/evidence/**",
	"initiatives/*/initiative.yaml",
}

// judgeHidden are paths a judge must not read: other people's claims about the work.
var judgeHidden = []string{
	".ws/judge/**",
	".ws/state/**",
	"initiatives/*/verdicts/**",
	"initiatives/*/evidence/**",
}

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

func matchAny(globs []string, rel string) (string, bool) {
	for _, g := range globs {
		if rules.GlobMatch(g, rel) {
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
var readTools = map[string]bool{"Read": true, "Grep": true, "Glob": true, "NotebookRead": true}

// PreTool blocks edits to protected paths, edits to existing rules, and judge access to claims.
func PreTool(m *manifest.Manifest, in *Input, stderr io.Writer) int {
	if writeTools[in.ToolName] {
		for _, fp := range filePaths(in) {
			rel, ok := relToRoot(m, absFrom(in.Cwd, fp))
			if !ok {
				continue
			}
			if g, hit := matchAny(protectedFor(m), rel); hit {
				fmt.Fprintf(stderr, "ws: %s está protegido (%s). Los agentes no modifican los checks, la configuración ni la evidencia. Si crees que hay que cambiarlo, explícaselo al humano y detente.\n", rel, g)
				return ExitBlock
			}
			if isExistingRule(m, rel) {
				fmt.Fprintf(stderr, "ws: %s es una regla existente. No se debilitan ni se amplían excepciones de reglas: arregla el código que la viola. Solo un humano edita reglas existentes.\n", rel)
				return ExitBlock
			}
		}
	}
	if role() == "judge" {
		var targets []string
		if readTools[in.ToolName] || writeTools[in.ToolName] {
			targets = filePaths(in)
			if p, ok := in.ToolInput["pattern"].(string); ok && in.ToolName == "Glob" {
				targets = append(targets, p)
			}
		}
		for _, t := range targets {
			if rel, ok := relToRoot(m, absFrom(in.Cwd, t)); ok {
				if _, hit := matchAny(judgeHidden, rel); hit || rel == ".ws" || rel == "initiatives" {
					fmt.Fprintf(stderr, "ws: el juez no puede leer %s (veredictos y evidencia de otros). Observa el comportamiento tú mismo con los comandos indicados.\n", rel)
					return ExitBlock
				}
			}
		}
		if in.ToolName == "Bash" {
			cmd, _ := in.ToolInput["command"].(string)
			for _, needle := range []string{".ws/judge", ".ws\\judge", ".ws/state", "/verdicts", "\\verdicts", "/evidence", "\\evidence"} {
				if strings.Contains(cmd, needle) {
					fmt.Fprintf(stderr, "ws: el juez no puede acceder a veredictos ni evidencia previa (%q). Ejecuta tú mismo build, tests y `ws verify`.\n", needle)
					return ExitBlock
				}
			}
		}
	}
	return ExitAllow
}

func isExistingRule(m *manifest.Manifest, rel string) bool {
	if !strings.HasPrefix(rel, "rules/") || strings.Count(rel, "/") != 1 {
		return false
	}
	if !(strings.HasSuffix(rel, ".yaml") || strings.HasSuffix(rel, ".yml")) {
		return false
	}
	_, err := os.Stat(filepath.Join(m.Root, filepath.FromSlash(rel)))
	return err == nil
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
