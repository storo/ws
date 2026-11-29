package main

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/storo/ws/internal/initiative"
	"github.com/storo/ws/internal/manifest"
)

// TestPortableFlow runs the core inner loop with only git, go and ws, so it also runs on
// Windows CI (the e2e suite uses sh scripts). It exercises the platform shell with quoted
// arguments through agent.judge, which is how the default `claude ... "Bash,Read"` lines run.
func TestPortableFlow(t *testing.T) {
	for _, tool := range []string{"git", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not available")
		}
	}
	t.Setenv("CLAUDECODE", "")
	t.Setenv("WS_ROLE", "")
	t.Setenv("WS_SHELL", "")
	root := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, "gitconfig"))
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(p, content string) {
		t.Helper()
		must(t, os.MkdirAll(filepath.Dir(p), 0o755))
		must(t, os.WriteFile(p, []byte(content), 0o644))
	}

	// fake judge: a Go binary that only passes if it received its quoted arguments intact
	judgeSrc := filepath.Join(root, "judgesrc")
	write(filepath.Join(judgeSrc, "go.mod"), "module fakejudge\ngo 1.22\n")
	write(filepath.Join(judgeSrc, "main.go"), `package main

import (
	"fmt"
	"io"
	"os"
	"strings"
)

func main() {
	packet, _ := io.ReadAll(os.Stdin)
	if len(os.Args) != 3 || os.Args[1] != "--allowedTools" || os.Args[2] != "Bash,Read, Grep" {
		fmt.Printf("VERDICT: FAIL\nEVIDENCE: args=%q\nDEFECTS:\n1. quoting\n", os.Args[1:])
		return
	}
	if os.Getenv("WS_ROLE") != "judge" || !strings.Contains(string(packet), "saluda en unicode") {
		fmt.Println("VERDICT: FAIL\nEVIDENCE: bad packet or role\nDEFECTS:\n1. packet")
		return
	}
	fmt.Println("VERDICT: PASS\nEVIDENCE: args and packet ok\nDEFECTS: none")
}
`)
	judgeBin := filepath.Join(root, "fakejudge")
	if runtime.GOOS == "windows" {
		judgeBin += ".exe"
	}
	build := exec.Command("go", "build", "-o", judgeBin, ".")
	build.Dir = judgeSrc
	build.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fake judge: %v\n%s", err, out)
	}

	// project repo + bare remote
	src := filepath.Join(root, "src", "app")
	write(filepath.Join(src, "go.mod"), "module example.com/app\ngo 1.22\n")
	write(filepath.Join(src, "app.go"), "package app\n\nfunc Hola() string { return \"hola\" }\n")
	git(src, "init", "-q", "-b", "main")
	git(src, "add", "-A")
	git(src, "commit", "-qm", "init")
	remote := filepath.Join(root, "app.git")
	git(root, "clone", "-q", "--bare", src, remote)

	ws := filepath.Join(root, "w")
	run := func(stdin string, args ...string) (int, string) {
		wd, _ := os.Getwd()
		must(t, os.Chdir(ws))
		defer os.Chdir(wd)
		var out bytes.Buffer
		code := runMain(args, strings.NewReader(stdin), &out, &out)
		return code, out.String()
	}
	ok := func(args ...string) string {
		t.Helper()
		code, out := run("", args...)
		if code != 0 {
			t.Fatalf("ws %v exit %d:\n%s", args, code, out)
		}
		return out
	}
	fail := func(args ...string) string {
		t.Helper()
		code, out := run("", args...)
		if code == 0 {
			t.Fatalf("ws %v should fail:\n%s", args, out)
		}
		return out
	}
	must(t, os.MkdirAll(ws, 0o755))
	ok("init", ".", "--name", "portable: ñ #1")
	ok("project", "add", "app", "--repo", remote, "--check", `vet=go vet ./...`, "--check", `quoted=git log -1 "--format=%s"`)
	manifestPath := filepath.Join(ws, "ws.yaml")
	raw, _ := os.ReadFile(manifestPath)
	var lines []string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "judge:") {
			l = l[:len(l)-len(strings.TrimLeft(l, " "))] + fmt.Sprintf("judge: '\"%s\" --allowedTools \"Bash,Read, Grep\"'", judgeBin)
		}
		lines = append(lines, l)
	}
	must(t, os.WriteFile(manifestPath, []byte(strings.Join(lines, "\n")), 0o644))
	ok("sync")
	if out := ok("check"); !strings.Contains(out, "RESULTADO: OK") {
		t.Fatalf("check: %s", out)
	}

	// rule with fixtures, violation detected
	ok("rule", "new", "no-panic", "--kind", "forbid", "--include", "**/*.go", "--pattern", `\bpanic\(`, "--message", "devuelve un error")
	write(filepath.Join(ws, "rules", "no-panic", "fixtures", "bad", "a.go"), "package a\nfunc F() { panic(1) }\n")
	write(filepath.Join(ws, "rules", "no-panic", "fixtures", "good", "a.go"), "package a\n")
	ok("rule", "test")
	app := filepath.Join(ws, "projects", "app")
	write(filepath.Join(app, "bad.go"), "package app\n\nfunc B() { panic(\"x\") }\n")
	if out := fail("check", "--affected"); !strings.Contains(out, "bad.go:3:12 [no-panic]") {
		t.Fatalf("violation not reported:\n%s", out)
	}
	must(t, os.Remove(filepath.Join(app, "bad.go")))

	// hooks: protected paths regardless of case and of the tool used
	for name, payload := range map[string]string{
		"Write WS.yaml":    fmt.Sprintf(`{"tool_name":"Write","cwd":%q,"tool_input":{"file_path":"WS.yaml"}}`, ws),
		"Bash > ws.yaml":   fmt.Sprintf(`{"tool_name":"Bash","cwd":%q,"tool_input":{"command":"echo x > ws.yaml"}}`, ws),
		"Edit requirement": fmt.Sprintf(`{"tool_name":"Edit","cwd":%q,"tool_input":{"file_path":"initiatives/x/requirement.md"}}`, ws),
	} {
		if code, _ := run(payload, "hook", "pre-tool"); code != 2 {
			t.Errorf("%s must be blocked", name)
		}
	}

	// initiative → commit → verify (no server) → blind judge through the platform shell → gate
	git(ws, "add", "-A")
	git(ws, "commit", "-qm", "config")
	reqFile := filepath.Join(root, "req.md")
	write(reqFile, "# Saludo\n\n## Requerimiento\nque Hola() saluda en unicode: «hola, ñandú»\n\n## Criterios de aceptación\n- [ ] AC1: Hola() == \"hola, ñandú\"\n")
	ok("initiative", "new", "Saludo unicode", "--projects", "app", "--requirement-file", reqFile, "--accept", `app=go vet ./...`)
	list := ok("initiative", "list")
	id := strings.Fields(list)[0]
	ok("initiative", "start", id)
	write(filepath.Join(app, "app.go"), "package app\n\nfunc Hola() string { return \"hola, ñandú\" }\n")
	ok("initiative", "commit", id)
	if out := ok("judge", "run", id); !strings.Contains(out, "VERDICT: PASS (ronda 1)") {
		t.Fatalf("judge through the platform shell must receive its quoted args intact:\n%s", out)
	}
	if out := ok("gate", id); !strings.Contains(out, "gate abierto") {
		t.Fatalf("gate: %s", out)
	}
	// the requirement is locked: rewriting it closes the gate
	reqPath := filepath.Join(ws, "initiatives", id, "requirement.md")
	orig, _ := os.ReadFile(reqPath)
	write(reqPath, "# otra cosa\n\n## Requerimiento\nnada\n\n## Criterios de aceptación\n- [ ] AC1: x\n")
	if out := fail("gate", id); !strings.Contains(out, "cambió desde que se fijó") {
		t.Fatalf("rewritten requirement must close the gate:\n%s", out)
	}
	must(t, os.WriteFile(reqPath, orig, 0o644))
	ok("gate", id)
}

