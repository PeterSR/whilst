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
//
// After every evaluation the Sim projects the engine's levels, as Run does
// at the end of each loop iteration, and checks that the levels rebuilt from
// the events reported so far equal the engine's Levels. A mismatch is a bug
// in the engine and is returned as an error by the call that found it.
//
// A change of a health level's text that the engine holds back for a minute
// (see engine.Event) is released by the Sim at the first evaluation after it
// is due; unlike Run, the Sim does not wake for it.
package whilsttest

import (
	"fmt"
	"reflect"
	"slices"
	"sort"
	"time"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/internal/enginehook"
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
	events  []engine.Event
	// rebuilt holds the levels rebuilt from the baseline and every level
	// event since.
	rebuilt map[levelKey]engine.Level
}

type levelKey struct{ kind, name, id string }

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
		OnEvent:   s.record,
	})
	// The baseline, as Run takes it when it starts.
	enginehook.Project(s.e, start)
	s.rebuilt = map[levelKey]engine.Level{}
	for _, l := range s.e.Levels() {
		s.rebuilt[levelKey{l.Kind, l.Name, l.ID}] = l
	}
	return s
}

func (s *Sim) record(ev engine.Event) {
	s.events = append(s.events, ev)
	if !engine.LevelKind(ev.Kind) {
		return
	}
	k := levelKey{ev.Kind, ev.Name, ev.ID}
	if removed, _ := ev.Detail["removed"].(bool); removed {
		delete(s.rebuilt, k)
		return
	}
	l, ok := s.rebuilt[k]
	if !ok || l.State != ev.State {
		l.Since = ev.At
	}
	l.Kind, l.Name, l.ID, l.State, l.Detail = ev.Kind, ev.Name, ev.ID, ev.State, ev.Detail
	s.rebuilt[k] = l
}

// project ends an iteration as Run does: the engine reports the levels that
// changed, and the levels rebuilt from the events must match its own.
func (s *Sim) project() error {
	enginehook.Project(s.e, s.now)
	levels := s.e.Levels()
	if len(levels) != len(s.rebuilt) {
		return fmt.Errorf("at %s: %d levels rebuilt from events, the engine has %d", s.now, len(s.rebuilt), len(levels))
	}
	for _, l := range levels {
		r, ok := s.rebuilt[levelKey{l.Kind, l.Name, l.ID}]
		if !ok || r.State != l.State || !r.Since.Equal(l.Since) || !reflect.DeepEqual(r.Detail, l.Detail) {
			return fmt.Errorf("at %s: level %s:%s#%s rebuilt from events as %+v, the engine has %+v", s.now, l.Kind, l.Name, l.ID, r, l)
		}
	}
	return nil
}

// evaluate evaluates at the current time and projects.
func (s *Sim) evaluate() error {
	s.e.Evaluate(s.now)
	return s.project()
}

// Events returns the events the engine reported since the last call, in
// order.
func (s *Sim) Events() []engine.Event {
	out := slices.Clone(s.events)
	s.events = s.events[:0]
	return out
}

// Levels returns the engine's levels as of the last evaluation.
func (s *Sim) Levels() []engine.Level { return s.e.Levels() }

// Reload switches to another compiled config, as a reload of the
// application does, and evaluates.
func (s *Sim) Reload(comp *engine.Compiled) error {
	s.e.Reload(comp)
	s.comp = comp
	return s.evaluate()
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
	return s.evaluate()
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
		if err := s.evaluate(); err != nil {
			return err
		}
	}
	s.now = end
	return s.evaluate()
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
		if err := s.evaluate(); err != nil {
			return err
		}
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
