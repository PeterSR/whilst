package engine

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/plugin"
)

// These tests drive the engine through Run and Do, as an application does,
// and check what OnEvent reports.

type eventLog struct {
	mu  sync.Mutex
	evs []Event
}

func (l *eventLog) add(e Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.evs = append(l.evs, e)
}

func (l *eventLog) all() []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.evs)
}

func recordEvents(h *harness) *eventLog {
	l := &eventLog{}
	h.e.deps.OnEvent = l.add
	return l
}

// waitFor polls on the engine goroutine until cond holds.
func waitFor(t *testing.T, h *harness, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var ok bool
		h.e.Do(func() { ok = cond() })
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func has(evs []Event, kind, name, state string) bool {
	return slices.ContainsFunc(evs, func(e Event) bool { return e.Kind == kind && e.Name == name && e.State == state })
}

func levelEvents(evs []Event) []Event {
	var out []Event
	for _, e := range evs {
		if LevelKind(e.Kind) {
			out = append(out, e)
		}
	}
	return out
}

// checkRebuild compares the levels rebuilt from the baseline and events
// with Levels, on the engine goroutine.
func checkRebuild(t *testing.T, h *harness, baseline []Level, log *eventLog) {
	t.Helper()
	type key struct{ k, n, id string }
	var bad string
	h.e.Do(func() {
		m := map[key]Level{}
		for _, l := range baseline {
			m[key{l.Kind, l.Name, l.ID}] = l
		}
		for _, e := range levelEvents(log.all()) {
			k := key{e.Kind, e.Name, e.ID}
			if e.Detail["removed"] == true {
				delete(m, k)
				continue
			}
			l, ok := m[k]
			if !ok || l.State != e.State {
				l.Since = e.At
			}
			l.Kind, l.Name, l.ID, l.State, l.Detail = e.Kind, e.Name, e.ID, e.State, e.Detail
			m[k] = l
		}
		levels := h.e.Levels()
		if len(levels) != len(m) {
			bad = "count differs"
			return
		}
		for _, l := range levels {
			r := m[key{l.Kind, l.Name, l.ID}]
			if r.State != l.State || !r.Since.Equal(l.Since) || !reflect.DeepEqual(r.Detail, l.Detail) {
				bad = l.Kind + ":" + l.Name + " differs"
			}
		}
	})
	if bad != "" {
		t.Errorf("levels rebuilt from events: %s", bad)
	}
}

const runConfig = `
[fact.ac]
type = "bool"
command = "true"

[[rule]]
name = "r"
while = "ac"
inhibit = ["sleep"]
`

// Run takes a silent baseline (restored state is not reported), reports
// engine.started, then the changes of each iteration, and at shutdown a
// last projection before engine.stopping.
func TestRunEventsStartAndStop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	h := newHarness(t, runConfig, path)
	h.set("ac", true)
	h = newHarness(t, runConfig, path)
	log := recordEvents(h)
	// The baseline as engine.started reports it, before any evaluation:
	// OnEvent runs on the engine goroutine.
	var baseline []Level
	add := h.e.deps.OnEvent
	h.e.deps.OnEvent = func(ev Event) {
		if ev.Kind == KindEngineStarted {
			baseline = h.e.Levels()
		}
		add(ev)
	}
	stop := runEngine(t, h)
	waitFor(t, h, "engine.started", func() bool { return len(log.all()) > 0 })
	evs := log.all()
	if evs[0].Kind != KindEngineStarted || evs[0].Detail["restored"] != true {
		t.Fatalf("start events %+v", evs)
	}
	for _, e := range evs {
		if e.Kind == KindRuleMatch {
			t.Fatalf("the restored match was reported: %+v", e)
		}
	}
	// A restored rule is matched in the baseline, but until its first
	// evaluation (after settle) its phase and health are unknown.
	want := map[string]string{KindRuleMatch: "matched", KindRulePhase: "unknown", KindRuleHealth: "unknown"}
	seen := 0
	for _, l := range baseline {
		if l.Name == "r" && want[l.Kind] != "" {
			seen++
			if l.State != want[l.Kind] {
				t.Errorf("restored rule in the baseline: %+v, want state %s", l, want[l.Kind])
			}
		}
	}
	if seen != len(want) {
		t.Fatalf("found %d of %d levels of rule r in the baseline %+v", seen, len(want), baseline)
	}
	h.e.Do(func() { h.e.Apply(sourceUpdate("ac", false), now()) })
	waitFor(t, h, "unmatched", func() bool { return has(log.all(), KindRuleMatch, "r", "unmatched") })
	checkRebuild(t, h, baseline, log)
	// A change that marks nothing dirty is still seen.
	h.e.Do(func() { h.e.SetConfigError(errors.New("bad config")) })
	waitFor(t, h, "config error", func() bool { return has(log.all(), KindEngineConfig, "", "error") })
	checkRebuild(t, h, baseline, log)
	// The source fails: shutdown's last projection reports it.
	h.e.Do(func() {
		h.e.Apply(plugin.Update{Fact: "ac", Err: errors.New("late error")}, now())
	})
	stop()
	evs = log.all()
	n := len(evs)
	if evs[n-1].Kind != KindEngineStopping || !has(evs, KindFactHealth, "ac", "error") {
		t.Errorf("last events %+v", evs[max(0, n-3):])
	}
}

