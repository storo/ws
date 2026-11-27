package rules

import (
	"path"
	"regexp"
	"strings"
)

// Import is an import specifier found in a source file.
type Import struct {
	Spec   string // as written
	Offset int    // byte offset of the specifier in the file
}

var (
	goSingle = regexp.MustCompile(`(?m)^\s*import\s+(?:[A-Za-z_.][A-Za-z0-9_]*\s+)?"([^"]+)"`)
	goBlock  = regexp.MustCompile(`(?ms)^\s*import\s*\((.*?)\)`)
	goInner  = regexp.MustCompile(`(?m)^\s*(?:[A-Za-z_.][A-Za-z0-9_]*\s+)?"([^"]+)"`)

	jsFrom    = regexp.MustCompile(`(?m)\b(?:import|export)\b[^'"` + "`" + `;]*?\bfrom\s*['"]([^'"]+)['"]`)
	jsBare    = regexp.MustCompile(`(?m)^\s*import\s*['"]([^'"]+)['"]`)
	jsRequire = regexp.MustCompile(`\b(?:require|import)\s*\(\s*['"]([^'"]+)['"]\s*\)`)
	// Template literals without interpolation are static specifiers too.
	jsTemplate = regexp.MustCompile("\\b(?:require|import)\\s*\\(\\s*`([^`$]+)`\\s*\\)")

	pyImportLine = regexp.MustCompile(`(?m)^[ \t]*import[ \t]+([^\n#;]+)`)
	pyModule     = regexp.MustCompile(`[A-Za-z0-9_.]+`)
	pyFrom       = regexp.MustCompile(`(?m)^\s*from\s+([A-Za-z0-9_.]+)\s+import\b`)
)

var jsExts = map[string]bool{".js": true, ".jsx": true, ".ts": true, ".tsx": true, ".mjs": true, ".cjs": true, ".mts": true, ".cts": true, ".vue": true, ".svelte": true}

// ExtractImports returns import specifiers for Go, JS/TS and Python files. Other files yield none.
func ExtractImports(file string, content string) []Import {
	ext := strings.ToLower(path.Ext(file))
	var out []Import
	add := func(re *regexp.Regexp, base int, src string) {
		for _, m := range re.FindAllStringSubmatchIndex(src, -1) {
			out = append(out, Import{Spec: src[m[2]:m[3]], Offset: base + m[2]})
		}
	}
	switch {
	case ext == ".go":
		add(goSingle, 0, content)
		for _, m := range goBlock.FindAllStringSubmatchIndex(content, -1) {
			add(goInner, m[2], content[m[2]:m[3]])
		}
	case jsExts[ext]:
		add(jsFrom, 0, content)
		add(jsBare, 0, content)
		add(jsRequire, 0, content)
		add(jsTemplate, 0, content)
	case ext == ".py":
		// `import a, b.c as d`: every module in the list counts.
		for _, m := range pyImportLine.FindAllStringSubmatchIndex(content, -1) {
			list := content[m[2]:m[3]]
			pos := 0
			for _, part := range strings.Split(list, ",") {
				name := strings.Fields(strings.TrimSpace(part))
				if len(name) > 0 {
					if loc := pyModule.FindStringIndex(part); loc != nil {
						out = append(out, Import{Spec: part[loc[0]:loc[1]], Offset: m[2] + pos + loc[0]})
					}
				}
				pos += len(part) + 1
			}
		}
		add(pyFrom, 0, content)
	}
	return dedupe(out)
}

func dedupe(in []Import) []Import {
	seen := map[int]bool{}
	var out []Import
	for _, i := range in {
		if !seen[i.Offset] {
			seen[i.Offset] = true
			out = append(out, i)
		}
	}
	return out
}

// ResolveRelative resolves "./x" or "../x" imports against the importing file's directory,
// returning a project-relative path. ok=false for non-relative specifiers or paths escaping the root.
func ResolveRelative(file, spec string) (string, bool) {
	if !strings.HasPrefix(spec, "./") && !strings.HasPrefix(spec, "../") && spec != "." && spec != ".." {
		return "", false
	}
	joined := path.Clean(path.Join(path.Dir(file), spec))
	if joined == ".." || strings.HasPrefix(joined, "../") {
		return "", false
	}
	return joined, true
}
