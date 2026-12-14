package whilsttest_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/internal/fake"
	"github.com/PeterSR/whilst/plugin"
	"github.com/PeterSR/whilst/whilsttest"
)

// The Sim checks the rebuild-equals-Levels invariant after every evaluation,
// so each test here checks it too.

const outCfg = `
[fact.ac]
type = "bool"
command = "true"

[[rule]]
name    = "r"
while   = "ac"
inhibit = ["sleep"]
`

var outKinds = []string{engine.KindOutputHeld, engine.KindOutputHealth}

// An output item held by a rule: it appears held, and when the rule stops it
// goes through released before it is removed (final state first).
func TestOutputHeldByRule(t *testing.T) {
	comp, outs := compile(t, outCfg)
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	sim.Events()
	must(t, sim.Set(map[string]any{"ac": true}))
	evs := only(sim.Events(), outKinds...)
	wantTexts(t, "held", evs, "output.held:inhibit:sleep=held", "output.health:inhibit:sleep=ok")
	if by, _ := evs[0].Detail["wanted_by"].([]string); !slices.Equal(by, []string{"r"}) {
		t.Errorf("wanted_by %+v", evs[0].Detail)
	}
	must(t, sim.Set(map[string]any{"ac": false}))
	wantTexts(t, "released", only(sim.Events(), outKinds...),
		"output.held:inhibit:sleep=held>released", "output.held:inhibit:sleep=released>removed",
		"output.health:inhibit:sleep=ok>removed")
}

// A temporary rule holds an item too; a second rule wanting it changes only
// wanted_by (a change of Detail alone has State equal to Prev).
func TestOutputWantedByChanges(t *testing.T) {
	comp, outs := compile(t, outCfg+"\n[[rule]]\nname = \"r2\"\nwhile = \"ac\"\ninhibit = [\"sleep\"]\n")
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"ac": true}))
	sim.Events()
	_, err := sim.Engine().Ensure(engine.TempSpec{Name: "x", Outputs: map[string]any{"inhibit": []any{"sleep"}}}, "")
	must(t, err)
	must(t, sim.Advance(0))
	evs := only(sim.Events(), outKinds...)
	wantTexts(t, "third wanter", evs, "output.held:inhibit:sleep=held>held")
	if by, _ := evs[0].Detail["wanted_by"].([]string); !slices.Equal(by, []string{"ensure:x", "r", "r2"}) {
		t.Errorf("wanted_by %+v", evs[0].Detail)
	}
	if n := sim.Engine().Release("x"); n != 1 {
		t.Errorf("release %d", n)
	}
	must(t, sim.Advance(0))
	evs = only(sim.Events(), outKinds...)
	wantTexts(t, "after release", evs, "output.held:inhibit:sleep=held>held")
	if by, _ := evs[0].Detail["wanted_by"].([]string); !slices.Equal(by, []string{"r", "r2"}) {
		t.Errorf("wanted_by %+v", evs[0].Detail)
	}
}

// More than 16 wanters: the first 16 in sorted order and the full count, so a
// change past 16 still shows.
func TestOutputWantedByCapped(t *testing.T) {
	out := &scripted{}
	comp := compileWith(t, "[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n", out)
	sim := whilsttest.New(comp, []plugin.Output{out}, whilsttest.DefaultStart())
	var names []string
	for _, n := range []string{"w01", "w02", "w03", "w04", "w05", "w06", "w07", "w08", "w09", "w10", "w11", "w12", "w13", "w14", "w15", "w16", "w17", "w18"} {
		names = append(names, n)
	}
	out.items = []plugin.Item{{Key: "k", Held: true, WantedBy: names}}
	must(t, sim.Advance(0))
	sim.Events()
	l := level(t, sim, engine.KindOutputHeld, "script:k")
	by, _ := l.Detail["wanted_by"].([]string)
	if len(by) != 16 || by[0] != "w01" || l.Detail["wanted_by_count"] != 18 {
		t.Fatalf("detail %+v", l.Detail)
	}
	// The levels do not keep the slice the output returned: changing it
	// afterwards changes nothing.
	names[0] = "zzz"
	if got := level(t, sim, engine.KindOutputHeld, "script:k").Detail["wanted_by"].([]string)[0]; got != "w01" {
		t.Errorf("level aliases the output's slice: %q", got)
	}
	names[0] = "w01"
	out.items = []plugin.Item{{Key: "k", Held: true, WantedBy: append(slices.Clone(names), "wz")}}
	must(t, sim.Advance(0))
	wantTexts(t, "a 19th wanter", sim.Events(), "output.held:script:k=held>held")
}