// While a batch is open nothing is projected; edges still come at once.
// The projection after the batch covers it. A rule that EnsureNow's own
// evaluation turned on during the batch and that ends after it is
// rule.flipped, as its changes are counted between projections.
func TestRunEventsBatch(t *testing.T) {
	h := newHarness(t, runConfig, "")
	log := recordEvents(h)
	stop := runEngine(t, h)
	defer stop()
	h.e.Do(func() { h.e.Apply(sourceUpdate("ac", true), now()) })
	waitFor(t, h, "matched", func() bool { return has(log.all(), KindRuleMatch, "r", "matched") })
	before := len(log.all())

	end := h.e.Batch()
	var id string
	h.e.Do(func() {
		var err error
		id, _, _, err = h.e.EnsureNow(TempSpec{Name: "t", While: "ac", Outputs: map[string]any{"inhibit": []any{"idle"}}}, "")
		if err != nil {
			t.Error(err)
		}
	})
	next, err := parseConfig(runConfig + "\n[fact.extra]\nstate = [\"x\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	comp, err := Compile(next, h.e.Outputs())
	if err != nil {
		t.Fatal(err)
	}
	h.e.Do(func() { h.e.Reload(comp) })
	h.e.Do(func() { h.e.Release(id) })
	// A few iterations pass with the batch open.
	for range 3 {
		h.e.Do(func() {})
	}
	mid := log.all()[before:]
	if len(levelEvents(mid)) != 0 || !slices.ContainsFunc(mid, func(e Event) bool { return e.Kind == KindEngineReloaded }) {
		t.Fatalf("during the batch: %+v", mid)
	}
	end()
	waitFor(t, h, "the projection after the batch", func() bool { return len(levelEvents(log.all()[before:])) > 0 })
	after := log.all()[before:]
	flipped := slices.IndexFunc(after, func(e Event) bool { return e.Kind == KindRuleFlipped && e.Name == "ensure:t" })
	if flipped < 0 || after[flipped].Detail["changes"] != 2 || after[flipped].ID != id {
		t.Errorf("no rule.flipped: %+v", after)
	}
	if !has(after, KindFactValue, "extra", "x") {
		t.Errorf("reload not projected: %+v", after)
	}
	// The temporary rule was added and dropped between two projections:
	// it never had a track.
	for _, e := range after {
		if LevelKind(e.Kind) && e.ID == id {
			t.Errorf("track of a temp that came and went: %+v", e)
		}
	}
}

// A matching temporary rule that was released (or whose caller went away)
// and that a reload drops before any evaluation still reports that it no
// longer matches, to OnRule and as events.
func TestReloadDropsEndedTempWithOnRule(t *testing.T) {
	h := newHarness(t, runConfig, "")
	rules := recordRules(h)
	log := recordEvents(h)
	stop := runEngine(t, h)
	defer stop()
	h.e.Do(func() { h.e.Apply(sourceUpdate("ac", true), now()) })
	var id string
	h.e.Do(func() {
		id, _, _, _ = h.e.EnsureNow(TempSpec{Name: "t", While: "ac", Outputs: map[string]any{"inhibit": []any{"idle"}}}, "")
	})
	waitFor(t, h, "temp matched", func() bool { return has(log.all(), KindRuleMatch, "ensure:t", "matched") })
	h.e.Do(func() {
		h.e.Release(id)
		h.reload(runConfig)
	})
	waitFor(t, h, "temp removed", func() bool { return has(log.all(), KindRuleMatch, "ensure:t", StateRemoved) })
	var got []RuleChange
	h.e.Do(func() { got = slices.Clone(*rules) })
	if n := len(got); n < 2 || got[n-1].Name != "ensure:t" || got[n-1].Matched {
		t.Errorf("OnRule: %+v", got)
	}
	evs := log.all()
	i := slices.IndexFunc(evs, func(e Event) bool { return e.Kind == KindRuleMatch && e.Name == "ensure:t" && e.State == "unmatched" })
	if i < 0 || evs[i+1].State != StateRemoved {
		t.Errorf("events %+v", evs)
	}
	if h.locker.Held() != "sleep" {
		t.Errorf("held %q", h.locker.Held())
	}
}

// engine.started names the temporary rules Restore dropped.
func TestRunEventsDroppedTemps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	h := newHarness(t, runConfig, path)
	h.set("ac", true)
	if _, err := h.e.Ensure(TempSpec{Name: "soon", Until: time.Now().Add(50 * time.Millisecond), Outputs: map[string]any{"inhibit": []any{"shutdown"}}}, ""); err != nil {
		t.Fatal(err)
	}
	h.eval()
	time.Sleep(60 * time.Millisecond)
	h = newHarness(t, runConfig, path)
	log := recordEvents(h)
	stop := runEngine(t, h)
	defer stop()
	waitFor(t, h, "engine.started", func() bool { return len(log.all()) > 0 })
	d := log.all()[0].Detail
	if names, _ := d["dropped_temps"].([]string); !slices.Equal(names, []string{"ensure:soon"}) {
		t.Errorf("detail %v", d)
	}
}

