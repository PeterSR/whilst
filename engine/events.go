package engine

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/internal/enginehook"
	"github.com/PeterSR/whilst/plugin"
	"github.com/PeterSR/whilst/value"
)

// Event is one change the engine made, reported to Deps.OnEvent.
//
// There are two sorts. A level is a state that lasts (whether a rule
// matches, a machine's state, a fact's health): the engine reports a level
// event whenever the state of one of its tracks changes, with the old state
// in Prev. An edge is a moment (a machine moving, an event occurring): State
// and Prev are empty, except for machine.moved.
//
// Kind is one of the Kind constants, never a user string. Name is a rule or
// fact name (OUTPUT:KEY for the output kinds), and empty for engine kinds. ID
// is the temporary rule id for a temporary rule's tracks and temp.* edges. Detail is small and kind specific: its values are
// strings, numbers, bools, lists of strings or (for labels) maps of strings.
//
// A track that appears reports its first state with Prev empty. A track that
// disappears (a rule or fact removed by a reload, a temporary rule dropped, an
// output item no longer listed) reports State "removed" with Detail "removed"
// set to true, so a value that happens to read "removed" is not mistaken for
// it. rule.match, rule.phase and output.held first report their resting state
// (unmatched, off, released) if they are not at rest. A change of Detail alone
// is reported with State equal to Prev; for health kinds such changes are
// reported at most once a minute per track, and a change held back is
// reported when the minute is up.
type Event struct {
	Kind  string
	Name  string
	ID    string
	State string
	Prev  string
	// At is the engine's time: for level events the time of the
	// iteration (or evaluation) that saw the change, for edges the time
	// they happened.
	At time.Time
	// Cause is the text status and why show for the change, if any.
	Cause  string
	Detail map[string]any
}

// Level is one track's current state, as of the last projection.
type Level struct {
	Kind, Name, ID, State string
	// Since is the At of the event that set State.
	Since  time.Time
	Detail map[string]any
}

// The event kinds. Level kinds come first, in the order a projection
// reports them.
const (
	KindRuleMatch     = "rule.match"     // matched, unmatched
	KindRulePhase     = "rule.phase"     // unknown, condition, lingering (Detail until), holding, off
	KindRuleHealth    = "rule.health"    // unknown, ok, waiting, error (Detail error)
	KindMachineState  = "machine.state"  // the machine's state (Detail via: reload after a reset)
	KindMachineHealth = "machine.health" // ok, waiting, error (Detail transitions, error)
	KindFactValue     = "fact.value"     // the value (Detail type); state facts and log_changes only
	KindFactQuality   = "fact.quality"   // none, guess, known
	KindFactHealth    = "fact.health"    // ok, waiting, error (Detail error)
	KindOutputHeld    = "output.held"    // held, released (Detail wanted_by); Name is OUTPUT:KEY
	KindOutputHealth  = "output.health"  // ok, error (Detail error); Name is OUTPUT:KEY
	KindEngineConfig  = "engine.config"  // ok, error (Detail error)

	KindRuleFired      = "rule.fired"      // a rule with on ran (Detail on, occurrences, pass)
	KindRuleFlipped    = "rule.flipped"    // a rule changed more than once between projections (Detail changes, states)
	KindMachineMoved   = "machine.moved"   // one transition; State and Prev are the states (Detail transition, when, after, labels, pass)
	KindEventOccurred  = "event.occurred"  // an occurrence of an event fact (Detail value, type)
	KindTempAdded      = "temp.added"      // Ensure added a temporary rule (Detail until, attached)
	KindTempEnded      = "temp.ended"      // released, caller gone or expired (Detail reason); a rule added before the baseline or restored gets no temp.added but does get this
	KindEngineStarted  = "engine.started"  // Run started (Detail restored, dropped_temps)
	KindEngineReloaded = "engine.reloaded" // Reload applied a config (Detail rules, facts)
	KindEngineStopping = "engine.stopping" // Run is returning
)

