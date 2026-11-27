package rules

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGlobMatch(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"**/*.go", "main.go", true},
		{"**/*.go", "a/b/c.go", true},
		{"**/*.go", "a/b/c.ts", false},
		{"src/**", "src/a/b.ts", true},
		{"src/**", "lib/a.ts", false},
		{"src/*.ts", "src/a.ts", true},
		{"src/*.ts", "src/x/a.ts", false},
		{"*.md", "docs/readme.md", true},
		{"src/**/*.{ts,tsx}", "src/app/a.tsx", true},
		{"src/**/*.{ts,tsx}", "src/app/a.js", false},
		{"src/framework/**", "src/framework/x/y.ts", true},
		{"a?c.go", "abc.go", true},
		{"a?c.go", "a/c.go", false},
		{"ñandú/*.go", "ñandú/x.go", true},
		{"/AGENTS.md", "AGENTS.md", true},
		{"/AGENTS.md", "projects/api/AGENTS.md", false},
		{"AGENTS.md", "projects/api/AGENTS.md", true},
		{"/rules/**", "rules/a.yaml", true},
		{"/rules/**", "projects/api/internal/rules/a.go", false},
	}
	for _, c := range cases {
		if got := GlobMatch(c.pattern, c.path); got != c.want {
			t.Errorf("GlobMatch(%q, %q) = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
	for _, bad := range []string{"{a,b", "a}", ""} {
		if err := ValidateGlob(bad); err == nil {
			t.Errorf("ValidateGlob(%q) should fail", bad)
		}
	}
}

func TestExtractImports(t *testing.T) {
	goSrc := "package x\n\nimport \"fmt\"\nimport alias \"a/b\"\nimport (\n\t\"os\"\n\tdb \"example.com/internal/db\"\n)\n"
	got := specs(ExtractImports("x.go", goSrc))
	for _, want := range []string{"fmt", "a/b", "os", "example.com/internal/db"} {
		if !contains(got, want) {
			t.Errorf("go imports %v missing %q", got, want)
		}
	}
	tsSrc := "import React from 'react';\nimport { a } from \"../main/a\";\nimport './side';\nexport * from './re';\nconst x = require('cjs');\nconst y = await import('dyn');\n"
	got = specs(ExtractImports("src/r/x.tsx", tsSrc))
	for _, want := range []string{"react", "../main/a", "./side", "./re", "cjs", "dyn"} {
		if !contains(got, want) {
			t.Errorf("ts imports %v missing %q", got, want)
		}
	}
	pySrc := "import os\nfrom app.db import x\nimport json, forbidden.mod as fm  # comment\n"
	got = specs(ExtractImports("a.py", pySrc))
	for _, want := range []string{"os", "app.db", "json", "forbidden.mod"} {
		if !contains(got, want) {
			t.Errorf("py imports %v missing %q", got, want)
		}
	}
	if contains(got, "fm") || contains(got, "comment") {
		t.Errorf("py alias/comment parsed as import: %v", got)
	}
	tpl := "const m = await import(`../main/db`);\nconst n = import(`./x/${name}`);\n"
	got = specs(ExtractImports("src/r/a.ts", tpl))
	if !contains(got, "../main/db") || len(got) != 1 {
		t.Errorf("template literal imports = %v (want only the static one)", got)
	}
	if n := len(ExtractImports("a.txt", "import x from 'y'")); n != 0 {
		t.Errorf("unknown extension should yield no imports, got %d", n)
	}
}

func TestResolveRelative(t *testing.T) {
	if got, ok := ResolveRelative("src/renderer/view.ts", "../main/db"); !ok || got != "src/main/db" {
		t.Errorf("got %q %v", got, ok)
	}
	if _, ok := ResolveRelative("a.ts", "react"); ok {
		t.Error("bare specifier must not resolve")
	}
	if _, ok := ResolveRelative("a.ts", "../../escape"); ok {
		t.Error("escaping the root must not resolve")
	}
}

func specs(in []Import) []string {
	var out []string
	for _, i := range in {
		out = append(out, i.Spec)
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

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRuleValidation(t *testing.T) {
	dir := t.TempDir()
	bad := map[string]string{
		"no-kind.yaml":     "id: no-kind\ninclude: ['**']\npattern: x\nmessage: m\n",
		"empty-re.yaml":    "id: empty-re\nkind: forbid\ninclude: ['**']\npattern: 'x*'\nmessage: m\n",
		"no-message.yaml":  "id: no-message\nkind: forbid\ninclude: ['**']\npattern: x\n",
		"mismatch.yaml":    "id: other\nkind: forbid\ninclude: ['**']\npattern: x\nmessage: m\n",
		"both.yaml":        "id: both\nkind: boundary\ninclude: ['**']\npattern: x\nimports: [y]\nmessage: m\n",
		"unknown-key.yaml": "id: unknown-key\nkind: forbid\ninclude: ['**']\npattern: x\nmessage: m\nallow_inline: true\n",
		"bad-re.yaml":      "id: bad-re\nkind: forbid\ninclude: ['**']\npattern: '('\nmessage: m\n",
	}
	for name, content := range bad {
		p := filepath.Join(dir, name)
		writeFile(t, p, content)
		if _, err := LoadFile(p); err == nil {
			t.Errorf("%s should be invalid", name)
		}
	}
	if _, err := LoadAll(dir); err == nil {
		t.Error("LoadAll must fail when any rule is invalid")
	}
	if rs, err := LoadAll(filepath.Join(dir, "missing")); err != nil || rs != nil {
		t.Errorf("missing rules dir should be empty, got %v %v", rs, err)
	}
}

func TestForbidAndBoundaryScanWithFixtures(t *testing.T) {
	root := t.TempDir()
	rulesDir := filepath.Join(root, "rules")
	writeFile(t, filepath.Join(rulesDir, "no-panic.yaml"), "id: no-panic\nkind: forbid\ninclude: ['**/*.go']\nexclude: ['**/*_test.go']\npattern: '\\bpanic\\('\nmessage: devuelve un error\n")
	writeFile(t, filepath.Join(rulesDir, "renderer-no-main.yaml"), "id: renderer-no-main\nkind: boundary\nprojects: [web]\ninclude: ['src/renderer/**']\nimports: ['^src/main(/|$)']\nmessage: usa IPC\n")
	rs, err := LoadAll(rulesDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 2 {
		t.Fatalf("loaded %d rules", len(rs))
	}

	// Fixture tests: missing fixtures fail, wrong fixtures fail, correct ones pass.
	panicRule := rs[0]
	if err := TestFixtures(panicRule, rulesDir); err == nil || !strings.Contains(err.Error(), "faltan fixtures") {
		t.Fatalf("missing fixtures must fail: %v", err)
	}
	fx := FixtureDir(rulesDir, "no-panic")
	writeFile(t, filepath.Join(fx, "bad", "a.go"), "package a\nfunc F() { /* nothing */ }\n")
	writeFile(t, filepath.Join(fx, "good", "a.go"), "package a\nfunc F() { panic(1) }\n")
	err = TestFixtures(panicRule, rulesDir)
	if err == nil || !strings.Contains(err.Error(), "no produce violaciones") || !strings.Contains(err.Error(), "falso positivo") {
		t.Fatalf("swapped fixtures must fail on both counts: %v", err)
	}
	writeFile(t, filepath.Join(fx, "bad", "a.go"), "package a\nfunc F() { panic(1) }\n")
	writeFile(t, filepath.Join(fx, "good", "a.go"), "package a\nfunc F() error { return nil }\n")
	writeFile(t, filepath.Join(fx, "good", "README.md"), "panic(\n")
	if err := TestFixtures(panicRule, rulesDir); err == nil || !strings.Contains(err.Error(), "no está cubierto") {
		t.Fatalf("fixture outside include must fail: %v", err)
	}
	os.Remove(filepath.Join(fx, "good", "README.md"))
	if err := TestFixtures(panicRule, rulesDir); err != nil {
		t.Fatalf("valid fixtures must pass: %v", err)
	}

	// Scanning a project tree (non-git: directory walk).
	proj := filepath.Join(root, "web")
	writeFile(t, filepath.Join(proj, "main.go"), "package main\n\nfunc main() {\n\tpanic(\"x\")\n}\n")
	writeFile(t, filepath.Join(proj, "main_test.go"), "package main\nfunc T() { panic(1) }\n")
	writeFile(t, filepath.Join(proj, "src/renderer/view.ts"), "import { db } from '../main/db';\n")
	writeFile(t, filepath.Join(proj, "src/renderer/ok.ts"), "import { ipc } from '../shared/ipc';\n")
	writeFile(t, filepath.Join(proj, "node_modules/x/y.go"), "package y\nfunc F() { panic(1) }\n")
	writeFile(t, filepath.Join(proj, "bin.go"), "package x\x00\x01panic(")
	res, err := Scan(rs, "web", proj, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Violations) != 2 {
		t.Fatalf("want 2 violations (main.go panic, renderer import), got %d: %+v", len(res.Violations), res.Violations)
	}
	v := res.Violations[0]
	if v.File != "main.go" || v.Line != 4 || v.Col != 2 || v.Rule != "no-panic" || v.Project != "web" {
		t.Errorf("unexpected violation %+v", v)
	}
	if res.Violations[1].Rule != "renderer-no-main" || res.Violations[1].File != "src/renderer/view.ts" {
		t.Errorf("unexpected boundary violation %+v", res.Violations[1])
	}
	// The boundary rule is scoped to project "web" only.
	res, err = Scan(rs, "api", proj, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range res.Violations {
		if v.Rule == "renderer-no-main" {
			t.Errorf("boundary rule leaked into project api: %+v", v)
		}
	}
	// Explicit file list: deleted files are ignored, not errors.
	res, err = Scan(rs, "web", proj, []string{"gone.go", "main.go"})
	if err != nil || len(res.Violations) != 1 {
		t.Fatalf("explicit scan: %v %+v", err, res.Violations)
	}
}

func TestScaffoldRefusesOverwriteAndValidates(t *testing.T) {
	dir := t.TempDir()
	r := Rule{ID: "no-x", Kind: KindForbid, Include: []string{"**/*.go"}, Pattern: `\bx\(`, Message: "no x"}
	p, err := Scaffold(dir, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFile(p); err != nil {
		t.Fatalf("scaffolded rule must load: %v", err)
	}
	if _, err := Scaffold(dir, r); err == nil {
		t.Fatal("scaffold must refuse to overwrite")
	}
	if _, err := Scaffold(dir, Rule{ID: "Bad ID", Kind: KindForbid}); err == nil {
		t.Fatal("invalid rule must not be scaffolded")
	}
	loaded, _ := LoadFile(p)
	if err := TestFixtures(loaded, dir); err == nil {
		t.Fatal("a fresh rule with only .gitkeep fixtures must fail its self-test")
	}
}