// While a batch is open, a held back health text that is due must not wake
// the loop again and again: nothing is projected during the batch, so the
// wake could not clear.
func TestRunBatchDoesNotSpinOnDueHeldText(t *testing.T) {
	h := newHarness(t, runConfig, "")
	recordEvents(h)
	stop := runEngine(t, h)
	defer stop()
	end := h.e.Batch()
	defer end()
	var before int
	h.e.Do(func() {
		h.e.levelWake = now().Add(-time.Second)
		before = h.e.iterations
	})
	time.Sleep(150 * time.Millisecond)
	var after int
	h.e.Do(func() { after = h.e.iterations })
	if n := after - before; n > 10 {
		t.Errorf("%d loop iterations in 150 ms with a batch open", n)
	}
}

// Without OnEvent Run does not project, and Levels projects on the call.
func TestLevelsWithoutOnEventAreFresh(t *testing.T) {
	h := newHarness(t, runConfig, "")
	stop := runEngine(t, h)
	defer stop()
	h.e.Do(func() {
		if h.e.baselined || len(h.e.levels) != 0 {
			t.Errorf("projected without OnEvent: baselined=%v, %d levels", h.e.baselined, len(h.e.levels))
		}
		h.e.Apply(sourceUpdate("ac", true), now())
		h.e.settled = true
		h.e.Evaluate(now())
		found := false
		for _, l := range h.e.Levels() {
			if l.Kind == KindRuleMatch && l.Name == "r" {
				found = true
				if l.State != "matched" {
					t.Errorf("stale level %+v", l)
				}
			}
		}
		if !found {
			t.Error("no levels")
		}
	})
}

