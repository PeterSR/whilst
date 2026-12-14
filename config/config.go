// Package config loads and validates whilst's TOML configuration.
//
// Config files are decoded into generic maps and checked by hand, so that rule
// tables can carry output keys known only to the engine, and so that every
// unknown key is reported instead of silently ignored.
//
// The core parses expr, state, state_machine and import facts, rules and
// set actions. Other fact and action kinds come through a Registry.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/PeterSR/whilst/ident"
	"github.com/PeterSR/whilst/value"
)

// Config is a loaded configuration, with includes merged in.
type Config struct {
	Path string
	// Files lists the files on disk the config was read from (the main
	// file and its includes, not presets), as absolute paths.
	Files []string
	Facts map[string]*Fact
	// FactOrder lists fact names in the order they were declared.
	FactOrder []string
	Rules     []*Rule
	// Exports lists the fact and rule names to share, without duplicates.
	Exports []string
	// Tick is how often expressions that depend on the clock are re-evaluated.
	Tick time.Duration
	// Settle is how long to wait at start for every source to report before
	// the first evaluation.
	Settle time.Duration
	// Tables holds the application's own top-level tables (see
	// Registry.AddTable), by table name.
	Tables map[string][]TableEntry

	reg *Registry
}

// The fact kinds the core implements itself. Every other kind is registered
// by the application.
const (
	SrcExpr         = "expr"
	SrcState        = "state"
	SrcStateMachine = "state_machine"
	SrcImport       = "import"
)

// Fact is one declared fact. Facts are built by Load and Parse, which set
// unexported fields from the fact's kind (such as whether it is
// rereadable); a Fact built by hand is not rereadable.
type Fact struct {
	Name   string
	Origin string // file that declared it
	Kind   string // a registered or core kind
	Type   string // one of value.Kinds(), "" meaning dyn

	Initial    any
	HasInitial bool
	Transform  string
	Debounce   time.Duration

	// Spec holds the parsed source for an import or registered kind.
	Spec FactSpec
	Expr string
	// States lists the allowed values of a state fact; nil allows any value.
	// For a state machine it lists the machine's states.
	States []string
	// Transitions are a state machine's transitions, in file order.
	Transitions []*Transition
	// Event is set for a fact whose every arrival is an occurrence (see
	// CONFIG.md), even when its value does not change.
	Event bool
	// LogChanges asks for the fact's value to be reported as an event level
	// (see engine.Event). State facts always are; nothing in evaluation
	// reads it.
	LogChanges bool
	// Metadata holds the fact's doc, annotations and labels.
	Metadata

	rereadable bool
}

// Rereadable reports whether the fact gets a real reading on its own soon
// after start (see FactKind.Rereadable). This includes expr and import facts.
func (f *Fact) Rereadable() bool { return f.rereadable }

// SourceKey identifies where the fact's value comes from (see
// FactSpec.SourceKey).
func (f *Fact) SourceKey() string {
	if f.Spec != nil {
		return f.Spec.SourceKey()
	}
	// expr and state facts keep the key whilst stored before kinds were
	// registered: the kind and then one slot each for dbus, dbus_signal,
	// unit, command, file, expr and state. This seven-slot layout is a
	// frozen historical format, kept because the key is stored in state
	// files; it has nothing to do with which kinds are registered now, and
	// it must not change when kinds are added or removed.
	b, _ := json.Marshal([]any{f.Kind, nil, nil, nil, nil, "", f.Expr, f.States})
	return string(b)
}

// Transition is one transition of a state machine fact.
type Transition struct {
	// Name is optional and unique within its machine. It is never blank
	// and never starts with "#". Nothing in evaluation reads it.
	Name string
	// From lists the states it leaves; nil means any state but To.
	From []string
	To   string
	// When is a CEL condition; empty means no condition.
	When string
	// After is how long the machine must have been in its current state;
	// zero means no wait.
	After time.Duration
	// Do are actions run once each time the transition is taken.
	Do []Action
	// Metadata holds the transition's doc, annotations and labels.
	Metadata
}

