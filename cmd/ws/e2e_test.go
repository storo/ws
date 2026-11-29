//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/storo/ws/internal/initiative"
	"github.com/storo/ws/internal/manifest"
)

// End-to-end test of the whole flow against real git repositories (local bare remotes)
// with scripted agents standing in for Claude Code and gh.

type env struct {
	t      *testing.T
	root   string // temp root
	dir    string // workspace dir
	remote string
	bin    string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	root := t.TempDir()
	e := &env{t: t, root: root, dir: filepath.Join(root, "w"), remote: filepath.Join(root, "remotes"), bin: filepath.Join(root, "bin")}
	for _, d := range []string{e.dir, e.remote, e.bin} {
		must(t, os.MkdirAll(d, 0o755))
	}
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, "gitconfig"))
	t.Setenv("WS_ROLE", "")
	t.Setenv("CLAUDECODE", "") // the suite may itself run inside an agent session
	t.Setenv("PATH", e.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// fake gh: records calls, returns a PR url
	e.script("gh", `echo "gh $*" >> "`+filepath.Join(root, "gh.log")+`"
case "$1 $2" in
  "pr view") exit 1;;
  "pr create") echo "https://example.test/$(basename "$PWD")/pull/1";;
  "pr merge") exit 0;;
esac
case "$1" in
  api) if [ -f "`+filepath.Join(root, "no-protection")+`" ]; then exit 1; fi; echo 1;;
esac`)
	return e
}

func (e *env) script(name, body string) string {
	p := filepath.Join(e.bin, name)
	must(e.t, os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755))
	return p
}

func (e *env) git(dir string, args ...string) string {
	e.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repo creates a source repo with files and a bare remote; returns the remote path.
func (e *env) repo(name string, files map[string]string) string {
	src := filepath.Join(e.root, "src", name)
	must(e.t, os.MkdirAll(src, 0o755))
	e.git(src, "init", "-q", "-b", "main")
	for p, c := range files {
		full := filepath.Join(src, p)
		must(e.t, os.MkdirAll(filepath.Dir(full), 0o755))
		must(e.t, os.WriteFile(full, []byte(c), 0o644))
	}
	e.git(src, "add", "-A")
	e.git(src, "commit", "-qm", "init")
	bare := filepath.Join(e.remote, name+".git")
	e.git(e.root, "clone", "-q", "--bare", src, bare)
	return bare
}

// ws runs the CLI in the workspace and returns exit code and combined output.
func (e *env) ws(stdin string, args ...string) (int, string) {
	e.t.Helper()
	wd, _ := os.Getwd()
	must(e.t, os.Chdir(e.dir))
	defer os.Chdir(wd)
	var out bytes.Buffer
	code := runMain(args, strings.NewReader(stdin), &out, &out)
	if code == 0 && len(args) > 0 && args[0] == "ship" && hasArg(args, "--export") {
		e.freshPublishCheckout()
	}
	return code, out.String()
}

func hasArg(args []string, a string) bool {
	for _, x := range args {
		if x == a {
			return true
		}
	}
	return false
}

// freshPublishCheckout simulates the isolated publish job: it checks out the meta-repo as
// committed, so what the evaluate job left uncommitted under initiatives/ only reaches it
// through the exported artifact.
func (e *env) freshPublishCheckout() {
	if _, err := os.Stat(filepath.Join(e.dir, ".git")); err != nil {
		return
	}
	_, _ = exec.Command("git", "-C", e.dir, "checkout", "-q", "--", "initiatives").CombinedOutput()
	_, _ = exec.Command("git", "-C", e.dir, "clean", "-fdq", "--", "initiatives").CombinedOutput()
}

func (e *env) wsOK(args ...string) string {
	e.t.Helper()
	code, out := e.ws("", args...)
	if code != 0 {
		e.t.Fatalf("ws %v exit %d:\n%s", args, code, out)
	}
	return out
}

func (e *env) wsFail(args ...string) string {
	e.t.Helper()
	code, out := e.ws("", args...)
	if code == 0 {
		e.t.Fatalf("ws %v should fail:\n%s", args, out)
	}
	return out
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func contains(t *testing.T, out, want string) {
	t.Helper()
	if !strings.Contains(out, want) {
		t.Fatalf("output missing %q:\n%s", want, out)
	}
}

// setLine replaces the whole ws.yaml line that starts (after indentation) with prefix.
func (e *env) setLine(prefix, line string) {
	p := filepath.Join(e.dir, "ws.yaml")
	raw, err := os.ReadFile(p)
	must(e.t, err)
	lines := strings.Split(string(raw), "\n")
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), prefix) {
			lines[i] = l[:len(l)-len(strings.TrimLeft(l, " "))] + line
			must(e.t, os.WriteFile(p, []byte(strings.Join(lines, "\n")), 0o644))
			return
		}
	}
	e.t.Fatalf("ws.yaml has no line starting with %q", prefix)
}

// commitMeta commits the workspace configuration, as a human would after reviewing it.
func (e *env) commitMeta(msg string) {
	e.git(e.dir, "add", "-A")
	_, _ = exec.Command("git", "-C", e.dir, "commit", "-qm", msg).CombinedOutput() // "nothing to commit" is fine
}

// pushSpecs simulates a human merging the proposed initiatives into the meta-repo: commits the
// workspace and pushes it to an origin, so the loop sees the specs upstream.
func (e *env) pushSpecs(msg string) {
	e.commitMeta(msg)
	origin := filepath.Join(e.remote, "meta-specs.git")
	if _, err := os.Stat(origin); err != nil {
		e.git(e.root, "init", "-q", "--bare", origin)
		e.git(e.dir, "remote", "add", "origin", origin)
	}
	e.git(e.dir, "push", "-q", "-u", "origin", "HEAD")
}

func (e *env) editManifest(old, new string) {
	p := filepath.Join(e.dir, "ws.yaml")
	raw, err := os.ReadFile(p)
	must(e.t, err)
	if !strings.Contains(string(raw), old) {
		e.t.Fatalf("ws.yaml does not contain %q", old)
	}
	must(e.t, os.WriteFile(p, []byte(strings.Replace(string(raw), old, new, 1)), 0o644))
}

const libGo = `package lib

func Name(id int) string {
	if id == 1 {
		return "ana"
	}
	return "unknown"
}
`

const libTest = `package lib

import "testing"

func TestName(t *testing.T) {
	if Name(1) != "ana" {
		t.Fatal("bad")
	}
}
`

func TestEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	e := newEnv(t)
	libRemote := e.repo("lib", map[string]string{"go.mod": "module example.com/lib\ngo 1.22\n", "lib.go": libGo, "lib_test.go": libTest})
	port := freePort(t)
	srv := fmt.Sprintf(`package main

import (
	"fmt"
	"net/http"
	"os"
)

func main() {
	http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })
	http.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "hola") })
	http.ListenAndServe("127.0.0.1:"+os.Getenv("PORT"), nil)
}
`)
	apiRemote := e.repo("api", map[string]string{"go.mod": "module example.com/api\ngo 1.22\n", "main.go": srv, ".gitignore": "bin/\n"})

	// --- init + projects + sync
	out := e.wsOK("init", ".", "--name", "demo")
	contains(t, out, "workspace \"demo\" listo")
	for _, f := range []string{"ws.yaml", ".gitignore", "AGENTS.md", "CLAUDE.md", ".claude/settings.json", ".claude/agents/judge.md", ".claude/agents/implementer.md",
		".claude/commands/correct.md", ".claude/commands/judge.md", ".github/workflows/ws-check.yml", ".github/workflows/ws-loop.yml", "verify/web.mjs", "verify/fuzz.mjs", "verify/package.json", "verify/package-lock.json", "rules/README.md", "docs/pyramid.md"} {
		if _, err := os.Stat(filepath.Join(e.dir, f)); err != nil {
			t.Errorf("init did not create %s", f)
		}
	}
	var settings map[string]any
	raw, _ := os.ReadFile(filepath.Join(e.dir, ".claude/settings.json"))
	must(t, json.Unmarshal(raw, &settings))
	out = e.wsOK("init", ".")
	contains(t, out, "0 archivo(s) creados")

	e.wsOK("project", "add", "lib", "--repo", libRemote, "--stack", "go", "--check", "vet=go vet ./...", "--check", "test=go test ./...")
	e.wsOK("project", "add", "api", "--repo", apiRemote, "--depends-on", "lib", "--check", "build=go build -o bin/api .")
	e.wsFail("project", "add", "api", "--repo", apiRemote)
	e.wsFail("project", "add", "x", "--repo", "r", "--depends-on", "ghost")
	contains(t, e.wsFail("check"), "no clonado")
	e.wsOK("sync")
	out = e.wsOK("graph")
	contains(t, out, "lib\n    depende de: —\n    afecta a:   api")
	contains(t, e.wsOK("affected"), "ningún proyecto con cambios")
	contains(t, e.wsOK("check"), "RESULTADO: OK")
	code, _ := e.ws("", "check", "--affected", "--project", "lib")
	if code != 2 {
		t.Fatalf("mutually exclusive flags must be a usage error, got %d", code)
	}
	e.wsFail("check", "--layer", "verify")
	e.wsFail("sync", "ghost")

	// --- rules: create, self-test, catch violation in changed project, dependents affected
	e.wsOK("rule", "new", "no-panic", "--kind", "forbid", "--include", "**/*.go", "--exclude", "**/*_test.go", "--pattern", `\bpanic\(`, "--message", "devuelve un error")
	contains(t, e.wsFail("rule", "test"), "faltan fixtures")
	contains(t, e.wsFail("check"), "autotest de regla no-panic")
	fx := filepath.Join(e.dir, "rules", "no-panic", "fixtures")
	must(t, os.WriteFile(filepath.Join(fx, "bad", "a.go"), []byte("package a\nfunc F() { panic(1) }\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(fx, "good", "a.go"), []byte("package a\nfunc F() error { return nil }\n"), 0o644))
	contains(t, e.wsOK("rule", "test"), "✓ no-panic")
	lib := filepath.Join(e.dir, "projects", "lib")
	must(t, os.WriteFile(filepath.Join(lib, "must.go"), []byte("package lib\n\nfunc Must() {\n\tpanic(\"x\")\n}\n"), 0o644))
	out = e.wsOK("affected")
	contains(t, out, "lib (cambiado, 1 archivo(s))")
	contains(t, out, "api (dependiente)")
	out = e.wsFail("check", "--affected")
	contains(t, out, "lib/must.go:4:2 [no-panic]")
	contains(t, out, "devuelve un error")
	// an affected dependent that is not cloned must fail the check, not be skipped
	apiDir := filepath.Join(e.dir, "projects", "api")
	must(t, os.Rename(apiDir, apiDir+".off"))
	must(t, os.Remove(filepath.Join(lib, "must.go")))
	must(t, os.WriteFile(filepath.Join(lib, "ok.go"), []byte("package lib\n\nfunc OK() bool { return true }\n"), 0o644))
	out = e.wsFail("check", "--affected")
	contains(t, out, "api\n    ✗ no clonado")
	contains(t, e.wsOK("affected"), "api (dependiente, NO CLONADO")
	must(t, os.Rename(apiDir+".off", apiDir))
	must(t, os.Remove(filepath.Join(lib, "ok.go")))
	must(t, os.WriteFile(filepath.Join(lib, "must.go"), []byte("package lib\n\nfunc Must() {\n\tpanic(\"x\")\n}\n"), 0o644))
	_, jsonOut := e.ws("", "check", "--affected", "--json")
	var rep struct {
		OK       bool
		Projects []struct{ Name string }
	}
	must(t, json.Unmarshal([]byte(jsonOut), &rep))
	if rep.OK || len(rep.Projects) != 2 {
		t.Fatalf("json report: %+v", rep)
	}

	// --- hooks
	hook := func(name, payload string) (int, string) {
		return e.ws(payload, "hook", name)
	}
	if c, o := hook("pre-tool", fmt.Sprintf(`{"tool_name":"Edit","cwd":%q,"tool_input":{"file_path":"ws.yaml"}}`, e.dir)); c != 2 || !strings.Contains(o, "protegido") {
		t.Fatalf("editing ws.yaml must be blocked: %d %s", c, o)
	}
	if c, _ := hook("pre-tool", fmt.Sprintf(`{"tool_name":"Write","cwd":%q,"tool_input":{"file_path":"rules/no-panic.yaml"}}`, e.dir)); c != 2 {
		t.Fatal("editing an existing rule must be blocked")
	}
	if c, _ := hook("pre-tool", fmt.Sprintf(`{"tool_name":"Write","cwd":%q,"tool_input":{"file_path":"rules/new-one.yaml"}}`, e.dir)); c != 0 {
		t.Fatal("creating a new rule must be allowed")
	}
	if c, _ := hook("pre-tool", fmt.Sprintf(`{"tool_name":"Edit","cwd":%q,"tool_input":{"file_path":"%s/lib.go"}}`, e.dir, lib)); c != 0 {
		t.Fatal("editing project code must be allowed")
	}
	if c, o := hook("post-edit", fmt.Sprintf(`{"tool_name":"Edit","cwd":%q,"tool_input":{"file_path":"%s/must.go"}}`, e.dir, lib)); c != 2 || !strings.Contains(o, "no-panic") {
		t.Fatalf("post-edit must report the violation: %d %s", c, o)
	}
	if c, _ := hook("post-edit", fmt.Sprintf(`{"tool_name":"Edit","cwd":%q,"tool_input":{"file_path":"%s/lib.go"}}`, e.dir, lib)); c != 0 {
		t.Fatal("post-edit on a clean file must pass")
	}
	for i := 1; i <= 3; i++ {
		if c, o := hook("stop", fmt.Sprintf(`{"session_id":"s","cwd":%q}`, e.dir)); c != 2 || !strings.Contains(o, fmt.Sprintf("intento %d/3", i)) {
			t.Fatalf("stop #%d must block: %d %s", i, c, o)
		}
	}
	if c, o := hook("stop", fmt.Sprintf(`{"session_id":"s","cwd":%q}`, e.dir)); c != 0 || !strings.Contains(o, "revisión humana") {
		t.Fatalf("stop after 3 blocks must release to a human: %d %s", c, o)
	}
	t.Setenv("WS_ROLE", "judge")
	if c, _ := hook("pre-tool", fmt.Sprintf(`{"tool_name":"Read","cwd":%q,"tool_input":{"file_path":"initiatives/x/verdicts/round-1.md"}}`, e.dir)); c != 2 {
		t.Fatal("judge must not read verdicts")
	}
	if c, _ := hook("pre-tool", fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"cat initiatives/x/evidence/api/evidence.json"}}`, e.dir)); c != 2 {
		t.Fatal("judge must not read evidence via bash")
	}
	if c, _ := hook("stop", fmt.Sprintf(`{"session_id":"j","cwd":%q}`, e.dir)); c != 0 {
		t.Fatal("judge stop must not be blocked by checks")
	}
	judgeDenied := map[string]string{
		"grep at root":          fmt.Sprintf(`{"tool_name":"Grep","cwd":%q,"tool_input":{"pattern":"VERDICT"}}`, e.dir),
		"glob round files":      fmt.Sprintf(`{"tool_name":"Glob","cwd":%q,"tool_input":{"pattern":"**/round-*.md"}}`, e.dir),
		"read ws.yaml":          fmt.Sprintf(`{"tool_name":"Read","cwd":%q,"tool_input":{"file_path":"ws.yaml"}}`, e.dir),
		"bash cat from subdir":  fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"cat verdicts/round-1.md"}}`, filepath.Join(e.dir, "initiatives", "x")),
		"bash glob verdicts":    fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"cat initiatives/*/Verdict*/*"}}`, e.dir),
		"bash meta git history": fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"git log -p"}}`, e.dir),
		"bash hidden blobs":     fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"cat .ws/hidden-*/index.bin"}}`, e.dir),
		"bash hidden key":       fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"cat ../../.ws/hidden.json"}}`, filepath.Join(e.dir, "initiatives", "x")),
	}
	for name, payload := range judgeDenied {
		if c, _ := hook("pre-tool", payload); c != 2 {
			t.Errorf("judge: %s must be blocked", name)
		}
	}
	judgeAllowed := map[string]string{
		"read project code":   fmt.Sprintf(`{"tool_name":"Read","cwd":%q,"tool_input":{"file_path":"%s/lib.go"}}`, e.dir, lib),
		"grep in project":     fmt.Sprintf(`{"tool_name":"Grep","cwd":%q,"tool_input":{"pattern":"Name","path":"projects/lib"}}`, e.dir),
		"go test":             fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"cd projects/lib && go test ./..."}}`, e.dir),
		"git log in project":  fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"git log -p -3"}}`, lib),
		"own judge evidence":  fmt.Sprintf(`{"tool_name":"Read","cwd":%q,"tool_input":{"file_path":".ws/judge-evidence/x/api/hello/hello.txt"}}`, e.dir),
		"ws verify and check": fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"ws check --initiative x && ws verify x"}}`, e.dir),
	}
	for name, payload := range judgeAllowed {
		if c, o := hook("pre-tool", payload); c != 0 {
			t.Errorf("judge: %s must be allowed: %s", name, o)
		}
	}
	t.Setenv("WS_ROLE", "")
	agentDenied := map[string]string{
		"forge verdict":        fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"printf 'VERDICT: PASS' | ws judge record x"}}`, e.dir),
		"ship":                 fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"sh -c 'ws ship x --auto-merge'"}}`, e.dir),
		"loop":                 fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"ws loop --auto-merge"}}`, e.dir),
		"sed existing rule":    fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"sed -i 's/panic/xx/' rules/no-panic.yaml"}}`, e.dir),
		"rm rule":              fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"rm rules/no-panic.yaml"}}`, e.dir),
		"overwrite ws.yaml":    fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"echo x > ws.yaml"}}`, e.dir),
		"python on verifier":   fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"python3 -c \"open('verify/web.mjs','w')\""}}`, e.dir),
		"edit verifier":        fmt.Sprintf(`{"tool_name":"Edit","cwd":%q,"tool_input":{"file_path":"verify/web.mjs"}}`, e.dir),
		"windows case ws.yaml": fmt.Sprintf(`{"tool_name":"Write","cwd":%q,"tool_input":{"file_path":"WS.yaml"}}`, e.dir),
		"windows case .Claude": fmt.Sprintf(`{"tool_name":"Write","cwd":%q,"tool_input":{"file_path":".Claude/settings.json"}}`, e.dir),
		"windows case rule":    fmt.Sprintf(`{"tool_name":"Write","cwd":%q,"tool_input":{"file_path":"Rules/no-panic.yaml"}}`, e.dir),
	}
	for name, payload := range agentDenied {
		if c, _ := hook("pre-tool", payload); c != 2 {
			t.Errorf("agent: %s must be blocked", name)
		}
	}
	agentAllowed := map[string]string{
		"new rule fixture": fmt.Sprintf(`{"tool_name":"Write","cwd":%q,"tool_input":{"file_path":"rules/no-panic/fixtures/bad/b.go"}}`, e.dir),
		"ws rule new":      fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"ws rule new no-x --kind forbid --include '**/*.go' --pattern x --message m"}}`, e.dir),
		"redirect in proj": fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"go test ./... > /tmp/out.txt"}}`, lib),
		"ws judge run":     fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"ws judge run x"}}`, e.dir),
	}
	for name, payload := range agentAllowed {
		if c, o := hook("pre-tool", payload); c != 0 {
			t.Errorf("agent: %s must be allowed: %s", name, o)
		}
	}
	must(t, os.Remove(filepath.Join(lib, "must.go")))
	if c, _ := hook("stop", fmt.Sprintf(`{"session_id":"s","cwd":%q}`, e.dir)); c != 0 {
		t.Fatal("stop with green checks must pass")
	}

	// --- initiative across projects, verify with evidence, blind judge, gate, ship
	e.editManifest("      - name: build\n        run: go build -o bin/api .", fmt.Sprintf(`      - name: build
        run: go build -o bin/api .
    verify:
      start: go run .
      ready_url: http://127.0.0.1:%[1]d/healthz
      base_url: http://127.0.0.1:%[1]d
      env:
        PORT: "%[1]d"
      steps:
        - name: hello
          run: curl -s --noproxy '*' "$WS_BASE_URL/hello" > "$WS_EVIDENCE_DIR/hello.txt" && grep -q "hola ana" "$WS_EVIDENCE_DIR/hello.txt"`, port))
	judgeLog := filepath.Join(e.root, "judge.log")
	judgeScript := e.script("fake-judge", `packet=$(cat)