// The projection comes out in the order of cmpLevel, and the cached order
// follows temporary rules and reloads.
func TestProjectionOrder(t *testing.T) {
	h := newHarness(t, runConfig, "")
	sorted := func(when string) {
		t.Helper()
		ls := h.e.build(nil)
		if !slices.IsSortedFunc(ls, cmpLevel) {
			t.Errorf("%s: projection not in order", when)
		}
	}
	count := func(name string) int {
		n := 0
		for _, l := range h.e.build(nil) {
			if l.name == name {
				n++
			}
		}
		return n
	}
	sorted("start")
	spec := func(n string) TempSpec {
		return TempSpec{Name: n, While: "ac", Outputs: map[string]any{"inhibit": []any{"idle"}}}
	}
	for _, n := range []string{"z", "a", "m"} {
		if _, _, _, err := h.e.EnsureNow(spec(n), ""); err != nil {
			t.Fatal(err)
		}
		sorted("ensure " + n)
	}
	if count("ensure:a") != 3 || count("ensure:z") != 3 {
		t.Errorf("temps missing from the projection")
	}
	h.reload(runConfig + "\n[fact.extra]\nstate = [\"x\"]\n")
	sorted("reload")
	if count("extra") != 3 || count("ensure:m") != 3 {
		t.Errorf("reload not in the projection")
	}
}

// A temporary rule that no longer compiles after a reload keeps its state,
// but not a stale wait: its error is no longer about a fact still to be read.
func TestReloadUncompilableTempClearsWaiting(t *testing.T) {
	h := newHarness(t, runConfig, "")
	if _, _, _, err := h.e.EnsureNow(TempSpec{Name: "t", While: "ac", Outputs: map[string]any{"inhibit": []any{"idle"}}}, ""); err != nil {
		t.Fatal(err)
	}
	if len(h.e.temps) != 1 || !h.e.temps[0].Waiting {
		t.Fatalf("setup: the temp is not waiting for ac: %+v", h.e.temps)
	}
	h.reload("[fact.other]\ntype = \"bool\"\ncommand = \"true\"\n")
	r := h.e.temps[0]
	if r.Waiting || r.Err == "" {
		t.Errorf("Waiting %v, Err %q", r.Waiting, r.Err)
	}
	for _, l := range h.e.Levels() {
		if l.Kind == KindRuleHealth && l.Name == "ensure:t" && l.State != "error" {
			t.Errorf("health %+v", l)
		}
	}
}

// The projection order survives an evaluation that changes no temporary
// rule.
func TestOrderCacheSurvivesEvaluation(t *testing.T) {
	h := newHarness(t, runConfig, "")
	if _, _, _, err := h.e.EnsureNow(TempSpec{Name: "t", While: "ac", Outputs: map[string]any{"inhibit": []any{"idle"}}}, ""); err != nil {
		t.Fatal(err)
	}
	h.e.build(nil)
	if !h.e.order.valid {
		t.Fatal("order not cached")
	}
	h.eval()
	if !h.e.order.valid {
		t.Error("an evaluation that changed no temp dropped the cached order")
	}
}

// rule.flipped edges of one projection come by name, then temp id.
func TestFlippedOrder(t *testing.T) {
	h := newHarness(t, runConfig, "")
	var evs []Event
	h.e.deps.OnEvent = func(e Event) { evs = append(evs, e) }
	h.e.projectEvents(h.now)
	for _, n := range []string{"z", "a", "m"} {
		r := &rule{Def: &RuleDef{Name: n}}
		h.e.noteFlip(r, true, h.now)
		h.e.noteFlip(r, false, h.now)
	}
	evs = nil
	h.e.projectEvents(h.now)
	var got []string
	for _, e := range evs {
		if e.Kind == KindRuleFlipped {
			got = append(got, e.Name)
		}
	}
	if !slices.Equal(got, []string{"a", "m", "z"}) {
		t.Errorf("order %v", got)
	}
}

type flakySource struct {
	mu    sync.Mutex
	fail  bool
	tries int
	ok    bool // a Start succeeded
}