// LevelKind reports whether kind is a level kind, as opposed to an edge.
func LevelKind(kind string) bool {
	for _, k := range kindNames {
		if k == kind {
			return true
		}
	}
	return false
}

// StateRemoved is the State of a track that disappeared.
const StateRemoved = "removed"

// kind numbers the level kinds in the order a diff reports them.
type kind uint8

const (
	kRuleMatch kind = iota
	kRulePhase
	kRuleHealth
	kMachineState
	kMachineHealth
	kFactValue
	kFactQuality
	kFactHealth
	kOutputHeld
	kOutputHealth
	kEngineConfig
)

var kindNames = [...]string{
	kRuleMatch:     KindRuleMatch,
	kRulePhase:     KindRulePhase,
	kRuleHealth:    KindRuleHealth,
	kMachineState:  KindMachineState,
	kMachineHealth: KindMachineHealth,
	kFactValue:     KindFactValue,
	kFactQuality:   KindFactQuality,
	kFactHealth:    KindFactHealth,
	kOutputHeld:    KindOutputHeld,
	kOutputHealth:  KindOutputHealth,
	kEngineConfig:  KindEngineConfig,
}

// rest is the state a vanishing track reports before it is removed, or ""
// for kinds without one.
func (k kind) rest() string {
	switch k {
	case kRuleMatch:
		return "unmatched"
	case kRulePhase:
		return "off"
	case kOutputHeld:
		return "released"
	}
	return ""
}

// health reports whether changes of Detail alone are rate limited.
func (k kind) health() bool {
	return k == kRuleHealth || k == kMachineHealth || k == kFactHealth || k == kOutputHealth
}

// textEvery bounds how often a health track reports a change of its Detail
// alone, so a source whose error text carries a counter cannot flood a log.
const textEvery = time.Minute

// maxDetailList bounds the lists in Detail.
const maxDetailList = 16

// detail is a level's Detail in a form that is cheap to build and compare;
// the map is built only for events and Levels.
type detail struct {
	err   string
	until time.Time
	typ   string
	via   string
	trans []string
	// wantedBy is the rules that want an output item, sorted.
	wantedBy []string
	// wantedN is the full count when wantedBy was cut at maxDetailList, else 0.
	wantedN int
}

func (d detail) equal(o detail) bool {
	return d.err == o.err && d.until.Equal(o.until) && d.typ == o.typ && d.via == o.via && slices.Equal(d.trans, o.trans) &&
		slices.Equal(d.wantedBy, o.wantedBy) && d.wantedN == o.wantedN
}

func (d detail) toMap() map[string]any {
	if d.err == "" && d.until.IsZero() && d.typ == "" && d.via == "" && d.trans == nil && d.wantedBy == nil {
		return nil
	}
	m := map[string]any{}
	if d.err != "" {
		m["error"] = d.err
	}
	if !d.until.IsZero() {
		m["until"] = d.until.Format(time.RFC3339Nano)
	}
	if d.typ != "" {
		m["type"] = d.typ
	}
	if d.via != "" {
		m["via"] = d.via
	}
	if d.trans != nil {
		m["transitions"] = slices.Clone(d.trans)
	}
	if d.wantedBy != nil {
		m["wanted_by"] = slices.Clone(d.wantedBy)
	}
	if d.wantedN > 0 {
		m["wanted_by_count"] = d.wantedN
	}
	return m
}

// level is one track of a projection.
type level struct {
	kind  kind
	name  string
	id    string
	state string
	d     detail
	since time.Time
	// textAt is when a change of Detail alone was last reported.
	textAt time.Time
	// rule is the rule of a rule track, for its cause.
	rule *rule
}

func cmpLevel(a, b level) int {
	if c := cmp.Compare(a.kind, b.kind); c != 0 {
		return c
	}
	if c := strings.Compare(a.name, b.name); c != 0 {
		return c
	}
	return strings.Compare(a.id, b.id)
}

