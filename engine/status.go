package engine

import (
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/plugin"
)

// Status is a snapshot of the engine: every fact, rule and output and why it
// is in its state. Its JSON form is meant to be shown to users or sent to
// clients.
type Status struct {
	Config      string         `json:"config"`
	ConfigError string         `json:"config_error,omitempty"`
	Started     time.Time      `json:"started"`
	Now         time.Time      `json:"now"`
	NextWake    time.Time      `json:"next_wake,omitzero"`
	Settled     bool           `json:"settled"`
	Facts       []FactStatus   `json:"facts"`
	Rules       []RuleStatus   `json:"rules"`
	Outputs     []OutputStatus `json:"outputs"`
	Warnings    []string       `json:"warnings,omitempty"`
}

// FactStatus describes one fact.
type FactStatus struct {
	Name        string    `json:"name"`
	Origin      string    `json:"origin,omitempty"`
	Kind        string    `json:"kind"`
	Source      string    `json:"source,omitempty"`
	Value       any       `json:"value"`
	HasValue    bool      `json:"has_value"`
	Provisional bool      `json:"provisional,omitempty"`
	Changed     time.Time `json:"changed,omitzero"`
	Updated     time.Time `json:"updated,omitzero"`
	Error       string    `json:"error,omitempty"`
	Pending     any       `json:"pending,omitempty"`
	PendingDue  time.Time `json:"pending_due,omitzero"`
	// Event is set for an event fact; Changed is then its last occurrence.
	Event bool `json:"event,omitempty"`
	// Transitions are a state machine's transitions.
	Transitions []TransitionStatus `json:"transitions,omitempty"`
	// Doc is the doc annotation; Annotations and Labels are the rest of
	// its metadata (see config.Metadata). Evaluation reads none of them.
	Doc         string            `json:"doc,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

// TransitionStatus describes one transition of a state machine.
type TransitionStatus struct {
	// Name is the transition's optional name, which is also its id in
	// events (see Event).
	Name string `json:"name,omitempty"`
	// From lists the states it leaves; empty means any other state.
	From  []string `json:"from,omitempty"`
	To    string   `json:"to"`
	When  string   `json:"when,omitempty"`
	After string   `json:"after,omitempty"`
	// Error says why its condition could not be evaluated last time.
	Error string `json:"error,omitempty"`
	// Doc is the doc annotation; Annotations and Labels are the rest of
	// its metadata (see config.Metadata). Evaluation reads none of them.
	Doc         string            `json:"doc,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

// RuleStatus describes one rule.
type RuleStatus struct {
	Name   string `json:"name"`
	Origin string `json:"origin,omitempty"`
	While  string `json:"while"`
	// On names the event fact of a rule that fires once per occurrence;
	// Fired is when it last ran its actions.
	On    string    `json:"on,omitempty"`
	Fired time.Time `json:"fired,omitzero"`
	Hold  string    `json:"hold,omitempty"`
	// Holding is set while the rule matches only through hold.
	Holding  bool           `json:"holding,omitempty"`
	Priority int            `json:"priority"`
	Matched  bool           `json:"matched"`
	Since    time.Time      `json:"since,omitzero"`
	Error    string         `json:"error,omitempty"`
	Facts    []string       `json:"facts,omitempty"`
	Outputs  map[string]any `json:"outputs,omitempty"`
	Enter    []string       `json:"enter,omitempty"`
	Exit     []string       `json:"exit,omitempty"`
	TempID   string         `json:"temp_id,omitempty"`
	Until    time.Time      `json:"until,omitzero"`
	// LingerUntil is set while the rule lingers after its condition
	// turned false.
	LingerUntil time.Time `json:"linger_until,omitzero"`
	Attached    bool      `json:"attached,omitempty"`
	// Cause says why the rule last started or stopped matching (for a
	// rule with on: why it last fired), when known.
	Cause []plugin.Cause `json:"cause,omitempty"`
	// Doc is the doc annotation; Annotations and Labels are the rest of
	// its metadata (see config.Metadata). Evaluation reads none of them.
	Doc         string            `json:"doc,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

// OutputStatus describes one output.
type OutputStatus struct {
	Output string        `json:"output"`
	Items  []plugin.Item `json:"items"`
}

// Snapshot builds a Status. It must run on the engine goroutine.
func (e *Engine) Snapshot() Status {
	s := Status{
		Config:      e.comp.Config.Path,
		ConfigError: e.configError,
		Started:     e.started,
		Now:         now(),
		NextWake:    e.nextWake,
		Settled:     e.settled,
		Warnings:    e.comp.Warnings,
	}
	names := make([]string, 0, len(e.facts))
	for n := range e.facts {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		f := e.facts[n]
		fs := FactStatus{
			Name: n, Origin: f.Def.Origin, Kind: f.Def.Kind, Value: f.Value, HasValue: f.Has, Provisional: f.Provisional,
			Changed: f.Changed, Updated: f.Updated, Error: f.Err,
		}
		if f.src != nil {
			fs.Source = f.src.Describe()
		} else if spec, ok := f.Def.Spec.(config.ImportSpec); ok {
			fs.Source = fmt.Sprintf("%s from %s", spec.Fact, spec.From)
		} else if f.Def.Expr != "" {
			fs.Source = f.Def.Expr
		}
		if f.pending != nil {
			fs.Pending, fs.PendingDue = f.pending.value, f.pending.due
		}
		fs.Event = f.Def.Event
		fs.Doc, fs.Annotations, fs.Labels = f.Def.Doc(), f.Def.Annotations, f.Def.Labels
		if f.Def.Kind == config.SrcStateMachine {
			fs.Source = fmt.Sprintf("state machine (%d transitions)", len(f.Def.Trans))
		}
		for i, tr := range f.Def.Trans {
			ts := TransitionStatus{Name: tr.Name, From: tr.From, To: tr.To, When: tr.Transition.When,
				Doc: tr.Doc(), Annotations: tr.Annotations, Labels: tr.Labels}
			if tr.After > 0 {
				ts.After = tr.After.String()
			}
			if i < len(f.transErr) {
				ts.Error = f.transErr[i]
			}
			fs.Transitions = append(fs.Transitions, ts)
		}
		s.Facts = append(s.Facts, fs)
	}
	for _, r := range e.allRules() {
		rs := RuleStatus{
			Name: r.Def.Name, Origin: r.Def.Origin, While: r.Def.While.Source, Priority: r.Def.Priority,
			Matched: r.Matched, Since: r.Since, Error: r.Err, Facts: r.Def.While.Facts,
			On: r.Def.On, Fired: r.Fired, Cause: r.Cause,
			Doc: r.Def.Doc(), Annotations: r.Def.Annotations, Labels: r.Def.Labels,
		}
		if r.Def.Hold != nil {
			rs.Hold = r.Def.Hold.Source
			rs.Holding = r.Holding
			rs.Facts = slices.Clone(rs.Facts)
			for _, f := range r.Def.Hold.Facts {
				if !slices.Contains(rs.Facts, f) {
					rs.Facts = append(rs.Facts, f)
				}
			}
		}
		if r.Err == "" {
			// While the condition cannot be evaluated, the rule keeps its
			// state and is not known to be lingering.
			rs.LingerUntil = r.lingerUntil()
		}
		if len(r.Def.Outputs) > 0 {
			rs.Outputs = r.Def.Outputs
		}
		for _, a := range r.Def.Enter {
			rs.Enter = append(rs.Enter, a.Kind())
		}
		for _, a := range r.Def.Exit {
			rs.Exit = append(rs.Exit, a.Kind())
		}
		if r.Temp != nil {
			rs.TempID, rs.Until, rs.Attached = r.Temp.ID, r.Temp.Until, r.Temp.Spec.Attach
		}
		s.Rules = append(s.Rules, rs)
	}
	for _, o := range e.outputs {
		s.Outputs = append(s.Outputs, OutputStatus{Output: o.Name(), Items: o.Status()})
	}
	return s
}
