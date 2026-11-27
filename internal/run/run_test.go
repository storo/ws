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