// cause is the cause text of a level event.
func (l *level) cause() string {
	if l.rule == nil {
		return ""
	}
	switch {
	case l.kind == kRuleMatch:
		return causeText(l.rule.Cause)
	case l.kind == kRulePhase && l.state == "lingering":
		return causeText(l.rule.lingerCause)
	}
	return ""
}

type flipKey struct{ name, id string }

// flip counts one rule's changes of Matched since the last projection.
type flip struct {
	name, id string
	n        int
	states   []string
	at       time.Time
}

// eventsOn reports whether events are being reported: Deps.OnEvent is set
// and the baseline has been taken.
func (e *Engine) eventsOn() bool { return e.deps.OnEvent != nil && e.baselined }

// emit reports an edge (or a level event the diff built).
func (e *Engine) emit(ev Event) {
	if e.eventsOn() {
		e.deps.OnEvent(ev)
	}
}

// emitEdge reports an edge at time t. Within an evaluation it adds the pass
// to Detail.
func (e *Engine) emitEdge(k, name, id, state, prev, cause string, d map[string]any, t time.Time) {
	if !e.eventsOn() {
		return
	}
	if e.pass > 0 {
		if d == nil {
			d = map[string]any{}
		}
		d["pass"] = e.pass
	}
	e.emit(Event{Kind: k, Name: name, ID: id, State: state, Prev: prev, At: t, Cause: cause, Detail: d})
}

// noteFlip counts a change of a rule's Matched for rule.flipped.
func (e *Engine) noteFlip(r *rule, matched bool, t time.Time) {
	if !e.eventsOn() {
		return
	}
	id := ""
	if r.Temp != nil {
		id = r.Temp.ID
	}
	k := flipKey{r.Def.Name, id}
	f := e.flips[k]
	if f == nil {
		if e.flips == nil {
			e.flips = map[flipKey]*flip{}
		}
		f = &flip{name: k.name, id: k.id}
		e.flips[k] = f
	}
	f.n++
	f.at = t
	if len(f.states) >= maxDetailList {
		f.states = slices.Delete(f.states, 0, 1)
	}
	f.states = append(f.states, matchState(matched))
}

func matchState(m bool) string {
	if m {
		return "matched"
	}
	return "unmatched"
}

// projectEvents compares the engine's state with the last projection and
// reports each difference to Deps.OnEvent, at time t. Run calls it at the end
// of every loop iteration (except while a Batch is open) and once more as it
// stops; package whilsttest, which drives the engine itself, calls it through
// internal/enginehook after each group of changes and evaluation. Without
// Deps.OnEvent it does nothing. The first call takes the baseline: it reports
// nothing but engine.started. It must run on the engine goroutine.
func (e *Engine) projectEvents(t time.Time) {
	if e.deps.OnEvent == nil {
		return
	}
	if !e.baselined {
		e.levels = e.build(nil)
		for i := range e.levels {
			e.levels[i].since = t
		}
		e.baselined = true
		d := map[string]any{"restored": e.restored}
		if len(e.droppedTemps) > 0 {
			d["dropped_temps"] = slices.Clone(e.droppedTemps)
		}
		e.emitEdge(KindEngineStarted, "", "", "", "", "", d, t)
		return
	}
	if len(e.flips) > 0 {
		keys := slices.SortedFunc(maps.Keys(e.flips), func(a, b flipKey) int {
			return cmp.Or(strings.Compare(a.name, b.name), strings.Compare(a.id, b.id))
		})
		for _, k := range keys {
			if f := e.flips[k]; f.n > 1 {
				e.emitEdge(KindRuleFlipped, f.name, f.id, "", "", "", map[string]any{"changes": f.n, "states": f.states}, f.at)
			}
		}
		clear(e.flips)
	}
	e.diff(t)
}

