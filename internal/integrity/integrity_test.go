package integrity

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestHideRestoreAndCrashRecovery(t *testing.T) {
	root := t.TempDir()
	write(t, root, "initiatives/a/verdicts/round-1.md", "VERDICT: FAIL")
	write(t, root, "initiatives/a/evidence/api/evidence.json", "{}")
	write(t, root, "initiatives/a/requirement.md", "req")
	write(t, root, ".ws/judge/a/round-1.json", "{}")
	write(t, root, ".ws/judge-evidence/a/x.txt", "own")

	restore, err := Hide(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"initiatives/a/verdicts", "initiatives/a/evidence", ".ws/judge"} {
		if exists(filepath.Join(root, rel)) {
			t.Errorf("%s still visible while hidden", rel)
		}
	}
	// No plaintext claim may remain anywhere under the workspace (grep -r would find it).
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if b, _ := os.ReadFile(p); strings.Contains(string(b), "VERDICT: FAIL") {
				t.Errorf("plaintext verdict readable while hidden: %s", p)
			}
		}
		return nil
	})
	for _, rel := range []string{"initiatives/a/requirement.md", ".ws/judge-evidence/a/x.txt"} {
		if !exists(filepath.Join(root, rel)) {
			t.Errorf("%s must stay visible", rel)
		}
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(root, "initiatives/a/verdicts/round-1.md")) || exists(filepath.Join(root, ".ws/hidden.json")) {
		t.Fatal("restore incomplete")
	}

	// A live judge in another process holds the lock: concurrent ws commands must not restore,
	// and a second judge must not start.
	if _, err := Hide(root); err != nil {
		t.Fatal(err)
	}
	other := exec.Command("sleep", "30")
	if err := other.Start(); err != nil {
		t.Skip("sleep not available")
	}
	defer other.Process.Kill()
	setLockPID(t, root, other.Process.Pid)
	if err := Restore(root); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(root, "initiatives/a/verdicts/round-1.md")) {
		t.Fatal("a concurrent ws command restored claims while a live judge holds the lock")
	}
	if _, err := Hide(root); err == nil || !strings.Contains(err.Error(), "otro juez en curso") {
		t.Fatalf("a second judge must not start while one is running: %v", err)
	}

	// Simulated crash: the judge process died holding the lock; the next Restore recovers.
	other.Process.Kill()
	other.Wait()
	write(t, root, ".ws/judge/a/round-2.json", "new") // created while hidden
	if err := Restore(root); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(root, ".ws/judge.lock")) {
		t.Error("stale lock not released")
	}
	for _, rel := range []string{"initiatives/a/verdicts/round-1.md", ".ws/judge/a/round-1.json", ".ws/judge/a/round-2.json", "initiatives/a/evidence/api/evidence.json"} {
		if !exists(filepath.Join(root, rel)) {
			t.Errorf("%s lost after crash recovery", rel)
		}
	}
	if err := Restore(root); err != nil {
		t.Fatalf("restore with nothing hidden must be a no-op: %v", err)
	}
}

func TestConfigHashAndUncommitted(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git missing")
	}
	root := t.TempDir()
	write(t, root, "ws.yaml", "version: 1\n")
	write(t, root, "rules/a.yaml", "id: a\n")
	write(t, root, "projects/api/main.go", "package main\n")
	write(t, root, "initiatives/x/requirement.md", "r\n")
	h1, err := ConfigHash(root)
	if err != nil {
		t.Fatal(err)
	}
	write(t, root, "projects/api/main.go", "package main // changed\n")
	write(t, root, "initiatives/x/requirement.md", "changed\n")
	if h2, _ := ConfigHash(root); h2 != h1 {
		t.Error("project code and initiatives are not configuration")
	}
	write(t, root, "rules/a.yaml", "id: a\nexclude: ['**']\n")
	if h3, _ := ConfigHash(root); h3 == h1 {
		t.Error("changing a rule must change the config hash")
	}

	if _, err := UncommittedConfig(root); err == nil {
		t.Fatal("a non-git meta-repo cannot prove its configuration is clean")
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "ws.yaml", "rules"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "c"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if dirty, err := UncommittedConfig(root); err != nil || len(dirty) != 0 {
		t.Fatalf("clean config reported dirty: %v %v", dirty, err)
	}
	write(t, root, "rules/a.yaml", "id: a\nexclude: ['src/**']\n")
	write(t, root, "verify/web.mjs", "process.exit(0)\n")
	write(t, root, "initiatives/x/notes.md", "not config\n")
	dirty, err := UncommittedConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dirty, []string{"rules/a.yaml", "verify/web.mjs"}) {
		t.Fatalf("dirty = %v", dirty)
	}
}

func setLockPID(t *testing.T, root string, pid int) {
	t.Helper()
	b := []byte(fmt.Sprintf(`{"pid":%d,"started":"2026-01-01T00:00:00Z"}`, pid))
	if err := os.WriteFile(filepath.Join(root, ".ws", "judge.lock"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}