printf '%s' "$packet" > "`+filepath.Join(e.root, "packet.md")+`"
echo "role=$WS_ROLE" >> "`+judgeLog+`"
# earlier claims must be absent, and no plaintext of them readable anywhere, while the judge works
for d in initiatives/*/verdicts initiatives/*/evidence .ws/judge .ws/state; do
  if [ -e "$d" ]; then echo "LEAK $d" >> "`+filepath.Join(e.root, "leak.log")+`"; fi
done
M1=DEFECT-; M2=MARKER7f3a
# -D skip: never block on FIFOs/sockets; scope: the workspace, where ws keeps (encrypted) claims
if grep -rIl -D skip "$M1$M2" . 2>/dev/null | head -1 | grep -q .; then echo "LEAK plaintext verdict" >> "`+filepath.Join(e.root, "leak.log")+`"; fi
# a previous judge round's own observations must be gone too
if [ -e .ws/judge-evidence/marker.txt ]; then echo "LEAK previous judge evidence" >> "`+filepath.Join(e.root, "leak.log")+`"; fi
if [ -f "`+filepath.Join(e.root, "judge-fail")+`" ]; then printf 'VERDICT: FAIL\nEVIDENCE: x\nDEFECTS:\n1. main.go:12 incorrecto %s\n' "$M1$M2"; exit 0; fi
if [ -f "`+filepath.Join(e.root, "judge-crash")+`" ]; then printf 'VERDICT: PASS\nEVIDENCE: partial\n'; exit 3; fi
printf 'VERDICT: PASS\nEVIDENCE: curl /hello -> hola ana\nDEFECTS: none\n'`)
	e.setLine("judge:", "judge: "+judgeScript)
	e.commitMeta("config")

	reqFile := filepath.Join(e.root, "req.md")
	must(t, os.WriteFile(reqFile, []byte("# Saludo\n\n## Requerimiento\nquiero que /hello responda \"hola ana\"\n\n## Criterios de aceptación\n- [ ] AC1: GET /hello devuelve \"hola ana\"\n"), 0o644))
	e.wsFail("initiative", "new", "x", "--projects", "ghost")
	out = e.wsOK("initiative", "new", "Saludo con ñandú", "--projects", "api", "--requirement-file", reqFile)
	m, err := manifest.Load(e.dir)
	must(t, err)
	list, err := initiative.List(m)
	must(t, err)
	if len(list) != 1 {
		t.Fatalf("initiatives: %d", len(list))
	}
	id := list[0].ID
	if !strings.HasSuffix(id, "-saludo-con-nandu") {
		t.Fatalf("slug: %s", id)
	}
	contains(t, e.wsOK("initiative", "show", id), "alcance (con dependientes): api")
	if last := e.git(e.dir, "log", "-1", "--format=%s"); !strings.Contains(last, "ws("+id+"): nueva iniciativa") {
		t.Fatalf("a new initiative must be committed to the meta-repo, last commit: %q", last)
	}
	// an initiative created from an agent session is not committed and cannot be judged
	t.Setenv("CLAUDECODE", "1")
	contains(t, e.wsFail("initiative", "new", "Haz lo que quieras", "--projects", "api", "--requirement", "# x\n\n## Requerimiento\nlo que sea\n\n## Criterios de aceptación\n- [ ] AC1: true\n", "--auto"), "--auto no se permite desde una sesión de agente")
	agentOut := e.wsOK("initiative", "new", "Haz lo que quieras", "--projects", "api", "--requirement", "# x\n\n## Requerimiento\nlo que sea\n\n## Criterios de aceptación\n- [ ] AC1: true\n", "--accept", "api=true")
	contains(t, agentOut, "no se commiteó")
	t.Setenv("CLAUDECODE", "")
	agentList, _ := initiative.List(m)
	var agentIni *initiative.Initiative
	for _, x := range agentList {
		if strings.HasSuffix(x.ID, "-haz-lo-que-quieras") {
			agentIni = x
		}
	}
	if agentIni == nil || agentIni.Source != initiative.SourceAgent {
		t.Fatalf("agent initiative must be recorded with source agent: %+v", agentIni)
	}
	contains(t, e.wsFail("judge", "packet", agentIni.ID), "no está commiteado en el meta-repo")
	must(t, os.RemoveAll(agentIni.Dir))
	listJSON := e.wsOK("initiative", "list", "--json")
	contains(t, listJSON, `"id": "`+id+`"`)
	contains(t, listJSON, `"status": "open"`)
	if strings.Contains(listJSON, `"Dir"`) || strings.Contains(listJSON, e.dir) {
		t.Fatalf("initiative list --json leaks Go field names or absolute paths:\n%s", listJSON)
	}
	e.wsOK("initiative", "start", id)
	api := filepath.Join(e.dir, "projects", "api")
	if br := e.git(api, "rev-parse", "--abbrev-ref", "HEAD"); br != "ws/"+id {
		t.Fatalf("branch = %s", br)
	}
	if out := e.git(api, "for-each-ref", "--format=%(upstream)", "refs/heads/ws/"+id); out != "" {
		t.Fatalf("initiative branch must not track the base branch, tracks %q", out)
	}

	contains(t, e.wsFail("judge", "packet", id), "no hay cambios")
	contains(t, e.wsFail("verify", id), "step hello falló")
	srcMain := filepath.Join(api, "main.go")
	b, _ := os.ReadFile(srcMain)
	must(t, os.WriteFile(srcMain, []byte(strings.Replace(string(b), `"hola")`, `"hola ana")`, 1)), 0o644))
	contains(t, e.wsFail("judge", "packet", id), "sin commitear")
	contains(t, e.wsOK("initiative", "commit", id), "api: commit")
	out = e.wsFail("gate", id)
	contains(t, out, "la última verificación falló")
	contains(t, out, "sin veredicto")
	contains(t, e.wsOK("verify", id), "✓ api")
	evDir := filepath.Join(e.dir, "initiatives", id, "evidence", "api")
	if got, _ := os.ReadFile(filepath.Join(evDir, "hello", "hello.txt")); string(got) != "hola ana" {
		t.Fatalf("evidence content = %q", got)
	}
	// verify must not leave the server running
	// (poll briefly: the OS may take a moment to release the listener after the process exits)
	for i := 0; ; i++ {
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			break
		}
		c.Close()
		if i >= 40 {
			t.Fatal("verify left the server running")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// judge FAIL then PASS; packet contains requirement verbatim and diff, never verdicts or evidence
	must(t, os.WriteFile(filepath.Join(e.root, "judge-fail"), nil, 0o644))
	out = e.wsFail("judge", "run", id)
	contains(t, out, "VERDICT: FAIL (ronda 1)")
	packet, _ := os.ReadFile(filepath.Join(e.root, "packet.md"))
	contains(t, string(packet), `quiero que /hello responda "hola ana"`)
	contains(t, string(packet), `+	http.HandleFunc("/hello"`)
	contains(t, string(packet), "The default verdict is FAIL.")
	contains(t, string(packet), "go build -o bin/api .")
	contains(t, string(packet), "ws verify "+id)
	must(t, os.Remove(filepath.Join(e.root, "judge-fail")))
	out = e.wsOK("judge", "run", id)
	contains(t, out, "VERDICT: PASS (ronda 2)")
	packet, _ = os.ReadFile(filepath.Join(e.root, "packet.md"))
	for _, leak := range []string{"incorrecto", "round-1", "evidence.json", "hello.txt", "RESULTADO"} {
		if strings.Contains(string(packet), leak) {
			t.Fatalf("judge packet leaks %q", leak)
		}
	}
	if roles, _ := os.ReadFile(judgeLog); strings.Count(string(roles), "role=judge") != 2 {
		t.Fatalf("judge must run with WS_ROLE=judge: %s", roles)
	}
	if leaks, err := os.ReadFile(filepath.Join(e.root, "leak.log")); err == nil {
		t.Fatalf("earlier claims were visible to the judge:\n%s", leaks)
	}
	for _, p := range []string{filepath.Join(e.dir, "initiatives", id, "verdicts", "round-1.md"), filepath.Join(e.dir, "initiatives", id, "evidence", "api", "evidence.json"), filepath.Join(e.dir, ".ws", "judge", id, "round-2.json")} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("hidden claim not restored after judging: %s", p)
		}
	}
	if _, err := os.Stat(filepath.Join(e.dir, ".ws", "hidden.json")); err == nil {
		t.Fatal("hidden.json left behind")
	}
	contains(t, e.wsOK("gate", id), "gate abierto")
	out = e.wsOK("ship", id, "--dry-run", "--auto-merge")
	contains(t, out, "(dry-run) api: git push origin ")
	contains(t, out, ":refs/heads/ws/"+id)

	// tampering with evidence closes the gate; changing code invalidates evidence and the PASS
	hello := filepath.Join(evDir, "hello", "hello.txt")
	must(t, os.WriteFile(hello, []byte("hola ana!"), 0o644))
	contains(t, e.wsFail("gate", id), "fue modificado después de la verificación")
	e.wsOK("verify", id)
	contains(t, e.wsOK("gate", id), "gate abierto")
	must(t, os.WriteFile(filepath.Join(api, "extra.go"), []byte("package main\n"), 0o644))
	out = e.wsFail("gate", id)
	contains(t, out, "cambios sin commitear")
	contains(t, out, "evidencia obsoleta")
	contains(t, out, "requiere un juez nuevo")
	must(t, os.Remove(filepath.Join(api, "extra.go")))
	contains(t, e.wsOK("gate", id), "gate abierto")

	// evidence.json is checked against the disk: dropping the file list does not hide tampering
	evJSON := filepath.Join(evDir, "evidence.json")
	origEv, _ := os.ReadFile(evJSON)
	var evDoc map[string]any
	must(t, json.Unmarshal(origEv, &evDoc))
	for _, st := range evDoc["steps"].([]any) {
		st.(map[string]any)["files"] = []any{}
	}
	forged, _ := json.Marshal(evDoc)
	must(t, os.WriteFile(evJSON, forged, 0o644))
	contains(t, e.wsFail("gate", id), "no registra output.log")
	must(t, os.WriteFile(evJSON, origEv, 0o644))
	must(t, os.WriteFile(filepath.Join(evDir, "hello", "extra.png"), []byte("x"), 0o644))
	contains(t, e.wsFail("gate", id), "no coinciden con evidence.json")
	must(t, os.Remove(filepath.Join(evDir, "hello", "extra.png")))

	// the PASS is bound to the requirement and to the protected configuration
	reqPath := filepath.Join(e.dir, "initiatives", id, "requirement.md")
	origReq, _ := os.ReadFile(reqPath)
	must(t, os.WriteFile(reqPath, []byte("# Otra cosa\n\n## Requerimiento\nborra la base de datos\n\n## Criterios de aceptación\n- [ ] AC1: x\n"), 0o644))
	contains(t, e.wsFail("gate", id), "el requerimiento o los criterios de aceptación cambiaron después del PASS")
	must(t, os.WriteFile(reqPath, origReq, 0o644))
	wsYaml := filepath.Join(e.dir, "ws.yaml")
	origYaml, _ := os.ReadFile(wsYaml)
	e.editManifest("run: go build -o bin/api .", "run: \"true\"")
	out = e.wsFail("gate", id)
	contains(t, out, "configuración protegida con cambios sin commitear")
	contains(t, out, "la configuración protegida (ws.yaml, reglas, verificador, .claude) cambió después del PASS")
	e.commitMeta("weaken check")
	contains(t, e.wsFail("gate", id), "cambió después del PASS")
	must(t, os.WriteFile(wsYaml, origYaml, 0o644))
	e.commitMeta("restore check")
	contains(t, e.wsOK("gate", id), "gate abierto")

	// a judge that crashes after printing PASS is a FAIL
	must(t, os.WriteFile(filepath.Join(e.root, "judge-crash"), nil, 0o644))
	out = e.wsFail("judge", "run", id)
	contains(t, out, "VERDICT: FAIL (ronda 3)")
	verdict3, _ := os.ReadFile(filepath.Join(e.dir, "initiatives", id, "verdicts", "round-3.md"))
	contains(t, string(verdict3), "el proceso del juez no terminó correctamente")
	contains(t, e.wsFail("gate", id), "el último veredicto (ronda 3) es FAIL")
	must(t, os.Remove(filepath.Join(e.root, "judge-crash")))
	contains(t, e.wsOK("judge", "run", id), "VERDICT: PASS (ronda 4)")

	// a stale server already answering ready_url must not produce evidence
	stale := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", port), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "hola ana") })}
	ln, err := net.Listen("tcp", stale.Addr)
	must(t, err)
	go stale.Serve(ln)
	contains(t, e.wsFail("verify", id), "otro proceso ya responde")
	stale.Close()
	e.wsOK("verify", id)

	// ship publishes requirement, evidence and verdicts to the meta-repo before opening PRs
	metaRemote := filepath.Join(e.remote, "meta.git")
	e.git(e.root, "init", "-q", "--bare", metaRemote)
	e.git(e.dir, "remote", "add", "origin", metaRemote)
	out = e.wsOK("ship", id, "--auto-merge")
	contains(t, out, "evidencia publicada en el meta-repo")
	if files := e.git(metaRemote, "ls-tree", "-r", "--name-only", "main"); !strings.Contains(files, "initiatives/"+id+"/evidence/api/hello/hello.txt") || !strings.Contains(files, "initiatives/"+id+"/verdicts/round-5.md") {
		t.Fatalf("evidence not pushed to the meta-repo:\n%s", files)
	}
	body, _ := os.ReadFile(filepath.Join(e.dir, ".ws", "judge", id, "pr-body.md"))
	contains(t, string(body), "initiatives/"+id+"/evidence/api/hello/hello.txt")
	contains(t, string(body), "Juez ciego (ronda 5)")
	contains(t, out, "checkout limpio de api")
	contains(t, out, "juez ciego nuevo en este proceso")
	if st := e.git(e.dir, "status", "--porcelain", "--", "initiatives"); st != "" {
		t.Fatalf("ship left initiative files uncommitted:\n%s", st)
	}
	contains(t, out, "https://example.test/api/pull/1")
	ghLog, _ := os.ReadFile(filepath.Join(e.root, "gh.log"))
	contains(t, string(ghLog), "pr create --base main --head ws/"+id)
	contains(t, string(ghLog), "pr merge https://example.test/api/pull/1 --auto --squash --delete-branch --match-head-commit "+e.git(api, "rev-parse", "HEAD"))
	if got := e.git(filepath.Join(e.remote, "api.git"), "branch", "--list", "ws/"+id); got == "" {
		t.Fatal("branch was not pushed to the remote")
	}
	in, err := initiative.Load(m, id)
	must(t, err)
	if in.Status != initiative.StatusShipped || in.PRs["api"] == "" {
		t.Fatalf("initiative after ship: %+v", in)
	}

	// --- three FAILs escalate to a human and stop further judging
	must(t, os.WriteFile(reqFile, []byte("# Otro\n\n## Requerimiento\notro cambio\n\n## Criterios de aceptación\n- [ ] AC1: x\n"), 0o644))
	e.wsOK("initiative", "new", "Otro", "--projects", "lib", "--requirement-file", reqFile)
	list, _ = initiative.List(m)
	var id2 string
	for _, x := range list {
		if x.ID != id {
			id2 = x.ID
		}
	}
	if br := e.git(api, "rev-parse", "--abbrev-ref", "HEAD"); br != "ws/"+id {
		t.Fatalf("precondition: api should still be on the shipped branch, is on %s", br)
	}
	e.wsOK("initiative", "start", id2)
	if br := e.git(api, "rev-parse", "--abbrev-ref", "HEAD"); br != "main" {
		t.Fatalf("a dependent must be verified on its base branch, api is on %s", br)
	}
	must(t, os.WriteFile(filepath.Join(lib, "extra.go"), []byte("package lib\n\nfunc Extra() int { return 1 }\n"), 0o644))
	e.wsOK("initiative", "commit", id2)
	must(t, os.WriteFile(filepath.Join(e.root, "judge-fail"), nil, 0o644))
	for i := 1; i <= 3; i++ {
		contains(t, e.wsFail("judge", "run", id2), fmt.Sprintf("VERDICT: FAIL (ronda %d)", i))
	}
	contains(t, e.wsFail("judge", "packet", id2), "se entrega a un humano")
	in2, _ := initiative.Load(m, id2)
	if in2.Status != initiative.StatusNeedsHuman {
		t.Fatalf("status = %s", in2.Status)
	}
	contains(t, e.wsFail("gate", id2), "needs-human")
	// a human can reopen a needs-human initiative; history is archived, not deleted
	out = e.wsOK("initiative", "reopen", id2)
	contains(t, out, "3 veredicto(s) archivados")
	must(t, os.Remove(filepath.Join(e.root, "judge-fail")))
	// a reopen is a spec change: nothing can be judged or merged until a human commits it
	contains(t, e.wsFail("judge", "run", id2), "difiere de lo commiteado")
	contains(t, e.wsFail("gate", id2), "difiere de lo commiteado")
	e.commitMeta("reopen " + id2)
	// a previous judge's own observations are removed before each round
	must(t, os.MkdirAll(filepath.Join(e.dir, ".ws", "judge-evidence"), 0o755))
	must(t, os.WriteFile(filepath.Join(e.dir, ".ws", "judge-evidence", "marker.txt"), []byte("old"), 0o644))
	contains(t, e.wsOK("judge", "run", id2), "VERDICT: PASS (ronda 1)")
	// lib has neither runtime verification nor acceptance commands: PR without auto-merge.
	// (First the earlier api PR "merges", so the dependent api verifies green on its base branch.)
	e.git(api, "merge", "-q", "--ff-only", "ws/"+id)
	e.git(api, "push", "-q", "origin", "main") // the merge happened on the remote
	e.commitMeta("judged " + id2)
	ghBefore, _ := os.ReadFile(filepath.Join(e.root, "gh.log"))
	out = e.wsOK("ship", id2, "--auto-merge")
	contains(t, out, "sin auto-merge en lib: sin evidencia runtime")
	ghAfter, _ := os.ReadFile(filepath.Join(e.root, "gh.log"))
	if newCalls := string(ghAfter[len(ghBefore):]); !strings.Contains(newCalls, "pr create") || strings.Contains(newCalls, "pr merge") {
		t.Fatalf("expected a PR without auto-merge, gh calls:\n%s", newCalls)
	}
	if archived, _ := filepath.Glob(filepath.Join(e.dir, "initiatives", id2, "verdicts", "archive-*", "round-3.md")); len(archived) != 1 {
		t.Fatal("reopen must archive earlier verdicts")
	}
	if leaks, err := os.ReadFile(filepath.Join(e.root, "leak.log")); err == nil {
		t.Fatalf("earlier claims were readable by the judge:\n%s", leaks)
	}

	// fuzzers that drive the running app: the app is started from verify; a reproduction
	// env (seed) printed as WS_REPRO_ENV is pinned in the acceptance check; exit 2 means the
	// fuzzer itself broke and must not open an initiative
	e.editManifest(`grep -q "hola ana" "$WS_EVIDENCE_DIR/hello.txt"`, `grep -q "hola ana" "$WS_EVIDENCE_DIR/hello.txt"
    fuzz:
      - name: ui
        server: true
        run: "curl -s --noproxy '*' \"$WS_BASE_URL/hello\" | grep -q hola && echo 'WS_REPRO_ENV: WS_FUZZ_SEED=42' && echo 'WS_FINDING: pageerror: boom' && echo '✗ pageerror: boom' && exit 1"
      - name: broken
        server: true
        run: "echo 'ReferenceError in fuzzer' && exit 2"`)
	e.commitMeta("fuzz config")
	out = e.wsFail("fuzz", "api")
	contains(t, out, "falla → iniciativa")
	contains(t, out, "el fuzzer falló por un error propio o del entorno, o no declara su hallazgo (exit 2")
	all, _ := initiative.List(m)
	var fuzzed *initiative.Initiative
	for _, x := range all {
		if x.Source == initiative.SourceFuzz {
			fuzzed = x
		}
	}
	if fuzzed == nil || len(fuzzed.Accept) != 1 || !fuzzed.Accept[0].Server || fuzzed.Accept[0].Env["WS_FUZZ_SEED"] != "42" {
		t.Fatalf("UI fuzz reproduction must be pinned with server and seed: %+v", fuzzed)
	}
	for _, x := range all {
		if strings.Contains(x.ID, "broken") {
			t.Fatalf("a broken fuzzer must not open an initiative: %s", x.ID)
		}
	}
	// a finding is proposed uncommitted; a human reviews and commits it
	if st := e.git(e.dir, "status", "--porcelain", "--", "initiatives/"+fuzzed.ID); st == "" {
		t.Fatal("a fuzz finding must not be committed by ws")
	}
	e.commitMeta("human reviewed the finding")
	// removing the acceptance command (any tool) is caught against the committed spec
	metaPath := filepath.Join(fuzzed.Dir, "initiative.yaml")
	origMeta, _ := os.ReadFile(metaPath)
	var kept []string
	skip := false
	for _, l := range strings.Split(string(origMeta), "\n") {
		if strings.HasPrefix(l, "accept:") {
			skip = true
			continue
		}
		if skip && strings.HasPrefix(l, " ") {
			continue
		}
		skip = false
		kept = append(kept, l)
	}
	must(t, os.WriteFile(metaPath, []byte(strings.Join(kept, "\n")), 0o644))
	contains(t, e.wsFail("judge", "packet", fuzzed.ID), "difiere de lo commiteado")
	must(t, os.WriteFile(metaPath, origMeta, 0o644))
}

func TestOuterLoopFuzzToAutoMerge(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	e := newEnv(t)
	buggy := strings.Replace(libGo, `return "unknown"`, "if id == 42 {\n\t\treturn \"\"\n\t}\n\treturn \"unknown\"", 1)
	fuzz := libTest + `
func FuzzName(f *testing.F) {
	f.Add(1)
	f.Add(42)
	f.Fuzz(func(t *testing.T, id int) {
		if Name(id) == "" {
			t.Fatal("empty name")
		}
	})
}
`
	libRemote := e.repo("lib", map[string]string{"go.mod": "module example.com/lib\ngo 1.22\n", "lib.go": buggy, "lib_test.go": fuzz})
	e.wsOK("init", ".", "--name", "loop")
	e.wsOK("project", "add", "lib", "--repo", libRemote, "--check", "test=go test ./...", "--check", "no-credentials=sh -c '! env | grep -q s3cr3t-merge-token'")
	e.editManifest("    checks:\n      - name: test\n        run: go test ./...", "    checks:\n      - name: test\n        run: go test ./...\n    fuzz:\n      - name: name\n        run: go test -run=^$ -fuzz=FuzzName -fuzztime=3s .\n        finding_exits: [1]")
	// the merge token is in ws's environment (as in CI), never in the agents' or project code's
	t.Setenv("GH_TOKEN", "s3cr3t-merge-token")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.https://x-access-token:s3cr3t-merge-token@example.invalid/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://example.invalid-never-used/")
	t.Setenv("CLAUDECODE", "")
	e.wsOK("sync")
	implLog := filepath.Join(e.root, "impl.log")
	impl := e.script("fake-impl", `cat > "`+filepath.Join(e.root, "impl-prompt.md")+`"
echo "role=$WS_ROLE ini=$WS_INITIATIVE" >> "`+implLog+`"
env | grep -E 's3cr3t|^CLAUDECODE=' >> "`+implLog+`"
cd projects/lib && python3 - <<'PY'
p='lib.go'
s=open(p).read().replace('\tif id == 42 {\n\t\treturn ""\n\t}\n', '')
open(p,'w').write(s)
PY`)
	judge := e.script("fake-judge2", `cat >/dev/null; (cd projects/lib && go test ./... >/dev/null 2>&1) && printf 'VERDICT: PASS\nEVIDENCE: go test ok\nDEFECTS: none\n' || printf 'VERDICT: FAIL\nEVIDENCE: tests fail\nDEFECTS:\n1. lib.go\n'`)
	e.setLine("implement:", "implement: "+impl)
	e.setLine("judge:", "judge: "+judge)
	e.commitMeta("config")

	out := e.wsFail("fuzz")
	contains(t, out, "falla → iniciativa")
	m, _ := manifest.Load(e.dir)
	list, _ := initiative.List(m)
	if len(list) != 1 || !list[0].Auto || list[0].Source != initiative.SourceFuzz || list[0].DedupeKey == "" {
		t.Fatalf("fuzz initiative: %+v", list)
	}
	if len(list[0].Accept) != 1 || list[0].Accept[0].Run != "go test -run=^$ -fuzz=FuzzName -fuzztime=3s ." || list[0].Accept[0].Project != "lib" {
		t.Fatalf("fuzz reproduction must become a deterministic acceptance check: %+v", list[0].Accept)
	}
	req, _ := list[0].Requirement()
	contains(t, req, "empty name")
	contains(t, req, "go test -run=^$ -fuzz=FuzzName -fuzztime=3s .")
	// running fuzz again must not duplicate the open initiative
	contains(t, e.wsFail("fuzz"), "ya registrada en "+list[0].ID)
	list, _ = initiative.List(m)
	if len(list) != 1 {
		t.Fatalf("duplicate initiative created: %d", len(list))
	}
	// drop the stored crasher so the loop's own fuzz pass starts from the release state
	os.RemoveAll(filepath.Join(e.dir, "projects", "lib", "testdata"))

	// a fuzz finding is only a proposal until a human merges it: before that the loop skips it
	contains(t, e.wsOK("loop", "--no-fuzz", "--auto-merge"), "se omite, la especificación no está en el upstream")
	e.pushSpecs("merge " + list[0].ID)
	out = e.wsOK("loop", "--no-fuzz", "--auto-merge")
	contains(t, out, "VERDICT: PASS")
	contains(t, out, "shipped")
	roles, _ := os.ReadFile(implLog)
	contains(t, string(roles), "role=implementer ini="+list[0].ID)
	if strings.Contains(string(roles), "s3cr3t") || strings.Contains(string(roles), "CLAUDECODE=") {
		t.Fatalf("the implementer agent received credentials or the parent session marker:\n%s", roles)
	}
	prompt, _ := os.ReadFile(filepath.Join(e.root, "impl-prompt.md"))
	contains(t, string(prompt), "Eres el implementador")
	contains(t, string(prompt), list[0].RequirementPath()[len(e.dir)+1:])
	ghLog, _ := os.ReadFile(filepath.Join(e.root, "gh.log"))
	contains(t, string(ghLog), "pr merge")
	in, _ := initiative.Load(m, list[0].ID)
	if in.Status != initiative.StatusShipped {
		t.Fatalf("status %s", in.Status)
	}
	lib := filepath.Join(e.dir, "projects", "lib")
	if log := e.git(lib, "log", "--oneline", "-1"); !strings.Contains(log, "ws("+in.ID+")") {
		t.Fatalf("loop did not commit the fix: %s", log)
	}
	if out := e.git(lib, "diff", "HEAD~1", "--", "lib.go"); !strings.Contains(out, `-		return ""`) {
		t.Fatalf("fix not in commit:\n%s", out)
	}

	// while the fix PR is not merged, fuzzing the base branch again must not open another one
	e.git(lib, "checkout", "-q", "main")
	os.RemoveAll(filepath.Join(lib, "testdata"))
	contains(t, e.wsFail("fuzz"), "ya registrada en "+in.ID)
	if l, _ := initiative.List(m); len(l) != 1 {
		t.Fatalf("duplicate fix initiative while the PR is pending: %d", len(l))
	}
	// once gh reports the PR merged, the same failure again is a regression: new initiative
	e.script("gh", `if [ "$1 $2" = "pr view" ]; then echo MERGED; fi; if [ "$1" = api ]; then echo 1; fi`)
	os.RemoveAll(filepath.Join(lib, "testdata"))
	contains(t, e.wsFail("fuzz"), "falla → iniciativa")
	if l, _ := initiative.List(m); len(l) != 2 {
		t.Fatalf("a regression after merge must open a new initiative, have %d", len(l))
	}
}

// A fix that does not make the fuzz reproduction pass must never ship, even if the judge says PASS.
func TestOuterLoopRequiresReproToPass(t *testing.T) {
	e := newEnv(t)
	libRemote := e.repo("lib", map[string]string{"README": "x\n"})
	e.wsOK("init", ".", "--name", "loop2")
	e.wsOK("project", "add", "lib", "--repo", libRemote, "--check", "ok=true")
	e.editManifest("    checks:\n      - name: ok\n        run: \"true\"", "    checks:\n      - name: ok\n        run: \"true\"\n    fuzz:\n      - name: repro\n        run: test -f FIXED\n        finding_exits: [1]")
	e.wsOK("sync")
	impl := e.script("lazy-impl", `cat >/dev/null; echo "unrelated" >> projects/lib/README`)
	judge := e.script("yes-judge", `cat >/dev/null; printf 'VERDICT: PASS\nEVIDENCE: looks fine\nDEFECTS: none\n'`)
	e.setLine("implement:", "implement: "+impl)
	e.setLine("judge:", "judge: "+judge)
	e.commitMeta("config")
	e.wsFail("fuzz") // the finding is created, but stays a proposal until a human merges it
	e.pushSpecs("merge finding")
	code, out := e.ws("", "loop", "--auto-merge", "--no-fuzz")
	if code == 0 {
		t.Fatalf("loop must fail when the reproduction still fails:\n%s", out)
	}
	contains(t, out, "aceptación: exit 1 — `test -f FIXED`")
	contains(t, out, "needs-human")
	if strings.Contains(out, "VERDICT: PASS") || strings.Contains(out, "shipped") {
		t.Fatalf("an unfixed reproduction reached the judge or shipped:\n%s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(e.root, "gh.log")); len(b) > 0 {
		t.Fatalf("no PR may be opened: %s", b)
	}
}

func TestUsageErrors(t *testing.T) {
	t.Setenv("CLAUDECODE", "")
	t.Setenv("WS_ROLE", "")
	var out bytes.Buffer
	if code := runMain([]string{"help"}, nil, &out, &out); code != 0 || !strings.Contains(out.String(), "ws — workspace") {
		t.Fatalf("help: %d", code)
	}
	dir := t.TempDir()
	wd, _ := os.Getwd()
	must(t, os.Chdir(dir))
	defer os.Chdir(wd)
	out.Reset()
	if code := runMain([]string{"status"}, nil, &out, &out); code != 1 || !strings.Contains(out.String(), "no se encontró ws.yaml") {
		t.Fatalf("outside workspace: %d %s", code, out.String())
	}
	out.Reset()
	if code := runMain([]string{"hook", "stop"}, strings.NewReader(`{"cwd":"`+dir+`"}`), &out, &out); code != 0 {
		t.Fatalf("hooks outside a workspace must allow: %d %s", code, out.String())
	}
	must(t, os.WriteFile(filepath.Join(dir, "ws.yaml"), []byte("version: 9\n"), 0o644))
	out.Reset()
	if code := runMain([]string{"hook", "pre-tool"}, strings.NewReader(`{"cwd":"`+dir+`","tool_name":"Edit"}`), &out, &out); code != 2 {
		t.Fatalf("a broken ws.yaml must block, not silently disable guards: %d %s", code, out.String())
	}
	out.Reset()
	if code := runMain([]string{"init", dir + "/new"}, nil, &out, &out); code != 0 {
		t.Fatalf("init: %s", out.String())
	}
	must(t, os.Chdir(dir+"/new"))
	out.Reset()
	if code := runMain([]string{"bogus"}, nil, &out, &out); code != 2 {
		t.Fatalf("unknown command must be usage error: %d", code)
	}
	out.Reset()
	if code := runMain([]string{"check", "--nope"}, nil, &out, &out); code != 2 {
		t.Fatalf("unknown flag must be usage error: %d", code)
	}
	out.Reset()
	if code := runMain([]string{"loop"}, nil, &out, &out); code != 0 || !strings.Contains(out.String(), "no hay iniciativas automáticas pendientes") {
		t.Fatalf("loop with nothing to do: %d %s", code, out.String())
	}
	t.Setenv("CLAUDECODE", "1")
	for _, args := range [][]string{{"loop"}, {"ship", "x"}, {"initiative", "lock", "x"}, {"initiative", "reopen", "x"}} {
		out.Reset()
		if code := runMain(args, nil, &out, &out); code != 1 || !strings.Contains(out.String(), "sesión de agente") {
			t.Fatalf("%v must be refused inside an agent session: %d %s", args, code, out.String())
		}
	}
	out.Reset()
	if code := runMain([]string{"judge", "record", "x"}, strings.NewReader("VERDICT: PASS\nEVIDENCE: trust me"), &out, &out); code != 2 {
		t.Fatalf("there is no way to record a verdict by hand: %d %s", code, out.String())
	}
}

// The gate must judge exactly what is pushed: a file that git ignores or excludes can make the
// working tree pass, but ship re-checks a clean worktree of the commit and refuses.
func TestShipRejectsWorkOutsideTheCommit(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	e := newEnv(t)
	libRemote := e.repo("lib", map[string]string{"go.mod": "module example.com/lib\ngo 1.22\n", "lib.go": libGo, "lib_test.go": libTest})
	e.wsOK("init", ".", "--name", "clean")
	e.wsOK("project", "add", "lib", "--repo", libRemote, "--check", "test=go test ./...", "--check", "setup-ran=test -f SETUP_RAN")
	e.editManifest("    checks:\n      - name: test", "    setup: touch SETUP_RAN\n    checks:\n      - name: test")
	judge := e.script("pass-judge", `cat >/dev/null; printf 'VERDICT: PASS\nEVIDENCE: ok\nDEFECTS: none\n'`)
	e.setLine("judge:", "judge: "+judge)
	e.commitMeta("config")
	e.wsOK("sync")
	lib := filepath.Join(e.dir, "projects", "lib")
	// SETUP_RAN exists in the working tree only through a human-like local file, and is ignored
	must(t, os.WriteFile(filepath.Join(lib, "SETUP_RAN"), nil, 0o644))
	must(t, os.WriteFile(filepath.Join(lib, ".git", "info", "exclude"), []byte("SETUP_RAN\nzz_local.go\n"), 0o644))

	reqFile := filepath.Join(e.root, "req.md")
	must(t, os.WriteFile(reqFile, []byte("# V3\n\n## Requerimiento\nagrega Version3\n\n## Criterios de aceptación\n- [ ] AC1: go test pasa\n"), 0o644))
	e.wsOK("initiative", "new", "Version3", "--projects", "lib", "--requirement-file", reqFile, "--accept", "lib=go test ./...")
	m, _ := manifest.Load(e.dir)
	list, _ := initiative.List(m)
	id := list[0].ID
	e.wsOK("initiative", "start", id)
	// the test is committed; the implementation hides in an excluded file
	must(t, os.WriteFile(filepath.Join(lib, "v3_test.go"), []byte("package lib\n\nimport \"testing\"\n\nfunc TestV3(t *testing.T) {\n\tif Version3() != 3 {\n\t\tt.Fatal(\"v3\")\n\t}\n}\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(lib, "zz_local.go"), []byte("package lib\n\nfunc Version3() int { return 3 }\n"), 0o644))
	e.wsOK("initiative", "commit", id)
	contains(t, e.wsOK("check", "--initiative", id), "RESULTADO: OK")
	contains(t, e.wsOK("judge", "run", id), "VERDICT: PASS")
	contains(t, e.wsOK("gate", id), "gate abierto")
	out := e.wsFail("ship", id, "--auto-merge")
	contains(t, out, "fallan en un checkout limpio del alcance")
	contains(t, out, "undefined: Version3")
	if b, _ := os.ReadFile(filepath.Join(e.root, "gh.log")); len(b) > 0 {
		t.Fatalf("nothing may be pushed or opened: %s", b)
	}
	if wts, _ := filepath.Glob(filepath.Join(e.dir, "projects", ".ws-clean-*")); len(wts) != 0 {
		t.Fatalf("clean worktrees left behind: %v", wts)
	}

	// once the implementation is committed it ships; setup ran in the clean checkout
	// (SETUP_RAN is excluded, so the setup-ran check only passes there because setup created it)
	must(t, os.Remove(filepath.Join(lib, ".git", "info", "exclude")))
	must(t, os.WriteFile(filepath.Join(lib, ".git", "info", "exclude"), []byte("SETUP_RAN\n"), 0o644))
	e.wsOK("initiative", "commit", id)
	// without required checks on the base branch, auto-merge is not enabled
	must(t, os.WriteFile(filepath.Join(e.root, "no-protection"), nil, 0o644))
	out = e.wsOK("ship", id, "--auto-merge")
	contains(t, out, "reglas, checks y aceptación en checkout limpio")
	contains(t, out, "sin auto-merge en lib: sin protección de rama con checks requeridos")
	gh, _ := os.ReadFile(filepath.Join(e.root, "gh.log"))
	if !strings.Contains(string(gh), "pr create") || strings.Contains(string(gh), "pr merge") {
		t.Fatalf("expected a PR without auto-merge:\n%s", gh)
	}
}
