package engine

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/internal/fake"
	"github.com/PeterSR/whilst/plugin"
)

// fakeLifetimes lets a test end a caller.
type fakeLifetimes struct {
	mu   sync.Mutex
	gone map[string]func()
}

func (l *fakeLifetimes) Watch(holder string, gone func()) (func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.gone == nil {
		l.gone = map[string]func(){}
	}
	l.gone[holder] = gone
	return func() {}, nil
}

func (l *fakeLifetimes) Alive(string) bool { return true }

func (l *fakeLifetimes) end(holder string) {
	l.mu.Lock()
	f := l.gone[holder]
	l.mu.Unlock()
	f()
}

func ofKind(evs []Event, kind string) []Event {
	return slices.DeleteFunc(slices.Clone(evs), func(e Event) bool { return e.Kind != kind })
}

func indexOf(evs []Event, kind, name, state string) int {
	return slices.IndexFunc(evs, func(e Event) bool { return e.Kind == kind && e.Name == name && e.State == state })
}

// A caller that goes away ends its attached temporary rule: temp.ended with
// reason "caller gone" comes before the level events it causes. A second
// notification, or a later release, reports nothing more.
func TestRunTempCallerGone(t *testing.T) {
	h := newHarness(t, runConfig, "")
	lt := &fakeLifetimes{}
	h.e.deps.Lifetimes = lt
	log := recordEvents(h)
	var baseline []Level
	add := h.e.deps.OnEvent
	h.e.deps.OnEvent = func(ev Event) {
		if ev.Kind == KindEngineStarted {
			baseline = h.e.Levels()
		}
		add(ev)
	}
	stop := runEngine(t, h)
	defer stop()
	waitFor(t, h, "engine.started", func() bool { return len(log.all()) > 0 })
	var id string
	h.e.Do(func() {
		var err error
		id, _, _, err = h.e.EnsureNow(TempSpec{Name: "c", Attach: true, While: "true", Outputs: map[string]any{"inhibit": []any{"idle"}}}, "conn1")
		if err != nil {
			t.Error(err)
		}
	})
	waitFor(t, h, "held", func() bool { return has(log.all(), KindOutputHeld, "inhibit:idle", "held") })
	added := ofKind(log.all(), KindTempAdded)
	if len(added) != 1 || added[0].Name != "ensure:c" || added[0].ID != id || added[0].Detail["attached"] != true {
		t.Fatalf("temp.added %+v", added)
	}
	lt.end("conn1")
	waitFor(t, h, "released", func() bool { return has(log.all(), KindOutputHeld, "inhibit:idle", "removed") })
	lt.end("conn1")
	h.e.Do(func() { h.e.Release(id) })
	h.e.Do(func() {})
	evs := log.all()
	ended := ofKind(evs, KindTempEnded)
	if len(ended) != 1 || ended[0].Detail["reason"] != "caller gone" || ended[0].ID != id {
		t.Fatalf("temp.ended %+v", ended)
	}
	if i, j := indexOf(evs, KindTempEnded, "ensure:c", ""), indexOf(evs, KindRuleMatch, "ensure:c", "unmatched"); i < 0 || j < i {
		t.Errorf("temp.ended at %d, rule.match unmatched at %d", i, j)
	}
	checkRebuild(t, h, baseline, log)
}

// An expired temporary rule that was unwatched by dropFinishedTemps may still
// get its Lifetimes callback afterwards: it reports nothing.
func TestRunTempExpiredThenCallerGone(t *testing.T) {
	h := newHarness(t, runConfig, "")
	lt := &fakeLifetimes{}
	h.e.deps.Lifetimes = lt
	log := recordEvents(h)
	stop := runEngine(t, h)
	defer stop()
	waitFor(t, h, "engine.started", func() bool { return len(log.all()) > 0 })
	h.e.Do(func() {
		_, err := h.e.Ensure(TempSpec{Name: "e", Attach: true, Until: now().Add(50 * time.Millisecond),
			Outputs: map[string]any{"inhibit": []any{"idle"}}}, "conn2")
		if err != nil {
			t.Error(err)
		}
	})
	waitFor(t, h, "expired", func() bool { return has(log.all(), KindRuleMatch, "ensure:e", "removed") })
	lt.end("conn2")
	h.e.Do(func() {})
	h.e.Do(func() {})
	ended := ofKind(log.all(), KindTempEnded)
	if len(ended) != 1 || ended[0].Detail["reason"] != "expired" {
		t.Fatalf("temp.ended %+v", ended)
	}
}

// During a Batch the temp edges come at once, while the level events (also
// the outputs of a reload) wait for the projection after it.
func TestRunTempEdgesInBatch(t *testing.T) {
	h := newHarness(t, runConfig, "")
	log := recordEvents(h)
	var baseline []Level
	add := h.e.deps.OnEvent
	h.e.deps.OnEvent = func(ev Event) {
		if ev.Kind == KindEngineStarted {
			baseline = h.e.Levels()
		}
		add(ev)
	}
	stop := runEngine(t, h)
	defer stop()
	h.e.Do(func() { h.e.Apply(sourceUpdate("ac", true), now()) })
	waitFor(t, h, "held", func() bool { return has(log.all(), KindOutputHeld, "inhibit:sleep", "held") })
	before := len(log.all())
	end := h.e.Batch()
	var id string
	h.e.Do(func() {
		var err error
		id, _, _, err = h.e.EnsureNow(TempSpec{Name: "b", While: "ac", Outputs: map[string]any{"inhibit": []any{"idle"}}}, "")
		if err != nil {
			t.Error(err)
		}
	})
	// A reload in the middle of the batch drops the config rule.
	next, err := parseConfig("[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n")
	if err != nil {
		t.Fatal(err)
	}
	comp, err := Compile(next, h.e.Outputs())
	if err != nil {
		t.Fatal(err)
	}
	h.e.Do(func() { h.e.Reload(comp) })
	h.e.Do(func() { h.e.Release(id) })
	for range 3 {
		h.e.Do(func() {})
	}
	mid := log.all()[before:]
	if len(ofKind(mid, KindTempAdded)) != 1 || len(ofKind(mid, KindTempEnded)) != 1 || len(levelEvents(mid)) != 0 {
		t.Fatalf("during the batch: %+v", mid)
	}
	end()
	waitFor(t, h, "projection", func() bool { return len(levelEvents(log.all()[before:])) > 0 })
	after := log.all()[before:]
	// Both items were released again by the end of the batch.
	if i := indexOf(after, KindOutputHeld, "inhibit:sleep", "removed"); i < 0 {
		t.Errorf("sleep not removed: %+v", after)
	}
	checkRebuild(t, h, baseline, log)
}

