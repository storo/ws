package rules

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
)

var globCache sync.Map

// GlobMatch matches slash-separated paths against gitignore-like globs:
// `**` spans directories, `*` and `?` stay inside a segment, `{a,b}` alternates.
// A pattern without `/` matches the base name at any depth; a leading `/` anchors it to the root.
func GlobMatch(pattern, path string) bool {
	re, err := compileGlob(pattern)
	if err != nil {
		return false
	}
	return re.MatchString(path)
}

func ValidateGlob(pattern string) error {
	_, err := compileGlob(pattern)
	return err
}

func compileGlob(pattern string) (*regexp.Regexp, error) {
	if v, ok := globCache.Load(pattern); ok {
		return v.(*regexp.Regexp), nil
	}
	p := strings.TrimPrefix(pattern, "./")
	anchored := strings.HasPrefix(p, "/") // "/ws.yaml" matches only at the root
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return nil, fmt.Errorf("glob vacío")
	}
	anyDepth := !anchored && !strings.Contains(strings.TrimSuffix(p, "/"), "/")
	var b strings.Builder
	b.WriteString("^")
	if anyDepth {
		b.WriteString("(?:.*/)?")
	}
	depth := 0
	rs := []rune(p)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch c {
		case '*':
			if i+1 < len(rs) && rs[i+1] == '*' {
				if i+2 < len(rs) && rs[i+2] == '/' {
					b.WriteString("(?:.*/)?")
					i += 2
				} else {
					b.WriteString(".*")
					i++
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '{':
			depth++
			b.WriteString("(?:")
		case '}':
			if depth == 0 {
				return nil, fmt.Errorf("glob %q: '}' sin abrir", pattern)
			}
			depth--
			b.WriteString(")")
		case ',':
			if depth > 0 {
				b.WriteString("|")
			} else {
				b.WriteString(",")
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	if depth != 0 {
		return nil, fmt.Errorf("glob %q: '{' sin cerrar", pattern)
	}
	if strings.HasSuffix(p, "/") {
		b.WriteString(".*")
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil, fmt.Errorf("glob %q: %w", pattern, err)
	}
	globCache.Store(pattern, re)
	return re, nil
}