func (s *flakySource) Start(context.Context, func(plugin.Update)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tries++
	if s.fail {
		return errors.New("service not up")
	}
	s.ok = true
	return nil
}
func (s *flakySource) Refresh()         {}
func (s *flakySource) Describe() string { return "flaky" }
func (s *flakySource) set(fail bool)    { s.mu.Lock(); s.fail = fail; s.mu.Unlock() }
func (s *flakySource) started() bool    { s.mu.Lock(); defer s.mu.Unlock(); return s.ok }
func (s *flakySource) count() int       { s.mu.Lock(); defer s.mu.Unlock(); return s.tries }

const signalConfig = "[fact.s]\ntype = \"bool\"\ndbus_signal = {}\n"

func fastRetry(t *testing.T) {
	old := startRetryDelay.Swap(int64(10 * time.Millisecond))
	t.Cleanup(func() { startRetryDelay.Store(old) })
}

func healthOf(h *harness, name string) (state string) {
	h.e.Do(func() {
		for _, l := range h.e.Levels() {
			if l.Kind == KindFactHealth && l.Name == name {
				state = l.State
			}
		}
	})
	return state
}

// A signal source that fails to start and then starts is healthy at once,
// although it never reports a reading.
func TestStartErrorClearsWhenStartSucceeds(t *testing.T) {
	fastRetry(t)
	h := newHarness(t, signalConfig, "")
	src := &flakySource{fail: true}
	h.e.deps.NewSource = func(*config.Fact) (plugin.Source, error) { return src, nil }
	log := recordEvents(h)
	stop := runEngine(t, h)
	defer stop()
	waitFor(t, h, "start error", func() bool { return has(log.all(), KindFactHealth, "s", "error") })
	src.set(false)
	waitFor(t, h, "health ok", func() bool { return has(log.all(), KindFactHealth, "s", "ok") })
	if st := healthOf(h, "s"); st != "ok" {
		t.Errorf("health %s", st)
	}
}

// A start error is carried over a reload (the restart is asynchronous, so
// clearing it would show a false recovery) and cleared when the restarted
// source starts.
func TestStartErrorClearedWhenRestartedSourceStarts(t *testing.T) {
	fastRetry(t)
	h := newHarness(t, signalConfig, "")
	src := &flakySource{fail: true}
	h.e.deps.NewSource = func(*config.Fact) (plugin.Source, error) { return src, nil }
	log := recordEvents(h)
	stop := runEngine(t, h)
	defer stop()
	waitFor(t, h, "start error", func() bool { return has(log.all(), KindFactHealth, "s", "error") })
	// The cause is fixed in the same step as the reload, so the old source
	// cannot have started before it.
	h.e.Do(func() {
		src.set(false)
		h.reload(signalConfig)
	})
	waitFor(t, h, "health ok", func() bool { return has(log.all(), KindFactHealth, "s", "ok") })
}

// A source that still fails to start after a reload shows no recovery
// across it.
func TestStillFailingStartNoFlickerOverReload(t *testing.T) {
	fastRetry(t)
	h := newHarness(t, signalConfig, "")
	src := &flakySource{fail: true}
	h.e.deps.NewSource = func(*config.Fact) (plugin.Source, error) { return src, nil }
	log := recordEvents(h)
	stop := runEngine(t, h)
	defer stop()
	waitFor(t, h, "start error", func() bool { return has(log.all(), KindFactHealth, "s", "error") })
	n := len(log.all())
	var tries int
	h.e.Do(func() {
		tries = src.count()
		h.reload(signalConfig)
	})
	waitFor(t, h, "the restarted source tried", func() bool { return src.count() >= tries+3 })
	h.e.Do(func() {})
	for _, e := range log.all()[n:] {
		if e.Kind == KindFactHealth && e.Name == "s" {
			t.Errorf("fact health moved across the reload: %+v", e)
		}
	}
}

// A reading clears startErr along with Err.
func TestReadingClearsStartErr(t *testing.T) {
	h := newHarness(t, signalConfig, "")
	f := h.e.facts["s"]
	f.Err, f.startErr = "cannot start source: x", "cannot start source: x"
	h.e.Apply(sourceUpdate("s", true), h.now)
	if f.Err != "" || f.startErr != "" {
		t.Errorf("Err %q startErr %q", f.Err, f.startErr)
	}
}

