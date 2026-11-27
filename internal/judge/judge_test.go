package judge

import (
	"strings"
	"testing"
)

func TestParseVerdict(t *testing.T) {
	cases := []struct {
		name, text, want string
	}{
		{"pass", "VERDICT: PASS\nEVIDENCE: go test -> ok\nDEFECTS: none", PASS},
		{"fail", "VERDICT: FAIL\nEVIDENCE: x\nDEFECTS:\n1. a.go:1", FAIL},
		{"markdown bold", "**VERDICT:** PASS\n**EVIDENCE:** ok", PASS},
		{"empty", "", FAIL},
		{"no verdict line", "looks good to me", FAIL},
		{"template echo", "VERDICT: PASS | FAIL\nEVIDENCE: x", FAIL},
		{"pass without evidence", "VERDICT: PASS\nDEFECTS: none", FAIL},
		{"contradictory", "VERDICT: PASS\nEVIDENCE: x\nVERDICT: FAIL", FAIL},
		{"lowercase is not a verdict", "verdict: pass\nEVIDENCE: x", FAIL},
		{"inline mention only", "I would say the VERDICT: PASS maybe", FAIL},
	}
	for _, c := range cases {
		if got := ParseVerdict(c.text); got != c.want {
			t.Errorf("%s: ParseVerdict = %s, want %s", c.name, got, c.want)
		}
	}
}

func TestPromptHasAllPlaceholdersAndDefaultFail(t *testing.T) {
	for _, ph := range []string{"{{REQUIREMENT}}", "{{CHANGED_FILES}}", "{{COMMANDS}}"} {
		if strings.Count(Prompt, ph) != 1 {
			t.Errorf("prompt must contain %s exactly once", ph)
		}
	}
	for _, must := range []string{"The default verdict is FAIL.", "Absence of evidence is FAIL.", "VERDICT: PASS | FAIL", "find reasons this FAILS"} {
		if !strings.Contains(Prompt, must) {
			t.Errorf("prompt lost %q", must)
		}
	}
}
