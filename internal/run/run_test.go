//go:build !windows

package run

import (
	"strings"
	"testing"
	"time"
)

func TestShellCapturesStdoutAndStderr(t *testing.T) {
	for i := 0; i < 50; i++ {
		r := Shell("echo out; echo err 1>&2; echo out2", Opts{})
		if !r.OK() {
			t.Fatalf("unexpected failure: %+v", r)
		}
		for _, want := range []string{"out\n", "err\n", "out2\n"} {
			if !strings.Contains(r.Output, want) {
				t.Fatalf("iteration %d: combined output %q missing %q", i, r.Output, want)
			}
		}
		if r.Stdout != "out\nout2\n" {
			t.Fatalf("stdout = %q", r.Stdout)
		}
	}
}

func TestShellExitCodeAndStdoutOnly(t *testing.T) {
	r := Shell("echo hi; exit 3", Opts{})
	if r.ExitCode != 3 || r.Err != nil || r.OK() {
		t.Fatalf("exit=%d err=%v", r.ExitCode, r.Err)
	}
	if r.Output != "hi\n" {
		t.Fatalf("output = %q", r.Output)
	}
}

func TestShellTimeoutKillsTree(t *testing.T) {
	start := time.Now()
	r := Shell("sleep 30 & sleep 30; wait", Opts{Timeout: 300 * time.Millisecond})
	if !r.TimedOut || r.OK() {
		t.Fatalf("expected timeout, got %+v", r)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("timeout did not kill the process tree in time: %s", time.Since(start))
	}
}

func TestShellEnvAndDir(t *testing.T) {
	dir := t.TempDir()
	r := Shell("pwd; echo $WS_X", Opts{Dir: dir, Env: map[string]string{"WS_X": "valor"}})
	if !strings.Contains(r.Output, "valor") {
		t.Fatalf("env not passed: %q", r.Output)
	}
}

func TestTail(t *testing.T) {
	if got := Tail("a\nb\nc\n", 2); !strings.HasSuffix(got, "b\nc") || !strings.Contains(got, "1 líneas omitidas") {
		t.Fatalf("Tail = %q", got)
	}
	if got := Tail("a\nb", 5); got != "a\nb" {
		t.Fatalf("Tail short = %q", got)
	}
}

func TestProjectEnvironDropsAgentModelCredentials(t *testing.T) {
	env := []string{"PATH=/bin", "ANTHROPIC_API_KEY=k", "CLAUDE_CODE_OAUTH_TOKEN=t", "GITHUB_TOKEN=g", "HOME=/h", "WS_APPROVAL_KEY=a"}
	got := strings.Join(ProjectEnviron(env), " ")
	for _, bad := range []string{"ANTHROPIC", "CLAUDE_CODE", "GITHUB_TOKEN", "WS_APPROVAL_KEY"} {
		if strings.Contains(got, bad) {
			t.Fatalf("%s leaked to project code: %s", bad, got)
		}
	}
	if !strings.Contains(got, "PATH=/bin") || !strings.Contains(got, "HOME=/h") {
		t.Fatalf("ordinary variables must survive: %s", got)
	}
	if a := strings.Join(AgentEnviron(env), " "); !strings.Contains(a, "ANTHROPIC_API_KEY") {
		t.Fatalf("the agent keeps its model credentials: %s", a)
	}
}

func TestGitNetworkEnvironKeepsAuthButNotSecretsAndPinsSSH(t *testing.T) {
	env := []string{"PATH=/bin", "GH_TOKEN=g", "GIT_CONFIG_COUNT=1", "WS_APPROVAL_KEY=a", "ANTHROPIC_API_KEY=k"}
	got := strings.Join(GHEnviron(env), " ")
	if !strings.Contains(got, "GH_TOKEN=g") || !strings.Contains(got, "GIT_CONFIG_COUNT=1") {
		t.Fatalf("auth configuration must survive: %s", got)
	}
	if strings.Contains(got, "WS_APPROVAL_KEY") || strings.Contains(got, "ANTHROPIC") {
		t.Fatalf("secrets git/gh never need leaked: %s", got)
	}
	if !strings.Contains(got, "GIT_SSH_COMMAND=ssh") {
		t.Fatalf("a project's core.sshCommand must be overridden: %s", got)
	}
	if got := strings.Join(GHEnviron([]string{"GIT_SSH_COMMAND=my-ssh"}), " "); strings.Contains(got, "GIT_SSH_COMMAND=ssh") {
		t.Fatalf("the user's own GIT_SSH_COMMAND must be respected: %s", got)
	}
}