// ID identifies the transition at index i (from 0) of its machine in
// events: its name, or "#" and its position from 1 when it has none. A
// position shifts when the config is edited.
func (t *Transition) ID(i int) string {
	if t.Name != "" {
		return t.Name
	}
	return fmt.Sprintf("#%d", i+1)
}

// Label names the transition at index i (from 0) in messages: by its name
// when it has one, otherwise by its position from 1.
func (t *Transition) Label(i int) string { return transitionLabel(t.Name, i) }

func transitionLabel(name string, i int) string {
	if name != "" {
		return fmt.Sprintf("transition %q", name)
	}
	return fmt.Sprintf("transition %d", i+1)
}

// Rule is one [[rule]] table.
type Rule struct {
	Name   string
	Origin string
	// While is the rule's condition; empty only for a rule with On, where
	// it means always.
	While string
	// On names an event fact: the rule runs its enter actions once for
	// each occurrence while its condition holds, and has nothing else.
	On string
	// Hold, if set, keeps a matching rule matching while it is true.
	Hold     string
	Priority int
	// HasPriority is false when the rule relies on file order.
	HasPriority bool
	Enter       []Action
	Exit        []Action
	// Linger keeps the rule matched this long after its condition turns
	// false. Zero means it ends at once.
	Linger time.Duration
	// Outputs holds the remaining keys, validated by the engine.
	Outputs map[string]any
	// Metadata holds the rule's doc, annotations and labels.
	Metadata
}

// Reserved rule keys; every other key in a rule is an output.
var ruleKeys = map[string]bool{"name": true, "while": true, "on": true, "hold": true, "priority": true, "linger": true, "enter": true, "exit": true, KeyDoc: true, KeyAnnotations: true, KeyLabels: true}

// RuleKeys lists the keys rules use themselves, in the order messages show
// them.
func RuleKeys() []string {
	return []string{"name", "while", "on", "hold", "priority", "linger", "enter", "exit", KeyDoc, KeyAnnotations, KeyLabels}
}

// IsRuleKey reports whether key is one that rules use themselves (see
// RuleKeys), so it cannot name an output.
func IsRuleKey(key string) bool { return ruleKeys[key] }

// Empty returns a configuration with no facts and no rules.
func Empty(path string) *Config {
	return &Config{Path: path, Facts: map[string]*Fact{}, Tick: 30 * time.Second, Settle: 3 * time.Second}
}

// Load reads the config at path and everything it includes, with the fact
// and action kinds in reg (which may be nil).
func Load(path string, reg *Registry) (*Config, error) {
	c := Empty(path)
	c.reg = reg
	l := &loader{cfg: c, reg: reg, seen: map[string]bool{}}
	if err := l.file(path, true, 0); err != nil {
		return nil, err
	}
	if err := c.validate(reg); err != nil {
		return nil, err
	}
	return c, nil
}

// Parse loads a config from a string, for tests.
func Parse(src string, reg *Registry) (*Config, error) {
	c := Empty("(inline)")
	c.reg = reg
	l := &loader{cfg: c, reg: reg, seen: map[string]bool{}}
	var raw map[string]any
	if _, err := toml.Decode(src, &raw); err != nil {
		return nil, err
	}
	if err := l.doc(raw, "(inline)", ".", true, 0); err != nil {
		return nil, err
	}
	if err := c.validate(reg); err != nil {
		return nil, err
	}
	return c, nil
}

type loader struct {
	cfg  *Config
	reg  *Registry
	seen map[string]bool
}

