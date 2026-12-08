// Package whilsttest plays fact changes against a compiled config on a
// virtual clock, so rules that depend on time (since(), linger, timed
// transitions of state machines) can be checked in seconds instead of by
// waiting.
//
// A Sim drives an engine directly, with no goroutines and no sources: the
// goroutine that uses the Sim is the engine goroutine. Values are set by
// hand, and Advance evaluates at every moment the engine would have woken up
// on its own. The outputs given to New must be safe to run in a test: they
// are reconciled like real ones, and Held reads their Status.
//
// Scenario files describe the same as TOML, for an application's test
// command; see ParseScenario.
package whilsttest

import (
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/plugin"
	"github.com/PeterSR/whilst/value"
)

// maxWakes bounds the evaluations of one Advance, so a config that ticks
// cannot make a long Advance run forever.
const maxWakes = 100000

// Action is one action a rule (or a state machine transition) ran.
type Action struct {
	Rule  string
	Event string // enter, exit or transition
	Kind  string // the action's kind, such as notify
}

func (a Action) String() string { return a.Rule + ":" + a.Event + ":" + a.Kind }

// Sim runs a compiled config on a virtual clock.
type Sim struct {
	e       *engine.Engine
	comp    *engine.Compiled
	outputs []plugin.Output
	now     time.Time
	ran     []Action
}

type recorder struct{ s *Sim }

func (r recorder) Run(rule, event string, acts []config.Action) {
	for _, a := range acts {
		r.s.ran = append(r.s.ran, Action{Rule: rule, Event: event, Kind: a.Kind()})
	}
}

// New starts a simulation at start. Nothing is evaluated until the first
// Set, Apply or Advance.
func New(comp *engine.Compiled, outputs []plugin.Output, start time.Time) *Sim {
	s := &Sim{comp: comp, outputs: outputs, now: start}
	s.e = engine.New(comp, engine.Deps{
		NewSource: func(*config.Fact) (plugin.Source, error) { return nil, nil },
		Outputs:   outputs,
		Actions:   recorder{s},
	})
	return s
}

// Engine returns the engine, for checks the Sim does not offer.
func (s *Sim) Engine() *engine.Engine { return s.e }

// Now is the virtual time.
func (s *Sim) Now() time.Time { return s.now }

// Set gives facts new values at the current time, as their sources would,
// and evaluates once, so the values are seen together. Every fact but expr
// facts can be set, including state facts and state machines. An import set
// this way has no change time (since() is never); use Apply with Changed.
func (s *Sim) Set(values map[string]any) error { return s.Change(values, nil) }

// Fail reports a read error for each named fact at the current time, and
// evaluates once.
func (s *Sim) Fail(facts ...string) error { return s.Change(nil, facts) }

// Change applies read errors for the facts in fail and new values, then
// evaluates once.
func (s *Sim) Change(values map[string]any, fail []string) error {
	return s.change(values, fail, nil)
}

func (s *Sim) change(values map[string]any, fail []string, extra []plugin.Update) error {
	updates := make([]plugin.Update, 0, len(values)+len(fail)+len(extra))
	for _, n := range fail {
		updates = append(updates, plugin.Update{Fact: n, Err: fmt.Errorf("read failed (scenario)")})
	}
	for _, n := range sortedKeys(values) {
		updates = append(updates, plugin.Update{Fact: n, Value: values[n]})
	}
	return s.Apply(append(updates, extra...)...)
}

// Apply feeds source updates at the current virtual time and evaluates once.
// For an import, set Changed to the exporter's time, Provisional for a
// guess, Snapshot to record an event without an occurrence, or Gone to simulate loss of availability.
func (s *Sim) Apply(updates ...plugin.Update) error {
	for _, u := range updates {
		if err := s.check(u.Fact); err != nil {
			return err
		}
		if u.Err == nil && u.Gone == "" {
			if err := s.checkValue(u.Fact, u.Value); err != nil {
				return err
			}
		}
	}
	for _, u := range updates {
		s.e.Apply(u, s.now)
	}
	s.e.Evaluate(s.now)
	return nil
}

