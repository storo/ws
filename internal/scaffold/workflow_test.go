package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The evaluate job must hand the process to ws with exec, so the signing key never sits in the
// environment of a parent shell that project code could read through /proc.
func TestLoopWorkflowExecsWs(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("templates", ".github", "workflows", "ws-loop.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "exec ws loop") {
		t.Fatal("ws-loop.yml must run `exec ws loop`")
	}
}