func (l *loader) file(path string, top bool, depth int) error {
	var data []byte
	var err error
	dir := "."
	origin := path
	if name, ok := strings.CutPrefix(path, "preset:"); ok {
		if data, err = l.preset(name); err != nil {
			return fmt.Errorf("include %q: no such preset (have: %s)", path, strings.Join(PresetNames(l.reg), ", "))
		}
	} else {
		if abs, aerr := filepath.Abs(path); aerr == nil {
			origin = abs
		}
		if data, err = os.ReadFile(origin); err != nil {
			return err
		}
		dir = filepath.Dir(origin)
		l.cfg.Files = append(l.cfg.Files, origin)
	}
	if l.seen[origin] {
		return fmt.Errorf("%s is included more than once", origin)
	}
	l.seen[origin] = true
	var raw map[string]any
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return fmt.Errorf("%s: %w", origin, err)
	}
	return l.doc(raw, origin, dir, top, depth)
}

func (l *loader) preset(name string) ([]byte, error) {
	if l.reg == nil || l.reg.Presets == nil || !fs.ValidPath(name) {
		return nil, fs.ErrNotExist
	}
	return fs.ReadFile(l.reg.Presets, name+".toml")
}

// PresetNames lists the presets in reg, sorted.
func PresetNames(reg *Registry) []string {
	if reg == nil || reg.Presets == nil {
		return nil
	}
	entries, _ := fs.ReadDir(reg.Presets, ".")
	var out []string
	for _, e := range entries {
		if n, ok := strings.CutSuffix(e.Name(), ".toml"); ok && !e.IsDir() {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func (l *loader) doc(raw map[string]any, origin, dir string, top bool, depth int) error {
	for _, k := range sortedKeys(raw) {
		v := raw[k]
		switch k {
		case "export":
			if err := l.exports(v); err != nil {
				return fmt.Errorf("%s: export: %w", origin, err)
			}
		case "import":
			if err := l.imports(v, origin); err != nil {
				return fmt.Errorf("%s: %w", origin, err)
			}
		case "include":
			list, err := stringList(v)
			if err != nil {
				return fmt.Errorf("%s: include: %w", origin, err)
			}
			if depth >= 8 {
				return fmt.Errorf("%s: includes nested too deeply", origin)
			}
			for _, inc := range list {
				p := inc
				if !strings.HasPrefix(p, "preset:") {
					p = expandHome(p)
					if !filepath.IsAbs(p) {
						p = filepath.Join(dir, p)
					}
				}
				if err := l.file(p, false, depth+1); err != nil {
					return fmt.Errorf("%s: %w", origin, err)
				}
			}
		case "fact":
			facts, ok := v.(map[string]any)
			if !ok {
				return fmt.Errorf("%s: fact must be a table of tables, like [fact.ac]", origin)
			}
			for _, name := range sortedKeys(facts) {
				ft, ok := facts[name].(map[string]any)
				if !ok {
					return fmt.Errorf("%s: fact.%s must be a table", origin, name)
				}
				if prev, dup := l.cfg.Facts[name]; dup {
					return fmt.Errorf("%s: fact %s is already declared in %s", origin, name, prev.Origin)
				}
				f, err := l.parseFact(name, ft)
				if err != nil {
					return fmt.Errorf("%s: fact %s: %w", origin, name, err)
				}
				f.Origin = origin
				l.cfg.Facts[name] = f
				l.cfg.FactOrder = append(l.cfg.FactOrder, name)
			}
		case "rule":
			rules, ok := v.([]map[string]any)
			if !ok {
				return fmt.Errorf("%s: rule must be an array of tables, like [[rule]]", origin)
			}
			for i, rt := range rules {
				r, err := l.parseRule(rt)
				if err != nil {
					label := fmt.Sprintf("rule %d", i+1)
					if n, ok := rt["name"].(string); ok {
						label = "rule " + n
					}
					return fmt.Errorf("%s: %s: %w", origin, label, err)
				}
				r.Origin = origin
				l.cfg.Rules = append(l.cfg.Rules, r)
			}
		case "tick", "settle":
			if !top {
				return fmt.Errorf("%s: %s can only be set in the main config", origin, k)
			}
			d, err := durationValue(v)
			if err != nil {
				return fmt.Errorf("%s: %s: %w", origin, k, err)
			}
			if d <= 0 {
				return fmt.Errorf("%s: %s must be positive", origin, k)
			}
			if k == "tick" {
				l.cfg.Tick = d
			} else {
				l.cfg.Settle = d
			}
		default:
			if t := l.reg.table(k); t != nil {
				if err := l.appTable(t, v, origin); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("%s: unknown key %q (expected %s)", origin, k, l.reg.expectedKeys())
		}
	}
	return nil
}

// genericFactKeys are accepted by facts of every registered kind.
var genericFactKeys = []string{"type", "initial", "transform", "debounce", "event", "log_changes", KeyDoc, KeyAnnotations, KeyLabels}

func (l *loader) parseFact(name string, t map[string]any) (*Fact, error) {
	if err := ident.Valid(name); err != nil {
		return nil, err
	}
	f := &Fact{Name: name}
	all := l.reg.FactKindNames()
	var kinds []string
	for _, k := range all {
		if _, ok := t[k]; ok {
			kinds = append(kinds, k)
		}
	}
	switch len(kinds) {
	case 0:
		return nil, fmt.Errorf("needs a source: one of %s", strings.Join(all, ", "))
	case 1:
		f.Kind = kinds[0]
	default:
		return nil, fmt.Errorf("has more than one source (%s)", strings.Join(kinds, ", "))
	}
	kind := l.reg.factKind(f.Kind)
	allowed := map[string]bool{f.Kind: true, "type": true, "initial": true, "debounce": true, "log_changes": true}
	for _, k := range metadataKeys {
		allowed[k] = true
	}
	switch {
	case kind != nil:
		allowed["transform"] = true
		allowed["event"] = true
		for _, k := range kind.Keys {
			allowed[k] = true
		}
		f.rereadable = kind.Rereadable
	case f.Kind == SrcStateMachine:
		delete(allowed, "debounce")
		allowed["transitions"] = true
	case f.Kind == SrcImport:
		delete(allowed, "debounce")
		allowed["transform"], allowed["event"] = true, true
		f.rereadable = true
	default:
		f.rereadable = f.Kind == SrcExpr
	}
	for _, k := range sortedKeys(t) {
		if !allowed[k] {
			return nil, fmt.Errorf("unknown key %q for a %s fact", k, f.Kind)
		}
	}

	var err error
	if f.Metadata, err = parseMetadata(t); err != nil {
		return nil, err
	}
	if v, ok := t["log_changes"]; ok {
		b, ok := v.(bool)
		switch {
		case !ok:
			return nil, fmt.Errorf("log_changes must be true or false")
		case f.Kind == SrcState || f.Kind == SrcStateMachine:
			return nil, fmt.Errorf("log_changes: the value of a %s fact is always logged", f.Kind)
		}
		f.LogChanges = b
	}
	if v, ok := t["type"]; ok {
		s, ok := v.(string)
		if !ok || !contains(value.Kinds(), s) {
			return nil, fmt.Errorf("type must be one of %s", strings.Join(value.Kinds(), ", "))
		}
		f.Type = s
	}
	if v, ok := t["initial"]; ok {
		f.Initial = value.Normalize(v)
		f.HasInitial = true
	}
	if v, ok := t["transform"]; ok {
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("transform must be a CEL expression string")
		}
		f.Transform = s
	}
	if v, ok := t["debounce"]; ok {
		if f.Debounce, err = durationValue(v); err != nil {
			return nil, fmt.Errorf("debounce: %w", err)
		}
	}
	if v, ok := t["event"]; ok {
		b, ok := v.(bool)
		switch {
		case !ok:
			return nil, fmt.Errorf("event must be true or false")
		case b && f.rereadable && f.Kind != SrcImport:
			// A re-read would count as an occurrence. Imported events are
			// occurrences pushed by the exporter, even though imports are
			// rereadable for settling and restoring guesses.
			return nil, fmt.Errorf("event = true needs a source that reports occurrences, such as a signal; a %s fact is read, so every re-read would count as one", f.Kind)
		case b && f.Debounce > 0:
			return nil, fmt.Errorf("an event fact cannot have debounce: every occurrence counts")
		}
		f.Event = b
	}

	src := t[f.Kind]
	if kind != nil {
		if f.Spec, err = kind.Parse(src, t); err != nil {
			return nil, err
		}
		if f.Spec == nil {
			return nil, fmt.Errorf("the %s fact kind returned no source (a bug in its parser)", f.Kind)
		}
	}
	switch f.Kind {
	case SrcImport:
		if f.Spec, err = parseImport(name, src); err != nil {
			return nil, err
		}
	case SrcExpr:
		s, ok := src.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("expr must be a CEL expression string")
		}
		f.Expr = s
	case SrcStateMachine:
		list, err := stringList(src)
		if err != nil || len(list) == 0 {
			return nil, fmt.Errorf("state_machine must be a non-empty list of states")
		}
		seen := map[string]bool{}
		for _, st := range list {
			if st == "" || st == "*" || seen[st] {
				return nil, fmt.Errorf("state_machine: states must be distinct, non-empty and not \"*\"")
			}
			seen[st] = true
		}
		f.States = list
		if f.Type != "" && f.Type != "string" {
			return nil, fmt.Errorf("a state machine's type is string")
		}
		f.Type = "string"
		if !f.HasInitial {
			f.Initial, f.HasInitial = list[0], true
		}
		if s, ok := f.Initial.(string); !ok || !seen[s] {
			return nil, fmt.Errorf("initial must be one of the states (%s)", strings.Join(list, ", "))
		}
		raw, ok := t["transitions"]
		if !ok {
			return nil, fmt.Errorf("a state machine needs transitions")
		}
		if f.Transitions, err = l.parseTransitions(raw, seen); err != nil {
			return nil, err
		}
	case SrcState:
		switch x := src.(type) {
		case bool:
			if !x {
				return nil, fmt.Errorf("state = false makes no sense; use true or a list of allowed values")
			}
		default:
			list, err := stringList(x)
			if err != nil || len(list) == 0 {
				return nil, fmt.Errorf("state must be true or a non-empty list of allowed values")
			}
			f.States = list
			if f.Type == "" {
				f.Type = "string"
			}
		}
		if !f.HasInitial {
			if f.States == nil {
				return nil, fmt.Errorf("a state fact needs an initial value")
			}
			f.Initial = f.States[0]
			f.HasInitial = true
		}
		if v, err := value.Coerce(f.Initial, f.Type); err == nil {
			f.Initial = v
		}
		if err := f.CheckState(f.Initial); err != nil {
			return nil, fmt.Errorf("initial: %w", err)
		}
	}
	if f.HasInitial && f.Kind != SrcState && f.Kind != SrcStateMachine {
		if f.Initial, err = value.Coerce(f.Initial, f.Type); err != nil {
			return nil, fmt.Errorf("initial: %w", err)
		}
	}
	return f, nil
}

func (l *loader) parseTransitions(raw any, states map[string]bool) ([]*Transition, error) {
	var list []map[string]any
	switch x := raw.(type) {
	case []map[string]any:
		list = x
	case []any:
		for _, e := range x {
			m, ok := e.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("transitions must be a list of tables, like { from = \"a\", to = \"b\", when = \"...\" }")
			}
			list = append(list, m)
		}
	default:
		return nil, fmt.Errorf("transitions must be a list of tables, like { from = \"a\", to = \"b\", when = \"...\" }")
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("a state machine needs transitions")
	}
	var out []*Transition
	names := map[string]bool{}
	for i, m := range list {
		// Errors name a transition by its name once it has a valid one.
		label := transitionLabel("", i)
		if name, ok := m["name"].(string); ok && validTransitionName(name) == nil {
			label = transitionLabel(name, i)
		}
		tr, err := l.parseTransition(m, states)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", label, err)
		}
		if tr.Name != "" {
			if names[tr.Name] {
				return nil, fmt.Errorf("%s: two transitions are named %q", label, tr.Name)
			}
			names[tr.Name] = true
		}
		out = append(out, tr)
	}
	return out, nil
}

