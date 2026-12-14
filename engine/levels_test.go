package engine

import (
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"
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
	stop := runEngine(t, h)
	var baseline []Level
	waitFor(t, h, "engine.started", func() bool { return len(log.all()) > 0 })
	evs := log.all()
	if evs[0].Kind != KindEngineStarted || evs[0].Detail["restored"] != true || len(evs) != 1 {
		t.Fatalf("start events %+v", evs)
	}
	h.e.Do(func() { baseline = h.e.Levels() })
	for _, l := range baseline {
		if l.Kind == KindRuleMatch && l.State != "matched" {
			t.Errorf("restored rule in the baseline: %+v", l)
		}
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
		h.e.facts["ac"].Err = "late error"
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
