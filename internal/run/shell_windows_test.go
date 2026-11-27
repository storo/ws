//go:build windows

package run

import (
	"strings"
	"testing"
)

func TestWindowsShellKeepsQuotes(t *testing.T) {
	r := Shell(`echo "a b"`, Opts{})
	if !r.OK() || strings.TrimSpace(r.Output) != `"a b"` {
		t.Fatalf("quotes mangled: exit=%d out=%q", r.ExitCode, r.Output)
	}
	r = Shell(`if "x y"=="x y" (echo same) else (echo diff)`, Opts{})
	if strings.TrimSpace(r.Output) != "same" {
		t.Fatalf("quoted comparison broken: %q", r.Output)
	}
	r = Shell(`exit /b 3`, Opts{})
	if r.ExitCode != 3 {
		t.Fatalf("exit code = %d", r.ExitCode)
	}
}
