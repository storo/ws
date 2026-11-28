package manifest

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func write(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

const valid = `version: 1
name: demo
# comentario que debe sobrevivir
projects:
  - name: contracts
    repo: git@x:contracts.git
  - name: api
    repo: git@x:api.git
    depends_on: [contracts]
    checks:
      - name: test
        run: go test ./...
  - name: web
    repo: git@x:web.git
    depends_on: [api]
`

func TestLoadDefaultsAndGraph(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, valid)
	m, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	api, _ := m.Project("api")
	if api.Path != "projects/api" || api.Branch != "main" || api.Checks[0].Layer != LayerStatic {
		t.Errorf("defaults not applied: %+v", api)
	}
	if m.Agent.MaxJudgeRounds != 3 {
		t.Errorf("max judge rounds default = %d", m.Agent.MaxJudgeRounds)
	}
	if got := m.Dependents([]string{"contracts"}); !reflect.DeepEqual(got, []string{"api", "web"}) {
		t.Errorf("Dependents(contracts) = %v", got)
	}
	if got := m.Dependents([]string{"web"}); len(got) != 0 {
		t.Errorf("Dependents(web) = %v", got)
	}
	if got := m.TopoOrder([]string{"web", "contracts", "api"}); !reflect.DeepEqual(got, []string{"contracts", "api", "web"}) {
		t.Errorf("TopoOrder = %v", got)
	}
	if got := m.TopoOrder([]string{"web", "contracts"}); !reflect.DeepEqual(got, []string{"contracts", "web"}) {
		t.Errorf("TopoOrder subset = %v", got)
	}
	p, rel, ok := m.ProjectForPath(filepath.Join(dir, "projects", "api", "cmd", "main.go"))
	if !ok || p.Name != "api" || rel != "cmd/main.go" {
		t.Errorf("ProjectForPath = %v %q %v", p, rel, ok)
	}
	if _, _, ok := m.ProjectForPath(filepath.Join(dir, "rules", "x.yaml")); ok {
		t.Error("rules/ is not inside a project")
	}
	sub := filepath.Join(dir, "projects", "api", "deep")
	os.MkdirAll(sub, 0o755)
	if root, err := Find(sub); err != nil || root != dir {
		t.Errorf("Find from subdir = %q %v", root, err)
	}
}

func TestValidationReportsEveryProblem(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, `version: 2
name: ""
projects:
  - name: Bad_Name
    repo: ""
  - name: a
    repo: r
    path: ../escape
    depends_on: [ghost, a]
    checks:
      - name: c
        run: ""
      - name: c
        layer: verify
        run: x
    verify:
      ready_url: http://x
      steps: []
  - name: a
    repo: r
`)
	_, err := Load(dir)
	if err == nil {
		t.Fatal("expected validation error")
	}
	for _, want := range []string{"version debe ser 1", "name es obligatorio", "nombre inválido", "repo es obligatorio",
		"path debe ser relativo", "depende de \"ghost\"", "depende de sí mismo", "check \"c\" duplicado", "layer debe ser",
		"al menos un step", "ready_url requiere verify.start", "duplicado"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q:\n%v", want, err)
		}
	}
}

func TestCycleAndUnknownFields(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "version: 1\nname: x\nprojects:\n  - {name: a, repo: r, depends_on: [b]}\n  - {name: b, repo: r, depends_on: [c]}\n  - {name: c, repo: r, depends_on: [a]}\n")
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "ciclo de dependencias") {
		t.Fatalf("cycle not detected: %v", err)
	}
	write(t, dir, "version: 1\nname: x\nprojetcs: []\n")
	if _, err := Load(dir); err == nil {
		t.Fatal("typo in a key must be rejected (KnownFields)")
	}
	write(t, dir, "")
	if _, err := Load(dir); err == nil {
		t.Fatal("empty manifest must fail validation")
	}
}

func TestAppendProjectPreservesCommentsAndValidates(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "version: 1\nname: x\n# keep me\nprojects: []\n")
	if err := AppendProject(dir, Project{Name: "a", Repo: "r"}); err != nil {
		t.Fatal(err)
	}
	if err := AppendProject(dir, Project{Name: "b", Repo: "r", DependsOn: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, FileName))
	if !strings.Contains(string(raw), "# keep me") {
		t.Errorf("comment lost:\n%s", raw)
	}
	m, err := Load(dir)
	if err != nil || len(m.Projects) != 2 {
		t.Fatalf("reload: %v %v", m, err)
	}
	before, _ := os.ReadFile(filepath.Join(dir, FileName))
	if err := AppendProject(dir, Project{Name: "c", Repo: "r", DependsOn: []string{"ghost"}}); err == nil {
		t.Fatal("invalid project must be rejected")
	}
	after, _ := os.ReadFile(filepath.Join(dir, FileName))
	if string(before) != string(after) {
		t.Error("a rejected append must not modify ws.yaml")
	}
	if _, err := os.Stat(filepath.Join(dir, FileName+".tmp")); err == nil {
		t.Error("temp file left behind")
	}
}

func TestIsFindingRequiresLineAnchoredMarker(t *testing.T) {
	f := Fuzz{}
	if f.IsFinding(1, "SyntaxError: if(1){ console.log(\"WS_FINDING: bad\") \n at foo") {
		t.Fatal("a marker quoted inside a stack trace is not a finding")
	}
	if !f.IsFinding(1, "noise\nWS_FINDING: real\n") {
		t.Fatal("a marker at the start of a line is a finding")
	}
	if !f.IsFinding(1, "WS_FINDING: real\r\n") {
		t.Fatal("CRLF must work")
	}
}