func (s *Sim) check(name string) error {
	d, ok := s.comp.Facts[name]
	switch {
	case !ok:
		return fmt.Errorf("no fact named %s", name)
	case d.Kind == config.SrcExpr:
		return fmt.Errorf("%s is an expr fact; set the facts it reads instead", name)
	}
	return nil
}

// checkValue checks a value for a state fact or a state machine, which have
// no source to check it.
func (s *Sim) checkValue(name string, v any) error {
	d := s.comp.Facts[name]
	switch d.Kind {
	case config.SrcState:
		cv, err := value.Coerce(value.Normalize(v), d.Type)
		if err == nil {
			err = d.CheckState(cv)
		}
		return err
	case config.SrcStateMachine:
		if st, ok := v.(string); !ok || !slices.Contains(d.States, st) {
			return fmt.Errorf("%s must be one of %v", name, d.States)
		}
	}
	return nil
}

// Advance moves the clock forward by d, evaluating at every wake-up the
// engine schedules on the way (a since() threshold, the end of a linger, a
// tick) and at the end.
func (s *Sim) Advance(d time.Duration) error {
	if d < 0 {
		return fmt.Errorf("cannot go back in time")
	}
	end := s.now.Add(d)
	for i := 0; ; i++ {
		if i >= maxWakes {
			return fmt.Errorf("more than %d wake-ups before %s", maxWakes, end)
		}
		next := s.e.Snapshot().NextWake
		if next.IsZero() || next.After(end) {
			break
		}
		if next.After(s.now) {
			s.now = next
		}
		s.e.Evaluate(s.now)
	}
	s.now = end
	s.e.Evaluate(s.now)
	return nil
}

// AdvanceTo moves the clock to t like Advance, but evaluates at t only when
// a wake-up falls there: the caller evaluates next, after applying changes.
func (s *Sim) AdvanceTo(t time.Time) error {
	if t.Before(s.now) {
		return fmt.Errorf("cannot go back in time")
	}
	for i := 0; ; i++ {
		if i >= maxWakes {
			return fmt.Errorf("more than %d wake-ups before %s", maxWakes, t)
		}
		next := s.e.Snapshot().NextWake
		if next.IsZero() || next.After(t) {
			break
		}
		if next.After(s.now) {
			s.now = next
		}
		s.e.Evaluate(s.now)
	}
	s.now = t
	return nil
}

// Status is the engine's status at the current time.
func (s *Sim) Status() engine.Status { return s.e.Snapshot() }

// Matched lists the rules that match, sorted.
func (s *Sim) Matched() []string {
	var out []string
	for _, r := range s.e.Snapshot().Rules {
		if r.Matched {
			out = append(out, r.Name)
		}
	}
	sort.Strings(out)
	return out
}

// Held lists the keys of the items an output holds, sorted, as its Status
// reports them.
func (s *Sim) Held(output string) ([]string, error) {
	for _, o := range s.outputs {
		if o.Name() != output {
			continue
		}
		out := []string{}
		for _, it := range o.Status() {
			if it.Held {
				out = append(out, it.Key)
			}
		}
		sort.Strings(out)
		return out, nil
	}
	return nil, fmt.Errorf("no output named %s", output)
}

// Actions returns the actions run since the last call, in order. set
// actions are applied by the engine itself and are not listed; check the
// state facts they write instead.
func (s *Sim) Actions() []Action {
	out := slices.Clone(s.ran)
	s.ran = s.ran[:0]
	return out
}

// Value returns a fact's value, and whether it has one.
func (s *Sim) Value(fact string) (any, bool) {
	for _, f := range s.e.Snapshot().Facts {
		if f.Name == fact {
			return f.Value, f.HasValue
		}
	}
	return nil, false
}