// buildHelpers compiles small Go programs used as stand-ins (app server, probe, gh, agents),
// so the flow below runs identically on Linux, macOS and Windows (no sh scripts).
func buildHelpers(t *testing.T, root string, progs map[string]string) string {
	t.Helper()
	bin := filepath.Join(root, "bin")
	must(t, os.MkdirAll(bin, 0o755))
	for name, src := range progs {
		dir := filepath.Join(root, "helpers", name)
		must(t, os.MkdirAll(dir, 0o755))
		must(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+name+"\ngo 1.22\n"), 0o644))
		must(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o644))
		out := filepath.Join(bin, name)
		if runtime.GOOS == "windows" {
			out += ".exe"
		}
		cmd := exec.Command("go", "build", "-o", out, ".")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "GOWORK=off")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", name, err, b)
		}
	}
	return bin
}

const helperServer = `package main

import (
	"fmt"
	"net/http"
	"os"
)

func main() {
	http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })
	http.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
		b, _ := os.ReadFile("greeting.txt")
		w.Write(b)
	})
	if err := http.ListenAndServe("127.0.0.1:"+os.Getenv("PORT"), nil); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}
`

// probe GETs $WS_BASE_URL+path, stores the body as evidence and fails unless it contains want.
const helperProbe = `package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	c := &http.Client{Transport: &http.Transport{Proxy: nil}}
	resp, err := c.Get(os.Getenv("WS_BASE_URL") + os.Args[1])
	if err != nil {
		fmt.Println("✗ request failed:", err)
		os.Exit(1)
	}
	b, _ := io.ReadAll(resp.Body)
	if d := os.Getenv("WS_EVIDENCE_DIR"); d != "" {
		os.WriteFile(filepath.Join(d, "body.txt"), b, 0o644)
	}
	if !strings.Contains(string(b), os.Args[2]) {
		fmt.Printf("WS_REPRO_ENV: PROBE_SEED=7\nWS_FINDING: probe mismatch\n✗ got %q, want %q\n", b, os.Args[2])
		os.Exit(1)
	}
}
`