func (l *loader) parseTransition(m map[string]any, states map[string]bool) (*Transition, error) {
	tr := &Transition{}
	for _, k := range sortedKeys(m) {
		switch k {
		case "name", "from", "to", "when", "after", "do", KeyDoc, KeyAnnotations, KeyLabels:
		default:
			return nil, fmt.Errorf("unknown key %q (expected name, from, to, when, after, do, doc, annotations or labels)", k)
		}
	}
	if v, ok := m["name"]; ok {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("name must be a string")
		}
		if err := validTransitionName(s); err != nil {
			return nil, err
		}
		tr.Name = s
	}
	var err error
	if tr.Metadata, err = parseMetadata(m); err != nil {
		return nil, err
	}
	from, err := stringList(m["from"])
	if err != nil || len(from) == 0 {
		return nil, fmt.Errorf("from must be a state, a list of states or \"*\" for any state")
	}
	if !(len(from) == 1 && from[0] == "*") {
		for _, s := range from {
			if !states[s] {
				return nil, fmt.Errorf("from: %q is not one of the states", s)
			}
		}
		tr.From = from
	}
	to, ok := m["to"].(string)
	if !ok || !states[to] {
		return nil, fmt.Errorf("to must be one of the states")
	}
	tr.To = to
	if contains(tr.From, to) {
		// The machine never moves to the state it is in.
		return nil, fmt.Errorf("from includes %q, the state it goes to", to)
	}
	if v, ok := m["when"]; ok {
		if tr.When, ok = v.(string); !ok || strings.TrimSpace(tr.When) == "" {
			return nil, fmt.Errorf("when must be a CEL condition string")
		}
	}
	if v, ok := m["after"]; ok {
		d, err := durationValue(v)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("after must be a positive duration like \"15m\"")
		}
		tr.After = d
	}
	if tr.When == "" && tr.After == 0 {
		return nil, fmt.Errorf("needs when, after or both")
	}
	if v, ok := m["do"]; ok {
		if tr.Do, err = parseActions(v, l.reg); err != nil {
			return nil, fmt.Errorf("do: %w", err)
		}
	}
	return tr, nil
}