// Levels returns every track's state. Once Run has taken the baseline with
// Deps.OnEvent set, it is the state as of the last projection, so it agrees
// with the events reported so far. Otherwise nothing is projected as the
// engine runs, so Levels projects the current state on each call, and Since
// is zero. It must run on the engine goroutine (in Do).
func (e *Engine) Levels() []Level {
	levels := e.levels
	if e.deps.OnEvent == nil || !e.baselined {
		levels = e.build(nil)
	}
	out := make([]Level, len(levels))
	for i := range levels {
		l := &levels[i]
		out[i] = Level{Kind: kindNames[l.kind], Name: l.name, ID: l.id, State: l.state, Since: l.since, Detail: l.d.toMap()}
	}
	return out
}

// diff projects the state at t, reports how it differs from the last
// projection and keeps it.
func (e *Engine) diff(t time.Time) {
	old := e.levels
	cur := e.build(e.spare)
	e.levelWake = time.Time{}
	i, j := 0, 0
	for i < len(old) || j < len(cur) {
		var c int
		switch {
		case i == len(old):
			c = 1
		case j == len(cur):
			c = -1
		default:
			c = cmpLevel(old[i], cur[j])
		}
		switch {
		case c < 0:
			o := &old[i]
			i++
			prev := o.state
			if rest := o.kind.rest(); rest != "" && o.state != rest {
				e.emitLevel(o, rest, prev, detail{}, t)
				prev = rest
			}
			e.emit(Event{Kind: kindNames[o.kind], Name: o.name, ID: o.id, State: StateRemoved, Prev: prev, At: t,
				Detail: map[string]any{"removed": true}})
		case c > 0:
			n := &cur[j]
			j++
			n.since = t
			e.emitLevel(n, n.state, "", n.d, t)
		default:
			o, n := &old[i], &cur[j]
			i++
			j++
			n.since, n.textAt = o.since, o.textAt
			switch {
			case n.state != o.state:
				n.since = t
				e.emitLevel(n, n.state, o.state, n.d, t)
			case !n.d.equal(o.d):
				if n.kind.health() {
					due := o.textAt.Add(textEvery)
					if !o.textAt.IsZero() && t.Before(due) && !t.Before(o.textAt) {
						// Held back: the level keeps the text last
						// reported, and Run wakes when the minute is up.
						n.d = o.d
						if e.levelWake.IsZero() || due.Before(e.levelWake) {
							e.levelWake = due
						}
						continue
					}
					n.textAt = t
				}
				e.emitLevel(n, n.state, o.state, n.d, t)
			}
		}
	}
	clear(old)
	e.spare, e.levels = old[:0], cur
}

func (e *Engine) emitLevel(l *level, state, prev string, d detail, t time.Time) {
	if !e.eventsOn() {
		return
	}
	e.emit(Event{Kind: kindNames[l.kind], Name: l.name, ID: l.id, State: state, Prev: prev, At: t, Cause: l.cause(), Detail: d.toMap()})
}

// projOrder is the order tracks are projected in: rules and temporary rules
// together by name then id, and facts by name. It is cached, and rebuilt
// after a change of the rules, temporary rules or facts (see
// invalidateOrder).
type projOrder struct {
	valid bool
	rules []*rule
	facts []namedFact
}

type namedFact struct {
	name string
	f    *fact
}

// invalidateOrder is called wherever e.rules, e.temps or e.facts change.
func (e *Engine) invalidateOrder() { e.order.valid = false }

func (e *Engine) projectionOrder() *projOrder {
	o := &e.order
	if o.valid {
		return o
	}
	o.rules = append(o.rules[:0], e.rules...)
	o.rules = append(o.rules, e.temps...)
	slices.SortStableFunc(o.rules, func(a, b *rule) int {
		if c := strings.Compare(a.Def.Name, b.Def.Name); c != 0 {
			return c
		}
		return strings.Compare(ruleID(a), ruleID(b))
	})
	o.facts = o.facts[:0]
	for name, f := range e.facts {
		o.facts = append(o.facts, namedFact{name, f})
	}
	slices.SortFunc(o.facts, func(a, b namedFact) int { return strings.Compare(a.name, b.name) })
	o.valid = true
	return o
}

func ruleID(r *rule) string {
	if r.Temp != nil {
		return r.Temp.ID
	}
	return ""
}

