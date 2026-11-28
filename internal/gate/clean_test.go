package gate

import (
	"os"
	"path/filepath"
	"testing"
)

// Project code running in the clean checkout must not be able to write through to the real
// meta-repo configuration; only node_modules is linked.
func TestCopyMetaIsolatesConfigButLinksNodeModules(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "verify")
	if err := os.MkdirAll(filepath.Join(src, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(src, "fuzz.mjs"), []byte("orig"), 0o644)
	os.WriteFile(filepath.Join(src, "node_modules", "pkg", "i.js"), []byte("dep"), 0o644)
	dst := filepath.Join(root, "tmp", "verify")
	links, err := copyMeta(src, dst)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "fuzz.mjs"), []byte("evil"), 0o644); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(src, "fuzz.mjs"))
	if string(b) != "orig" {
		t.Fatalf("writing in the clean copy changed the real file: %q", b)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "node_modules", "pkg", "i.js")); err != nil || string(b) != "dep" {
		t.Fatalf("node_modules should be reachable in the copy: %v %q", err, b)
	}
	_ = links
}
