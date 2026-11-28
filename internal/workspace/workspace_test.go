package workspace

import "testing"

func TestNormRepoMatchesSSHAndHTTPS(t *testing.T) {
	same := [][2]string{
		{"git@github.com:Acme/Lib.git", "https://github.com/acme/lib"},
		{"https://token@github.com/acme/lib.git/", "ssh://git@github.com/acme/lib"},
	}
	for _, c := range same {
		if normRepo(c[0]) != normRepo(c[1]) {
			t.Errorf("%q and %q are the same repository", c[0], c[1])
		}
	}
	if normRepo("git@github.com:acme/lib.git") == normRepo("git@github.com:other/lib.git") {
		t.Error("different owners must differ")
	}
}