// validTransitionName checks a transition's name: not blank, and not
// starting with "#", which transitions without a name use for their
// position.
func validTransitionName(s string) error {
	switch {
	case strings.TrimSpace(s) == "":
		return fmt.Errorf("name must not be blank")
	case strings.HasPrefix(s, "#"):
		return fmt.Errorf("name must not start with \"#\" (that is how transitions without a name are numbered)")
	}
	return nil
}

// CheckState validates a value for a state fact.
func (f *Fact) CheckState(v any) error {
	if f.Kind == SrcStateMachine {
		return fmt.Errorf("%s is a state machine: only its transitions change it", f.Name)
	}
	if f.Kind != SrcState {
		return fmt.Errorf("%s is not a state fact", f.Name)
	}
	if f.States != nil {
		s, ok := v.(string)
		if !ok || !contains(f.States, s) {
			return fmt.Errorf("%s must be one of %s, not %s", f.Name, strings.Join(f.States, ", "), value.Format(v))
		}
	}
	if f.Type != "" && f.Type != "dyn" && value.Kind(v) != f.Type {
		return fmt.Errorf("%s must be a %s, not %s", f.Name, f.Type, value.Format(v))
	}
	return nil
}

func (l *loader) parseRule(t map[string]any) (*Rule, error) {
	r := &Rule{Outputs: map[string]any{}}
	if v, ok := t["name"]; ok {
		s, ok := v.(string)
		if !ok || s == "" {
			return nil, fmt.Errorf("name must be a non-empty string")
		}
		r.Name = s
	}
	if v, ok := t["on"]; ok {
		if r.On, ok = v.(string); !ok || r.On == "" {
			return nil, fmt.Errorf("on must name an event fact")
		}
	}
	if w, ok := t["while"]; ok {
		if r.While, ok = w.(string); !ok || strings.TrimSpace(r.While) == "" {
			return nil, fmt.Errorf("while must be a CEL condition string")
		}
	} else if r.On == "" {
		return nil, fmt.Errorf("while is required")
	}
	if v, ok := t["priority"]; ok {
		i, ok := v.(int64)
		if !ok {
			return nil, fmt.Errorf("priority must be an integer")
		}
		r.Priority = int(i)
		r.HasPriority = true
	}
	if v, ok := t["hold"]; ok {
		if r.Hold, ok = v.(string); !ok || strings.TrimSpace(r.Hold) == "" {
			return nil, fmt.Errorf("hold must be a CEL condition string")
		}
	}
	if v, ok := t["linger"]; ok {
		d, err := durationValue(v)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("linger must be a positive duration like \"1m\"")
		}
		r.Linger = d
	}
	var err error
	if r.Metadata, err = parseMetadata(t); err != nil {
		return nil, err
	}
	if v, ok := t["enter"]; ok {
		if r.Enter, err = parseActions(v, l.reg); err != nil {
			return nil, fmt.Errorf("enter: %w", err)
		}
	}
	if v, ok := t["exit"]; ok {
		if r.Exit, err = parseActions(v, l.reg); err != nil {
			return nil, fmt.Errorf("exit: %w", err)
		}
	}
	for k, v := range t {
		if !ruleKeys[k] {
			r.Outputs[k] = v
		}
	}
	if r.On != "" {
		// An occurrence has no duration: there is nothing to hold and
		// nothing to undo.
		switch {
		case r.Hold != "" || r.Linger > 0:
			return nil, fmt.Errorf("a rule with on cannot have hold or linger")
		case len(r.Exit) > 0:
			return nil, fmt.Errorf("a rule with on runs enter actions only; it cannot have exit")
		case len(r.Outputs) > 0:
			return nil, fmt.Errorf("a rule with on runs actions only; it cannot hold outputs (%s)", strings.Join(sortedKeys(r.Outputs), ", "))
		case len(r.Enter) == 0:
			return nil, fmt.Errorf("a rule with on needs enter actions")
		}
	}
	return r, nil
}

