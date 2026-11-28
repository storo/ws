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
	"github.com/storo/ws/internal/gitx"
	"github.com/storo/ws/internal/initiative"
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
// the verifier, the agent configuration, the manifest, the requirement an initiative is judged
// against and everything that records verification.
var DefaultProtected = append(append([]string{}, manifest.ProtectedConfig...),
	"/.ws/**",
	"/initiatives/*/verdicts/**",
	"/initiatives/*/evidence/**",
	"/initiatives/*/initiative.yaml",
	"/initiatives/*/requirement.md",
)

// judgeHidden are paths a judge must not touch: other people's claims about the work.
var judgeHidden = []string{"/.ws", "/.ws/**", "/initiatives/*/verdicts", "/initiatives/*/verdicts/**", "/initiatives/*/evidence", "/initiatives/*/evidence/**"}

var mutatingRe = regexp.MustCompile(`(?i)(\brm\b|\bmv\b|\bcp\b|\bsed\b[^|;&]*\s-i|\btee\b|\btruncate\b|\bchmod\b|\bln\b|\bdd\b|\binstall\b|\btouch\b|\bunlink\b|` +
	`\bgit\s+(checkout|restore|reset|rm|mv|stash|commit|add|clean|apply|am|cherry-pick|revert|merge|rebase|pull)\b|` +
	`\bperl\b|\bpython[0-9.]*\b|\bnode\b|\bruby\b|\bgo\s+run\b|\bawk\b[^|;&]*-i|` +
	`set-content|out-file|add-content|remove-item|move-item|copy-item|new-item|\bdel\b|\berase\b|\bren\b|\bmove\b|\bcopy\b)`)

// redirectRe captures output redirection targets (`> f`, `>> f`, `2> f`), not `2>&1`.
var redirectRe = regexp.MustCompile(`[0-9]?>{1,2}\s*([^\s&|;<>]+)`)

// pathTokenRe extracts path-like words, including those inside quoted inline scripts.
var pathTokenRe = regexp.MustCompile(`[A-Za-z0-9_.~*?\-]*[/\\.][A-Za-z0-9_./\\*?\-]*`)

var segmentSplit = regexp.MustCompile(`&&|\|\||[;|\n]`)

// privileged ws subcommands that certify or ship work: only a human or CI runs them.
var wsWordRe = regexp.MustCompile(`(?i)(^|[\s/\\(;&|$'"` + "`" + `])ws(\.exe)?([\s)'"` + "`" + `]|$)`)
var privilegedRe = regexp.MustCompile(`(?i)(^|[\s/\\'"(` + "`" + `])ws(\.exe)?['")]*\s+(-\S+\s+)*(ship|loop|publish)\b|judge\s+record|initiative\s+(lock|reopen)\b|initiative\s+new\b[^|;&]*--auto\b|(^|[\s;&|(])env\s+[^|;&]*-u\s*=?\s*(CLAUDECODE|WS_ROLE)|\bunset\s+(CLAUDECODE|WS_ROLE)|(CLAUDECODE|WS_ROLE)=\s`)

// gitWriteRe are git operations that create or move commits. Agents never run them: project
// work is committed with `ws initiative commit`, and only a human commits the meta-repo.
var gitWriteRe = regexp.MustCompile(`(?i)\bgit\b[^|;&]*\s(commit|push|add|reset|rebase|merge|cherry-pick|am|update-ref|replace|tag|filter-branch|filter-repo|notes|fast-import|config|update-index|worktree|sparse-checkout)(\s|$)`)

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
	return append(append([]string{}, DefaultProtected...), m.Protected...)
}

// workspaceRel resolves a path token against cwd. inProject is true for paths inside a
// project repo (project code is never workspace configuration).
func workspaceRel(m *manifest.Manifest, cwd, token string) (rel string, inWorkspace, inProject bool) {
	token = strings.Trim(token, `"'`+"`")
	if token == "" {
		return "", false, false
	}
	if strings.HasPrefix(token, "~") {
		return "", false, false
	}
	abs := absFrom(cwd, filepath.FromSlash(strings.ReplaceAll(token, "\\", "/")))
	if _, _, ok := m.ProjectForPath(abs); ok {
		return "", true, true
	}
	r, ok := relToRoot(m, abs)
	return r, ok, false
}

// touchesProtected reports a Bash segment that mutates a protected workspace path.
func touchesProtected(m *manifest.Manifest, cwd, cmd string) (string, bool) {
	globs := protectedFor(m)
	// `cd ../.. && echo x > ws.yaml` changes what a relative path means mid-command. Every
	// directory the command may be in is tried: the hook's cwd, each cd target, and the workspace root.
	cwds := []string{cwd}
	check := func(token string) (string, bool) {
		for _, c := range cwds {
			if rel, hit := checkAt(m, globs, c, token); hit {
				return rel, true
			}
		}
		return "", false
	}
	for _, seg := range segmentSplit.Split(cmd, -1) {
		fields := strings.Fields(seg)
		if len(fields) > 0 && (fields[0] == "cd" || fields[0] == "pushd") {
			cwds = append(cwds, m.Root)
			for _, f := range fields[1:] {
				f = strings.Trim(f, `"'`+"`")
				if f == "" || strings.HasPrefix(f, "-") || strings.HasPrefix(f, "$") || strings.HasPrefix(f, "~") {
					continue
				}
				cwds = append(cwds, absFrom(cwds[len(cwds)-1], filepath.FromSlash(strings.ReplaceAll(f, "\\", "/"))))
			}
		}
	}
	return scanSegments(cmd, check)
}

