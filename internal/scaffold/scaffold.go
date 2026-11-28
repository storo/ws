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
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/storo/ws/internal/gitx"
	"github.com/storo/ws/internal/run"
)

//go:embed all:templates
var templates embed.FS

// rename maps template names that cannot be stored verbatim in the module.
var rename = map[string]string{"gitignore": ".gitignore", "gitattributes": ".gitattributes"}

func yamlScalar(s string) string {
	b, err := yaml.Marshal(s)
	if err != nil {
		return strconv.Quote(s)
	}
	return strings.TrimRight(string(b), "\n")
}

// Init writes the templates into dir without overwriting existing files.
func Init(dir, name string, out io.Writer) error {
	name = strings.TrimSpace(name)
	if name == "" {
		name = filepath.Base(dir)
	}
	if strings.ContainsAny(name, "\n\r") {
		return fmt.Errorf("el nombre del workspace no puede tener saltos de línea")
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
		value := name
		if strings.HasSuffix(rel, ".yaml") || strings.HasSuffix(rel, ".yml") {
			value = yamlScalar(name) // a name like "a: b #c" must not break ws.yaml
		}
		content := strings.ReplaceAll(string(raw), "{{NAME}}", value)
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
		r := run.Git(run.Opts{Dir: dir}, "init", "-b", "main")
		if !r.OK() {
			return fmt.Errorf("git init: %s", strings.TrimSpace(r.Output))
		}
		fmt.Fprintln(out, "  + git init (main)")
	}
	fmt.Fprintf(out, "workspace %q listo en %s: %d archivo(s) creados, %d existentes\n", name, dir, created, skipped)
	return nil
}