// An import whose source cannot start keeps that error as the reason once
// settle has expired it; a later successful start does not wipe it.
func TestImportStartErrorSurvivesLaterStart(t *testing.T) {
	fastRetry(t)
	h := newHarness(t, "settle = \"20ms\"\n[fact.x]\nimport = \"up\"\n", "")
	src := &flakySource{fail: true}
	h.e.deps.NewSource = func(*config.Fact) (plugin.Source, error) { return src, nil }
	stop := runEngine(t, h)
	defer stop()
	waitFor(t, h, "settled", func() bool { return h.e.settled && len(h.e.waiting) == 0 })
	waitFor(t, h, "start error", func() bool { return strings.Contains(h.e.facts["x"].Err, "cannot start source") })
	src.set(false)
	waitFor(t, h, "a start", src.started)
	// The goroutine posts its follow-up after Start returns, so a fence is
	// not enough: watch for a while, and fail as soon as the error is gone.
	for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); time.Sleep(time.Millisecond) {
		var err string
		h.e.Do(func() { err = h.e.facts["x"].Err })
		if !strings.Contains(err, "cannot start source") {
			t.Fatalf("error wiped: %q", err)
		}
	}
}

// A create error is carried over a reload and cleared when the restarted
// source starts.
func TestCreateErrorClearedWhenRestartedSourceStarts(t *testing.T) {
	h := newHarness(t, signalConfig, "")
	broken := true
	h.e.deps.NewSource = func(*config.Fact) (plugin.Source, error) {
		if broken {
			return nil, errors.New("no such thing")
		}
		return &flakySource{}, nil
	}
	log := recordEvents(h)
	stop := runEngine(t, h)
	defer stop()
	// The error is there at the baseline, so it is no event.
	waitFor(t, h, "engine.started", func() bool { return len(log.all()) > 0 })
	if st := healthOf(h, "s"); st != "error" {
		t.Fatalf("health %s", st)
	}
	h.e.Do(func() { broken = false; h.reload(signalConfig) })
	waitFor(t, h, "health ok", func() bool { return has(log.all(), KindFactHealth, "s", "ok") })
}

// Levels works before Run has taken the baseline, also with OnEvent set.
func TestLevelsBeforeBaseline(t *testing.T) {
	h := newHarness(t, runConfig, "")
	recordEvents(h)
	if len(h.e.Levels()) == 0 {
		t.Error("no levels before the baseline")
	}
}

// Two temporary rules of one name come by id.
func TestFlippedOrderTempIDs(t *testing.T) {
	h := newHarness(t, runConfig, "")
	var evs []Event
	h.e.deps.OnEvent = func(e Event) { evs = append(evs, e) }
	h.e.projectEvents(h.now)
	for _, id := range []string{"t9", "t2", "t5"} {
		r := &rule{Def: &RuleDef{Name: "ensure:x"}, Temp: &temp{ID: id}}
		h.e.noteFlip(r, true, h.now)
		h.e.noteFlip(r, false, h.now)
	}
	evs = nil
	h.e.projectEvents(h.now)
	var got []string
	for _, e := range evs {
		if e.Kind == KindRuleFlipped {
			got = append(got, e.ID)
		}
	}
	if !slices.Equal(got, []string{"t2", "t5", "t9"}) {
		t.Errorf("order %v", got)
	}
}

// Dropping a finished temporary rule invalidates the cached order.
func TestDropTempInvalidatesOrder(t *testing.T) {
	h := newHarness(t, runConfig, "")
	id, _, _, err := h.e.EnsureNow(TempSpec{Name: "t", While: "ac", Outputs: map[string]any{"inhibit": []any{"idle"}}}, "")
	if err != nil {
		t.Fatal(err)
	}
	h.e.Release(id)
	h.e.build(nil)
	h.eval()
	if len(h.e.temps) != 0 {
		t.Fatalf("temp not dropped: %d", len(h.e.temps))
	}
	if h.e.order.valid {
		t.Error("order still cached after a temp was dropped")
	}
	for _, l := range h.e.build(nil) {
		if l.id == id {
			t.Errorf("dropped temp still projected: %+v", l)
		}
	}
}
