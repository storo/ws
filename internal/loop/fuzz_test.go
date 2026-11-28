package loop

import "testing"

func TestDedupeKeyUsesDeclaredSignature(t *testing.T) {
	a := "WS_REPRO_ENV: WS_FUZZ_SEED=11\nWS_FINDING: página caída (desde /)\n✗ página caída (desde /)\n  pasos:\n    3: click #a\n    7: reload"
	b := "WS_REPRO_ENV: WS_FUZZ_SEED=99\nWS_FINDING: página caída (desde /)\n✗ página caída (desde /)\n  pasos:\n    12: fill #q\n    40: reload"
	if dedupeKey("web", "ui", a) != dedupeKey("web", "ui", b) {
		t.Fatal("same finding with different seeds must deduplicate")
	}
	c := "WS_FINDING: otro fallo (desde /x)"
	if dedupeKey("web", "ui", a) == dedupeKey("web", "ui", c) {
		t.Fatal("different findings must not deduplicate")
	}
}

func TestDedupeKeyHeuristicStillIgnoresNoise(t *testing.T) {
	a := "--- FAIL: TestX (0.12s)\nboom 0xdeadbeef"
	b := "--- FAIL: TestX (3.40s)\nboom 0xcafe"
	if dedupeKey("p", "t", a) != dedupeKey("p", "t", b) {
		t.Fatal("timings and addresses must not change the key")
	}
}
