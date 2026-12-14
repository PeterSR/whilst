// Package engine is the reconcile loop: it keeps fact values current,
// evaluates rules, runs enter/exit actions and makes outputs match what the
// matching rules want.
//
// # Threading
//
// All engine state is owned by the goroutine that calls Run: the engine
// goroutine. Everything else (sources, IPC handlers, signal handlers) talks
// to it through Do, which runs a function on the engine goroutine and waits
// for it.
//
// These methods may be called from any goroutine: Do, DoContext,
// StatusContext, Wake, Resumed and Batch (and the function Batch returns).
//
// These must run on the engine goroutine, so from any other goroutine wrap
// them in Do: Ensure, EnsureNow, Release, Snapshot, Exports, Levels, Reload,
// SetConfigError, RefreshAll, Apply and Evaluate. Restore runs before Run, on
// the goroutine that will call Run (or one that starts it). New, Compile and
// Outputs need no engine goroutine: Compile reads only its arguments, so a
// new config can be loaded and compiled anywhere and then applied with
// Do(func() { e.Reload(comp) }).
//
// Once Run has returned, Do runs nothing and returns false, and Wake,
// Resumed, Batch and the emit functions of sources drop what they are given.
//
// Plugin methods are called as follows (see package plugin):
//
//   - Source.Start: on a goroutine of its own, per source; Source.Refresh
//     and Source.Describe: on the engine goroutine. The emit function given
//     to Start may be called from any goroutine, at any time.
//   - Output.Parse: on the goroutine that calls Compile, on the goroutine
//     that calls Restore when temporary rules are restored, and on the
//     engine goroutine when a temporary rule is added or recompiled by a
//     reload. Output.Reconcile, Status, Save and Close: on the engine
//     goroutine; Output.Load: on the goroutine that calls Restore.
//   - Runner.Run: on the engine goroutine.
//   - Lifetimes.Watch and Alive: on the engine goroutine (from Ensure); the
//     gone callback may be called from any goroutine.
//   - Deps.NewSource, OnExport, OnOccurrence, OnRule and OnEvent: on the
//     engine goroutine.
package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/expr"
	"github.com/PeterSR/whilst/plugin"
	"github.com/PeterSR/whilst/value"
)

// Deps are the engine's connections to the outside world. The application
// provides them; tests replace them with fakes.
type Deps struct {
	// Lifetimes lets temporary rules end when their caller goes away; nil
	// when nothing can attach.
	Lifetimes plugin.Lifetimes
	// NewSource builds the source for a fact. It returns nil for facts
	// without one (expr and state facts).
	NewSource func(*config.Fact) (plugin.Source, error)
	Outputs   []plugin.Output
	Actions   plugin.Runner
	// OnExport receives the first evaluated snapshot and later changes.
	// Removed exports are reported with Has false. It runs on the engine
	// goroutine after evaluation and must not block or call Do.
	OnExport func([]Exported)
	// OnRule receives every change of a rule's matched state (true while
	// the rule holds or lingers, as in RuleStatus.Matched), including rules
	// added with Ensure, and one call per run of a rule with on (Fired set,
	// Matched false). A rule removed by Reload while it matched is reported
	// as no longer matching. A reload that keeps a rule's state, and
	// restoring state, report nothing. Calls come in the order the engine
	// applies the changes, after the state is updated, and At is the
	// engine's time. One evaluation can report a rule true and then false at
	// the same At, when a later pass after set actions flips it back. It
	// runs on the engine goroutine and must not block or call Do.
	OnRule func(RuleChange)
	// OnOccurrence receives each occurrence of an exported event fact.
	// It runs on the engine goroutine as the update is applied and must
	// not block or call Do.
	OnOccurrence func(Exported)
	// OnEvent receives every event (see Event): level changes found by
	// a projection, which Run calls at the end of each loop iteration, and edges
	// as they happen. Run reports engine.started after its first
	// projection, the baseline, and engine.stopping as it returns. OnRule
	// is unaffected. It runs on the engine goroutine and must not block or
	// call Do (or anything else that waits for the engine goroutine):
	// queue the event for another goroutine instead.
	OnEvent func(Event)
	// StatePath is where state is persisted; empty disables persistence.
	StatePath string
	// BootID identifies the current boot; see the state file. Values
	// remembered from another boot are only guesses, and rule and output
	// state (whether each rule matched, what outputs held) is restored only
	// within the same boot. An empty BootID never matches, so with it rule
	// and output state is never restored: after every restart rules start
	// fresh, run their enter actions again and outputs are not loaded.
	BootID string
}

// maxPasses bounds how often one evaluation may loop because set actions
// changed state facts, so a rule set that flips forever cannot hang whilst.
const maxPasses = 8

// retryAfter is how soon a failed output is retried.
const retryAfter = 30 * time.Second

// Engine is the running state.
type Engine struct {
	deps    Deps
	comp    *Compiled
	facts   map[string]*fact
	rules   []*rule // config rules, highest priority first
	temps   []*rule
	outputs []plugin.Output
	// Only config rules can be exported.
	exportRules map[string]*rule
	lastExports []Exported

	ch       chan func()
	stopped  chan struct{} // closed when Run returns
	stopOnce sync.Once
	dirty    bool
	settled  bool
	settleBy time.Time
	waiting  map[string]bool // facts whose source has not reported yet
	// batches holds the open batches (see Batch) by id, with when each
	// was opened; batchSeq numbers them.
	batches  map[int]time.Time
	batchSeq int

	srcCtx    context.Context
	srcCancel context.CancelFunc
	runCtx    context.Context

	started     time.Time
	gen         int // incremented whenever sources are restarted
	nextWake    time.Time
	outputErr   bool
	tempSeq     int
	lastSaved   []byte
	configError string

	// changes lists the fact changes since the last evaluation, and
	// reasons other things that happened (a reload, say), for causes.
	changes  []plugin.Cause
	reasons  []string
	lastEval time.Time
	// machineStuck is set when a state machine reached its limit of
	// transitions in one evaluation, so another evaluation is scheduled.
	machineStuck bool

	// iterations counts turns of the Run loop (for tests).
	iterations int
	// order caches the order tracks are projected in.
	order projOrder
	// levels is the last projection (see projectEvents), sorted; spare is a
	// buffer for the next one. baselined is set once the first projection
	// was taken; events are reported only from then on.
	levels []level
	spare  []level
	// itemBuf and the two itemNames maps are reused by each projection of
	// output items (see outputItems).
	itemBuf                 []level
	itemNames, itemNamesOld map[outKey]string
	baselined               bool
	// flips counts rules' changes of Matched since the last projection.
	flips map[flipKey]*flip
	// pass is the pass of the evaluation in progress, from 1; 0 outside
	// Evaluate.
	pass int
	// levelWake is when a change of Detail held back by the rate limit is
	// due to be reported, or zero.
	levelWake time.Time
	// restored is set when Restore read a state file. It does not mean rule
	// state was applied: another boot's file is read without applying it.
	// droppedTemps names the temporary rules it could not restore.
	restored     bool
	droppedTemps []string
}

// maxChanges bounds the fact changes kept between two evaluations.
const maxChanges = 256

// maxCauses bounds the causes kept for one rule or transition.
const maxCauses = 8

