//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/storo/ws/internal/initiative"
	"github.com/storo/ws/internal/manifest"
)

// crossEnv builds a workspace with two related repos: api depends on lib, and the acceptance
// criterion of api reads a file of lib through the sibling path (../lib/VERSION).
func crossEnv(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	libRemote := e.repo("lib", map[string]string{"README.md": "lib\n"})
	apiRemote := e.repo("api", map[string]string{"README.md": "api\n"})
	// repos live on GitHub by name; git rewrites them to the local bare remotes
	cfg := "[url \"" + libRemote + "\"]\n\tinsteadOf = git@github.com:acme/lib.git\n[url \"" + apiRemote + "\"]\n\tinsteadOf = git@github.com:acme/api.git\n"
	must(t, os.WriteFile(filepath.Join(e.root, "gitconfig"), []byte(cfg), 0o644))
	e.script("gh", `echo "gh $*" >> "`+filepath.Join(e.root, "gh.log")+`"
repo="$(basename "$PWD")"
prev=""
for a in "$@"; do if [ "$prev" = "--repo" ]; then repo="$(echo "$a" | tr / -)"; fi; prev="$a"; done
case "$1 $2" in
  "pr view")
    case "$*" in
      *"--json state"*) cat "`+filepath.Join(e.root, "state-")+`$repo" 2>/dev/null || echo OPEN; exit 0;;
    esac
    exit 1;;
  "pr create") echo "https://example.test/$repo/pull/1";;
  "pr merge") exit 0;;
  "pr edit") exit 0;;
esac
case "$1" in
  api) echo 1;;
esac`)
	e.wsOK("init", ".", "--name", "cross")
	e.wsOK("project", "add", "lib", "--repo", "git@github.com:acme/lib.git", "--check", "readme=test -f README.md")
	e.wsOK("project", "add", "api", "--repo", "git@github.com:acme/api.git", "--depends-on", "lib", "--check", "readme=test -f README.md")
	judge := e.script("pass-judge", `cat >/dev/null; printf 'VERDICT: PASS\nEVIDENCE: ok\nDEFECTS: none\n'`)
	e.setLine("judge:", "judge: "+judge)
	e.commitMeta("config")
	e.wsOK("sync")
	reqFile := filepath.Join(e.root, "req.md")
	must(t, os.WriteFile(reqFile, []byte("# Cambio compatible\n\n## Requerimiento\nlib publica VERSION v2 y api lo consume\n\n## Criterios de aceptación\n- [ ] AC1: api ve VERSION de lib\n"), 0o644))
	e.wsOK("initiative", "new", "Cambio cruzado", "--projects", "lib,api", "--requirement-file", reqFile,
		"--accept", "lib=test -f VERSION", "--accept", "api=grep -q v2 ../lib/VERSION")
	m, err := manifest.Load(e.dir)
	must(t, err)
	list, _ := initiative.List(m)
	id := list[0].ID
	e.wsOK("initiative", "start", id)
	must(t, os.WriteFile(filepath.Join(e.dir, "projects", "lib", "VERSION"), []byte("v2\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(e.dir, "projects", "api", "CONSUMES"), []byte("lib v2\n"), 0o644))
	e.wsOK("initiative", "commit", id)
	e.wsOK("judge", "run", id)
	return e, id
}

func ghLog(e *env) string {
	b, _ := os.ReadFile(filepath.Join(e.root, "gh.log"))
	return string(b)
}

// One compatible change across two repos becomes two linked PRs; the dependent's auto-merge
// waits until its prerequisite is merged, and every PR is pinned to the SHA that was verified.
func TestShipMultiRepoOrdersMerges(t *testing.T) {
	e, id := crossEnv(t)
	lib := filepath.Join(e.dir, "projects", "lib")
	api := filepath.Join(e.dir, "projects", "api")
	libSHA := e.git(lib, "rev-parse", "HEAD")
	apiSHA := e.git(api, "rev-parse", "HEAD")

	out := e.wsOK("ship", id, "--auto-merge")
	contains(t, out, "checkout limpio de lib, api")
	contains(t, out, "api: auto-merge en espera hasta que se mergee lib")
	log := ghLog(e)
	if n := strings.Count(log, "gh pr merge"); n != 1 || !strings.Contains(log, "--match-head-commit "+libSHA) {
		t.Fatalf("only lib may have auto-merge enabled, pinned to its SHA:\n%s", log)
	}
	if strings.Contains(log, apiSHA+" ") && strings.Contains(log, "pr merge https://example.test/api") {
		t.Fatalf("api must wait for lib:\n%s", log)
	}
	if !strings.Contains(log, "gh pr edit") {
		t.Fatalf("PRs must be cross-linked:\n%s", log)
	}
	for _, d := range []string{lib, api} {
		if got := e.git(d, "ls-remote", "origin", "refs/heads/ws/"+id); !strings.Contains(got, e.git(d, "rev-parse", "HEAD")) {
			t.Fatalf("%s: the pushed ref must be the verified SHA, got %q", d, got)
		}
	}

	// lib is still open: nothing changes
	out = e.wsOK("publish", "--continue")
	contains(t, out, "api: sigue esperando a lib")
	if strings.Count(ghLog(e), "gh pr merge") != 1 {
		t.Fatal("api must not get auto-merge before lib merges")
	}

	// lib merges: api gets auto-merge, pinned to its own SHA
	must(t, os.WriteFile(filepath.Join(e.root, "state-acme-lib"), []byte("MERGED\n"), 0o644))
	out = e.wsOK("publish", "--continue")
	contains(t, out, "auto-merge activado en api")
	if log := ghLog(e); strings.Count(log, "gh pr merge") != 2 || !strings.Contains(log, "--match-head-commit "+apiSHA) {
		t.Fatalf("api auto-merge must be pinned to %s:\n%s", apiSHA, log)
	}
	m, _ := manifest.Load(e.dir)
	in, err := initiative.Load(m, id)
	must(t, err)
	if in.Merge["lib"] != "merged" || in.Merge["api"] != "auto" {
		t.Fatalf("merge state not recorded: %v", in.Merge)
	}
}

// A prerequisite closed without merging blocks its dependents for a human.
func TestShipMultiRepoBlocksDependentWhenPrerequisiteIsClosed(t *testing.T) {
	e, id := crossEnv(t)
	e.wsOK("ship", id, "--auto-merge")
	must(t, os.WriteFile(filepath.Join(e.root, "state-acme-lib"), []byte("CLOSED\n"), 0o644))
	out := e.wsOK("publish", "--continue")
	contains(t, out, "api: bloqueado")
	if strings.Count(ghLog(e), "gh pr merge") != 1 {
		t.Fatal("a blocked dependent must not get auto-merge")
	}
}

// ship publishes the SHAs it verified and judged, never whatever the branch points to later.
func TestShipRefusesWhenACommitMovesWhileJudging(t *testing.T) {
	e, id := crossEnv(t)
	lib := filepath.Join(e.dir, "projects", "lib")
	mover := e.script("moving-judge", `cat >/dev/null
git -C "`+lib+`" -c user.name=x -c user.email=x@x commit -q --allow-empty -m "sneaky"
printf 'VERDICT: PASS\nEVIDENCE: ok\nDEFECTS: none\n'`)
	e.setLine("judge:", "judge: "+mover)
	e.commitMeta("moving judge")
	// either the judge run notices the moved HEAD (FAIL) or ship's snapshot check does
	e.wsFail("ship", id, "--auto-merge")
	if log := ghLog(e); strings.Contains(log, "pr create") {
		t.Fatalf("nothing may be published when a SHA moved:\n%s", log)
	}
	if got := e.git(lib, "ls-remote", "origin", "refs/heads/ws/"+id); got != "" {
		t.Fatalf("nothing may be pushed: %s", got)
	}
}

// The evaluating job never needs the write token: it exports SHAs; a separate job publishes them.
func TestShipExportAndIsolatedPublish(t *testing.T) {
	e, id := crossEnv(t)
	lib := filepath.Join(e.dir, "projects", "lib")
	libSHA := e.git(lib, "rev-parse", "HEAD")
	exp := filepath.Join(e.root, "approved")
	out := e.wsOK("ship", id, "--auto-merge", "--export", exp)
	contains(t, out, "aprobación exportada")
	if log := ghLog(e); strings.Contains(log, "pr create") || strings.Contains(log, "pr merge") {
		t.Fatalf("export must not touch GitHub:\n%s", log)
	}
	if got := e.git(lib, "ls-remote", "origin", "refs/heads/ws/"+id); got != "" {
		t.Fatalf("export must not push: %s", got)
	}
	for _, f := range []string{"approval.json", "lib.bundle", "api.bundle", filepath.Join("initiative", "initiative.yaml")} {
		if _, err := os.Stat(filepath.Join(exp, id, f)); err != nil {
			t.Fatalf("export missing %s: %v", f, err)
		}
	}
	m, _ := manifest.Load(e.dir)
	if in, _ := initiative.Load(m, id); in.Status != initiative.StatusApproved {
		t.Fatalf("status should be approved, got %s", in.Status)
	}

	// the publish job has no project checkouts at all: only the meta-repo and the approval
	must(t, os.Rename(filepath.Join(e.dir, "projects"), filepath.Join(e.root, "projects.gone")))
	libRemote := filepath.Join(e.remote, "lib.git")
	out = e.wsOK("publish", exp)
	contains(t, out, "https://example.test/acme-lib/pull/1")
	contains(t, out, "https://example.test/acme-api/pull/1")
	if got := e.git(libRemote, "rev-parse", "refs/heads/ws/"+id); got != libSHA {
		t.Fatalf("published ref must be the approved SHA %s, got %q", libSHA, got)
	}
	log := ghLog(e)
	if !strings.Contains(log, "--match-head-commit "+libSHA) || strings.Count(log, "gh pr merge") != 1 {
		t.Fatalf("publish must enable auto-merge only for the root project, pinned to its SHA:\n%s", log)
	}
	m, _ = manifest.Load(e.dir)
	if in, _ := initiative.Load(m, id); in.Status != initiative.StatusShipped || in.Merge["api"] != "waiting" {
		t.Fatalf("after publish: status %s merge %v", in.Status, in.Merge)
	}

	// a bundle that does not hold the approved SHA is rejected
	must(t, os.Rename(filepath.Join(e.root, "projects.gone"), filepath.Join(e.dir, "projects")))
	exp2 := filepath.Join(e.root, "tampered")
	e.wsOK("ship", id, "--export", exp2) // idempotent re-export of the same SHAs
	ap := filepath.Join(exp2, id, "approval.json")
	raw, _ := os.ReadFile(ap)
	bad := strings.Replace(string(raw), libSHA, strings.Repeat("0", 40), 1)
	must(t, os.WriteFile(ap, []byte(bad), 0o644))
	contains(t, e.wsFail("publish", exp2), "el bundle apunta a")
}

// A fresh clone has not run `setup` yet: ship prepares the clean checkout (setup first) instead
// of failing in a precondition that ran the checks on an unprepared working tree.
func TestShipOnFreshCloneRunsSetupBeforeChecks(t *testing.T) {
	e := newEnv(t)
	libRemote := e.repo("lib", map[string]string{"README.md": "lib\n"})
	e.wsOK("init", ".", "--name", "fresh")
	e.wsOK("project", "add", "lib", "--repo", libRemote, "--check", "prepared=test -f PREPARED")
	e.editManifest("    checks:\n      - name: prepared", "    setup: touch PREPARED\n    checks:\n      - name: prepared")
	e.setLine("judge:", "judge: "+e.script("pass-judge", `cat >/dev/null; printf 'VERDICT: PASS\nEVIDENCE: ok\nDEFECTS: none\n'`))
	e.commitMeta("config")
	e.wsOK("sync")
	lib := filepath.Join(e.dir, "projects", "lib")
	if _, err := os.Stat(filepath.Join(lib, "PREPARED")); err == nil {
		t.Fatal("precondition: a fresh clone has not run setup")
	}
	reqFile := filepath.Join(e.root, "req.md")
	must(t, os.WriteFile(reqFile, []byte("# X\n\n## Requerimiento\nagrega X\n\n## Criterios de aceptación\n- [ ] AC1: existe X\n"), 0o644))
	e.wsOK("initiative", "new", "X", "--projects", "lib", "--requirement-file", reqFile, "--accept", "lib=test -f X")
	m, _ := manifest.Load(e.dir)
	list, _ := initiative.List(m)
	id := list[0].ID
	e.wsOK("initiative", "start", id)
	must(t, os.WriteFile(filepath.Join(lib, "X"), nil, 0o644))
	e.wsOK("initiative", "commit", id)
	e.wsOK("judge", "run", id)
	out := e.wsOK("ship", id, "--export", filepath.Join(e.root, "approved"))
	contains(t, out, "setup en checkout limpio")
	contains(t, out, "aprobación exportada")
}