// build appends every track of the engine's current state to buf, already in
// the order of cmpLevel: kind by kind, and within a kind by name then id.
func (e *Engine) build(buf []level) []level {
	out := buf[:0]
	o := e.projectionOrder()
	var items []level
	for k := kRuleMatch; k <= kEngineConfig; k++ {
		switch k {
		case kOutputHeld, kOutputHealth:
			if k == kOutputHeld {
				items = e.outputItems()
			}
			for _, it := range items {
				out = append(out, outputLevel(k, it))
			}
		case kRuleMatch, kRulePhase, kRuleHealth:
			for _, r := range o.rules {
				if l, ok := ruleLevel(k, r); ok {
					out = append(out, l)
				}
			}
		case kEngineConfig:
			cfg := level{kind: kEngineConfig, state: "ok"}
			if e.configError != "" {
				cfg.state, cfg.d.err = "error", e.configError
			}
			out = append(out, cfg)
		default:
			for _, nf := range o.facts {
				if l, ok := e.factLevel(k, nf.name, nf.f); ok {
					out = append(out, l)
				}
			}
		}
	}
	return out
}

// outKey identifies an output item, to reuse its OUTPUT:KEY name.
type outKey struct{ out, key string }

// outputItems returns one level per output item, named OUTPUT:KEY, sorted by
// name, in the engine's reused buffer. The level carries the item's state as
// held, and outputLevel derives each kind's track from it. When an output
// reports a key twice, the first item in its Status order counts and the rest
// are dropped.
func (e *Engine) outputItems() []level {
	buf := e.itemBuf[:0]
	if e.itemNames == nil {
		e.itemNames, e.itemNamesOld = map[outKey]string{}, map[outKey]string{}
	}
	names := e.itemNames
	for _, o := range e.outputs {
		oname := o.Name()
		for _, it := range o.Status() {
			k := outKey{oname, it.Key}
			name, ok := e.itemNamesOld[k]
			if !ok {
				name = oname + ":" + it.Key
			}
			names[k] = name
			l := level{name: name, state: "released"}
			if it.Held {
				l.state = "held"
			}
			if w := it.WantedBy; len(w) > 0 {
				if !slices.IsSorted(w) {
					w = slices.Clone(w)
					slices.Sort(w)
				}
				if len(w) > maxDetailList {
					l.d.wantedN = len(w)
					w = w[:maxDetailList]
				}
				// Never keep the output's own slice.
				l.d.wantedBy = slices.Clone(w)
			}
			l.d.err = it.Err
			buf = append(buf, l)
		}
	}
	clear(e.itemNamesOld)
	// The swapped maps keep their peak capacity, which is bounded by the
	// most items an output has listed at once.
	e.itemNames, e.itemNamesOld = e.itemNamesOld, names
	slices.SortStableFunc(buf, func(a, b level) int { return strings.Compare(a.name, b.name) })
	buf = slices.CompactFunc(buf, func(a, b level) bool { return a.name == b.name })
	e.itemBuf = buf
	return buf
}

// outputLevel is the track of kind k for an output item.
func outputLevel(k kind, it level) level {
	l := level{kind: k, name: it.name}
	switch k {
	case kOutputHeld:
		l.state, l.d.wantedBy, l.d.wantedN = it.state, it.d.wantedBy, it.d.wantedN
	case kOutputHealth:
		l.state = "ok"
		if it.d.err != "" {
			l.state, l.d.err = "error", it.d.err
		}
	}
	return l
}

func ruleHealth(r *rule) (state, err string) {
	switch {
	case !r.evaluated:
		return "unknown", ""
	case r.Err == "":
		return "ok", ""
	case r.Waiting:
		return "waiting", r.Err
	}
	return "error", r.Err
}