// fact is a fact's runtime state.
type fact struct {
	Def *FactDef
	// Value is valid when Has is set.
	Value any
	Has   bool
	// Provisional is set while the value is an initial or carried-over guess
	// rather than an observation in this boot. Replacing a provisional value
	// is not counted as a change.
	Provisional bool
	// Changed is when the value last changed; zero if never seen to change.
	Changed time.Time
	Updated time.Time
	Err     string
	pending *pending
	src     plugin.Source
	lastSeq int64 // highest Update.Seq applied
	// reported means an import received a usable value or a Gone update.
	reported bool
	// real is set once the fact has had a real (non-provisional) reading
	// in this run. Until then, confirming a guess counts as a first reading.
	real bool
	// srcErr is set while the fact's error comes from failing to build its
	// source.
	srcErr bool
	// startErr is the text of Err while it comes from creating or starting
	// the source rather than from reading it, or "". Not set for imports,
	// whose error is cleared by their next reading.
	startErr string
	// occurred counts occurrences of an event fact not yet evaluated.
	occurred int
	// transErr holds, per transition of a state machine, why its
	// condition could not be evaluated last time; "" when it could.
	transErr []string
	// transEval marks the transitions evaluated in the machine's latest
	// step (transErr of the others is stale), and transWaiting those whose
	// error only means an input has no confirmed value yet.
	transEval    []bool
	transWaiting []bool
	// viaReload is set when a reload reset a state machine, until it moves.
	viaReload bool
	// steps counts the transitions a state machine took in the current
	// evaluation, so it cannot go round in a loop; -1 before its first.
	steps int
	// entered stands in for Changed in timed transitions while a state
	// machine has not been seen to change: it is when it was first
	// evaluated.
	entered time.Time
}

// noteReal updates the first-reading flag from a stored or confirmed
// reading. For a read fact it is sticky; for a derived fact it says whether
// the current value was computed from confirmed inputs.
func (f *fact) noteReal(r reading) {
	real := !r.provisional && !r.guessed
	if f.Def.Kind == config.SrcExpr {
		f.real = real
	} else {
		f.real = f.real || real
	}
}

type reading struct {
	value       any
	changed     time.Time
	provisional bool
	// guessed is set for a derived reading computed while an input was a
	// guess; such a reading is no real reading of the fact.
	guessed bool
}

type pending struct {
	reading
	due time.Time
}

// rule is a rule's runtime state.
type rule struct {
	Def     *RuleDef
	Matched bool
	Since   time.Time // when Matched last changed
	// FalseSince is set while the rule lingers: it still matches, but its
	// condition has been false since then.
	FalseSince time.Time
	// Holding is set while the rule matches only through its hold
	// condition.
	Holding bool
	Err     string
	// Waiting is set when Err only means a fact has no confirmed value
	// yet, as opposed to a condition that cannot work.
	Waiting bool
	// evaluated is set once the rule's condition has been evaluated since
	// the engine started; until then an export of the rule is a guess.
	evaluated bool
	Temp      *temp
	// Cause says why the rule last started or stopped matching (for a
	// rule with on: why it last fired).
	Cause []plugin.Cause
	// lingerCause is the cause of the condition turning false, kept while
	// the rule lingers.
	lingerCause []plugin.Cause
	// Fired is when a rule with on last ran its actions.
	Fired time.Time
}

// New prepares an engine for a compiled config. Call Run to start it.
func New(comp *Compiled, deps Deps) *Engine {
	e := &Engine{
		deps:    deps,
		outputs: deps.Outputs,
		ch:      make(chan func(), 1024),
		stopped: make(chan struct{}),
		started: now(),
	}
	e.install(comp, nil, nil)
	return e
}

// initial gives a fact its configured initial value, if any.
func (e *Engine) initial(f *fact) {
	if f.Def.HasInitial {
		f.Value, f.Has = f.Def.Initial, true
		// Only a fact that gets a real reading soon on its own can hold a
		// guess: a signal fact or a state fact may never be "read", so
		// its initial value is taken as real.
		f.Provisional = f.Def.Rereadable()
	}
}

// now returns wall-clock time without a monotonic reading, so durations
// include time spent suspended.
func now() time.Time { return time.Now().Round(0) }

// install switches to a compiled config, carrying over fact values and rule
// match state by name.
func (e *Engine) install(comp *Compiled, oldFacts map[string]*fact, oldRules []*rule) {
	e.comp = comp
	e.invalidateOrder()
	e.facts = map[string]*fact{}
	for name, d := range comp.Facts {
		f := &fact{Def: d}
		old, ok := oldFacts[name]
		carry := ok && old.Has && old.Def.Kind == d.Kind
		switch {
		case ok && d.Kind == config.SrcImport && old.Def.Kind == d.Kind &&
			defKey(old.Def) == defKey(d) && old.Def.Event == d.Event:
			f.Value, f.Has, f.Provisional = old.Value, old.Has, old.Provisional
			f.Changed, f.Updated, f.Err = old.Changed, old.Updated, old.Err
			f.reported, f.occurred = old.reported, old.occurred
			f.real, f.srcErr = old.real, old.srcErr
		case carry && d.Kind == config.SrcStateMachine:
			// A state machine keeps its state while the state exists.
			if s, ok := old.Value.(string); ok && slices.Contains(d.States, s) {
				f.Value, f.Has, f.Changed, f.Updated = s, true, old.Changed, old.Updated
				f.entered = old.entered
				f.viaReload = old.viaReload
			} else {
				e.initial(f)
				// Events report the reset as a change of the level
				// alone, with no machine.moved.
				f.viaReload = true
			}
		case carry && d.Kind == config.SrcState:
			// A state fact keeps its value as long as it is still allowed,
			// even if the list of allowed values changed.
			if v, err := value.Coerce(old.Value, d.Type); err == nil && d.CheckState(v) == nil {
				f.Value, f.Has, f.Changed, f.Updated = v, true, old.Changed, old.Updated
			} else {
				e.initial(f)
			}
		case carry && old.Def.SourceKey() == d.SourceKey() && old.Def.Type == d.Type && old.Def.Transform == d.Transform:
			f.Value, f.Has, f.Provisional, f.Changed, f.Updated = old.Value, true, old.Provisional, old.Changed, old.Updated
			// A derived fact's flag follows its inputs, so it is not carried.
			f.real = old.real && d.Kind != config.SrcExpr
			if d.Event && old.Def.Event {
				f.occurred = old.occurred
			}
		case carry && d.Rereadable():
			// The definition changed: keep the old value as a guess until
			// the new source reads, if it still fits. An import is held to
			// its strict check.
			v, err := value.Coerce(old.Value, d.Type)
			if d.Kind == config.SrcImport {
				var ok bool
				if v, ok = fitImport(d.Type, old.Value); !ok {
					err = errors.New("does not fit")
				} else {
					err = nil
				}
			}
			if err == nil {
				// since() keeps running: replacing a guess is not a change.
				f.Value, f.Has, f.Provisional, f.Changed = v, true, true, old.Changed
			} else {
				e.initial(f)
			}
		default:
			e.initial(f)
		}
		if ok && d.Kind != config.SrcImport && old.Err != "" && old.Def.Kind == d.Kind &&
			old.Def.SourceKey() == d.SourceKey() && old.Def.Type == d.Type && old.Def.Transform == d.Transform {
			// A source that fails still fails: the reload must not show a
			// recovery until it reports again. That holds for an error from
			// creating or starting the source too, since starting is
			// asynchronous: it is cleared when the restarted source starts
			// (see startSources).
			f.Err, f.startErr = old.Err, old.startErr
		}
		e.facts[name] = f
	}
	prev := map[string]*rule{}
	for _, r := range oldRules {
		prev[r.Def.Name] = r
	}
	e.rules = nil
	e.exportRules = map[string]*rule{}
	for _, d := range comp.Rules {
		r := &rule{Def: d}
		if old, ok := prev[d.Name]; ok && (d.On == "") == (old.Def.On == "") {
			// A rule that became or stopped being one with on starts
			// over (see Reload).
			r.Matched, r.Since, r.FalseSince = old.Matched, old.Since, old.FalseSince
			r.Cause, r.lingerCause, r.Fired = old.Cause, old.lingerCause, old.Fired
			r.evaluated = old.evaluated
			r.carryHealth(old)
		}
		e.rules = append(e.rules, r)
		if name := "rule:" + d.Name; slices.Contains(comp.Config.Exports, name) {
			e.exportRules[name] = r
		}
	}
}

