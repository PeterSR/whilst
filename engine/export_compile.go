package engine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/PeterSR/whilst/config"
)

func (c *Compiled) checkExportDependencies() error {
	if len(c.Config.Exports) == 0 {
		return nil
	}
	deps := map[string][]string{}
	addSetters := func(setter string, actions []config.Action) {
		for _, action := range actions {
			for name := range action.Set {
				deps[name] = append(deps[name], setter)
			}
		}
	}
	for _, name := range c.Config.FactOrder {
		f := c.Facts[name]
		deps[name] = append(deps[name], f.Deps...)
		for _, tr := range f.Trans {
			if len(tr.Do) == 0 {
				continue
			}
			// A transition depends on how its machine got to the current
			// state and whether earlier transitions can take precedence.
			id := tr.ID
			if tr.Name != "" {
				id = fmt.Sprintf("%q", tr.Name)
			}
			setter := fmt.Sprintf("transition %s %s", name, id)
			deps[setter] = []string{name}
			addSetters(setter, tr.Do)
		}
	}
	for _, r := range c.Rules {
		name := "rule:" + r.Name
		deps[name] = slices.Clone(r.While.Facts)
		if r.Hold != nil {
			deps[name] = append(deps[name], r.Hold.Facts...)
		}
		if r.On != "" {
			deps[name] = append(deps[name], r.On)
		}
		addSetters(name, r.Enter)
		addSetters(name, r.Exit)
	}
	for _, name := range c.Config.Exports {
		seen := map[string]bool{}
		var chain func(string) []string
		chain = func(name string) []string {
			if seen[name] {
				return nil
			}
			seen[name] = true
			if f := c.Facts[name]; f != nil && f.Kind == config.SrcImport {
				return []string{name}
			}
			for _, dep := range deps[name] {
				if path := chain(dep); path != nil {
					return append([]string{name}, path...)
				}
			}
			return nil
		}
		if path := chain(name); path != nil {
			return fmt.Errorf("export %q depends on imported fact %q: %s", name, path[len(path)-1], strings.Join(path, " -> "))
		}
	}
	return nil
}