// A key an output reports twice counts once: the first item wins.
func TestOutputDuplicateKeyFirstWins(t *testing.T) {
	out := &scripted{items: []plugin.Item{{Key: "k", Held: true}, {Key: "k", Err: "x"}}}
	comp := compileWith(t, "[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n", out)
	sim := whilsttest.New(comp, []plugin.Output{out}, whilsttest.DefaultStart())
	if l := level(t, sim, engine.KindOutputHeld, "script:k"); l.State != "held" {
		t.Errorf("level %+v", l)
	}
	if l := level(t, sim, engine.KindOutputHealth, "script:k"); l.State != "ok" {
		t.Errorf("level %+v", l)
	}
}

// scripted is an output whose items the test sets.
type scripted struct{ items []plugin.Item }

func (*scripted) Name() string                  { return "script" }
func (*scripted) Parse(raw any) (any, error)    { return raw, nil }
func (*scripted) Reconcile([]plugin.Want) error { return nil }
func (s *scripted) Status() []plugin.Item       { return slices.Clone(s.items) }
func (*scripted) Save() json.RawMessage         { return nil }
func (*scripted) Load(json.RawMessage) error    { return nil }
func (*scripted) Close()                        {}

func compileWith(t *testing.T, src string, outs ...plugin.Output) *engine.Compiled {
	t.Helper()
	cfg, err := config.Parse(src, fake.Registry())
	must(t, err)
	comp, err := engine.Compile(cfg, outs)
	must(t, err)
	return comp
}

// Item keys are free text, with colons too; the name is OUTPUT:KEY and
// nothing is parsed out of it. An error that changes its text while the item
// stays in error is one event a minute, like the other health kinds, and the
// levels keep the text last reported.
func TestOutputOddKeysAndErrorText(t *testing.T) {
	out := &scripted{}
	comp := compileWith(t, "[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n", out)
	sim := whilsttest.New(comp, []plugin.Output{out}, whilsttest.DefaultStart())
	sim.Events()
	keys := []string{"units:system:foo.service", "a=b #c", "ünï ç", "dot.ted", "", "*?[x]"}
	for _, k := range keys {
		out.items = append(out.items, plugin.Item{Key: k, Held: true})
	}
	must(t, sim.Advance(0))
	evs := only(sim.Events(), engine.KindOutputHeld)
	if len(evs) != len(keys) {
		t.Fatalf("events %v", texts(evs))
	}
	for _, k := range keys {
		if l := level(t, sim, engine.KindOutputHeld, "script:"+k); l.State != "held" {
			t.Errorf("level %+v", l)
		}
	}
	// Error, then the same error with other text: the first text change is
	// reported, the next within the minute is not.
	out.items = []plugin.Item{{Key: "k", Err: "fail 1"}}
	must(t, sim.Advance(time.Second))
	sim.Events()
	out.items[0].Err = "fail 2"
	must(t, sim.Advance(time.Second))
	wantTexts(t, "first text change", only(sim.Events(), engine.KindOutputHealth), "output.health:script:k=error>error")
	out.items[0].Err = "fail 3"
	must(t, sim.Advance(time.Second))
	if evs := only(sim.Events(), engine.KindOutputHealth); len(evs) != 0 {
		t.Fatalf("text change inside the minute: %v", texts(evs))
	}
	if l := level(t, sim, engine.KindOutputHealth, "script:k"); l.Detail["error"] != "fail 2" {
		t.Errorf("level %+v", l)
	}
	must(t, sim.Advance(time.Minute))
	evs = only(sim.Events(), engine.KindOutputHealth)
	wantTexts(t, "after the minute", evs, "output.health:script:k=error>error")
	if evs[0].Detail["error"] != "fail 3" {
		t.Errorf("detail %+v", evs[0].Detail)
	}
	// Recovery.
	out.items[0].Err = ""
	must(t, sim.Advance(time.Second))
	wantTexts(t, "recovery", only(sim.Events(), engine.KindOutputHealth), "output.health:script:k=error>ok")
}

// An item that fails to be held, then recovers when the output works again.
func TestOutputErrorAndRecovery(t *testing.T) {
	comp, outs := compile(t, outCfg)
	locks := outs[0].(*fake.Locks)
	locks.Fail = true
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	sim.Events()
	must(t, sim.Set(map[string]any{"ac": true}))
	wantTexts(t, "failing", only(sim.Events(), outKinds...),
		"output.held:inhibit:sleep=released", "output.health:inhibit:sleep=error")
	locks.Fail = false
	must(t, sim.Advance(time.Minute))
	wantTexts(t, "recovered", only(sim.Events(), outKinds...),
		"output.held:inhibit:sleep=released>held", "output.health:inhibit:sleep=error>ok")
}