// checkAt classifies one path token as seen from cwd.
func checkAt(m *manifest.Manifest, globs []string, cwd, token string) (string, bool) {
	check := func(token string) (string, bool) {
		if token == "/dev/null" || strings.EqualFold(token, "nul") {
			return "", false
		}
		if t := strings.Trim(token, `"'`+"`"); t != "" && !strings.HasPrefix(t, "~") && inGitDir(absFrom(cwd, filepath.FromSlash(strings.ReplaceAll(t, "\\", "/")))) {
			return t, true
		}
		rel, inWS, inProj := workspaceRel(m, cwd, token)
		if !inWS || inProj || rel == "" || rel == "." {
			return "", false
		}
		low := strings.ToLower(rel)
		if strings.HasPrefix(low, "rules/") {
			// fixtures may be written (they prove a rule); rule definitions may not
			if strings.Contains(low, "/fixtures/") {
				return "", false
			}
			return rel, true
		}
		if _, hit := matchAny(globs, rel); hit {
			return rel, true
		}
		if containsProtected(globs, rel) {
			return rel, true // e.g. `rm -rf initiatives` or `mv rules x`
		}
		return "", false
	}
	return check(token)
}

func scanSegments(cmd string, check func(string) (string, bool)) (string, bool) {
	for _, seg := range segmentSplit.Split(cmd, -1) {
		for _, mm := range redirectRe.FindAllStringSubmatch(seg, -1) {
			if rel, hit := check(mm[1]); hit {
				return rel, true
			}
		}
		if !mutatingRe.MatchString(seg) {
			continue
		}
		tokens := append(strings.Fields(seg), pathTokenRe.FindAllString(seg, -1)...)
		for _, tok := range tokens {
			tok = strings.Trim(tok, `"'()$`+"`")
			if tok == "" || strings.HasPrefix(tok, "-") {
				continue
			}
			if rel, hit := check(tok); hit {
				return rel, true
			}
		}
	}
	return "", false
}

