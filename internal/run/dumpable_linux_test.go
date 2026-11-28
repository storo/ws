//go:build linux

package run

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// /proc/<pid>/environ shows the environment the process started with, so the test re-executes
// itself with the secret already in its initial environment.
func TestHardenProcessHidesEnvironmentFromChildren(t *testing.T) {
	if os.Getenv("WS_HARDEN_CHILD") == "1" {
		if os.Getenv("WS_HARDEN_ON") == "1" {
			HardenProcess()
		}
		r := Shell(`cat /proc/$PPID/environ 2>&1 | tr '\0' '\n'`, Opts{AgentEnv: true})
		os.Stdout.WriteString("OUT:" + r.Output)
		return
	}
	if os.Getuid() == 0 {
		t.Skip("root can read any /proc/<pid>/environ")
	}
	probe := func(on string) string {
		cmd := exec.Command(os.Args[0], "-test.run=TestHardenProcessHidesEnvironmentFromChildren")
		cmd.Env = append(os.Environ(), "WS_HARDEN_CHILD=1", "WS_HARDEN_ON="+on, "WS_TEST_SECRET=s3cr3t-token")
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	if !strings.Contains(probe("0"), "s3cr3t-token") {
		t.Skip("the platform does not expose environ to children here; nothing to harden")
	}
	if got := probe("1"); strings.Contains(got, "s3cr3t-token") {
		t.Fatalf("a child could still read the parent's environment:\n%s", got)
	}
}