func (c *Config) validate(reg *Registry) error {
	if reg != nil {
		for _, check := range reg.checks {
			if err := check(c); err != nil {
				return err
			}
		}
	}
	names := map[string]bool{}
	origins := map[string]string{}
	for _, r := range c.Rules {
		if strings.HasPrefix(r.Name, "ensure:") {
			return fmt.Errorf("%s: rule %s: names starting with ensure: are reserved for %s", r.Origin, r.Name, reg.tempRules())
		}
		if r.Name != "" {
			if names[r.Name] {
				return fmt.Errorf("two rules are named %q, in %s and in %s; rule names must be unique", r.Name, origins[r.Name], r.Origin)
			}
			names[r.Name] = true
			origins[r.Name] = r.Origin
		}
	}
	for _, r := range c.Rules {
		if r.Name == "" {
			// Rule state is persisted and carried over by name, so an
			// unnamed rule is named after its content rather than its
			// position: reordering rules must not swap their state.
			base := "rule-" + contentHash(r, reg)
			r.Name = base
			for i := 2; names[r.Name]; i++ {
				r.Name = fmt.Sprintf("%s-%d", base, i)
			}
			names[r.Name] = true
		}
		if err := c.checkSets(append(append([]Action{}, r.Enter...), r.Exit...)); err != nil {
			return fmt.Errorf("rule %s: %w", r.Name, err)
		}
		if r.On != "" {
			f, ok := c.Facts[r.On]
			switch {
			case !ok:
				return fmt.Errorf("rule %s: on: no fact named %s", r.Name, r.On)
			case !f.Event:
				return fmt.Errorf("rule %s: on: %s is not an event fact (give it event = true)", r.Name, r.On)
			}
		}
	}
	for _, name := range c.FactOrder {
		for i, tr := range c.Facts[name].Transitions {
			if err := c.checkSets(tr.Do); err != nil {
				return fmt.Errorf("fact %s: %s: %w", name, tr.Label(i), err)
			}
		}
	}
	return c.checkExports(names, reg)
}

