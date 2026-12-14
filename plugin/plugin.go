// Package plugin defines how an application connects the engine to the
// world: sources that read facts, outputs that rules keep true while they
// match, a runner for enter and exit actions, and lifetimes that tie
// temporary rules to whoever asked for them.
//
// The engine knows nothing about where values come from or how outputs are
// applied. The application provides these, together with the fact and action
// kinds it registers in a config.Registry.
//
// # Threading
//
// The engine owns its state on one goroutine, the one that runs
// engine.Engine.Run (the engine goroutine). Each method below says which
// goroutine calls it. A method called on the engine goroutine must not block
// for long, since nothing else is evaluated meanwhile, and must not call
// engine.Engine.Do, which would deadlock. Source.Start runs on a goroutine
// of its own. Output.Parse may run on another goroutine at the same time as
// the other Output methods (a config is compiled off the engine goroutine
// before a reload), so it should only validate its input.
package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/PeterSR/whilst/config"
)

// Update carries a raw value, an error reading it, or a loss of availability.
type Update struct {
	Fact  string
	Value any
	Err   error
	// Seq orders updates from one source: the engine drops an update with a
	// lower Seq than one it already applied. Zero means unordered.
	Seq int64
	// Changed supplies the value's change time, including on a first reading.
	// For an import fact without a transform it is exactly the change time
	// at the exporter, and zero means the value has never been seen to
	// change (since() is then never); with a transform, it is adopted only
	// when the transformed value changes. For other facts zero uses the engine's local timing rules, and
	// an occurrence of an event fact with no change time happens at the
	// time of arrival.
	Changed time.Time
	// Provisional keeps this value as a guess. An equal confirmed reading
	// clears the guess without counting as a value change.
	Provisional bool
	// Snapshot says the value comes from a snapshot of the exporter's state,
	// not a new arrival. For an event fact it records the value and change
	// time without counting an occurrence (no on rules fire and there is no
	// occurrence cause); a zero Changed replaces the change time only for an
	// import. For other facts it has no effect.
	Snapshot bool
	// Gone clears the fact's value and supplies the reason shown in status.
	// It takes precedence over Err, which alone leaves the value in place.
	Gone string
}

// Source produces updates for one fact.
type Source interface {
	// Start begins watching. The engine calls it on a goroutine of its own
	// for each source, so it may block briefly (on a call that subscribes,
	// say), but it should return as soon as watching is set up: the first
	// read happens in the background and is reported through emit. Values
	// should already be in the normal form of package value (the engine
	// normalises them again, but knows only plain Go types).
	//
	// emit may be called from any goroutine, at any time, also after ctx
	// is done: updates from a source that was replaced, or that arrive
	// after the engine stopped, are dropped. emit can block while the
	// engine's queue is full, so a source must not call it from Refresh
	// or Describe (which run on the engine goroutine); call it from a
	// goroutine of the source's own.
	Start(ctx context.Context, emit func(Update)) error
	// Refresh re-reads the value in the background, if the source can. It
	// is called on the engine goroutine, so it must not block.
	Refresh()
	// Describe is a short human description, shown in status. It is
	// called on the engine goroutine.
	Describe() string
}

// permanent marks a Start error that retrying cannot fix.
type permanent struct {
	err    error
	reason string
}

func (p *permanent) Error() string { return p.err.Error() }
func (p *permanent) Unwrap() error { return p.err }

// Permanent wraps an error from Source.Start that retrying will not fix. The
// engine then logs reason and stops retrying that source.
func Permanent(err error, reason string) error {
	if err == nil {
		return nil
	}
	return &permanent{err: err, reason: reason}
}

// IsPermanent reports whether err was wrapped with Permanent, and why.
func IsPermanent(err error) (reason string, ok bool) {
	var p *permanent
	if errors.As(err, &p) {
		return p.reason, true
	}
	return "", false
}

// Want is one matching rule's claim on an output.
type Want struct {
	Rule  string
	Claim any // as returned by Parse
}

// Item is one thing an output manages, for status.
type Item struct {
	Key      string   `json:"key"`
	Held     bool     `json:"held"`
	WantedBy []string `json:"wanted_by,omitempty"`
	Note     string   `json:"note,omitempty"`
	Err      string   `json:"error,omitempty"`
}

