// Package scaffold creates a new workspace from embedded templates.
package scaffold

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/voidlab/ws/internal/gitx"
	"github.com/voidlab/ws/internal/run"
)

//go:embed all:templates
var templates embed.FS

// rename maps template names that cannot be stored verbatim in the module.
var rename = map[string]string{"gitignore": ".gitignore"}

// Init writes the templates into dir without overwriting existing files.
func Init(dir, name string, out io.Writer) error {
	if name == "" {
		name = filepath.Base(dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	created, skipped := 0, 0
	err := fs.WalkDir(templates, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel := strings.TrimPrefix(p, "templates/")
		if r, ok := rename[path.Base(rel)]; ok {
			rel = path.Join(path.Dir(rel), r)
		}
		dst := filepath.Join(dir, filepath.FromSlash(rel))
		if _, err := os.Stat(dst); err == nil {
			fmt.Fprintf(out, "  = %s (ya existe, no se toca)\n", rel)
			skipped++
			return nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		raw, err := templates.ReadFile(p)
		if err != nil {
			return err
		}
		content := strings.ReplaceAll(string(raw), "{{NAME}}", name)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, []byte(content), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(out, "  + %s\n", rel)
		created++
		return nil
	})
	if err != nil {
		return err
	}
	if !gitx.IsRepo(dir) {
		r := run.Exec(run.Opts{Dir: dir}, "git", "init", "-b", "main")
		if !r.OK() {
			return fmt.Errorf("git init: %s", strings.TrimSpace(r.Output))
		}
		fmt.Fprintln(out, "  + git init (main)")
	}
	fmt.Fprintf(out, "workspace %q listo en %s: %d archivo(s) creados, %d existentes\n", name, dir, created, skipped)
	return nil
}
