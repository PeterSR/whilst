package engine

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/expr"
	"github.com/PeterSR/whilst/plugin"
)

// Compiled is a config turned into programs, ready to run.
type Compiled struct {
	Config *config.Config
	Env    *expr.Env
	Facts  map[string]*FactDef
	// ExprOrder lists the facts computed from other facts, expr facts and
	// state machines, so that every one comes after those it reads.
	ExprOrder []string
	Rules     []*RuleDef
	Warnings  []string
}

// FactDef is a fact's config plus its compiled expressions.
type FactDef struct {
	*config.Fact
	Prog      *expr.Program // expr facts
	TransProg *expr.Program // transform
	// Trans are a state machine's transitions, in file order.
	Trans []*TransDef
	// Deps lists the facts an expr fact or a state machine reads (for a
	// machine, in any transition's when), not counting itself.
	Deps []string
}

// TransDef is a state machine transition with its compiled condition.
type TransDef struct {
	*config.Transition
	When *expr.Program // nil without when
	// Inputs holds every fact the condition depends on (see
	// RuleDef.Inputs).
	Inputs map[string]bool
	// ID identifies the transition in events (see config.Transition.ID).
	ID string
}

// leaves reports whether the transition can be taken from state.
func (t *TransDef) leaves(state string) bool {
	if t.From == nil {
		return state != t.To
	}
	return slices.Contains(t.From, state)
}

// RuleDef is a rule's config plus its compiled condition and parsed outputs.
type RuleDef struct {
	Name   string
	Origin string
	// On names the event fact of a rule that runs once per occurrence.
	On       string
	Priority int
	Linger   time.Duration
	While    *expr.Program
	Hold     *expr.Program
	Outputs  map[string]any
	Enter    []config.Action
	Exit     []config.Action
	// Inputs holds every fact the rule depends on: those its conditions
	// read, and through expr facts and state machines, those they read.
	Inputs map[string]bool
	// Metadata holds the rule's doc, annotations and labels, which
	// evaluation never reads.
	config.Metadata
}

// Compile type-checks every expression in cfg and parses rule outputs. Each
// output must have a unique Name that is not a key rules use themselves
// (see config.IsRuleKey). Compile reads only its arguments, so it may run on
// any goroutine; it calls Output.Parse.
func Compile(cfg *config.Config, outputs []plugin.Output) (*Compiled, error) {
	types := map[string]string{}
	for name, f := range cfg.Facts {
		types[name] = f.Type
	}
	env, err := expr.NewEnv(types)
	if err != nil {
		return nil, err
	}
	c := &Compiled{Config: cfg, Env: env, Facts: map[string]*FactDef{}}
	var tenv *expr.Env
	for _, name := range cfg.FactOrder {
		f := cfg.Facts[name]
		d := &FactDef{Fact: f}
		if f.Kind == config.SrcExpr {
			if d.Prog, err = env.Compile(f.Expr, f.Type == "bool"); err != nil {
				return nil, fmt.Errorf("%sfact %s: expr: %w", at(f.Origin), name, err)
			}
			if d.Prog.Ticks {
				c.Warnings = append(c.Warnings, fmt.Sprintf("fact %s depends on the clock in a way whilst cannot schedule exactly; it is re-evaluated every %s", name, cfg.Tick))
			}
			// An expr fact reading itself is a cycle, which exprOrder
			// reports.
			d.Deps = slices.Clone(d.Prog.Facts)
		}
		for i, tr := range f.Transitions {
			td := &TransDef{Transition: tr, ID: tr.ID(i)}
			if tr.When != "" {
				if td.When, err = env.Compile(tr.When, true); err != nil {
					return nil, fmt.Errorf("%sfact %s: %s: when: %w", at(f.Origin), name, tr.Label(i), err)
				}
				if td.When.Ticks {
					c.Warnings = append(c.Warnings, fmt.Sprintf("fact %s: %s depends on the clock in a way whilst cannot schedule exactly; it is re-evaluated every %s", name, tr.Label(i), cfg.Tick))
				}
				for _, n := range td.When.Facts {
					if n != name && !slices.Contains(d.Deps, n) {
						d.Deps = append(d.Deps, n)
					}
				}
			}
			d.Trans = append(d.Trans, td)
		}
		sort.Strings(d.Deps)
		if f.Transform != "" {
			if tenv == nil {
				if tenv, err = expr.NewTransformEnv(); err != nil {
					return nil, err
				}
			}
			if d.TransProg, err = tenv.Compile(f.Transform, false); err != nil {
				return nil, fmt.Errorf("%sfact %s: transform: %w", at(f.Origin), name, err)
			}
		}
		c.Facts[name] = d
	}
	if c.ExprOrder, err = exprOrder(c.Facts, cfg.FactOrder); err != nil {
		return nil, err
	}
	for _, d := range c.Facts {
		for _, tr := range d.Trans {
			tr.Inputs = c.inputs(tr.When)
		}
	}

	byName := map[string]plugin.Output{}
	var outNames []string
	for _, o := range outputs {
		n := o.Name()
		switch {
		case n == "":
			return nil, fmt.Errorf("an output has no name")
		case strings.Contains(n, ":"):
			return nil, fmt.Errorf("output name %q contains a colon (the event log names an item OUTPUT:KEY, so the name must not)", n)
		case config.IsRuleKey(n):
			return nil, fmt.Errorf("output %q has the name of a rule key", n)
		case byName[n] != nil:
			return nil, fmt.Errorf("two outputs are named %q", n)
		}
		byName[n] = o
		outNames = append(outNames, n)
	}
	for _, r := range cfg.Rules {
		d, err := compileRule(env, r.Name, r.While, r.Outputs, byName, outNames)
		if err != nil {
			return nil, fmt.Errorf("%srule %s: %w", at(r.Origin), r.Name, err)
		}
		if r.Hold != "" {
			if d.Hold, err = env.Compile(r.Hold, true); err != nil {
				return nil, fmt.Errorf("%srule %s: hold: %w", at(r.Origin), r.Name, err)
			}
		}
		d.Origin = r.Origin
		d.Metadata = r.Metadata
		d.On = r.On
		d.Enter, d.Exit, d.Linger = r.Enter, r.Exit, r.Linger
		d.Inputs = c.inputs(d.While, d.Hold)
		if d.On != "" {
			d.Inputs[d.On] = true
		}
		if r.HasPriority {
			d.Priority = r.Priority
		}
		if d.While.Ticks || (d.Hold != nil && d.Hold.Ticks) {
			c.Warnings = append(c.Warnings, fmt.Sprintf("rule %s depends on the clock in a way whilst cannot schedule exactly; it is re-evaluated every %s", r.Name, cfg.Tick))
		}
		if len(d.Outputs) == 0 && len(d.Enter) == 0 && len(d.Exit) == 0 {
			c.Warnings = append(c.Warnings, fmt.Sprintf("rule %s has no outputs and no actions", r.Name))
		}
		c.Rules = append(c.Rules, d)
	}
	if err := c.checkExportDependencies(); err != nil {
		return nil, err
	}
	c.Warnings = append(c.Warnings, eventWarnings(c)...)
	// Higher priority first; file order breaks ties.
	sort.SliceStable(c.Rules, func(i, j int) bool { return c.Rules[i].Priority > c.Rules[j].Priority })
	return c, nil
}

