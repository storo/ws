package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