type colonOutput struct{ fake.Locks }

func (*colonOutput) Name() string { return "units:system" }

// Compile rejects an output name with a colon, as the event log names items
// OUTPUT:KEY; item keys may have colons.
func TestCompileRejectsColonInOutputName(t *testing.T) {
	cfg, err := config.Parse("[fact.x]\ncommand = \"true\"\n", fake.Registry())
	if err != nil {
		t.Fatal(err)
	}
	_, err = Compile(cfg, []plugin.Output{&colonOutput{}})
	if err == nil {
		t.Fatal("no error")
	}
	if want := `output name "units:system" contains a colon`; len(err.Error()) < len(want) || err.Error()[:len(want)] != want {
		t.Errorf("error %q", err)
	}
	if _, err := Compile(cfg, []plugin.Output{&fake.Locks{}}); err != nil {
		t.Error(err)
	}
}

// racyLifetimes reports the caller as gone right after Watch, as when it
// exits between Watch and Alive.
type racyLifetimes struct{ gone func() }

func (l *racyLifetimes) Watch(_ string, gone func()) (func(), error) {
	l.gone = gone
	return func() {}, nil
}
func (l *racyLifetimes) Alive(string) bool { return false }

// An attached Ensure whose caller exits between Watch and Alive fails; the
// gone callback that was already posted reports nothing for the id nobody got.
func TestEnsureAttachRaceReportsNothing(t *testing.T) {
	h := newHarness(t, runConfig, "")
	lt := &racyLifetimes{}
	h.e.deps.Lifetimes = lt
	log := recordEvents(h)
	stop := runEngine(t, h)
	defer stop()
	waitFor(t, h, "engine.started", func() bool { return len(log.all()) > 0 })
	h.e.Do(func() {
		_, err := h.e.Ensure(TempSpec{Name: "z", Attach: true, Outputs: map[string]any{"inhibit": []any{"idle"}}}, "c")
		if err == nil {
			t.Error("Ensure succeeded")
		}
	})
	lt.gone()
	for range 3 {
		h.e.Do(func() {})
	}
	for _, ev := range log.all() {
		if ev.Kind == KindTempEnded || ev.Kind == KindTempAdded {
			t.Errorf("unexpected %+v", ev)
		}
	}
	var reasons int
	h.e.Do(func() { reasons = len(h.e.reasons) })
	if reasons != 0 {
		t.Errorf("reasons added for a rule that does not exist: %d", reasons)
	}
}

// A temporary rule kept across a Reload keeps its ended flag: releasing it
// afterwards reports one temp.ended, and a second release none.
func TestTempEndedOnceAcrossReload(t *testing.T) {
	h := newHarness(t, runConfig, "")
	log := recordEvents(h)
	stop := runEngine(t, h)
	defer stop()
	var id string
	h.e.Do(func() {
		var err error
		id, err = h.e.Ensure(TempSpec{Name: "k", Outputs: map[string]any{"inhibit": []any{"idle"}}}, "")
		if err != nil {
			t.Error(err)
		}
	})
	waitFor(t, h, "held", func() bool { return has(log.all(), KindOutputHeld, "inhibit:idle", "held") })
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
	h.e.Do(func() { h.e.Release(id) })
	waitFor(t, h, "removed", func() bool { return has(log.all(), KindRuleMatch, "ensure:k", "removed") })
	if n := len(ofKind(log.all(), KindTempEnded)); n != 1 {
		t.Errorf("%d temp.ended", n)
	}
}

// A temporary rule whose condition stops compiling after a Reload keeps its
// state until it expires; it then reports one temp.ended, reason expired.
func TestTempExpiresAfterFailedRecompile(t *testing.T) {
	h := newHarness(t, runConfig, "")
	log := recordEvents(h)
	stop := runEngine(t, h)
	defer stop()
	h.e.Do(func() {
		_, err := h.e.Ensure(TempSpec{Name: "f", While: "ac", Until: now().Add(300 * time.Millisecond),
			Outputs: map[string]any{"inhibit": []any{"idle"}}}, "")
		if err != nil {
			t.Error(err)
		}
	})
	waitFor(t, h, "added", func() bool { return len(ofKind(log.all(), KindTempAdded)) == 1 })
	next, err := parseConfig("[fact.other]\nstate = [\"x\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	comp, err := Compile(next, h.e.Outputs())
	if err != nil {
		t.Fatal(err)
	}
	h.e.Do(func() { h.e.Reload(comp) })
	waitFor(t, h, "removed", func() bool { return has(log.all(), KindRuleMatch, "ensure:f", "removed") })
	ended := ofKind(log.all(), KindTempEnded)
	if len(ended) != 1 || ended[0].Detail["reason"] != "expired" {
		t.Errorf("temp.ended %+v", ended)
	}
}