// checkSets checks that set actions write state facts with allowed values.
func (c *Config) checkSets(actions []Action) error {
	for _, a := range actions {
		for _, fact := range sortedKeys(a.Set) {
			v := a.Set[fact]
			f, ok := c.Facts[fact]
			if !ok {
				return fmt.Errorf("set: no fact named %s", fact)
			}
			if cv, err := value.Coerce(v, f.Type); err == nil {
				v = cv
			}
			if err := f.CheckState(v); err != nil {
				return fmt.Errorf("set: %w", err)
			}
		}
	}
	return nil
}

func contentHash(r *Rule, reg *Registry) string {
	// Outputs go through hashJSON so a value JSON cannot encode (a NaN)
	// still tells rules apart.
	b, _ := json.Marshal(struct {
		While   string
		On      string `json:",omitempty"`
		Hold    string `json:",omitempty"`
		Outputs json.RawMessage
		Enter   []json.RawMessage
		Exit    []json.RawMessage
	}{r.While, r.On, r.Hold, hashJSON(r.Outputs), hashActions(r.Enter, reg), hashActions(r.Exit, reg)})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:4])
}

// helpers

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func stringList(v any) ([]string, error) {
	switch x := v.(type) {
	case string:
		return []string{x}, nil
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("expected a list of strings")
			}
			out = append(out, s)
		}
		return out, nil
	case []string:
		return x, nil
	}
	return nil, fmt.Errorf("expected a string or a list of strings")
}

