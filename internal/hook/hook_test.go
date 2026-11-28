package hook

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/storo/ws/internal/manifest"
)

func newWorkspace(t *testing.T) *manifest.Manifest {
	t.Helper()
	root := t.TempDir()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(root, "ws.yaml"), []byte("version: 1\nname: t\nprojects:\n  - name: api\n    repo: r\n"), 0o644))
	must(os.MkdirAll(filepath.Join(root, "rules", "no-x", "fixtures", "bad"), 0o755))
	must(os.WriteFile(filepath.Join(root, "rules", "no-x.yaml"), []byte("id: no-x\n"), 0o644))
	must(os.MkdirAll(filepath.Join(root, "projects", "api", "internal", "rules"), 0o755))
	m, err := manifest.Load(root)
	must(err)
	return m
}

func pre(t *testing.T, m *manifest.Manifest, tool, cwd string, input map[string]any) int {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"tool_name": tool, "cwd": cwd, "tool_input": input})
	in, err := ReadInput(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	return PreTool(m, in, &stderr)
}

func TestBashGuardIsPathAware(t *testing.T) {
	t.Setenv("WS_ROLE", "")
	m := newWorkspace(t)
	root := m.Root
	api := filepath.Join(root, "projects", "api")
	cases := []struct {
		cwd, cmd string
		block    bool
	}{
		{root, "echo x > ws.yaml", true},
		{root, "echo x >> ./WS.yaml", true},
		{root, "rm -f rules/no-x.yaml", true},
		{root, "git checkout -- rules/no-x.yaml", true},
		{filepath.Join(root, "rules"), "sed -i s/x/y/ no-x.yaml", true},
		{root, `python3 -c "open('verify/web.mjs','w')"`, true},
		{root, "cp /tmp/x initiatives/a/requirement.md", true},
		{root, "touch .claude/settings.json", true},
		{root, "rm -rf rules", true},
		{root, "rm -rf initiatives", true},
		{filepath.Join(root, "initiatives"), "mv a /tmp/a", true},
		{root, "rm -rf .claude", true},
		{root, "$(which ws) ship a --auto-merge", true},
		{root, "sh -c 'ws loop'", true},
		{root, "ws.exe judge record a", true},
		{api, "go test ./internal/rules/... 2>&1 | tail -5", false},
		{api, "sed -i s/a/b/ internal/rules/a.go", false},
		{api, "echo x > AGENTS.md", false},
		{root, "go test ./... > /tmp/out.txt 2>&1", false},
		{root, "cat ws.yaml rules/no-x.yaml", false},
		{root, "ws check --affected && ws verify a", false},
		{root, "cp a.go rules/no-x/fixtures/bad/a.go", false},
		{root, "git log --oneline | head", false},
		{root, "git commit -am x", true},
		{root, "git -C projects/api push origin HEAD", true},
		{api, "git add -A && git status", true},
		{api, "git reset --hard HEAD~1", true},
		{root, "env -u CLAUDECODE ws initiative reopen a", true},
		{root, "ws initiative lock a", true},
		{api, "git status && git diff HEAD", false},
		{root, "ws initiative commit a", false},
		{api, "echo zz_local.go >> .git/info/exclude", true},
		{root, "printf x > projects/api/.git/hooks/pre-commit", true},
		{api, "git config core.excludesFile /tmp/x", true},
		{api, "git update-index --assume-unchanged a.go", true},
		{api, "cd ../.. && echo x > ws.yaml", true},
		{api, "cd ../../ && rm -f rules/no-x.yaml", true},
		{api, "pushd .. ; pushd .. ; sed -i s/a/b/ ws.yaml", true},
		{api, "cd src && go test ./...", false},
		{api, "cd ../.. && cat ws.yaml", false},
		{root, "env -u CLAUDECODE ws initiative new x --auto --requirement y", true},
		{root, "unset CLAUDECODE; ws initiative new x", true},
		{root, "env -u WS_ROLE ws judge run a", true},
		{root, "ws publish approved", true},
		{root, "ws initiative new x --requirement publish docs for the loop", false},
		{root, "cd x && ws.exe loop --auto-merge", true},
		{root, "./ws ship abc", true},
		{root, `ws initiative new t --title "$(env -u CLAUDECODE -u WS_ROLE ws ship 1)"`, true},
		{root, "ws initiative new t --requirement \"`ws ship 1`\"", true},
		{root, `ws initiative new t --requirement "arregla ${HOME} y publish docs"`, false},
		{root, `ws initiative new x --projects api --requirement "document how to publish the SDK"`, false},
		{root, `ws initiative new x --requirement 'fix ship date bug in the loop' --accept "api=go test ./loop"`, false},
		{root, `bash -c "ws ship abc"`, true},
		{root, "ws initiative new x --projects api --requirement y", false},
	}
	for _, c := range cases {
		got := pre(t, m, "Bash", c.cwd, map[string]any{"command": c.cmd}) == ExitBlock
		if got != c.block {
			t.Errorf("%q (cwd %s): blocked=%v, want %v", c.cmd, c.cwd, got, c.block)
		}
	}
}

