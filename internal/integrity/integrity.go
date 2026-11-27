// Package integrity binds verdicts to the exact configuration that defined quality and
// physically hides earlier claims from a judge while it works.
package integrity

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/storo/ws/internal/manifest"
	"github.com/storo/ws/internal/rules"
	"github.com/storo/ws/internal/run"
)

func protected(rel string) bool {
	low := strings.ToLower(filepath.ToSlash(rel))
	for _, g := range manifest.ProtectedConfig {
		if rules.GlobMatch(strings.ToLower(g), low) {
			return true
		}
	}
	return false
}

// ConfigFiles lists the protected configuration files present in the workspace.
func ConfigFiles(root string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch rel {
			case ".git", "projects", "initiatives", ".ws", "node_modules":
				return filepath.SkipDir
			}
			if d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && protected(rel) {
			out = append(out, rel)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// ConfigHash hashes every protected configuration file (paths and contents).
func ConfigHash(root string) (string, error) {
	files, err := ConfigFiles(root)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, f := range files {
		io.WriteString(h, f+"\x00")
		fh, err := os.Open(filepath.Join(root, filepath.FromSlash(f)))
		if err != nil {
			return "", err
		}
		_, err = io.Copy(h, fh)
		fh.Close()
		if err != nil {
			return "", err
		}
		io.WriteString(h, "\x00")
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// HashBytes is a short content hash.
func HashBytes(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])[:16]
}

// UncommittedConfig returns protected configuration paths with uncommitted changes in the
// meta-repo (modified, staged, deleted or untracked). An error means it could not be proven clean.
func UncommittedConfig(root string) ([]string, error) {
	r := run.Exec(run.Opts{Dir: root}, "git", "status", "--porcelain", "-z", "--untracked-files=all")
	if !r.OK() {
		return nil, fmt.Errorf("el meta-repo debe ser un repositorio git para probar que la configuración no fue alterada: %s", strings.TrimSpace(r.Output))
	}
	var out []string
	entries := strings.Split(r.Stdout, "\x00")
	for i := 0; i < len(entries); i++ {
		e := entries[i]
		if len(e) < 4 {
			continue
		}
		status, path := e[:2], e[3:]
		if status[0] == 'R' || status[0] == 'C' {
			i++ // rename/copy: next entry is the source path
			if i < len(entries) && protected(entries[i]) {
				out = append(out, entries[i])
			}
		}
		if protected(path) {
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Hidden records claims moved out of the workspace while a judge runs.
type Hidden struct {
	Dir     string   `json:"dir"`
	Entries []string `json:"entries"` // workspace-relative paths that were moved
}

func hiddenFile(root string) string { return filepath.Join(root, ".ws", "hidden.json") }

// claimPaths are earlier claims about the work: verdicts, evidence, packets and hook state.
func claimPaths(root string) []string {
	var out []string
	inits, _ := filepath.Glob(filepath.Join(root, "initiatives", "*"))
	for _, d := range inits {
		for _, sub := range []string{"verdicts", "evidence"} {
			if st, err := os.Stat(filepath.Join(d, sub)); err == nil && st.IsDir() {
				rel, _ := filepath.Rel(root, filepath.Join(d, sub))
				out = append(out, filepath.ToSlash(rel))
			}
		}
	}
	for _, sub := range []string{".ws/judge", ".ws/state"} {
		if st, err := os.Stat(filepath.Join(root, filepath.FromSlash(sub))); err == nil && st.IsDir() {
			out = append(out, sub)
		}
	}
	return out
}

// Hide moves every earlier claim outside the workspace and returns a function that restores
// them. If the process dies, the next ws command restores them (see Restore).
func Hide(root string) (func() error, error) {
	if err := Restore(root); err != nil {
		return nil, err
	}
	paths := claimPaths(root)
	tmp, err := os.MkdirTemp("", "wsh-")
	if err != nil {
		return nil, err
	}
	h := Hidden{Dir: tmp}
	if err := os.MkdirAll(filepath.Dir(hiddenFile(root)), 0o755); err != nil {
		return nil, err
	}
	save := func() error {
		b, _ := json.MarshalIndent(h, "", "  ")
		return os.WriteFile(hiddenFile(root), b, 0o600)
	}
	if err := save(); err != nil {
		return nil, err
	}
	for _, rel := range paths {
		if err := move(filepath.Join(root, filepath.FromSlash(rel)), filepath.Join(tmp, filepath.FromSlash(rel))); err != nil {
			_ = save()
			_ = Restore(root)
			return nil, fmt.Errorf("no se pudo ocultar %s al juez: %w", rel, err)
		}
		h.Entries = append(h.Entries, rel)
		if err := save(); err != nil {
			_ = Restore(root)
			return nil, err
		}
	}
	return func() error { return Restore(root) }, nil
}

// Restore brings back claims hidden by an interrupted Hide. It is a no-op when nothing is hidden.
func Restore(root string) error {
	raw, err := os.ReadFile(hiddenFile(root))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var h Hidden
	if err := json.Unmarshal(raw, &h); err != nil {
		return fmt.Errorf("%s corrupto: %w", hiddenFile(root), err)
	}
	var failed []string
	for _, rel := range h.Entries {
		src := filepath.Join(h.Dir, filepath.FromSlash(rel))
		dst := filepath.Join(root, filepath.FromSlash(rel))
		if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if _, err := os.Stat(dst); err == nil {
			// Something recreated the path while hidden (e.g. a new round): merge the old content back.
			if err := mergeInto(src, dst); err != nil {
				failed = append(failed, rel+": "+err.Error())
			}
			continue
		}
		if err := move(src, dst); err != nil {
			failed = append(failed, rel+": "+err.Error())
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("no se pudo restaurar lo ocultado al juez (copia en %s): %s", h.Dir, strings.Join(failed, "; "))
	}
	os.RemoveAll(h.Dir)
	return os.Remove(hiddenFile(root))
}

func move(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if err := copyTree(src, dst); err != nil {
		return err
	}
	return os.RemoveAll(src)
}

func mergeInto(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if _, err := os.Stat(target); err == nil {
			return nil // newer content wins
		}
		return copyFile(p, target)
	})
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFile(p, target)
	})
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