// StringList accepts a string or a list of strings, for parsers of
// registered kinds and outputs.
func StringList(v any) ([]string, error) { return stringList(v) }

// Fields copies string fields out of a table, rejecting unknown keys and
// requiring the keys in required, for parsers of registered kinds.
func Fields(t map[string]any, dst map[string]*string, required ...string) error {
	return fields(t, dst, required...)
}

// Duration parses a config duration, which always needs a unit ("30s").
func Duration(v any) (time.Duration, error) { return durationValue(v) }

// ExpandHome replaces a leading ~ in a path with the home directory.
func ExpandHome(p string) string { return expandHome(p) }

// fields copies string fields out of a table, rejecting unknown keys.
func fields(t map[string]any, dst map[string]*string, required ...string) error {
	for _, k := range sortedKeys(t) {
		p, ok := dst[k]
		if !ok {
			return fmt.Errorf("unknown key %q", k)
		}
		s, ok := t[k].(string)
		if !ok {
			return fmt.Errorf("%s must be a string", k)
		}
		*p = s
	}
	for _, k := range required {
		p, ok := dst[k]
		if !ok {
			// A bug in the caller, not in the config.
			return fmt.Errorf("required key %q has no destination", k)
		}
		if *p == "" {
			return fmt.Errorf("%s is required", k)
		}
	}
	return nil
}

func durationValue(v any) (time.Duration, error) {
	s, ok := v.(string)
	if !ok {
		return 0, fmt.Errorf("expected a duration string like \"30s\" or \"5m\"")
	}
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q (use a unit, like \"30s\", \"5m\" or \"1h\")", s)
	}
	return d, nil
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p[1:])
	}
	return p
}