const helperGH = `package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	f, _ := os.OpenFile(os.Getenv("FAKE_GH_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	fmt.Fprintln(f, "gh "+strings.Join(os.Args[1:], " "))
	f.Close()
	switch {
	case len(os.Args) > 2 && os.Args[1] == "pr" && os.Args[2] == "view":
		os.Exit(1)
	case len(os.Args) > 2 && os.Args[1] == "pr" && os.Args[2] == "create":
		wd, _ := os.Getwd()
		fmt.Println("https://example.test/" + filepath.Base(wd) + "/pull/1")
	case len(os.Args) > 1 && os.Args[1] == "api":
		fmt.Println(1)
	}
}
`

// implementer fixes the greeting and records whether it saw credentials or the parent session.
const helperImpl = `package main

import (
	"io"
	"os"
	"path/filepath"
)

func main() {
	io.ReadAll(os.Stdin)
	leak := ""
	if os.Getenv("GH_TOKEN") != "" || os.Getenv("CLAUDECODE") != "" {
		leak = "LEAK"
	}
	os.WriteFile(os.Getenv("FAKE_IMPL_LOG"), []byte("role="+os.Getenv("WS_ROLE")+" "+leak), 0o644)
	os.WriteFile(filepath.Join("projects", "app", "greeting.txt"), []byte("hola ana"), 0o644)
}
`

const helperJudge = `package main

import (
	"fmt"
	"io"
	"os"
	"strings"
)

func main() {
	packet, _ := io.ReadAll(os.Stdin)
	if os.Getenv("WS_ROLE") != "judge" || os.Getenv("GH_TOKEN") != "" || os.Getenv("CLAUDECODE") != "" || !strings.Contains(string(packet), "CHANGED FILES") {
		fmt.Println("VERDICT: FAIL\nEVIDENCE: wrong role, leaked credentials or empty packet\nDEFECTS:\n1. env")
		return
	}
	fmt.Println("VERDICT: PASS\nEVIDENCE: packet and environment ok\nDEFECTS: none")
}
`

