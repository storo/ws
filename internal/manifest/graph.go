package manifest

import "sort"

// findCycle returns one dependency cycle if the graph has any.
func (m *Manifest) findCycle() []string {
	const (
		white = iota
		grey
		black
	)
	color := map[string]int{}
	deps := map[string][]string{}
	for _, p := range m.Projects {
		deps[p.Name] = p.DependsOn
	}
	var stack []string
	var cycle []string
	var visit func(n string) bool
	visit = func(n string) bool {
		color[n] = grey
		stack = append(stack, n)
		for _, d := range deps[n] {
			if color[d] == grey {
				for i, s := range stack {
					if s == d {
						cycle = append(append([]string{}, stack[i:]...), d)
						break
					}
				}
				return true
			}
			if color[d] == white && visit(d) {
				return true
			}
		}
		stack = stack[:len(stack)-1]
		color[n] = black
		return false
	}
	for _, n := range m.names() {
		if color[n] == white && visit(n) {
			return cycle
		}
	}
	return nil
}

func (m *Manifest) names() []string {
	out := make([]string, 0, len(m.Projects))
	for _, p := range m.Projects {
		out = append(out, p.Name)
	}
	sort.Strings(out)
	return out
}

// Names returns all project names sorted.
func (m *Manifest) Names() []string { return m.names() }

// Dependents returns every project that transitively depends on any of the given ones.
func (m *Manifest) Dependents(names []string) []string {
	rev := map[string][]string{}
	for _, p := range m.Projects {
		for _, d := range p.DependsOn {
			rev[d] = append(rev[d], p.Name)
		}
	}
	seen := map[string]bool{}
	queue := append([]string{}, names...)
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		for _, r := range rev[n] {
			if !seen[r] {
				seen[r] = true
				queue = append(queue, r)
			}
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// TopoOrder returns the given project names ordered so dependencies come first.
func (m *Manifest) TopoOrder(names []string) []string {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	done := map[string]bool{}
	var out []string
	var visit func(n string)
	visit = func(n string) {
		if done[n] {
			return
		}
		done[n] = true
		if p, ok := m.Project(n); ok {
			deps := append([]string{}, p.DependsOn...)
			sort.Strings(deps)
			for _, d := range deps {
				visit(d)
			}
		}
		if want[n] {
			out = append(out, n)
		}
	}
	sorted := append([]string{}, names...)
	sort.Strings(sorted)
	for _, n := range sorted {
		visit(n)
	}
	return out
}

// Union returns the sorted union of name lists without duplicates.
func Union(lists ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range lists {
		for _, n := range l {
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	sort.Strings(out)
	return out
}

// Upstream returns every project the given ones transitively depend on.
func (m *Manifest) Upstream(names []string) []string {
	seen := map[string]bool{}
	var walk func(n string)
	walk = func(n string) {
		p, ok := m.Project(n)
		if !ok {
			return
		}
		for _, d := range p.DependsOn {
			if !seen[d] {
				seen[d] = true
				walk(d)
			}
		}
	}
	for _, n := range names {
		walk(n)
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