// Output is one output type, named by the rule key that configures it.
type Output interface {
	// Name is the rule key, such as "lock". It must be unique among the
	// outputs, must not be a key that rules use themselves (see
	// config.RuleKeys) and must not contain a colon, because the event log
	// names an item OUTPUT:KEY. engine.Compile rejects such names among the
	// outputs it is given. It may be called from any goroutine.
	Name() string
	// Parse validates a rule's value for this output. It is called on the
	// goroutine that runs engine.Compile, on the goroutine that calls
	// Engine.Restore when temporary rules are restored, and on the engine
	// goroutine when one is added or recompiled, possibly while other
	// methods run: it should only
	// validate and build the claim, not touch the output's state.
	Parse(raw any) (any, error)
	// Reconcile makes the held state match the union of wants. It is called
	// on the engine goroutine after every evaluation, so it must be cheap
	// when nothing changed and must not block for long. An error means some
	// part could not be applied; it is retried later.
	Reconcile(wants []Want) error
	// Status lists the managed items. It is called on the engine goroutine,
	// and after every evaluation when the engine reports events (see
	// engine.Deps.OnEvent), so it must be cheap and must not block. The engine
	// does not keep the returned slices.
	Status() []Item
	// Save returns state to persist across restarts; it is called on the
	// engine goroutine. Load restores it; it is called by
	// engine.Engine.Restore, before Run, and only when the state was saved
	// in the same boot (see engine.Deps.BootID).
	Save() json.RawMessage
	Load(json.RawMessage) error
	// Close releases what can be released on shutdown. It is called on the
	// engine goroutine as Run returns.
	Close()
}

// Runner runs the enter and exit actions of rules (all but set actions,
// which the engine applies itself). Run is called on the engine goroutine
// and must not block it.
type Runner interface {
	// Run queues one rule's enter or exit actions. Actions run in the order
	// they are listed, and batches run in the order they were queued, so a
	// rule's exit actions finish before the next rule's enter actions start.
	Run(rule, event string, actions []config.Action)
}

// CauseRunner is a Runner that also wants to know why the actions run. When
// the Runner given to the engine implements it, the engine calls RunCause
// instead of Run, with the same threading rules.
type CauseRunner interface {
	Runner
	// RunCause is Run with the causes of the change that led to the
	// actions (see Cause); cause may be empty when none is known.
	RunCause(rule, event string, actions []config.Action, cause []Cause)
}

// Cause is one reason a rule started or stopped matching, or a state
// machine took a transition: a fact that changed, or something else, such
// as time passing, described by Reason.
type Cause struct {
	// Fact names the fact that changed; empty for a cause that is not a
	// fact change.
	Fact string `json:"fact,omitempty"`
	// From and To are the old and new values, formatted for people (see
	// value.Format). From is empty when the fact had no value before (its
	// first reading).
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	// Event is set for an occurrence of an event fact, which counts even
	// when its value is the same as before.
	Event bool `json:"event,omitempty"`
	// By says what changed the fact when it was not its source:
	// "transition" for a state machine's own move, "rule NAME" for a set
	// action of a rule, "transition FACT:FROM->TO" for a set action of a
	// transition.
	By string `json:"by,omitempty"`
	// Reason describes a cause that is not a fact change, such as
	// "since('ac') passed 30m0s" or "linger of 1m0s ended".
	Reason string `json:"reason,omitempty"`
}

// String describes the cause in one line, such as "ac: true -> false".
func (c Cause) String() string {
	if c.Fact == "" {
		return c.Reason
	}
	var s string
	switch {
	case c.Event:
		s = c.Fact + " occurred: " + c.To
	case c.From == "":
		s = c.Fact + " read: " + c.To
	default:
		s = c.Fact + ": " + c.From + " -> " + c.To
	}
	if c.By != "" {
		s += " (by " + c.By + ")"
	}
	if c.Reason != "" {
		s += " (" + c.Reason + ")"
	}
	return s
}

// Lifetimes ties temporary rules to the life of whoever asked for them, such
// as a client process that wants something held only while it runs. A holder
// is an id the application understands and passes to engine.Engine.Ensure
// as the sender, such as a connection or process id. Watch and Alive are
// called on the engine goroutine.
type Lifetimes interface {
	// Watch calls gone, from any goroutine, once holder has gone away. The
	// returned function stops watching.
	Watch(holder string, gone func()) (stop func(), err error)
	// Alive reports whether holder is still there.
	Alive(holder string) bool
}