// containsProtected reports a directory that is an ancestor of a protected glob
// (rules, .claude, initiatives, initiatives/<id>, ...).
func containsProtected(globs []string, rel string) bool {
	segs := strings.Split(strings.ToLower(strings.Trim(rel, "/")), "/")
	for _, g := range globs {
		gsegs := strings.Split(strings.ToLower(strings.Trim(g, "/")), "/")
		if len(segs) >= len(gsegs) {
			continue
		}
		match := true
		for i, sg := range segs {
			if !rules.GlobMatch("/"+gsegs[i], sg) && !rules.GlobMatch("/"+sg, gsegs[i]) {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// inGitDir reports a path inside (or naming) a .git directory.
func inGitDir(abs string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(abs), "/") {
		if strings.EqualFold(seg, ".git") {
			return true
		}
	}
	return false
}

var agentEnvTamperRe = regexp.MustCompile(`(?i)(^|[\s;&|(])env\s+[^|;&]*-u\s*=?\s*(CLAUDECODE|WS_ROLE)|\bunset\s+(CLAUDECODE|WS_ROLE)|\b(CLAUDECODE|WS_ROLE)=\s`)

// freeTextFlagRe matches flags whose quoted value is prose (a requirement, a title, a shell
// snippet stored as data) and never a command ws runs on its own: `--requirement "... publish ..."`.
var freeTextFlagRe = regexp.MustCompile(`(--(?:requirement|title|description|accept|check|layer-note)(?:=|\s+))("[^"]*"|'[^']*')`)

func privileged(cmd string) bool {
	// Blank the prose value of those flags, except when the shell would still run something
	// inside it ($(...), backticks, ${...} in double quotes): then the value is left visible.
	cmd = freeTextFlagRe.ReplaceAllStringFunc(cmd, func(m string) string {
		sub := freeTextFlagRe.FindStringSubmatch(m)
		if strings.HasPrefix(sub[2], `"`) && strings.ContainsAny(sub[2], "$`") {
			return m
		}
		return sub[1] + `""`
	})
	// Hiding the agent environment from ws (so it takes the session for a human) is itself
	// privileged, wherever in the command line the ws call is.
	if agentEnvTamperRe.MatchString(cmd) && wsWordRe.MatchString(cmd) {
		return true
	}
	for _, seg := range segmentSplit.Split(cmd, -1) {
		if wsWordRe.MatchString(seg) && privilegedRe.MatchString(seg) {
			return true
		}
	}
	return false
}

var writeTools = map[string]bool{"Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true}
var readTools = map[string]bool{"Read": true, "Grep": true, "Glob": true, "NotebookRead": true, "LS": true}

// PreTool blocks edits to protected paths and existing rules, privileged ws commands from
// agent sessions, and restricts a judge to the project code and its own observations.
func PreTool(m *manifest.Manifest, in *Input, stderr io.Writer) int {
	if writeTools[in.ToolName] {
		for _, fp := range filePaths(in) {
			if inGitDir(absFrom(in.Cwd, fp)) {
				fmt.Fprintf(stderr, "ws: %s está dentro de un directorio .git: los agentes no tocan la configuración de git (exclude, hooks, config) porque cambia qué se verifica y qué se mergea.\n", fp)
				return ExitBlock
			}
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
		if privileged(cmd) {
			fmt.Fprintln(stderr, "ws: `ws ship`, `ws loop` y `ws initiative lock|reopen` no se ejecutan desde una sesión de agente: los corre el humano en su terminal o el outer loop en CI.")
			return ExitBlock
		}
		for _, seg := range segmentSplit.Split(cmd, -1) {
			if gitWriteRe.MatchString(seg) {
				fmt.Fprintln(stderr, "ws: los agentes no crean ni mueven commits (git commit/push/add/reset/...). Para el trabajo de una iniciativa usa `ws initiative commit <id>` cuando el humano lo pida; el meta-repo lo commitea solo el humano.")
				return ExitBlock
			}
		}
		if rel, hit := touchesProtected(m, in.Cwd, cmd); hit {
			fmt.Fprintf(stderr, "ws: este comando modificaría %s, que está protegido. Los agentes no tocan checks, reglas existentes, verificador, configuración, requerimientos ni evidencia. Si hace falta, explícaselo al humano.\n", rel)
			return ExitBlock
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
		for _, tok := range pathTokenRe.FindAllString(cmd, -1) {
			rel, inWS, inProj := workspaceRel(m, in.Cwd, tok)
			if !inWS || inProj || rel == "" {
				continue
			}
			low := strings.ToLower(rel)
			if low == ".ws/judge-evidence" || strings.HasPrefix(low, ".ws/judge-evidence/") {
				continue
			}
			if _, hit := matchAny(judgeHidden, rel); hit {
				return deny(rel)
			}
			if strings.ContainsAny(rel, "*?[") {
				// A wildcard could expand into hidden claims: test each segment as a glob.
				for _, seg := range strings.Split(strings.ToLower(rel), "/") {
					for _, name := range []string{".ws", "verdicts", "evidence"} {
						if seg != "" && rules.GlobMatch("/"+seg, name) {
							return deny(rel)
						}
					}
				}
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
	// When the affected projects sit on an initiative branch, its acceptance commands count too.
	var accept []initiative.Accept
	if ini := activeInitiative(m, aff.All); ini != nil {
		accept = ini.Accept
	}
	rep := check.Run(m, check.Options{Projects: aff.All, Accept: accept})
	if rep.OK {
		os.Remove(statePath)
		return ExitAllow
	}
	var st stopState
	if raw, err := os.ReadFile(statePath); err == nil {
		if err := json.Unmarshal(raw, &st); err != nil {
			st = stopState{}
		}
	}
	st.Blocks++
	b, _ := json.Marshal(st)
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err == nil {
		err = os.WriteFile(statePath, b, 0o644)
		if err != nil {
			goto counterFailed
		}
	} else {
		goto counterFailed
	}
	if st.Blocks > MaxStopBlocks {
		os.Remove(statePath)
		fmt.Fprintf(stdout, `{"systemMessage": %q}`+"\n", fmt.Sprintf("ws: los checks siguen fallando tras %d intentos del agente; se requiere revisión humana (`ws check --affected`).", MaxStopBlocks))
		return ExitAllow
	}
	fmt.Fprintf(stderr, "ws: no puedes terminar todavía (intento %d/%d). `ws check --affected` falla en proyectos afectados (%s):\n\n%s",
		st.Blocks, MaxStopBlocks, strings.Join(aff.All, ", "), rep.Text())
	return ExitBlock

counterFailed:
	// Without a persistent counter the 3-attempt limit cannot hold: do not trap the agent in an
	// endless loop; hand over to the human instead.
	fmt.Fprintf(stdout, `{"systemMessage": %q}`+"\n", "ws: los checks fallan y no se pudo guardar el contador de intentos en .ws/state; se requiere revisión humana (`ws check --affected`).")
	return ExitAllow
}

// activeInitiative returns the initiative whose branch the affected projects are on, if any.
func activeInitiative(m *manifest.Manifest, projects []string) *initiative.Initiative {
	list, err := initiative.List(m)
	if err != nil {
		return nil
	}
	branches := map[string]bool{}
	for _, name := range projects {
		p, ok := m.Project(name)
		if !ok {
			continue
		}
		if br, err := gitx.CurrentBranch(m.Dir(p)); err == nil {
			branches[br] = true
		}
	}
	for _, ini := range list {
		if branches[ini.Branch] {
			return ini
		}
	}
	return nil
}
