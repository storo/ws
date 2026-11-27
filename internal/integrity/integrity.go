// Package integrity binds verdicts to the exact configuration that defined quality and
// physically hides earlier claims from a judge while it works.
package integrity

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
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
	"time"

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

// While a judge works, earlier claims (verdicts, evidence, packets, hook state) are encrypted
// with a fresh random key into .ws/hidden-*/ and the plaintext is removed. A judge that greps,
// finds or cats its way around the workspace or /tmp only sees ciphertext. The key lives in
// .ws/hidden.json (off-limits to the judge) so an interrupted run can always be restored.

type hiddenState struct {
	Dir string `json:"dir"` // workspace-relative
	Key string `json:"key"` // hex AES-256 key
}

type hiddenEntry struct {
	Rel  string      `json:"rel"`
	Blob string      `json:"blob"`
	Mode fs.FileMode `json:"mode"`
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

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func seal(aead cipher.AEAD, plain []byte) ([]byte, error) {
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return aead.Seal(nonce, nonce, plain, nil), nil
}

func open(aead cipher.AEAD, data []byte) ([]byte, error) {
	if len(data) < aead.NonceSize() {
		return nil, errors.New("blob truncado")
	}
	return aead.Open(nil, data[:aead.NonceSize()], data[aead.NonceSize():], nil)
}

type judgeLock struct {
	PID     int       `json:"pid"`
	Started time.Time `json:"started"`
}

func lockFile(root string) string { return filepath.Join(root, ".ws", "judge.lock") }

// lockHolder returns the live process holding the judge lock, or 0 when the lock is free or stale.
func lockHolder(root string) int {
	raw, err := os.ReadFile(lockFile(root))
	if err != nil {
		return 0
	}
	var l judgeLock
	if json.Unmarshal(raw, &l) != nil || l.PID <= 0 {
		return 0
	}
	if l.PID != os.Getpid() && pidAlive(l.PID) {
		return l.PID
	}
	if l.PID == os.Getpid() {
		return l.PID
	}
	return 0
}

// Hide encrypts every earlier claim and removes the plaintext, holding .ws/judge.lock while the
// judge works so no concurrent ws command restores them mid-review. The returned function
// restores them and releases the lock; if the process dies first, the next ws command finds a
// stale lock and restores (see Restore).
func Hide(root string) (func() error, error) {
	if pid := lockHolder(root); pid != 0 && pid != os.Getpid() {
		return nil, fmt.Errorf("hay otro juez en curso (pid %d): espera a que termine", pid)
	}
	if err := restore(root); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(lockFile(root)), 0o755); err != nil {
		return nil, err
	}
	os.Remove(lockFile(root)) // stale or our own
	lf, err := os.OpenFile(lockFile(root), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("no se pudo tomar el lock del juez: %w", err)
	}
	b, _ := json.Marshal(judgeLock{PID: os.Getpid(), Started: time.Now().UTC()})
	_, werr := lf.Write(b)
	lf.Close()
	if werr != nil {
		return nil, werr
	}
	release := func() error {
		err := restore(root)
		if err == nil {
			os.Remove(lockFile(root))
		}
		return err
	}
	if _, err := hide(root); err != nil {
		os.Remove(lockFile(root))
		return nil, err
	}
	return release, nil
}

func hide(root string) (bool, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return false, err
	}
	aead, err := newGCM(key)
	if err != nil {
		return false, err
	}
	suffix := make([]byte, 6)
	rand.Read(suffix)
	relDir := ".ws/hidden-" + hex.EncodeToString(suffix)
	dir := filepath.Join(root, filepath.FromSlash(relDir))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	paths := claimPaths(root)
	var index []hiddenEntry
	n := 0
	for _, claim := range paths {
		err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(claim)), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !d.Type().IsRegular() {
				return err
			}
			plain, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			blob, err := seal(aead, plain)
			if err != nil {
				return err
			}
			n++
			name := fmt.Sprintf("%06d.bin", n)
			if err := os.WriteFile(filepath.Join(dir, name), blob, 0o600); err != nil {
				return err
			}
			info, _ := d.Info()
			rel, _ := filepath.Rel(root, p)
			index = append(index, hiddenEntry{Rel: filepath.ToSlash(rel), Blob: name, Mode: info.Mode().Perm()})
			return nil
		})
		if err != nil {
			os.RemoveAll(dir)
			return false, fmt.Errorf("no se pudo cifrar %s para ocultarlo al juez: %w", claim, err)
		}
	}
	idx, _ := json.Marshal(index)
	blob, err := seal(aead, idx)
	if err != nil {
		os.RemoveAll(dir)
		return false, err
	}
	if err := os.WriteFile(filepath.Join(dir, "index.bin"), blob, 0o600); err != nil {
		os.RemoveAll(dir)
		return false, err
	}
	st, _ := json.Marshal(hiddenState{Dir: relDir, Key: hex.EncodeToString(key)})
	if err := os.WriteFile(hiddenFile(root), st, 0o600); err != nil {
		os.RemoveAll(dir)
		return false, err
	}
	// Only now, with everything recoverable, remove the plaintext.
	for _, claim := range paths {
		if err := os.RemoveAll(filepath.Join(root, filepath.FromSlash(claim))); err != nil {
			_ = restore(root)
			return false, fmt.Errorf("no se pudo ocultar %s al juez: %w", claim, err)
		}
	}
	return true, nil
}

// Restore decrypts claims hidden by an interrupted judge run. It does nothing while a live
// judge holds the lock, so a concurrent ws command never undoes the judge's blindness.
func Restore(root string) error {
	if lockHolder(root) != 0 {
		return nil
	}
	if err := restore(root); err != nil {
		return err
	}
	os.Remove(lockFile(root)) // stale lock of a dead judge
	return nil
}

// restore decrypts hidden claims. Files recreated while hidden are kept: newer content wins.
func restore(root string) error {
	raw, err := os.ReadFile(hiddenFile(root))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var st hiddenState
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("%s corrupto: %w", hiddenFile(root), err)
	}
	key, err := hex.DecodeString(st.Key)
	if err != nil {
		return fmt.Errorf("%s: clave inválida", hiddenFile(root))
	}
	aead, err := newGCM(key)
	if err != nil {
		return err
	}
	dir := filepath.Join(root, filepath.FromSlash(st.Dir))
	idxBlob, err := os.ReadFile(filepath.Join(dir, "index.bin"))
	if err != nil {
		return fmt.Errorf("no se pudo restaurar lo ocultado al juez (%s): %w", dir, err)
	}
	idxPlain, err := open(aead, idxBlob)
	if err != nil {
		return fmt.Errorf("índice de %s ilegible: %w", dir, err)
	}
	var index []hiddenEntry
	if err := json.Unmarshal(idxPlain, &index); err != nil {
		return err
	}
	var failed []string
	for _, e := range index {
		dst := filepath.Join(root, filepath.FromSlash(e.Rel))
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		blob, err := os.ReadFile(filepath.Join(dir, e.Blob))
		if err == nil {
			var plain []byte
			if plain, err = open(aead, blob); err == nil {
				if err = os.MkdirAll(filepath.Dir(dst), 0o755); err == nil {
					mode := e.Mode
					if mode == 0 {
						mode = 0o644
					}
					err = os.WriteFile(dst, plain, mode)
				}
			}
		}
		if err != nil {
			failed = append(failed, e.Rel+": "+err.Error())
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("no se pudo restaurar lo ocultado al juez (copia cifrada en %s): %s", dir, strings.Join(failed, "; "))
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.Remove(hiddenFile(root))
}