// A reload that removes the rule holding an item releases it first.
func TestOutputReloadRemoves(t *testing.T) {
	comp, outs := compile(t, outCfg)
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"ac": true}))
	sim.Events()
	next, _ := compile(t, "[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n")
	must(t, sim.Reload(next))
	got := texts(only(sim.Events(), outKinds...))
	want := []string{"output.held:inhibit:sleep=held>released", "output.held:inhibit:sleep=released>removed", "output.health:inhibit:sleep=ok>removed"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

// The first projection is the baseline: a restored output item is not
// reported.
func TestOutputBaselineSilent(t *testing.T) {
	out := &scripted{items: []plugin.Item{{Key: "k", Held: true}}}
	comp := compileWith(t, "[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n", out)
	sim := whilsttest.New(comp, []plugin.Output{out}, whilsttest.DefaultStart())
	wantTexts(t, "baseline", sim.Events(), "engine.started:")
	if l := level(t, sim, engine.KindOutputHeld, "script:k"); l.State != "held" {
		t.Errorf("level %+v", l)
	}
	out.items = nil
	must(t, sim.Advance(0))
	wantTexts(t, "gone", sim.Events(),
		"output.held:script:k=held>released", "output.held:script:k=released>removed", "output.health:script:k=ok>removed")
}

func ensure(t *testing.T, sim *whilsttest.Sim, name string, until time.Time) string {
	t.Helper()
	id, err := sim.Engine().Ensure(engine.TempSpec{Name: name, Until: until, Outputs: map[string]any{"inhibit": []any{"idle"}}}, "")
	must(t, err)
	return id
}

// A temporary rule: temp.added comes at once with until and attached, the
// output item is held through the rule, and release reports temp.ended before
// the level events it causes.
func TestTempAddedAndReleased(t *testing.T) {
	comp, outs := compile(t, outCfg)
	start := time.Now().Round(0)
	sim := whilsttest.New(comp, outs, start)
	sim.Events()
	until := start.Add(time.Hour)
	id := ensure(t, sim, "x", until)
	evs := sim.Events()
	wantTexts(t, "added", evs, "temp.added:ensure:x#"+id)
	if evs[0].Detail["attached"] != false || evs[0].Detail["until"] != until.Format(time.RFC3339Nano) {
		t.Errorf("detail %+v", evs[0].Detail)
	}
	must(t, sim.Advance(0))
	wantTexts(t, "held", only(sim.Events(), engine.KindOutputHeld), "output.held:inhibit:idle=held")
	if n := sim.Engine().Release("x"); n != 1 {
		t.Fatalf("released %d", n)
	}
	must(t, sim.Advance(0))
	evs = sim.Events()
	wantTexts(t, "released", evs,
		"temp.ended:ensure:x#"+id,
		"rule.match:ensure:x#"+id+"=matched>unmatched", "rule.match:ensure:x#"+id+"=unmatched>removed",
		"rule.phase:ensure:x#"+id+"=condition>off", "rule.phase:ensure:x#"+id+"=off>removed",
		"rule.health:ensure:x#"+id+"=ok>removed",
		"output.held:inhibit:idle=held>released", "output.held:inhibit:idle=released>removed",
		"output.health:inhibit:idle=ok>removed")
	if evs[0].Detail["reason"] != "released" {
		t.Errorf("detail %+v", evs[0].Detail)
	}
	if n := sim.Engine().Release("x"); n != 0 {
		t.Errorf("second release %d", n)
	}
	must(t, sim.Advance(time.Minute))
	if len(sim.Events()) != 0 {
		t.Errorf("more events after release")
	}
}

func endedOf(evs []engine.Event) []engine.Event { return only(evs, engine.KindTempEnded) }

// A temporary rule that expires reports temp.ended once, reason expired.
func TestTempExpired(t *testing.T) {
	comp, outs := compile(t, outCfg)
	start := time.Now().Round(0)
	sim := whilsttest.New(comp, outs, start)
	id := ensure(t, sim, "x", start.Add(time.Minute))
	must(t, sim.Advance(0))
	sim.Events()
	must(t, sim.Advance(2*time.Minute))
	evs := sim.Events()
	if e := endedOf(evs); len(e) != 1 || e[0].Detail["reason"] != "expired" || e[0].ID != id || !e[0].At.Equal(start.Add(time.Minute)) {
		t.Fatalf("temp.ended %+v", e)
	}
	if evs[0].Kind != engine.KindTempEnded {
		t.Errorf("edge not first: %v", texts(evs))
	}
	if n := sim.Engine().Release("x"); n != 0 {
		t.Errorf("released a dropped rule: %d", n)
	}
	must(t, sim.Advance(time.Minute))
	if e := endedOf(sim.Events()); len(e) != 0 {
		t.Errorf("again: %+v", e)
	}
}

// Release and expiry race: whichever comes first reports, the other does not.
func TestTempReleaseExpiryRace(t *testing.T) {
	for _, releaseFirst := range []bool{true, false} {
		comp, outs := compile(t, outCfg)
		start := time.Now().Round(0)
		sim := whilsttest.New(comp, outs, start)
		ensure(t, sim, "x", start.Add(time.Minute))
		must(t, sim.Advance(0))
		sim.Events()
		if releaseFirst {
			// Released before the deadline, evaluated after it.
			sim.Engine().Release("x")
		}
		must(t, sim.Advance(2*time.Minute))
		sim.Engine().Release("x") // a no-op: the rule is gone either way
		must(t, sim.Advance(time.Minute))
		e := endedOf(sim.Events())
		if len(e) != 1 {
			t.Fatalf("releaseFirst=%v: %d temp.ended: %+v", releaseFirst, len(e), e)
		}
		want := "expired"
		if releaseFirst {
			want = "released"
		}
		if e[0].Detail["reason"] != want {
			t.Errorf("releaseFirst=%v: reason %v", releaseFirst, e[0].Detail["reason"])
		}
	}
}

// Released and added again with the same name in one iteration: two temp ids,
// each with its own ended, and the old tracks go while the new ones appear.
func TestTempReaddedSameName(t *testing.T) {
	comp, outs := compile(t, outCfg)
	sim := whilsttest.New(comp, outs, time.Now().Round(0))
	id1 := ensure(t, sim, "x", time.Time{})
	must(t, sim.Advance(0))
	sim.Events()
	sim.Engine().Release("x")
	id2 := ensure(t, sim, "x", time.Time{})
	if id1 == id2 {
		t.Fatal("same id")
	}
	must(t, sim.Advance(0))
	evs := sim.Events()
	if len(evs) < 2 || texts(evs)[0] != "temp.ended:ensure:x#"+id1 || texts(evs)[1] != "temp.added:ensure:x#"+id2 {
		t.Fatalf("events %v", texts(evs))
	}
	if e := endedOf(evs); len(e) != 1 {
		t.Errorf("ended %+v", e)
	}
	if l := level(t, sim, engine.KindRuleMatch, "ensure:x"); l.ID != id2 || l.State != "matched" {
		t.Errorf("level %+v", l)
	}
	for _, l := range sim.Levels() {
		if l.ID == id1 {
			t.Errorf("old track left: %+v", l)
		}
	}
	// The item stays held throughout: the new rule wants it again.
	if l := level(t, sim, engine.KindOutputHeld, "inhibit:idle"); l.State != "held" {
		t.Errorf("level %+v", l)
	}
}

// A temp ended by a reload in the middle of other changes: a reload drops a
// released temporary rule that still matched, and reports it once.
func TestTempReleasedThenReload(t *testing.T) {
	comp, outs := compile(t, outCfg)
	sim := whilsttest.New(comp, outs, time.Now().Round(0))
	ensureID := ensure(t, sim, "x", time.Time{})
	must(t, sim.Advance(0))
	sim.Events()
	sim.Engine().Release("x")
	next, _ := compile(t, outCfg)
	must(t, sim.Reload(next))
	evs := sim.Events()
	if e := endedOf(evs); len(e) != 1 || e[0].Detail["reason"] != "released" {
		t.Errorf("ended %v", texts(evs))
	}
	want := []string{"temp.ended:ensure:x#" + ensureID, "engine.reloaded:"}
	if got := texts(evs); len(got) < 3 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("order %v", got)
	}
	got := texts(only(evs, engine.KindRuleMatch))
	if len(got) < 2 || got[0] != "rule.match:ensure:x#"+ensureID+"=matched>unmatched" || got[1] != "rule.match:ensure:x#"+ensureID+"=unmatched>removed" {
		t.Errorf("rule.match events %v", got)
	}
}