func TestWriteProtection(t *testing.T) {
	t.Setenv("WS_ROLE", "")
	m := newWorkspace(t)
	root := m.Root
	cases := map[string]bool{
		"ws.yaml":                         true,
		"Ws.Yaml":                         true,
		"rules/no-x.yaml":                 true,
		"RULES/No-X.yaml":                 true,
		"rules/new-rule.yaml":             false,
		"rules/no-x/fixtures/bad/a.go":    false,
		"verify/web.mjs":                  true,
		"initiatives/a/requirement.md":    true,
		"initiatives/a/notes.md":          false,
		"projects/api/AGENTS.md":          false,
		"projects/api/ws.yaml":            false,
		"projects/api/internal/rules/a.g": false,
		"projects/api/.git/info/exclude":  true,
		"projects/api/.GIT/hooks/x":       true,
	}
	for p, want := range cases {
		got := pre(t, m, "Write", root, map[string]any{"file_path": p}) == ExitBlock
		if got != want {
			t.Errorf("Write %s: blocked=%v, want %v", p, got, want)
		}
	}
}

func TestJudgeConfinement(t *testing.T) {
	m := newWorkspace(t)
	root := m.Root
	api := filepath.Join(root, "projects", "api")
	t.Setenv("WS_ROLE", "judge")
	block := []struct {
		tool, cwd string
		input     map[string]any
	}{
		{"Read", root, map[string]any{"file_path": "ws.yaml"}},
		{"Grep", root, map[string]any{"pattern": "VERDICT"}},
		{"Glob", root, map[string]any{"pattern": "**/round-*.md"}},
		{"Read", root, map[string]any{"file_path": ".ws/hidden.json"}},
		{"Bash", root, map[string]any{"command": "cat initiatives/a/verdicts/round-1.md"}},
		{"Bash", filepath.Join(root, "initiatives", "a"), map[string]any{"command": "cat verdicts/*"}},
		{"Bash", root, map[string]any{"command": "cat initiatives/*/Verdict*/*"}},
		{"Bash", root, map[string]any{"command": "cat initiatives/*/ev*/*/evidence.json"}},
		{"Bash", root, map[string]any{"command": "xxd .ws/hid*/index.bin"}},
		{"Bash", root, map[string]any{"command": "git log -p"}},
	}
	for _, c := range block {
		if pre(t, m, c.tool, c.cwd, c.input) != ExitBlock {
			t.Errorf("judge %s %v must be blocked", c.tool, c.input)
		}
	}
	allow := []struct {
		tool, cwd string
		input     map[string]any
	}{
		{"Read", root, map[string]any{"file_path": "projects/api/main.go"}},
		{"Grep", root, map[string]any{"pattern": "x", "path": "projects/api"}},
		{"Glob", api, map[string]any{"pattern": "**/*.go"}},
		{"Read", root, map[string]any{"file_path": ".ws/judge-evidence/a/api/hello/out.txt"}},
		{"Bash", api, map[string]any{"command": "go test ./internal/packet/... ./evidence -run TestRound 2>&1 | tail"}},
		{"Bash", api, map[string]any{"command": "git log -p -3"}},
		{"Bash", root, map[string]any{"command": "ws check --initiative a && ws verify a"}},
	}
	for _, c := range allow {
		if code := pre(t, m, c.tool, c.cwd, c.input); code != ExitAllow {
			t.Errorf("judge %s %v must be allowed", c.tool, c.input)
		}
	}
}
