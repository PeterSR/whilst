package config

import "fmt"

// TableShape says how an application table is written in a config.
type TableShape int

const (
	// OneTable is a single table, like [root]. It may be set in any file of
	// a config, but only in one.
	OneTable TableShape = iota
	// NamedTables is a table of named tables, like [resource.NAME]. Any
	// file may add entries; a name given twice is an error, as for facts.
	NamedTables
	// TableArray is an array of tables, like [[job]]. Every file may add
	// to it; entries are kept in the order they were read.
	TableArray
)

// TableKind is a top-level table the application adds to the config
// language, beside fact and rule.
type TableKind struct {
	// Name is the top-level key, such as "resource".
	Name  string
	Shape TableShape
	// Parse checks one table and returns its parsed value, which the
	// config keeps in Tables. name is the entry's name for NamedTables and
	// "" otherwise. Parse should reject unknown keys itself (see Fields);
	// its errors are prefixed with the file and the table's place in it.
	Parse func(name string, t map[string]any) (any, error)
}

// TableEntry is one parsed application table.
type TableEntry struct {
	// Name is the entry's name for NamedTables, and "" otherwise.
	Name string
	// Origin is the file that declared it.
	Origin string
	// Value is what the kind's Parse returned.
	Value any
}

// coreKeys are the top-level keys the core uses itself.
var coreKeys = []string{"include", "fact", "rule", "tick", "settle", "export", "import"}

// AddTable registers an application table. It panics on a missing parser,
// an unknown shape, or a name that is already taken, by the core or by
// another table.
func (r *Registry) AddTable(k TableKind) {
	if k.Name == "" || k.Parse == nil {
		panic("config: a table needs a name and a parser")
	}
	if k.Shape != OneTable && k.Shape != NamedTables && k.Shape != TableArray {
		panic(fmt.Sprintf("config: table %q has an unknown shape", k.Name))
	}
	if contains(coreKeys, k.Name) || r.table(k.Name) != nil {
		panic(fmt.Sprintf("config: table %q is registered twice or is a key whilst uses", k.Name))
	}
	r.tables = append(r.tables, &k)
}

// AddCheck registers a check that runs once every file of a config has been
// read, before rules are validated, on every Load and Parse. It may look at
// facts, rules and tables together (a budget naming a resource, say) and
// may add facts the application provides itself with Config.AddFact. Its
// error fails the load as it is, so it should say where the problem is.
func (r *Registry) AddCheck(check func(*Config) error) {
	if check == nil {
		panic("config: a check must not be nil")
	}
	r.checks = append(r.checks, check)
}

// TableNames lists the registered tables, in the order they were added.
func (r *Registry) TableNames() []string {
	var out []string
	if r != nil {
		for _, k := range r.tables {
			out = append(out, k.Name)
		}
	}
	return out
}

func (r *Registry) table(name string) *TableKind {
	if r == nil {
		return nil
	}
	for _, k := range r.tables {
		if k.Name == name {
			return k
		}
	}
	return nil
}

// topKeys lists every key a config may have at top level, for messages.
func (r *Registry) topKeys() []string {
	return append(append([]string{}, coreKeys...), r.TableNames()...)
}

// Table returns the entries of an application table, in the order they
// were read (and by name within one file for NamedTables). It is nil when
// the config has none.
func (c *Config) Table(name string) []TableEntry { return c.Tables[name] }

// TableValue returns the parsed value of a NamedTables entry, or of a
// OneTable when name is "".
func (c *Config) TableValue(table, name string) (any, bool) {
	for _, e := range c.Tables[table] {
		if e.Name == name {
			return e.Value, true
		}
	}
	return nil, false
}

// AddFact declares a fact the application provides itself, such as a count
// it pushes into the engine, so that rules can read it. t is the fact's
// table as it would be written in a config (for example
// {"sluice": "caterflow.waiting", "type": "int"} for a kind the application
// registered as "sluice"), and is checked the same way. The fact's Origin is
// "(application)"; set it on the returned fact to name the application.
//
// Call it from a check (see Registry.AddCheck), so that every load gets the
// fact and rules can be validated against it. It fails when a fact of that
// name is already declared, by a config file or by the application.
func (c *Config) AddFact(name string, t map[string]any) (*Fact, error) {
	if prev, dup := c.Facts[name]; dup {
		return nil, fmt.Errorf("fact %s is already declared in %s", name, prev.Origin)
	}
	l := &loader{cfg: c, reg: c.reg}
	f, err := l.parseFact(name, t)
	if err != nil {
		return nil, fmt.Errorf("fact %s: %w", name, err)
	}
	f.Origin = "(application)"
	c.Facts[name] = f
	c.FactOrder = append(c.FactOrder, name)
	return f, nil
}

// appTable parses an application table's value v from origin.
func (l *loader) appTable(k *TableKind, v any, origin string) error {
	add := func(name, label string, t map[string]any) error {
		val, err := k.Parse(name, t)
		if err != nil {
			return fmt.Errorf("%s: %s: %w", origin, label, err)
		}
		if l.cfg.Tables == nil {
			l.cfg.Tables = map[string][]TableEntry{}
		}
		l.cfg.Tables[k.Name] = append(l.cfg.Tables[k.Name], TableEntry{Name: name, Origin: origin, Value: val})
		return nil
	}
	switch k.Shape {
	case OneTable:
		t, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: %s must be a table, like [%s]", origin, k.Name, k.Name)
		}
		if prev := l.cfg.Tables[k.Name]; len(prev) > 0 {
			return fmt.Errorf("%s: %s is already set in %s", origin, k.Name, prev[0].Origin)
		}
		return add("", k.Name, t)
	case NamedTables:
		m, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: %s must be a table of tables, like [%s.NAME]", origin, k.Name, k.Name)
		}
		for _, name := range sortedKeys(m) {
			label := k.Name + "." + name
			t, ok := m[name].(map[string]any)
			if !ok {
				return fmt.Errorf("%s: %s must be a table", origin, label)
			}
			for _, e := range l.cfg.Tables[k.Name] {
				if e.Name == name {
					return fmt.Errorf("%s: %s is already declared in %s", origin, label, e.Origin)
				}
			}
			if err := add(name, label, t); err != nil {
				return err
			}
		}
		return nil
	default: // TableArray
		var list []map[string]any
		switch x := v.(type) {
		case []map[string]any:
			list = x
		case []any:
			for _, e := range x {
				if m, ok := e.(map[string]any); ok {
					list = append(list, m)
				}
			}
			if len(list) != len(x) {
				list = nil
			}
		}
		if list == nil {
			return fmt.Errorf("%s: %s must be an array of tables, like [[%s]]", origin, k.Name, k.Name)
		}
		for i, t := range list {
			if err := add("", fmt.Sprintf("%s %d", k.Name, i+1), t); err != nil {
				return err
			}
		}
		return nil
	}
}

// expectedKeys words the list of top-level keys for an unknown-key error.
func (r *Registry) expectedKeys() string {
	return orList(r.topKeys())
}
