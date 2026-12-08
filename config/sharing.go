package config

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// ImportSpec names an exporter and an entry it shares. Fact holds the
// remote name, which may be a fact or a rule:NAME export.
type ImportSpec struct {
	From string
	Fact string
}

// SourceKey identifies the pair of exporter and remote name.
func (s ImportSpec) SourceKey() string {
	key, _ := json.Marshal([3]string{SrcImport, s.From, s.Fact})
	return string(key)
}

func parseImport(name string, raw any) (ImportSpec, error) {
	s := ImportSpec{Fact: name}
	switch v := raw.(type) {
	case string:
		s.From = v
	case map[string]any:
		s.Fact = ""
		if err := fields(v, map[string]*string{"from": &s.From, "fact": &s.Fact}, "from", "fact"); err != nil {
			return s, fmt.Errorf("import: %w", err)
		}
	default:
		return s, fmt.Errorf("import must be an exporter name or a table with from and fact")
	}
	if strings.TrimSpace(s.From) == "" || strings.TrimSpace(s.Fact) == "" {
		return s, fmt.Errorf("import needs a non-empty exporter and fact name")
	}
	return s, nil
}

func (l *loader) imports(raw any, origin string) error {
	groups, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("import must be a table of tables, like [import.whilst]")
	}
	for _, from := range sortedKeys(groups) {
		label := "import." + from
		group, ok := groups[from].(map[string]any)
		if !ok || strings.TrimSpace(from) == "" {
			return fmt.Errorf("%s must be a table with a non-empty exporter name", label)
		}
		for _, k := range sortedKeys(group) {
			if k != "facts" {
				return fmt.Errorf("%s: unknown key %q (expected facts)", label, k)
			}
		}
		facts, ok := group["facts"].(map[string]any)
		if !ok {
			return fmt.Errorf("%s: facts must be a table of fact = type", label)
		}
		for _, name := range sortedKeys(facts) {
			f, err := l.cfg.AddFact(name, map[string]any{SrcImport: from, "type": facts[name]})
			if err != nil {
				return fmt.Errorf("%s: %w", label, err)
			}
			f.Origin = origin
		}
	}
	return nil
}

func (l *loader) exports(raw any) error {
	switch raw.(type) {
	case []any, []string:
	default:
		return fmt.Errorf("expected a list of strings")
	}
	names, err := stringList(raw)
	if err != nil {
		return err
	}
	for _, name := range names {
		if !slices.Contains(l.cfg.Exports, name) {
			l.cfg.Exports = append(l.cfg.Exports, name)
		}
	}
	return nil
}

func (c *Config) checkExports(rules map[string]bool, reg *Registry) error {
	for _, name := range c.Exports {
		if rule, ok := strings.CutPrefix(name, "rule:"); ok {
			if strings.HasPrefix(rule, "ensure:") {
				return fmt.Errorf("export %q: names starting with ensure: are reserved for %s", name, reg.tempRules())
			}
			if !rules[rule] {
				return fmt.Errorf("export %q: no rule named %q", name, rule)
			}
			for _, r := range c.Rules {
				if r.Name == rule && r.On != "" {
					return fmt.Errorf("export %q: rule %q has on and never matches, so it cannot be exported", name, rule)
				}
			}
		} else if c.Facts[name] == nil {
			return fmt.Errorf("export %q: no fact named %q", name, name)
		}
	}
	return nil
}