// carryHealth carries a rule's error and hold state over a reload, so status
// and events do not show a burst of false recoveries before the next
// evaluation. The error carries only when the conditions are the same, and
// Holding only when the new rule has a hold condition. Evaluation resets
// both before use.
func (r *rule) carryHealth(old *rule) {
	src := func(p *expr.Program) string {
		if p == nil {
			return ""
		}
		return p.Source
	}
	if src(r.Def.While) == src(old.Def.While) && (r.Def.Hold == nil) == (old.Def.Hold == nil) && src(r.Def.Hold) == src(old.Def.Hold) {
		r.Err, r.Waiting = old.Err, old.Waiting
	}
	if r.Def.Hold != nil {
		r.Holding = old.Holding
	}
}

// post queues fn to run on the engine goroutine. Once Run has returned, fn
// is dropped instead, so a source or a callback that posts late never
// blocks.
func (e *Engine) post(fn func()) {
	select {
	case e.ch <- fn:
	case <-e.stopped:
	}
}

// Do runs fn on the engine goroutine and waits for it. It reports whether fn
// ran: once Run has returned (or when it returns while fn is still queued),
// fn is not run and Do returns false at once instead of blocking. Before Run
// starts, Do waits for it.
//
// Call Do from any goroutine except the engine goroutine itself: calling it
// from inside fn, or from an Output or Runner method (which the engine
// calls on its goroutine), deadlocks.
func (e *Engine) Do(fn func()) bool {
	done := make(chan struct{})
	e.post(func() { fn(); close(done) })
	select {
	case <-done:
		return true
	case <-e.stopped:
		// fn may have run just before Run returned; done is then closed
		// before stopped.
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
}

// ErrStopped is returned by DoContext and StatusContext once Run has returned.
var ErrStopped = errors.New("engine stopped")

// DoContext is Do with a context. It returns nil once fn has run, ctx.Err()
// if ctx ends before fn starts, and ErrStopped if Run returned without
// running fn. An error means fn has not run and never will: a request
// abandoned while queued is skipped when the engine reaches it, so a stuck
// engine does not collect work and nothing is left blocked. Once fn has
// started on the engine goroutine, DoContext waits for it to finish, so
// fn should be short.
func (e *Engine) DoContext(ctx context.Context, fn func()) error {
	const (
		queued int32 = iota
		started
		abandoned
	)
	var state atomic.Int32
	done := make(chan struct{})
	run := func() {
		if !state.CompareAndSwap(queued, started) {
			return // abandoned by the caller
		}
		defer close(done)
		fn()
	}
	select {
	case e.ch <- run:
	case <-e.stopped:
		return ErrStopped
	case <-ctx.Done():
		return ctx.Err()
	}
	// giveUp abandons the request unless fn has started, in which case it
	// waits for fn to finish.
	giveUp := func(err error) error {
		if state.CompareAndSwap(queued, abandoned) {
			return err
		}
		<-done
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return giveUp(ctx.Err())
	case <-e.stopped:
		return giveUp(ErrStopped)
	}
}

// StatusContext returns Snapshot, taken on the engine goroutine, or
// ctx.Err() if the engine does not answer before ctx ends (or ErrStopped
// once Run has returned). It is safe to call from any goroutine. A stuck
// engine leaves nothing behind that blocks: no goroutine waits for it, the
// reply channel is buffered, and the queued request does nothing when the
// engine gets to it.
func (e *Engine) StatusContext(ctx context.Context) (Status, error) {
	reply := make(chan Status, 1)
	err := e.DoContext(ctx, func() { reply <- e.Snapshot() })
	if err != nil {
		return Status{}, err
	}
	return <-reply, nil
}

// Run starts the sources and runs the loop until ctx is cancelled. The
// goroutine that calls Run is the engine goroutine. Call Run once; after it
// returns, the engine has saved its state and closed its outputs, and Do
// no longer runs anything.
func (e *Engine) Run(ctx context.Context) error {
	defer e.stopOnce.Do(func() { close(e.stopped) })
	e.runCtx = ctx
	e.settleBy = now().Add(e.comp.Config.Settle)
	e.startSources()
	// Re-apply restored rule state (same boot) at once rather than after
	// settle, so a restart of whilst does not drop locks for seconds.
	e.reconcile()
	// The baseline: what Restore and the first reconcile did is not
	// reported.
	e.projectEvents(now())
	timer := time.NewTimer(time.Until(e.settleBy))
	defer timer.Stop()
	// levelOnly is set when the timer was set for a held back level text
	// alone.
	levelOnly := false
	for {
		select {
		case <-ctx.Done():
			e.shutdown()
			return nil
		case fn := <-e.ch:
			fn()
		case <-timer.C:
			// A wake for a held back level text needs no evaluation.
			if !levelOnly {
				e.dirty = true
			}
		}
		levelOnly = false
		e.iterations++
	drain:
		for {
			select {
			case fn := <-e.ch:
				fn()
			default:
				break drain
			}
		}
		t := now()
		if len(e.waiting) > 0 && !t.Before(e.settleBy) {
			if !e.settled {
				slog.Warn("starting before every source reported", "waiting", sortedSet(e.waiting))
			}
			e.expireImports(t)
			clear(e.waiting)
		}
		if !e.settled && len(e.waiting) == 0 {
			e.settled = true
			e.dirty = true
			e.reasons = append(e.reasons, "whilst started")
		}
		batchEnd := e.batchDeadline(t)
		if e.settled && batchEnd.IsZero() && (e.dirty || (!e.nextWake.IsZero() && !t.Before(e.nextWake))) {
			e.dirty = false
			e.Evaluate(t)
		}
		if batchEnd.IsZero() {
			// Every iteration, dirty or not: a change nothing marks dirty
			// (a config error, a source recovering with the same value) is
			// still seen. An open batch is reported once it ends.
			e.projectEvents(t)
		}
		wake := e.nextWake
		switch {
		case !e.settled:
			wake = e.settleBy
		case !batchEnd.IsZero():
			// Nothing is evaluated until the batch ends or runs out of
			// time; wake for the latter rather than for a wake-up that
			// has to wait anyway.
			wake = batchEnd
		}
		if len(e.waiting) > 0 && e.settleBy.After(t) && (wake.IsZero() || e.settleBy.Before(wake)) {
			wake = e.settleBy
		}
		// Not while a batch is open: nothing is projected then, so the wake
		// would not clear and the timer would fire again at once.
		if lw := e.levelWake; batchEnd.IsZero() && !lw.IsZero() && (wake.IsZero() || lw.Before(wake)) {
			// A held back change of a level's Detail falls due; it is
			// reported even if nothing else happens.
			wake, levelOnly = lw, true
			if limit := t.Add(textEvery); lw.After(limit) {
				wake = limit // the clock stepped back
			}
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		if !wake.IsZero() {
			timer.Reset(max(time.Until(wake), time.Millisecond))
		}
	}
}

// clearStartErr clears an error that came from creating or starting f's
// source, now that the source is there.
func (e *Engine) clearStartErr(f *fact) {
	if f.startErr == "" {
		return
	}
	if f.Err == f.startErr {
		f.Err = ""
		e.dirty = true
	}
	f.startErr = ""
}

func (e *Engine) startSources() {
	ctx := e.runCtx
	if ctx == nil {
		ctx = context.Background()
	}
	e.srcCtx, e.srcCancel = context.WithCancel(ctx)
	e.waiting = map[string]bool{}
	e.gen++
	gen := e.gen
	for _, name := range e.comp.Config.FactOrder {
		f := e.facts[name]
		if f.Def.Kind == config.SrcImport && !f.reported {
			e.waiting[name] = true
		}
		if e.deps.NewSource == nil {
			e.clearStartErr(f)
			continue
		}
		src, err := e.deps.NewSource(f.Def.Fact)
		if err != nil {
			if f.Def.Kind == config.SrcImport {
				// Clear any guess and keep the error as the reason.
				f.reported, f.srcErr = true, true
				delete(e.waiting, name)
				e.gone(f, err.Error(), now())
			} else {
				f.Err = err.Error()
				f.startErr = f.Err
			}
			slog.Error("cannot create source", "fact", name, "error", err)
			continue
		}
		if src == nil {
			e.clearStartErr(f)
			continue
		}
		if f.srcErr {
			// The source can be built now: wait for it like any import.
			f.srcErr, f.reported, f.Err = false, false, ""
			e.waiting[name] = true
		}
		f.src = src
		if f.Def.Rereadable() && f.Def.Kind != config.SrcImport {
			// A source that may never report (a signal) is not waited for.
			e.waiting[name] = true
		}
		// Updates from sources of an earlier config are dropped, even when
		// the new config has a fact with the same name.
		emit := func(u plugin.Update) {
			e.post(func() {
				if gen == e.gen {
					e.onUpdate(u)
				}
			})
		}
		// Starting may block (on a bus call, say); keep it off the engine
		// goroutine.
		// A source that cannot start (a service not up yet at login) is
		// retried with backoff until the config is replaced.
		go func(name string, src plugin.Source, ctx context.Context) {
			delay := time.Duration(startRetryDelay.Load())
			for {
				// Each attempt gets its own context, so the subscriptions
				// a failed attempt did make are undone before retrying.
				attempt, cancel := context.WithCancel(ctx)
				err := src.Start(attempt, emit)
				if err == nil {
					// Lives until the config is replaced.
					go func() { <-ctx.Done(); cancel() }()
					// A start error (carried over a reload, or from an
					// earlier attempt) is over, also for a source that
					// never reports (a signal).
					e.post(func() {
						if f := e.facts[name]; gen == e.gen && f != nil {
							e.clearStartErr(f)
						}
					})
					return
				}
				cancel()
				if ctx.Err() != nil {
					return
				}
				u := plugin.Update{Fact: name, Err: fmt.Errorf("cannot start source: %w", err)}
				e.post(func() {
					if gen != e.gen {
						return
					}
					e.onUpdate(u)
					if f := e.facts[name]; f != nil && f.Def.Kind != config.SrcImport && f.Err == u.Err.Error() {
						f.startErr = f.Err
					}
				})
				if reason, ok := plugin.IsPermanent(err); ok {
					slog.Error("cannot start source; "+reason+", not retrying", "fact", name, "error", err)
					return
				}
				slog.Error("cannot start source; will retry", "fact", name, "error", err, "in", delay)
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
				delay = min(delay*2, 5*time.Minute)
			}
		}(name, src, e.srcCtx)
	}
}

// expireImports removes guesses for imports that never reported. After a
// reload the same deadline applies only to new or unreported imports.
func (e *Engine) expireImports(t time.Time) {
	for _, name := range sortedSet(e.waiting) {
		f := e.facts[name]
		if f.Def.Kind == config.SrcImport {
			spec := f.Def.Spec.(config.ImportSpec)
			reason := spec.From + " has not reported"
			if f.Err != "" {
				reason = f.Err // such as a source that cannot start
			}
			e.gone(f, reason, t)
		}
	}
}

func (e *Engine) stopSources() {
	if e.srcCancel != nil {
		e.srcCancel()
	}
}

func (e *Engine) shutdown() {
	e.stopSources()
	e.save(true)
	for _, o := range e.outputs {
		o.Close()
	}
	// The last projection, even while a batch is open: shutdown neither
	// drains nor evaluates.
	t := now()
	e.projectEvents(t)
	e.emitEdge(KindEngineStopping, "", "", "", "", "", nil, t)
}

// RefreshAll asks every source to re-read, for example after resume. It must
// run on the engine goroutine; Resumed is the same from any goroutine.
func (e *Engine) RefreshAll() {
	for _, f := range e.facts {
		if f.src != nil {
			f.src.Refresh()
		}
	}
	e.dirty = true
}

// maxBatch is how long an open batch may hold back evaluation.
const maxBatch = time.Second

// Batch holds back evaluation until end is called, so that updates which
// belong together are evaluated together: rules never see some of them
// without the others. It may be called from any goroutine.
//
// Updates count as part of the batch when their emit is called after Batch
// and before end, from the same goroutine: everything goes through one
// queue in order. A source that answers an event by starting a read of its
// own reports that value later, outside the batch.
//
// end may be called more than once; only the first call counts. A batch
// left open longer than a second is ignored, with a warning, so a forgotten
// end cannot stop the engine. Evaluate itself ignores batches, so a direct
// call (EnsureNow makes one) evaluates at once. Once Run has returned, Batch
// and end do nothing.
func (e *Engine) Batch() (end func()) {
	var id int
	e.post(func() {
		e.batchSeq++
		id = e.batchSeq
		if e.batches == nil {
			e.batches = map[int]time.Time{}
		}
		e.batches[id] = now()
	})
	var once sync.Once
	return func() {
		once.Do(func() {
			// id is only read on the engine goroutine, after the
			// function above set it: the queue keeps them in order.
			e.post(func() {
				// The updates in the batch marked the engine dirty
				// already; with none, nothing needs evaluating.
				delete(e.batches, id)
			})
		})
	}
}

// batchDeadline returns when the oldest open batch runs out of time, or zero
// when no batch holds back evaluation at t. Batches that ran out are dropped.
func (e *Engine) batchDeadline(t time.Time) time.Time {
	var first time.Time
	for id, opened := range e.batches {
		end := opened.Add(maxBatch)
		if !t.Before(end) {
			slog.Warn("a batch of updates was not ended within a second; evaluating anyway", "batch", id)
			delete(e.batches, id)
			continue
		}
		if first.IsZero() || end.Before(first) {
			first = end
		}
	}
	return first
}

// Wake marks the engine for evaluation on the next loop iteration. It may be
// called from any goroutine.
func (e *Engine) Wake() { e.post(func() { e.dirty = true }) }

func (e *Engine) onUpdate(u plugin.Update) {
	e.Apply(u, now())
}

// Apply takes an update from a source as if it arrived at time t. Updates
// from the sources the engine started go through here; it is exported for
// applications that feed values themselves and for their tests. It must run
// on the engine goroutine, and an evaluation must follow (Evaluate, or the
// next pass of Run).
//
// The value is passed through value.Normalize, which leaves a value already
// in normal form unchanged, so the engine does not rely on sources for it.
// Sources should still emit normal-form values: Normalize knows only plain Go
// types, not the wrapper types of a wire protocol.
func (e *Engine) Apply(u plugin.Update, t time.Time) {
	f, ok := e.facts[u.Fact]
	if !ok {
		return
	}
	if u.Seq != 0 {
		if u.Seq < f.lastSeq {
			return // an older read that lost the race with a pushed value
		}
		f.lastSeq = u.Seq
	}
	imported := f.Def.Kind == config.SrcImport
	if !imported || u.Gone != "" || u.Err == nil {
		delete(e.waiting, u.Fact)
	}
	if u.Gone != "" {
		f.reported = imported
		e.gone(f, u.Gone, t)
		return
	}
	if u.Err != nil {
		if f.Err != u.Err.Error() {
			slog.Warn("cannot read fact", "fact", u.Fact, "error", u.Err)
		}
		f.Err = u.Err.Error()
		e.dirty = true
		return
	}
	raw := value.Normalize(u.Value)
	v, err := e.convert(f, raw)
	if err != nil {
		if imported {
			f.reported = true
			spec := f.Def.Spec.(config.ImportSpec)
			e.gone(f, fmt.Sprintf("import %s from %s: %v", spec.Fact, spec.From, err), t)
			return
		}
		f.Err = err.Error()
		e.dirty = true
		return
	}
	if f.Err != "" && !f.Def.Event && f.Has && value.Equal(f.Value, v) {
		// A changed value records its change itself.
		e.note(plugin.Cause{Fact: f.Def.Name, To: fmtCause(v), Reason: "read again after an error"})
	}
	f.Err, f.startErr = "", ""
	f.reported = imported
	r := reading{value: v, changed: u.Changed.Round(0), provisional: u.Provisional}
	if f.Def.Event {
		if u.Snapshot {
			e.snapshotEvent(f, r, t)
			return
		}
		e.occur(f, r, t)
		return
	}
	e.offerReading(f, r, t)
}

// gone clears only this fact and any pending reading for it.
func (e *Engine) gone(f *fact, reason string, t time.Time) {
	f.Updated = t
	if f.Has || f.pending != nil || f.Err != reason {
		cause := plugin.Cause{Fact: f.Def.Name, To: fmtCause(nil), Reason: reason}
		if f.Has {
			cause.From = fmtCause(f.Value)
		}
		e.note(cause)
		e.dirty = true
	}
	f.Has, f.Value, f.Provisional = false, nil, false
	f.Changed, f.Err, f.pending = time.Time{}, reason, nil
}

// occur records an occurrence of an event fact: it counts even when the
// value is the same as before.
func (e *Engine) occur(f *fact, r reading, t time.Time) {
	f.Value, f.Has, f.Provisional = r.value, true, r.provisional
	f.Changed, f.Updated = r.changed, t
	if f.Changed.IsZero() {
		f.Changed = t
	}
	f.occurred++
	e.dirty = true
	e.note(plugin.Cause{Fact: f.Def.Name, To: fmtCause(r.value), Event: true})
	slog.Info("event", "fact", f.Def.Name, "value", value.Format(r.value))
	if e.eventsOn() {
		e.emitEdge(KindEventOccurred, f.Def.Name, "", "", "", "", map[string]any{"value": valueState(r.value), "type": value.Kind(r.value)}, t)
	}
	if e.deps.OnOccurrence != nil && slices.Contains(e.comp.Config.Exports, f.Def.Name) {
		e.deps.OnOccurrence(exportedFact(f))
	}
}

// snapshotEvent records the value and change time of an event fact from a
// snapshot of the exporter's state, without counting an occurrence.
func (e *Engine) snapshotEvent(f *fact, r reading, t time.Time) {
	f.Updated = t
	changed := f.Changed
	if !r.changed.IsZero() || f.Def.Kind == config.SrcImport {
		changed = r.changed
	}
	if f.Has && f.Provisional == r.provisional && f.Changed.Equal(changed) && value.Equal(f.Value, r.value) {
		return
	}
	switch {
	case !f.Has || !value.Equal(f.Value, r.value):
		c := plugin.Cause{Fact: f.Def.Name, To: fmtCause(r.value)}
		if f.Has && !f.Provisional {
			c.From = fmtCause(f.Value)
		}
		e.note(c)
	case f.Provisional && !r.provisional:
		e.note(plugin.Cause{Fact: f.Def.Name, To: fmtCause(r.value), Reason: "confirmed"})
	case !f.Provisional && r.provisional:
		e.note(plugin.Cause{Fact: f.Def.Name, To: fmtCause(r.value), Reason: "value is now provisional"})
	}
	f.Value, f.Has, f.Provisional = r.value, true, r.provisional
	f.Changed = changed
	e.dirty = true
}

// note records a change, for the causes of the next evaluation.
func (e *Engine) note(c plugin.Cause) {
	if len(e.changes) >= maxChanges {
		e.changes = slices.Delete(e.changes, 0, len(e.changes)-maxChanges+1)
	}
	e.changes = append(e.changes, c)
}

// convert applies a fact's transform and checks its declared type.
func (e *Engine) convert(f *fact, raw any) (any, error) {
	v := raw
	if p := f.Def.TransProg; p != nil {
		out, err := p.Eval(map[string]any{"value": raw}, nil)
		if err != nil {
			if f.Def.Kind == config.SrcImport {
				return nil, fmt.Errorf("transform of %s value for %s fact: %w", value.Kind(raw), cmp.Or(f.Def.Type, "dyn"), err)
			}
			return nil, fmt.Errorf("transform: %w", err)
		}
		v = out
	}
	if f.Def.Kind == config.SrcImport {
		if n, ok := fitImport(f.Def.Type, v); ok {
			return n, nil
		}
		return nil, fmt.Errorf("expected %s, got %s", f.Def.Type, value.Kind(v))
	}
	return value.Coerce(v, f.Def.Type)
}

// fitImport checks an imported value against a declared type, converting
// between numeric kinds only when nothing is lost.
func fitImport(typ string, v any) (any, bool) {
	kind := value.Kind(v)
	if typ == "" || typ == "dyn" || typ == kind {
		return v, true
	}
	return convertNumber(v, typ)
}

// convertNumber converts a number to another numeric kind when nothing is
// lost, as value.Coerce does for local facts.
func convertNumber(v any, kind string) (any, bool) {
	switch x := v.(type) {
	case int64:
		switch kind {
		case "uint":
			if x >= 0 {
				return uint64(x), true
			}
		case "double":
			if f := float64(x); int64(f) == x && f < 1<<63 {
				return f, true
			}
		}
	case uint64:
		switch kind {
		case "int":
			if x <= math.MaxInt64 {
				return int64(x), true
			}
		case "double":
			if f := float64(x); f < 1<<64 && uint64(f) == x {
				return f, true
			}
		}
	case float64:
		if x != math.Trunc(x) || math.IsInf(x, 0) || math.IsNaN(x) {
			return nil, false
		}
		switch kind {
		case "int":
			if x >= -(1<<63) && x < 1<<63 {
				return int64(x), true
			}
		case "uint":
			if x >= 0 && x < 1<<64 {
				return uint64(x), true
			}
		}
	}
	return nil, false
}

// offer proposes a new value, honouring debounce.
func (e *Engine) offer(f *fact, v any, t time.Time) {
	e.offerReading(f, reading{value: v}, t)
}

func (e *Engine) offerReading(f *fact, r reading, t time.Time) {
	f.Updated = t
	if f.Has && value.Equal(f.Value, r.value) {
		e.confirmReading(f, r)
		return
	}
	if d := f.Def.Debounce; d > 0 && f.Has {
		switch {
		case f.pending == nil:
			f.pending = &pending{reading: r, due: t.Add(d)}
			e.dirty = true
		case f.Provisional:
			// Replacing a guess: the first reading that differs starts
			// the clock, and whatever is current when it runs out is
			// taken. A fact that keeps changing still gets confirmed.
			f.pending.reading = r
		case !value.Equal(f.pending.value, r.value):
			f.pending = &pending{reading: r, due: t.Add(d)}
			e.dirty = true
		default:
			f.pending.reading = r
		}
		return
	}
	e.storeReading(f, r, t, "")
}

func (e *Engine) confirmReading(f *fact, r reading) {
	var reason string
	switch {
	case f.Provisional && !r.provisional:
		reason = "confirmed"
	case !f.Provisional && r.provisional:
		reason = "value is now provisional"
	case f.Def.Kind == config.SrcImport && (f.Def.TransProg == nil || !f.real) && !f.Changed.Equal(r.changed),
		f.Def.Kind != config.SrcImport && !r.changed.IsZero() && !f.Changed.Equal(r.changed):
		reason = "reported change time changed"
	}
	if reason != "" {
		e.note(plugin.Cause{Fact: f.Def.Name, To: fmtCause(r.value), Reason: reason})
	}
	if reason != "" || f.pending != nil || !reflect.DeepEqual(f.Value, r.value) {
		e.dirty = true
	}
	// An import with a transform adopts the exporter's change time only
	// when its transformed value changes, which is not the case here.
	if f.Def.Kind == config.SrcImport {
		if f.Def.TransProg == nil || !f.real {
			f.Changed = r.changed
		}
	} else if !r.changed.IsZero() {
		f.Changed = r.changed
	}
	f.Value, f.Provisional, f.pending = r.value, r.provisional, nil
	f.noteReal(r)
}

// setBy is set for a change made by something other than the fact's source,
// named in by (see plugin.Cause.By).
func (e *Engine) setBy(f *fact, v any, t time.Time, by string) bool {
	f.pending = nil
	if f.Has && value.Equal(f.Value, v) {
		f.Provisional = false
		return false
	}
	e.storeReading(f, reading{value: v}, t, by)
	return true
}

func (e *Engine) storeReading(f *fact, r reading, t time.Time, by string) {
	f.pending = nil
	c := plugin.Cause{Fact: f.Def.Name, To: fmtCause(r.value), By: by}
	switch {
	case f.Def.Kind == config.SrcImport:
		// An import's change time is the exporter's, zero meaning never.
		f.Changed = r.changed
	case !r.changed.IsZero():
		f.Changed = r.changed
	case f.Has && (!f.Provisional || (f.real && f.Def.Kind != config.SrcExpr)):
		// Replacing a guess is no change, but only before the first real
		// reading: after that, any new value is one. A derived fact has no
		// such memory: replacing a value computed from a guess never counts.
		f.Changed = t
	}
	f.noteReal(r)
	if f.Has && !f.Provisional {
		c.From = fmtCause(f.Value)
		slog.Info("fact changed", "fact", f.Def.Name, "from", value.Format(f.Value), "to", value.Format(r.value))
	} else {
		slog.Info("fact read", "fact", f.Def.Name, "value", value.Format(r.value))
	}
	e.note(c)
	f.Value, f.Has, f.Provisional = r.value, true, r.provisional
	f.viaReload = false
	e.dirty = true
}

// vars returns the current fact values for CEL.
func (e *Engine) vars() map[string]any {
	m := make(map[string]any, len(e.facts))
	for name, f := range e.facts {
		if f.Has {
			m[name] = f.Value
		}
	}
	return m
}

func (e *Engine) ctx(t time.Time) *expr.Context {
	return &expr.Context{Now: t, Since: func(name string) time.Duration {
		f, ok := e.facts[name]
		if !ok || f.Changed.IsZero() {
			return expr.Never
		}
		return max(t.Sub(f.Changed), 0)
	}}
}

// Evaluate runs one full evaluation at time t: debounced values, expr facts,
// rules and their actions, outputs, persistence and the next wake-up. It
// must run on the engine goroutine; Run calls it whenever needed, so an
// application rarely does.
func (e *Engine) Evaluate(t time.Time) {
	for _, f := range e.facts {
		if f.pending != nil && !t.Before(f.pending.due) {
			e.storeReading(f, f.pending.reading, t, "")
		}
		f.steps = -1
	}
	e.machineStuck = false
	fired := false
	defer func() { e.pass = 0 }()
	for pass := 0; ; pass++ {
		e.pass = pass + 1
		changed := e.computeDerived(t)
		var exits, enters, flips []*rule
		vars := e.vars()
		ctx := e.ctx(t)
		for _, r := range e.allRules() {
			if r.Def.On != "" {
				continue // runs per occurrence, below
			}
			wasLingering := !r.FalseSince.IsZero()
			m, err := r.Def.While.EvalBool(vars, ctx)
			inputs := r.Def.While.Facts
			r.Waiting, r.Holding = false, false
			r.evaluated = true
			if r.Matched && r.Def.Hold != nil && (err != nil || !m) {
				// A matching rule stays on while its hold condition is
				// true, even when its while condition is not.
				hm, herr := r.Def.Hold.EvalBool(vars, ctx)
				inputs = append(slices.Clone(inputs), r.Def.Hold.Facts...)
				switch {
				case herr == nil && hm:
					m, err, r.Holding = true, nil, true
				case err == nil:
					m, err = false, herr
				}
			}
			if p := e.provisionalInput(inputs); p != "" && err == nil {
				// Do not act on guesses (values remembered from before a
				// reboot, initial values): keep the rule as it is until
				// the fact has really been read.
				err = fmt.Errorf("waiting for a first reading of %s", p)
				r.Waiting = true
			} else if p := cmp.Or(e.missingInput(inputs), e.provisionalInput(inputs)); p != "" && err != nil {
				// An input without a confirmed value can explain the error;
				// it is re-checked once the input has been read.
				err = fmt.Errorf("waiting for a first reading of %s", p)
				r.Waiting = true
			}
			if err != nil {
				r.Holding = false
				if r.Err != err.Error() {
					slog.Warn("cannot evaluate rule", "rule", r.Def.Name, "error", err)
				}
				r.Err = err.Error()
				m = r.Matched
			} else {
				r.Err = ""
			}
			if r.Temp != nil && r.Temp.finished(t) {
				e.endTemp(r, "expired", t) // no-op when released or orphaned first
				m = false
			} else if err == nil {
				m = r.linger(m, t)
			}
			if m == r.Matched {
				switch {
				case !wasLingering && !r.FalseSince.IsZero():
					// The condition turned false; remember why, for when
					// the linger ends.
					r.lingerCause = e.causesFor(r, t)
				case r.FalseSince.IsZero():
					r.lingerCause = nil
				}
				continue
			}
			cause := e.causesFor(r, t)
			if !m && wasLingering {
				cause = capCauses(append(slices.Clone(r.lingerCause), plugin.Cause{Reason: fmt.Sprintf("linger of %s ended", r.Def.Linger)}))
			}
			r.lingerCause = nil
			r.Cause = cause
			r.Matched, r.Since, r.FalseSince = m, t, time.Time{}
			if m {
				slog.Info("rule matches", "rule", r.Def.Name, "cause", causeText(cause))
				enters = append(enters, r)
			} else {
				slog.Info("rule no longer matches", "rule", r.Def.Name, "cause", causeText(cause))
				exits = append(exits, r)
			}
			flips = append(flips, r)
		}
		for _, r := range flips {
			e.ruleChanged(r, r.Matched, false, t)
		}
		for _, r := range exits {
			changed = e.runActions(r.Def.Name, "exit", r.Def.Exit, r.Cause, "rule "+r.Def.Name, t) || changed
		}
		for _, r := range enters {
			changed = e.runActions(r.Def.Name, "enter", r.Def.Enter, r.Cause, "rule "+r.Def.Name, t) || changed
		}
		if !changed && !fired {
			// Rules with on see the state once set actions have
			// settled; their own set actions may start another pass.
			fired = true
			changed = e.fireOn(vars, ctx, t)
		}
		if !changed {
			break
		}
		if pass+1 >= maxPasses {
			slog.Error("set actions keep changing state; stopping this evaluation", "passes", maxPasses)
			if !fired {
				e.computeDerived(t)
				e.fireOn(e.vars(), ctx, t)
			}
			break
		}
	}
	e.reconcile()
	e.dropFinishedTemps(t)
	for _, f := range e.facts {
		f.occurred = 0
	}
	e.changes, e.reasons, e.lastEval = nil, nil, t
	e.save(false)
	e.schedule(t)
	e.publishExports()
}

// fireOn runs the rules with on whose event occurred since the last
// evaluation and whose condition holds. Occurrences that arrived together
// fire such a rule once.
func (e *Engine) fireOn(vars map[string]any, ctx *expr.Context, t time.Time) bool {
	changed := false
	for _, r := range e.rules {
		if r.Def.On == "" {
			continue
		}
		f := e.facts[r.Def.On]
		if f == nil || f.occurred == 0 {
			if r.Waiting && e.missingInput(r.Def.While.Facts) == "" && e.provisionalInput(r.Def.While.Facts) == "" {
				// It only waited for inputs, which have been read since.
				r.Err, r.Waiting = "", false
			}
			continue
		}
		m, err := r.Def.While.EvalBool(vars, ctx)
		r.Waiting = false
		r.evaluated = true
		if p := e.provisionalInput(r.Def.While.Facts); p != "" && err == nil {
			err = fmt.Errorf("waiting for a first reading of %s", p)
			r.Waiting = true
		} else if p := cmp.Or(e.missingInput(r.Def.While.Facts), e.provisionalInput(r.Def.While.Facts)); p != "" && err != nil {
			err = fmt.Errorf("waiting for a first reading of %s", p)
			r.Waiting = true
		}
		if err != nil {
			r.Err = err.Error()
			slog.Warn("ignoring an occurrence: cannot evaluate the rule's condition", "rule", r.Def.Name, "on", r.Def.On, "error", err)
			continue
		}
		r.Err = ""
		if !m {
			continue
		}
		r.Fired = t
		r.Cause = e.causesFor(r, t)
		slog.Info("rule fires", "rule", r.Def.Name, "on", r.Def.On, "occurrences", f.occurred, "cause", causeText(r.Cause))
		e.ruleChanged(r, false, true, t)
		if e.eventsOn() {
			e.emitEdge(KindRuleFired, r.Def.Name, "", "", "", causeText(r.Cause), map[string]any{"on": r.Def.On, "occurrences": f.occurred}, t)
		}
		changed = e.runActions(r.Def.Name, "enter", r.Def.Enter, r.Cause, "rule "+r.Def.Name, t) || changed
	}
	return changed
}

// computeDerived computes expr facts and steps state machines, in
// dependency order. It reports whether a transition's set actions changed
// state; when one does, it starts over, so that everything computed before
// sees the new state. That ends, since each machine takes a bounded number
// of transitions per evaluation.
func (e *Engine) computeDerived(t time.Time) bool {
	ctx := e.ctx(t)
	changed := false
again:
	vars := e.vars()
	for _, name := range e.comp.ExprOrder {
		f := e.facts[name]
		if f.Def.Kind == config.SrcStateMachine {
			if e.stepMachine(f, vars, ctx, t) {
				changed = true
				goto again
			}
			continue
		}
		out, err := f.Def.Prog.Eval(vars, ctx)
		if err == nil {
			out, err = value.Coerce(out, f.Def.Type)
		}
		if err != nil {
			if f.Err != err.Error() {
				slog.Warn("cannot evaluate fact", "fact", name, "error", err)
			}
			f.Err = err.Error()
			continue
		}
		f.Err = ""
		// A value computed from a guess is itself a guess: replacing it
		// later must not count as a change.
		guess := e.anyProvisional(f.Def.Prog.Facts)
		if guess && f.Has && !value.Equal(f.Value, out) {
			f.Provisional = true
		}
		e.offerReading(f, reading{value: out, guessed: guess}, t)
		f.Provisional = f.Provisional || guess
		vars[name] = f.Value
	}
	return changed
}

// stepMachine takes the transitions of a state machine whose conditions
// hold, one after another, and reports whether their set actions changed
// state; it stops at the first transition that does. A machine takes at most as many transitions in one evaluation as it
// has states, so transitions whose conditions keep holding cannot loop
// forever; it then goes on at the next tick.
func (e *Engine) stepMachine(f *fact, vars map[string]any, ctx *expr.Context, t time.Time) bool {
	name := f.Def.Name
	if !f.Has {
		f.Value, f.Has = f.Def.Initial, true
	}
	if f.Changed.IsZero() && f.entered.IsZero() {
		f.entered = t
	}
	if len(f.transErr) != len(f.Def.Trans) {
		f.transErr = make([]string, len(f.Def.Trans))
		f.transEval = make([]bool, len(f.Def.Trans))
		f.transWaiting = make([]bool, len(f.Def.Trans))
	}
	if f.steps < 0 {
		f.Err, f.steps = "", 0
	}
	changed := false
	for {
		state, _ := f.Value.(string)
		var take *TransDef
		// Health reads only the transitions of this, the latest step.
		clear(f.transEval)
		clear(f.transWaiting)
		for i, tr := range f.Def.Trans {
			if !tr.leaves(state) {
				continue
			}
			ok, waiting, err := e.transReady(f, tr, vars, ctx, t)
			f.transEval[i], f.transWaiting[i] = true, waiting
			f.transErr[i] = ""
			if err != nil {
				f.transErr[i] = err.Error()
			}
			if ok {
				take = tr
				break
			}
		}
		if take == nil {
			vars[name] = f.Value
			return changed
		}
		if f.steps >= len(f.Def.States) {
			if f.Err == "" {
				slog.Error("state machine keeps moving; it goes on at the next tick", "fact", name, "state", state, "transitions", f.steps)
			}
			f.Err = fmt.Sprintf("took %d transitions in one evaluation; stopped in %s until the next tick", f.steps, state)
			e.machineStuck = true
			vars[name] = f.Value
			return changed
		}
		f.steps++
		cause := e.transCause(f, take, state)
		f.Value, f.Changed, f.Updated, f.Provisional = take.To, t, t, false
		f.entered, f.viaReload = time.Time{}, false
		e.note(plugin.Cause{Fact: name, From: fmtCause(state), To: fmtCause(take.To), By: "transition"})
		slog.Info("state machine moves", "fact", name, "from", state, "to", take.To, "cause", causeText(cause))
		e.machineMoved(f, take, state, cause, t)
		vars[name] = take.To
		if len(take.Do) > 0 {
			tname := name + ":" + state + "->" + take.To
			if e.runActions(tname, "transition", take.Do, cause, "transition "+tname, t) {
				// Set actions changed state facts: the caller computes
				// everything again before this machine goes on.
				return true
			}
		}
	}
}

// inState is when a state machine entered its current state, as far as
// whilst knows.
func (f *fact) inState() time.Time {
	if f.Changed.IsZero() {
		return f.entered
	}
	return f.Changed
}

// transReady reports whether a transition can be taken now. A condition
// that reads a guess, or cannot be evaluated, does not hold; waiting is set
// when the error only means an input has no confirmed value yet.
func (e *Engine) transReady(f *fact, tr *TransDef, vars map[string]any, ctx *expr.Context, t time.Time) (ok, waiting bool, err error) {
	if tr.After > 0 && t.Before(f.inState().Add(tr.After)) {
		return false, false, nil
	}
	if tr.When == nil {
		return true, false, nil
	}
	if p := e.provisionalInput(tr.When.Facts); p != "" {
		return false, true, fmt.Errorf("waiting for a first reading of %s", p)
	}
	ok, err = tr.When.EvalBool(vars, ctx)
	if err != nil {
		if p := e.missingInput(tr.When.Facts); p != "" {
			return false, true, fmt.Errorf("waiting for a first reading of %s", p)
		}
		return false, false, err
	}
	return ok, false, nil
}

// transCause is why a transition is taken now: the changes among what its
// condition depends on, and for a timed one, the time spent in the state.
func (e *Engine) transCause(f *fact, tr *TransDef, state string) []plugin.Cause {
	var out []plugin.Cause
	for _, c := range e.changes {
		if tr.Inputs[c.Fact] && c.Fact != f.Def.Name {
			out = append(out, c)
		}
	}
	if tr.After > 0 {
		out = append(out, plugin.Cause{Reason: fmt.Sprintf("in %s for %s", state, tr.After)})
	}
	return capCauses(out)
}

// causesFor is why a rule changes now: the changes among the facts it
// depends on or, failing that, time passing or something else that happened.
func (e *Engine) causesFor(r *rule, t time.Time) []plugin.Cause {
	var out []plugin.Cause
	for _, c := range e.changes {
		if r.Def.Inputs[c.Fact] {
			out = append(out, c)
		}
	}
	if len(out) > 0 {
		return capCauses(out)
	}
	ticks := false
	for _, p := range e.programsOf(r) {
		ticks = ticks || p.Ticks
		if e.lastEval.IsZero() {
			continue
		}
		for _, th := range p.Thresholds {
			f := e.facts[th.Fact]
			if f == nil || f.Changed.IsZero() {
				continue
			}
			at := f.Changed.Add(th.After)
			if at.After(e.lastEval) && !at.After(t) {
				out = append(out, plugin.Cause{Reason: fmt.Sprintf("since('%s') passed %s", th.Fact, th.After)})
			}
		}
	}
	if r.Temp != nil && r.Temp.finished(t) {
		out = append(out, plugin.Cause{Reason: "temporary rule ended"})
	}
	if len(out) == 0 && ticks {
		out = append(out, plugin.Cause{Reason: "the time of day"})
	}
	if len(out) == 0 {
		for _, s := range e.reasons {
			out = append(out, plugin.Cause{Reason: s})
		}
	}
	return capCauses(out)
}

// programsOf lists the programs a rule's state depends on: its conditions
// and those of the expr facts and state machines it reads.
func (e *Engine) programsOf(r *rule) []*expr.Program {
	progs := []*expr.Program{r.Def.While}
	if r.Def.Hold != nil {
		progs = append(progs, r.Def.Hold)
	}
	for n := range r.Def.Inputs {
		f := e.facts[n]
		if f == nil {
			continue
		}
		if f.Def.Prog != nil {
			progs = append(progs, f.Def.Prog)
		}
		for _, tr := range f.Def.Trans {
			if tr.When != nil {
				progs = append(progs, tr.When)
			}
		}
	}
	return progs
}

// maxCauseValue bounds a value's length in a cause (a list fact can be long).
const maxCauseValue = 80

// fmtCause formats a value for a cause, shortened past maxCauseValue.
func fmtCause(v any) string {
	s := value.Format(v)
	if r := []rune(s); len(r) > maxCauseValue {
		s = string(r[:maxCauseValue-3]) + "..."
	}
	return s
}

// capCauses keeps the last maxCauses causes.
func capCauses(c []plugin.Cause) []plugin.Cause {
	if len(c) > maxCauses {
		c = c[len(c)-maxCauses:]
	}
	return c
}

// causeText joins causes for a log line.
func causeText(c []plugin.Cause) string {
	parts := make([]string, len(c))
	for i, x := range c {
		parts[i] = x.String()
	}
	return strings.Join(parts, "; ")
}

// provisionalInput returns the first of the named facts whose value is
// still a guess, or "".
func (e *Engine) provisionalInput(names []string) string {
	for _, n := range names {
		if f, ok := e.facts[n]; ok && f.Has && f.Provisional {
			return n
		}
	}
	return ""
}

// missingInput returns the first of the named facts that has no value at
// all, or "".
func (e *Engine) missingInput(names []string) string {
	for _, n := range names {
		if f, ok := e.facts[n]; ok && !f.Has {
			return n
		}
	}
	return ""
}

func (e *Engine) anyProvisional(names []string) bool { return e.provisionalInput(names) != "" }

// runActions applies set actions (by names who did it, for causes) and
// hands the others to the runner as one batch named rule. It reports
// whether a set action changed state.
func (e *Engine) runActions(rule, event string, actions []config.Action, cause []plugin.Cause, by string, t time.Time) bool {
	changed := false
	var others []config.Action
	for _, a := range actions {
		if a.Set != nil {
			names := make([]string, 0, len(a.Set))
			for n := range a.Set {
				names = append(names, n)
			}
			sort.Strings(names)
			for _, n := range names {
				f, ok := e.facts[n]
				if !ok {
					continue
				}
				v, err := value.Coerce(a.Set[n], f.Def.Type)
				if err == nil {
					err = f.Def.CheckState(v)
				}
				if err != nil {
					// Possible for exit actions of a rule that a reload
					// removed, checked against the old config.
					slog.Warn("ignoring set action", "rule", rule, "fact", n, "error", err)
					continue
				}
				if e.setBy(f, v, t, by) {
					changed = true
				}
			}
			continue
		}
		others = append(others, a)
	}
	if len(others) > 0 && e.deps.Actions != nil {
		if cr, ok := e.deps.Actions.(plugin.CauseRunner); ok {
			cr.RunCause(rule, event, others, cause)
		} else {
			e.deps.Actions.Run(rule, event, others)
		}
	}
	return changed
}

// linger applies the rule's linger time to a freshly evaluated condition and
// returns whether the rule should match.
func (r *rule) linger(cond bool, t time.Time) bool {
	if cond || !r.Matched || r.Def.Linger <= 0 {
		if cond && !r.FalseSince.IsZero() {
			slog.Info("rule condition true again while lingering", "rule", r.Def.Name)
		}
		r.FalseSince = time.Time{}
		return cond
	}
	if r.FalseSince.IsZero() {
		r.FalseSince = t
		slog.Info("rule condition false; lingering", "rule", r.Def.Name, "for", r.Def.Linger)
	}
	return t.Before(r.lingerUntil())
}

// lingerUntil is when a lingering rule stops matching, or zero.
func (r *rule) lingerUntil() time.Time {
	if r.FalseSince.IsZero() || r.Def.Linger <= 0 {
		return time.Time{}
	}
	return r.FalseSince.Add(r.Def.Linger)
}

func (e *Engine) allRules() []*rule {
	if len(e.temps) == 0 {
		return e.rules
	}
	out := make([]*rule, 0, len(e.temps)+len(e.rules))
	out = append(out, e.temps...)
	return append(out, e.rules...)
}

func (e *Engine) reconcile() {
	e.outputErr = false
	for _, o := range e.outputs {
		var wants []plugin.Want
		for _, r := range e.allRules() {
			if !r.Matched {
				continue
			}
			if claim, ok := r.Def.Outputs[o.Name()]; ok {
				wants = append(wants, plugin.Want{Rule: r.Def.Name, Claim: claim})
			}
		}
		if err := o.Reconcile(wants); err != nil {
			slog.Warn("cannot apply output", "output", o.Name(), "error", err)
			e.outputErr = true
		}
	}
}

// schedule works out when the next evaluation is needed.
func (e *Engine) schedule(t time.Time) {
	var next time.Time
	consider := func(w time.Time) {
		if w.After(t) && (next.IsZero() || w.Before(next)) {
			next = w
		}
	}
	ticks := false
	progs := make([]*expr.Program, 0, len(e.comp.ExprOrder)+len(e.rules)+len(e.temps))
	for _, name := range e.comp.ExprOrder {
		if p := e.facts[name].Def.Prog; p != nil {
			progs = append(progs, p)
		}
	}
	for _, name := range e.comp.ExprOrder {
		f := e.facts[name]
		state, _ := f.Value.(string)
		for _, tr := range f.Def.Trans {
			if !tr.leaves(state) {
				continue
			}
			if tr.When != nil {
				progs = append(progs, tr.When)
			}
			if at := f.inState(); tr.After > 0 && !at.IsZero() {
				consider(at.Add(tr.After))
			}
		}
	}
	for _, r := range e.allRules() {
		if r.Def.On != "" {
			continue // evaluated only when its event occurs
		}
		progs = append(progs, r.Def.While)
		if r.Def.Hold != nil {
			progs = append(progs, r.Def.Hold)
		}
		if r.Temp != nil && !r.Temp.Until.IsZero() {
			consider(r.Temp.Until)
		}
		if u := r.lingerUntil(); !u.IsZero() {
			consider(u)
		}
	}
	for _, p := range progs {
		ticks = ticks || p.Ticks
		for _, th := range p.Thresholds {
			f := e.facts[th.Fact]
			if f == nil || f.Changed.IsZero() {
				continue
			}
			// A strict comparison flips just after the threshold.
			consider(f.Changed.Add(th.After + time.Millisecond))
		}
	}
	for _, f := range e.facts {
		if f.pending != nil {
			consider(f.pending.due)
		}
	}
	if ticks {
		consider(t.Add(e.comp.Config.Tick))
	}
	if e.outputErr {
		consider(t.Add(retryAfter))
	}
	if e.machineStuck {
		consider(t.Add(e.comp.Config.Tick))
	}
	e.nextWake = next
}

func sortedSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Resumed is called from any goroutine after the machine wakes from sleep.
// Every source re-reads, since values may have changed while asleep.
func (e *Engine) Resumed() { e.post(e.RefreshAll) }

// defKey identifies everything about a fact's definition that shapes its
// value. It is stored in the state file.
func defKey(d *FactDef) string {
	return d.SourceKey() + "|" + d.Type + "|" + d.Transform
}