// TestPortableVerifyShipLoop covers, on every OS, the server lifecycle of verify (start, ready,
// stop the whole tree), ship with a clean checkout and auto-merge, and the outer loop from a
// UI-style finding to an auto-merged PR, plus credential scrubbing and CRLF requirements.
func TestPortableVerifyShipLoop(t *testing.T) {
	for _, tool := range []string{"git", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not available")
		}
	}
	root := t.TempDir()
	bin := buildHelpers(t, root, map[string]string{"server": helperServer, "probe": helperProbe, "gh": helperGH, "fakeimpl": helperImpl, "fakejudge": helperJudge})
	exe := func(n string) string {
		p := filepath.Join(bin, n)
		if runtime.GOOS == "windows" {
			p += ".exe"
		}
		return p
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_GH_LOG", filepath.Join(root, "gh.log"))
	t.Setenv("FAKE_IMPL_LOG", filepath.Join(root, "impl.log"))
	t.Setenv("GH_TOKEN", "s3cr3t-merge-token")
	t.Setenv("CLAUDECODE", "")
	t.Setenv("WS_ROLE", "")
	t.Setenv("WS_SHELL", "")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, "gitconfig"))
	for _, kv := range [][2]string{{"GIT_AUTHOR_NAME", "t"}, {"GIT_AUTHOR_EMAIL", "t@t"}, {"GIT_COMMITTER_NAME", "t"}, {"GIT_COMMITTER_EMAIL", "t@t"}} {
		t.Setenv(kv[0], kv[1])
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	src := filepath.Join(root, "src", "app")
	must(t, os.MkdirAll(src, 0o755))
	must(t, os.WriteFile(filepath.Join(src, "greeting.txt"), []byte("hola"), 0o644))
	git(src, "init", "-q", "-b", "main")
	git(src, "add", "-A")
	git(src, "commit", "-qm", "init")
	remote := filepath.Join(root, "app.git")
	git(root, "clone", "-q", "--bare", src, remote)

	ws := filepath.Join(root, "w")
	must(t, os.MkdirAll(ws, 0o755))
	run := func(args ...string) (int, string) {
		wd, _ := os.Getwd()
		must(t, os.Chdir(ws))
		defer os.Chdir(wd)
		var out bytes.Buffer
		code := runMain(args, strings.NewReader(""), &out, &out)
		return code, out.String()
	}
	ok := func(args ...string) string {
		t.Helper()
		code, out := run(args...)
		if code != 0 {
			t.Fatalf("ws %v exit %d:\n%s", args, code, out)
		}
		return out
	}
	fail := func(args ...string) string {
		t.Helper()
		code, out := run(args...)
		if code == 0 {
			t.Fatalf("ws %v should fail:\n%s", args, out)
		}
		return out
	}
	ok("init", ".", "--name", "portable2")
	if _, err := os.Stat(filepath.Join(ws, ".gitattributes")); err != nil {
		t.Fatal("init must write .gitattributes (LF line endings for requirements and config)")
	}
	ok("project", "add", "app", "--repo", remote, "--check", "git=git --version")
	port := freePortPortable(t)
	manifestPath := filepath.Join(ws, "ws.yaml")
	raw, _ := os.ReadFile(manifestPath)
	q := func(p string) string { return strings.ReplaceAll(p, `\`, `\\`) }
	yamlCfg := fmt.Sprintf(`    verify:
      start: "\"%[1]s\""
      ready_url: http://127.0.0.1:%[2]d/healthz
      base_url: http://127.0.0.1:%[2]d
      env:
        PORT: "%[2]d"
      steps:
        - name: hello
          run: "\"%[3]s\" /hello \"hola ana\""
    fuzz:
      - name: ui
        server: true
        run: "\"%[3]s\" /hello \"hola ana\""
`, q(exe("server")), port, q(exe("probe")))
	var lines []string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "implement:") {
			l = l[:len(l)-len(strings.TrimLeft(l, " "))] + `implement: "\"` + q(exe("fakeimpl")) + `\""`
		}
		if strings.HasPrefix(strings.TrimSpace(l), "judge:") {
			l = l[:len(l)-len(strings.TrimLeft(l, " "))] + `judge: "\"` + q(exe("fakejudge")) + `\""`
		}
		lines = append(lines, l)
	}
	must(t, os.WriteFile(manifestPath, []byte(strings.TrimRight(strings.Join(lines, "\n"), "\n")+"\n"+yamlCfg), 0o644))
	ok("sync")
	git(ws, "add", "-A")
	git(ws, "commit", "-qm", "config")

	// outer loop: the UI-style fuzz finds the wrong greeting (with the app started from verify)
	out := fail("fuzz")
	if !strings.Contains(out, "falla → iniciativa") {
		t.Fatalf("fuzz:\n%s", out)
	}
	m, err := manifest.Load(ws)
	must(t, err)
	list, _ := initiative.List(m)
	if len(list) != 1 || !list[0].Accept[0].Server || list[0].Accept[0].Env["PROBE_SEED"] != "7" {
		t.Fatalf("fuzz initiative with pinned server repro expected: %+v", list)
	}
	id := list[0].ID
	// the verify server must be gone after fuzzing (whole process tree stopped)
	if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
		c.Close()
		t.Fatal("the app started for fuzzing is still running")
	}
	// a finding is only proposed: a human reviews and commits it
	if out, err := exec.Command("git", "-C", ws, "add", "-A", "initiatives").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v %s", err, out)
	}
	if out, err := exec.Command("git", "-C", ws, "commit", "-qm", "human reviewed the finding").CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v %s", err, out)
	}
	// a requirement checked out with CRLF (Windows core.autocrlf) is the same requirement
	reqPath := filepath.Join(list[0].Dir, "requirement.md")
	req, _ := os.ReadFile(reqPath)
	must(t, os.WriteFile(reqPath, []byte(strings.ReplaceAll(strings.ReplaceAll(string(req), "\r\n", "\n"), "\n", "\r\n")), 0o644))
	if err := list[0].CheckRequirement(); err != nil {
		t.Fatalf("CRLF requirement rejected: %v", err)
	}
	if err := list[0].SpecCommitted(ws); err != nil {
		t.Fatalf("CRLF requirement differs from the committed one: %v", err)
	}
	must(t, os.WriteFile(reqPath, req, 0o644))

	// the finding is a proposal until a human merges it into the meta-repo
	origin := filepath.Join(root, "meta-specs.git")
	git(root, "init", "-q", "--bare", origin)
	git(ws, "remote", "add", "origin", origin)
	git(ws, "push", "-q", "-u", "origin", "HEAD")
	out = ok("loop", "--no-fuzz", "--auto-merge")
	for _, want := range []string{"VERDICT: PASS", "reglas, checks y aceptación en checkout limpio", "shipped"} {
		if !strings.Contains(out, want) {
			t.Fatalf("loop output missing %q:\n%s", want, out)
		}
	}
	impl, _ := os.ReadFile(filepath.Join(root, "impl.log"))
	if string(impl) != "role=implementer " {
		t.Fatalf("implementer env: %q (must be role=implementer without credentials)", impl)
	}
	gh, _ := os.ReadFile(filepath.Join(root, "gh.log"))
	head := git(filepath.Join(ws, "projects", "app"), "rev-parse", "HEAD")
	if !strings.Contains(string(gh), "pr merge https://example.test/app/pull/1 --auto --squash --delete-branch --match-head-commit "+head) {
		t.Fatalf("auto-merge bound to the gated commit expected:\n%s", gh)
	}
	ev, err := os.ReadFile(filepath.Join(ws, "initiatives", id, "evidence", "app", "hello", "body.txt"))
	if err != nil || string(ev) != "hola ana" {
		t.Fatalf("runtime evidence: %q %v", ev, err)
	}
	if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
		c.Close()
		t.Fatal("verify left the app running")
	}
	if wts, _ := filepath.Glob(filepath.Join(ws, "projects", ".ws-clean-*")); len(wts) != 0 {
		t.Fatalf("clean worktrees left behind: %v", wts)
	}
}

func freePortPortable(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}