// ruleLevel is rule r's track of kind k, if it has one.
func ruleLevel(k kind, r *rule) (level, bool) {
	l := level{kind: k, name: r.Def.Name, id: ruleID(r), rule: r}
	hs, herr := ruleHealth(r)
	// A rule with on never matches; its runs are rule.fired edges.
	switch k {
	case kRuleHealth:
		l.state, l.d.err = hs, herr
	case kRuleMatch:
		if r.Def.On != "" {
			return l, false
		}
		l.state = matchState(r.Matched)
	case kRulePhase:
		if r.Def.On != "" {
			return l, false
		}
		switch {
		case !r.Matched:
			l.state = "off"
		case hs != "ok":
			// As in status, a linger is not known while the condition
			// cannot be evaluated.
			l.state = "unknown"
		case r.Holding:
			l.state = "holding"
		case !r.lingerUntil().IsZero():
			l.state, l.d.until = "lingering", r.lingerUntil()
		default:
			l.state = "condition"
		}
	}
	return l, true
}

// factLevel is fact f's track of kind k, if it has one.
func (e *Engine) factLevel(k kind, name string, f *fact) (level, bool) {
	l := level{kind: k, name: name}
	machine := f.Def.Kind == config.SrcStateMachine
	switch k {
	case kMachineState:
		if !machine {
			return l, false
		}
		l.state, _ = f.Value.(string)
		if f.viaReload {
			l.d.via = "reload"
		}
	case kMachineHealth:
		if !machine {
			return l, false
		}
		return machineHealth(name, f), true
	case kFactValue:
		if machine || !(f.Def.Kind == config.SrcState || f.Def.LogChanges) {
			return l, false
		}
		if f.Has {
			// A string "" and no value both read as ""; type tells them
			// apart.
			l.state, l.d.typ = valueState(f.Value), value.Kind(f.Value)
		}
	case kFactQuality:
		switch {
		case !f.Has:
			l.state = "none"
		case f.Provisional:
			l.state = "guess"
		default:
			l.state = "known"
		}
	case kFactHealth:
		switch {
		case f.Err != "":
			l.state, l.d.err = "error", f.Err
		case e.waiting[name]:
			l.state = "waiting"
		default:
			l.state = "ok"
		}
	}
	return l, true
}

// machineHealth reads the transitions the machine evaluated in its latest
// step only: transErr keeps stale text for the others.
func machineHealth(name string, f *fact) level {
	l := level{kind: kMachineHealth, name: name, state: "ok"}
	var errs, waits []string
	var errText, waitText string
	for i, ev := range f.transEval {
		if !ev || f.transErr[i] == "" {
			continue
		}
		id := f.Def.Trans[i].ID
		if f.transWaiting[i] {
			if waitText == "" {
				waitText = f.transErr[i]
			}
			if len(waits) < maxDetailList {
				waits = append(waits, id)
			}
			continue
		}
		if errText == "" {
			errText = f.transErr[i]
		}
		if len(errs) < maxDetailList {
			errs = append(errs, id)
		}
	}
	switch {
	case errs != nil:
		l.state, l.d.err, l.d.trans = "error", errText, errs
	case waits != nil:
		l.state, l.d.err, l.d.trans = "waiting", waitText, waits
	}
	return l
}

// valueState is a value as a reader would type it: a string as is, anything
// else as compact JSON.
func valueState(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return ""
	case bool:
		if x {
			return "true"
		}
		return "false"
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return value.Format(v)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// machineMoved reports one transition of a state machine.
func (e *Engine) machineMoved(f *fact, tr *TransDef, from string, cause []plugin.Cause, t time.Time) {
	if !e.eventsOn() {
		return
	}
	d := map[string]any{"transition": tr.ID}
	if tr.When != nil {
		d["when"] = tr.When.Source
	}
	if tr.After > 0 {
		d["after"] = tr.After.String()
	}
	if len(tr.Labels) > 0 {
		d["labels"] = maps.Clone(tr.Labels)
	}
	e.emitEdge(KindMachineMoved, f.Def.Name, "", tr.To, from, causeText(cause), d, t)
}

func init() {
	enginehook.Project = func(e any, t time.Time) { e.(*Engine).projectEvents(t) }
}