func compileRule(env *expr.Env, name, while string, raw map[string]any, byName map[string]plugin.Output, outNames []string) (*RuleDef, error) {
	d := &RuleDef{Name: name, Outputs: map[string]any{}}
	var err error
	if strings.TrimSpace(while) == "" {
		while = "true" // a rule with on and no while
	}
	if d.While, err = env.Compile(while, true); err != nil {
		return nil, fmt.Errorf("while: %w", err)
	}
	for k, v := range raw {
		o, ok := byName[k]
		if !ok {
			return nil, fmt.Errorf("unknown key %q (outputs are: %s; other keys are %s)", k, strings.Join(outNames, ", "), strings.Join(config.RuleKeys(), ", "))
		}
		claim, err := o.Parse(v)
		if err != nil {
			return nil, err
		}
		d.Outputs[k] = claim
	}
	return d, nil
}

// inputs returns every fact the programs depend on, directly or through
// expr facts and state machines.
func (c *Compiled) inputs(progs ...*expr.Program) map[string]bool {
	out := map[string]bool{}
	var add func(name string)
	add = func(name string) {
		if out[name] {
			return
		}
		out[name] = true
		if d, ok := c.Facts[name]; ok {
			for _, dep := range d.Deps {
				add(dep)
			}
		}
	}
	for _, p := range progs {
		if p == nil {
			continue
		}
		for _, n := range p.Facts {
			add(n)
		}
	}
	return out
}

// derived reports whether a fact is computed from other facts.
func (d *FactDef) derived() bool {
	return d.Kind == config.SrcExpr || d.Kind == config.SrcStateMachine
}

func exprOrder(facts map[string]*FactDef, declared []string) ([]string, error) {
	const (
		unvisited = iota
		visiting
		done
	)
	state := map[string]int{}
	var order []string
	var visit func(name string, path []string) error
	visit = func(name string, path []string) error {
		switch state[name] {
		case done:
			return nil
		case visiting:
			return fmt.Errorf("facts depend on each other in a cycle: %s", strings.Join(append(path, name), " -> "))
		}
		state[name] = visiting
		for _, dep := range facts[name].Deps {
			if d, ok := facts[dep]; ok && d.derived() {
				if err := visit(dep, append(path, name)); err != nil {
					return err
				}
			}
		}
		state[name] = done
		order = append(order, name)
		return nil
	}
	for _, name := range declared {
		if facts[name].derived() {
			if err := visit(name, nil); err != nil {
				return nil, err
			}
		}
	}
	return order, nil
}

// eventWarnings warns about event facts read as values: an event's value
// stays what its last occurrence carried, so a condition on it holds long
// after the event. since() and on are the ways to react to occurrences.
func eventWarnings(c *Compiled) []string {
	var out []string
	check := func(where string, p *expr.Program) {
		if p == nil {
			return
		}
		for _, n := range p.Values {
			if d, ok := c.Facts[n]; ok && d.Event {
				out = append(out, fmt.Sprintf("%s reads the value of event fact %s, which stays what its last occurrence carried; use since('%s') or a rule with on = %q to react to occurrences", where, n, n, n))
			}
		}
	}
	for _, name := range c.Config.FactOrder {
		d := c.Facts[name]
		check("fact "+name, d.Prog)
		for i, tr := range d.Trans {
			check(fmt.Sprintf("fact %s: %s", name, tr.Label(i)), tr.When)
		}
	}
	for _, r := range c.Rules {
		if r.On == "" {
			check("rule "+r.Name, r.While)
			check("rule "+r.Name, r.Hold)
		}
	}
	return out
}

// at prefixes a message with where its subject was declared, when known.
func at(origin string) string {
	if origin == "" {
		return ""
	}
	return origin + ": "
}
