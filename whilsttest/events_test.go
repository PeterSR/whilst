package whilsttest_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/internal/enginehook"
	"github.com/PeterSR/whilst/plugin"
	"github.com/PeterSR/whilst/whilsttest"
)

// The Sim checks after every evaluation that the levels rebuilt from the
// events equal the engine's Levels, so every test here (and every other
// scenario) checks that too. These tests check what the events say.

// evText formats an event compactly: KIND:NAME[#ID]=STATE, with PREV> before
// the state of a level event that had one.
func evText(e engine.Event) string {
	s := e.Kind + ":" + e.Name
	if e.ID != "" {
		s += "#" + e.ID
	}
	if e.Prev != "" {
		return s + "=" + e.Prev + ">" + e.State
	}
	if e.State != "" {
		return s + "=" + e.State
	}
	return s
}

func texts(evs []engine.Event) []string {
	out := []string{}
	for _, e := range evs {
		out = append(out, evText(e))
	}
	return out
}

// only keeps the events of the given kinds.
func only(evs []engine.Event, kinds ...string) []engine.Event {
	var out []engine.Event
	for _, e := range evs {
		if slices.Contains(kinds, e.Kind) {
			out = append(out, e)
		}
	}
	return out
}

func level(t *testing.T, sim *whilsttest.Sim, kind, name string) engine.Level {
	t.Helper()
	for _, l := range sim.Levels() {
		if l.Kind == kind && l.Name == name {
			return l
		}
	}
	t.Fatalf("no level %s:%s in %v", kind, name, sim.Levels())
	return engine.Level{}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantTexts(t *testing.T, what string, got []engine.Event, want ...string) {
	t.Helper()
	if g := texts(got); !slices.Equal(g, want) {
		t.Errorf("%s:\n got  %s\n want %s", what, strings.Join(g, " "), strings.Join(want, " "))
	}
}

// A rule goes from unknown (before its first evaluation) through matching
// and lingering to off; level events of one rule come match, phase, health.
func TestEventsRuleLifecycle(t *testing.T) {
	comp, outs := compile(t, lidConfig)
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	if l := level(t, sim, engine.KindRuleHealth, "just-unplugged"); l.State != "unknown" {
		t.Fatalf("baseline health %+v", l)
	}
	wantTexts(t, "baseline", sim.Events(), "engine.started:")
	must(t, sim.Set(map[string]any{"ac": true}))
	wantTexts(t, "first reading", only(sim.Events(), engine.KindRuleMatch, engine.KindRulePhase, engine.KindRuleHealth),
		"rule.health:just-unplugged=unknown>ok")
	must(t, sim.Advance(time.Hour))
	sim.Events()
	must(t, sim.Set(map[string]any{"ac": false}))
	evs := only(sim.Events(), engine.KindRuleMatch, engine.KindRulePhase, engine.KindRuleHealth)
	wantTexts(t, "unplugged", evs,
		"rule.match:just-unplugged=unmatched>matched", "rule.phase:just-unplugged=off>condition")
	if evs[0].Cause == "" || !evs[0].At.Equal(sim.Now()) {
		t.Errorf("match event %+v", evs[0])
	}
	// The threshold passes at 30m: the rule lingers for a minute, then ends.
	must(t, sim.Advance(32*time.Minute))
	evs = only(sim.Events(), engine.KindRuleMatch, engine.KindRulePhase)
	wantTexts(t, "after 30m", evs,
		"rule.phase:just-unplugged=condition>lingering",
		"rule.match:just-unplugged=matched>unmatched", "rule.phase:just-unplugged=lingering>off")
	if until, _ := evs[0].Detail["until"].(string); until == "" {
		t.Errorf("lingering without until: %+v", evs[0])
	}
}

// Rule names are arbitrary strings; they are names, never part of a kind.
func TestEventsOddNames(t *testing.T) {
	name := `a.b:c=d #e *? ü "q"`
	comp, outs := compile(t, fmt.Sprintf("[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n[[rule]]\nname = %q\nwhile = \"ac\"\ninhibit = [\"sleep\"]\n", name))
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"ac": true}))
	if l := level(t, sim, engine.KindRuleMatch, name); l.State != "matched" {
		t.Fatalf("level %+v", l)
	}
	for _, e := range sim.Events() {
		if !strings.HasPrefix(e.Kind, "rule.") && !strings.HasPrefix(e.Kind, "fact.") && !strings.HasPrefix(e.Kind, "output.") && e.Kind != engine.KindEngineStarted {
			t.Errorf("unexpected kind %q", e.Kind)
		}
	}
}

const reloadBase = `
[fact.ac]
type = "bool"
command = "true"

[fact.old]
state = ["x", "y"]

[[rule]]
name = "keep"
while = "ac"
inhibit = ["sleep"]

[[rule]]
name = "gone"
while = "ac"
inhibit = ["idle"]
`

const reloadNext = `
[fact.ac]
type = "bool"
command = "true"

[fact.added]
state = ["p", "q"]

[[rule]]
name = "keep"
while = "ac"
inhibit = ["sleep"]

[[rule]]
name = "new"
while = "!ac"
inhibit = ["shutdown"]
`

// A reload that adds and removes rules and facts reports the new tracks
// and removes the old ones, a matching rule after first reporting it no
// longer matches. A kept rule reports nothing.
func TestEventsReloadAddsAndRemoves(t *testing.T) {
	comp, outs := compile(t, reloadBase)
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"ac": true}))
	sim.Events()
	next, _ := compile(t, reloadNext)
	must(t, sim.Reload(next))
	evs := sim.Events()
	if evs[0].Kind != engine.KindEngineReloaded || evs[0].Detail["rules"] != 2 || evs[0].Detail["facts"] != 2 {
		t.Errorf("first event %+v", evs[0])
	}
	wantTexts(t, "reload", evs[1:],
		"rule.match:gone=matched>unmatched", "rule.match:gone=unmatched>removed", "rule.match:new=unmatched",
		"rule.phase:gone=condition>off", "rule.phase:gone=off>removed", "rule.phase:new=off",
		"rule.health:gone=ok>removed", "rule.health:new=ok",
		"fact.value:added=p", "fact.value:old=x>removed",
		"fact.quality:added=known", "fact.quality:old=known>removed",
		"fact.health:added=ok", "fact.health:old=ok>removed",
		"output.held:inhibit:idle=held>released", "output.held:inhibit:idle=released>removed",
		"output.health:inhibit:idle=ok>removed",
	)
	for _, e := range evs {
		if e.State == engine.StateRemoved && e.Detail["removed"] != true {
			t.Errorf("removed without the flag: %+v", e)
		}
		if e.Kind == engine.KindRuleMatch && e.Name == "gone" && e.State == "unmatched" && !strings.Contains(e.Cause, "removed") {
			t.Errorf("cause %q", e.Cause)
		}
	}
}

// A state fact whose value is the string "removed" is not mistaken for a
// removal: the flag tells them apart.
func TestEventsValueRemovedIsNotRemoval(t *testing.T) {
	comp, outs := compile(t, "[fact.s]\nstate = [\"here\", \"removed\"]\n[[rule]]\nname = \"r\"\nwhile = \"s == 'here'\"\nenter = [{ set = { s = \"removed\" } }]\n")
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Advance(0))
	if l := level(t, sim, engine.KindFactValue, "s"); l.State != "removed" {
		t.Fatalf("level %+v", l)
	}
}

// A reload keeps a rule's error and hold state while its conditions are
// the same, and drops Holding when the new rule has no hold.
func TestReloadCarriesRuleHealth(t *testing.T) {
	src := func(div, while, hold string) string {
		s := "[fact.n]\ntype = \"int\"\ncommand = \"true\"\n[fact.d]\ntype = \"int\"\ncommand = \"true\"\n" +
			"[[rule]]\nname = \"div\"\nwhile = " + fmt.Sprintf("%q", div) + "\ninhibit = [\"sleep\"]\n" +
			"[[rule]]\nname = \"h\"\nwhile = " + fmt.Sprintf("%q", while) + "\ninhibit = [\"idle\"]\n"
		if hold != "" {
			s += "hold = " + fmt.Sprintf("%q", hold) + "\n"
		}
		return s
	}
	comp, outs := compile(t, src("n / d > 1", "n > 10", "n > 5"))
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"n": 20, "d": 1}))
	must(t, sim.Set(map[string]any{"n": 7, "d": 0}))
	rules := func() map[string]engine.RuleStatus {
		m := map[string]engine.RuleStatus{}
		for _, r := range sim.Engine().Snapshot().Rules {
			m[r.Name] = r
		}
		return m
	}
	before := rules()
	if before["div"].Error == "" || !before["h"].Holding {
		t.Fatalf("before %+v", before)
	}
	sim.Events()
	// Right after the reload, before any evaluation, the state is carried.
	same, _ := compile(t, src("n / d > 1", "n > 10", "n > 5"))
	sim.Engine().Reload(same)
	// Project before any evaluation, as Run does after a reload, or in a
	// batch: carried health must not read as unknown.
	enginehook.Project(sim.Engine(), sim.Now())
	for _, e := range sim.Events() {
		if engine.LevelKind(e.Kind) && (e.Name == "div" || e.Name == "h") {
			t.Errorf("level of a rule with carried state moved right after the reload: %+v", e)
		}
	}
	after := rules()
	if after["div"].Error != before["div"].Error || !after["h"].Holding {
		t.Errorf("not carried: %+v", after)
	}
	// Without hold, Holding is not carried; with another while, the error
	// is not.
	other, _ := compile(t, src("n / d > 2", "n > 10", ""))
	sim.Engine().Reload(other)
	if r := rules()["h"]; r.Holding {
		t.Errorf("Holding carried into a rule without hold: %+v", r)
	}
	if r := rules()["div"]; r.Error != "" {
		t.Errorf("error carried into a changed rule: %+v", r)
	}
	must(t, sim.Advance(0))
}

// A reload with a failing source unchanged does not show a recovery: the
// error is carried until the source reports again.
func TestReloadCarriesFactError(t *testing.T) {
	src := "[fact.n]\ntype = \"int\"\ncommand = \"true\"\n[fact.never]\ntype = \"int\"\ncommand = \"true\"\n"
	comp, outs := compile(t, src)
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"n": 1}))
	must(t, sim.Fail("n", "never"))
	sim.Events()
	same, _ := compile(t, src)
	sim.Engine().Reload(same)
	enginehook.Project(sim.Engine(), sim.Now())
	for _, e := range sim.Events() {
		if e.Kind == engine.KindFactHealth {
			t.Errorf("fact health moved right after the reload: %+v", e)
		}
	}
	for _, name := range []string{"n", "never"} {
		if l := level(t, sim, engine.KindFactHealth, name); l.State != "error" {
			t.Errorf("not carried: %+v", l)
		}
	}
	must(t, sim.Advance(0))
	// A read clears the carried error, also with the same value.
	must(t, sim.Set(map[string]any{"n": 1}))
	if l := level(t, sim, engine.KindFactHealth, "n"); l.State != "ok" {
		t.Errorf("stuck after a read: %+v", l)
	}
	for _, f := range sim.Engine().Snapshot().Facts {
		if f.Name == "n" && f.Error != "" {
			t.Errorf("status stuck: %+v", f)
		}
	}
}

const lingerHold = `
[fact.n]
type = "int"
command = "true"

[fact.d]
type = "int"
command = "true"

[[rule]]
name = "l"
while = "n / d > 10"
linger = "5m"
inhibit = ["sleep"]

[[rule]]
name = "h"
while = "n / d > 10"
hold = "n / d > 5"
inhibit = ["idle"]
`

// An error while lingering or holding shows the phase as unknown, as status
// hides the linger then; the linger deadline keeps running.
func TestEventsErrorWhileLingeringOrHolding(t *testing.T) {
	comp, outs := compile(t, lingerHold)
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"n": 20, "d": 1}))
	must(t, sim.Set(map[string]any{"n": 7}))
	if l, h := level(t, sim, engine.KindRulePhase, "l"), level(t, sim, engine.KindRulePhase, "h"); l.State != "lingering" || h.State != "holding" {
		t.Fatalf("phases %s %s", l.State, h.State)
	}
	sim.Events()
	must(t, sim.Set(map[string]any{"d": 0}))
	wantTexts(t, "error", only(sim.Events(), engine.KindRulePhase, engine.KindRuleHealth),
		"rule.phase:h=holding>unknown", "rule.phase:l=lingering>unknown",
		"rule.health:h=ok>error", "rule.health:l=ok>error")
	if e := level(t, sim, engine.KindRuleHealth, "l"); e.Detail["error"] == "" {
		t.Errorf("no error text: %+v", e)
	}
	// The linger ran out during the error: once it clears, l ends at once.
	must(t, sim.Advance(10*time.Minute))
	sim.Events()
	must(t, sim.Set(map[string]any{"d": 1}))
	wantTexts(t, "recovered", only(sim.Events(), engine.KindRuleMatch, engine.KindRulePhase, engine.KindRuleHealth),
		"rule.match:l=matched>unmatched",
		"rule.phase:h=unknown>holding", "rule.phase:l=unknown>off",
		"rule.health:h=error>ok", "rule.health:l=error>ok")
}

// A guess keeps rules waiting; the first real reading makes them ok, and
// fact.quality goes from guess to known.
func TestEventsProvisional(t *testing.T) {
	comp, outs := compile(t, "[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\ninitial = true\n[[rule]]\nname = \"r\"\nwhile = \"ac\"\ninhibit = [\"sleep\"]\n")
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	if q := level(t, sim, engine.KindFactQuality, "ac"); q.State != "guess" {
		t.Fatalf("quality %+v", q)
	}
	must(t, sim.Advance(0))
	if h := level(t, sim, engine.KindRuleHealth, "r"); h.State != "waiting" || h.Detail["error"] == nil {
		t.Fatalf("health %+v", h)
	}
	sim.Events()
	must(t, sim.Set(map[string]any{"ac": true}))
	wantTexts(t, "confirmed", sim.Events(),
		"rule.match:r=unmatched>matched", "rule.phase:r=off>condition", "rule.health:r=waiting>ok",
		"fact.quality:ac=guess>known", "output.held:inhibit:sleep=held", "output.health:inhibit:sleep=ok")
}

// A rule that a set action flips on and off within one evaluation leaves no
// level change; rule.flipped reports the changes, before the diff.
func TestEventsSameInstantFlip(t *testing.T) {
	comp, outs := compile(t, `
[fact.trigger]
type = "bool"
command = "true"

[fact.armed]
state = true
type = "bool"
initial = true

[[rule]]
name = "once"
while = "armed && trigger"
enter = [{ set = { armed = false } }, { notify = "fired" }]
`)
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"trigger": false}))
	sim.Events()
	must(t, sim.Set(map[string]any{"trigger": true}))
	evs := sim.Events()
	wantTexts(t, "flip", evs, "rule.flipped:once", "fact.value:armed=true>false")
	f := evs[0]
	if f.Detail["changes"] != 2 || !slices.Equal(f.Detail["states"].([]string), []string{"matched", "unmatched"}) {
		t.Errorf("flipped %+v", f)
	}
}

// Changes are counted between projections, not per evaluation: two
// separate flips with an evaluation between them but no projection still
// count, as with EnsureNow during a batch. Here each evaluation projects,
// so a rule that flips once per evaluation is never rule.flipped.
func TestEventsFlipsCountedPerProjection(t *testing.T) {
	comp, outs := compile(t, "[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n[[rule]]\nname = \"r\"\nwhile = \"ac\"\ninhibit = [\"sleep\"]\n")
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	for _, v := range []bool{true, false, true} {
		must(t, sim.Set(map[string]any{"ac": v}))
	}
	if len(only(sim.Events(), engine.KindRuleFlipped)) != 0 {
		t.Error("a single change per projection was reported as a flip")
	}
}

const machineChain = `
[fact.go]
type = "bool"
command = "true"

[fact.n]
type = "int"
command = "true"

[fact.m]
state_machine = ["idle", "a", "b"]
transitions = [
  { name = "start", from = "idle", to = "a", when = "go", labels = { k = "v" } },
  { from = "a", to = "b", when = "go" },
  { name = "broken", from = "b", to = "idle", when = "10 / n > 100" },
  { from = "b", to = "idle", when = "!go" },
]
`

// A chain of transitions in one evaluation reports each step, then the
// final state once.
func TestEventsMachineChain(t *testing.T) {
	comp, outs := compile(t, machineChain)
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"go": false, "n": 1}))
	sim.Events()
	must(t, sim.Set(map[string]any{"go": true}))
	evs := only(sim.Events(), engine.KindMachineMoved, engine.KindMachineState)
	wantTexts(t, "chain", evs, "machine.moved:m=idle>a", "machine.moved:m=a>b", "machine.state:m=idle>b")
	if evs[0].Detail["transition"] != "start" || evs[1].Detail["transition"] != "#2" {
		t.Errorf("transition ids %v %v", evs[0].Detail, evs[1].Detail)
	}
	if evs[0].Detail["when"] != "go" || evs[0].Detail["pass"] != 1 || evs[0].Detail["labels"].(map[string]string)["k"] != "v" {
		t.Errorf("detail %v", evs[0].Detail)
	}
	if !evs[0].At.Equal(sim.Now()) {
		t.Errorf("at %v", evs[0].At)
	}
}

// Machine health reads only the transitions of the latest step: an error
// in one that leaves another state is stale and ignored. Waiting (an input
// without a value) and error are told apart.
func TestEventsMachineHealth(t *testing.T) {
	comp, outs := compile(t, machineChain)
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"go": true}))
	// In b, "broken" reads n, which has no value yet.
	h := level(t, sim, engine.KindMachineHealth, "m")
	if h.State != "waiting" || !slices.Equal(h.Detail["transitions"].([]string), []string{"broken"}) {
		t.Fatalf("health %+v", h)
	}
	must(t, sim.Set(map[string]any{"n": 0}))
	if h := level(t, sim, engine.KindMachineHealth, "m"); h.State != "error" || !strings.Contains(h.Detail["error"].(string), "division") {
		t.Fatalf("health %+v", h)
	}
	// Leaving b: "broken" keeps its error text in status, but it is not
	// evaluated in idle, so the machine is ok.
	must(t, sim.Set(map[string]any{"go": false}))
	if v, _ := sim.Value("m"); v != "idle" {
		t.Fatalf("m = %v", v)
	}
	if h := level(t, sim, engine.KindMachineHealth, "m"); h.State != "ok" {
		t.Fatalf("health %+v", h)
	}
	var stale bool
	for _, f := range sim.Status().Facts {
		if f.Name == "m" {
			stale = f.Transitions[2].Error != "" && f.Transitions[2].Name == "broken"
		}
	}
	if !stale {
		t.Error("the test needs a stale transition error in status")
	}
}

// A reload that resets a machine reports the new state with via: reload
// and no machine.moved.
func TestEventsMachineReloadReset(t *testing.T) {
	comp, outs := compile(t, machineChain)
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"go": true, "n": 1}))
	sim.Events()
	next, _ := compile(t, strings.Replace(strings.Replace(machineChain, `"a", "b"]`, `"a"]`, 1),
		"  { from = \"a\", to = \"b\", when = \"go\" },\n  { name = \"broken\", from = \"b\", to = \"idle\", when = \"10 / n > 100\" },\n  { from = \"b\", to = \"idle\", when = \"!go\" },\n", "", 1))
	must(t, sim.Reload(next))
	evs := only(sim.Events(), engine.KindMachineMoved, engine.KindMachineState)
	// The machine is reset to idle, and go still holds, so it moves to a
	// in the evaluation after the reload; only the diff reports the reset.
	wantTexts(t, "reset", evs, "machine.moved:m=idle>a", "machine.state:m=b>a")
	if v := level(t, sim, engine.KindMachineState, "m"); v.Detail["via"] != nil {
		t.Errorf("via kept after a move: %+v", v)
	}
}

// A machine reset by a reload that does not move afterwards carries
// via: reload in its level.
func TestEventsMachineResetVia(t *testing.T) {
	src := "[fact.go]\ntype = \"bool\"\ncommand = \"true\"\n[fact.m]\nstate_machine = %s\ntransitions = [{ from = \"idle\", to = \"a\", when = \"go\" }]\n"
	comp, outs := compile(t, fmt.Sprintf(src, `["idle", "a", "b"]`))
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"go": true}))
	must(t, sim.Set(map[string]any{"go": false}))
	sim.Events()
	// a is gone in the new config, and go is false, so the machine stays
	// in idle.
	cfg := strings.Replace(fmt.Sprintf(src, `["idle", "b"]`), `to = "a"`, `to = "b"`, 1)
	next, _ := compile(t, cfg)
	must(t, sim.Reload(next))
	evs := only(sim.Events(), engine.KindMachineMoved, engine.KindMachineState)
	wantTexts(t, "reset", evs, "machine.state:m=a>idle")
	if evs[0].Detail["via"] != "reload" {
		t.Errorf("detail %v", evs[0].Detail)
	}
}

// fact.value tracks exist for state facts and facts with log_changes only;
// values read as a reader would type them, with their type in Detail.
func TestEventsFactValues(t *testing.T) {
	comp, outs := compile(t, `
[fact.quiet]
type = "int"
command = "true"

[fact.loud]
command = "true"
log_changes = true

[fact.mode]
state = ["a", "b"]
`)
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"quiet": 1, "loud": "true"}))
	evs := only(sim.Events(), engine.KindFactValue)
	wantTexts(t, "values", evs, "fact.value:loud=true")
	if evs[0].Detail["type"] != "string" {
		t.Errorf("detail %v", evs[0].Detail)
	}
	if l := level(t, sim, engine.KindFactValue, "mode"); l.State != "a" || l.Detail["type"] != "string" {
		t.Errorf("mode %+v", l)
	}
	// The string "true" and the bool read the same; only the type differs.
	must(t, sim.Set(map[string]any{"loud": true}))
	evs = only(sim.Events(), engine.KindFactValue)
	if len(evs) != 1 || evs[0].State != "true" || evs[0].Prev != "true" || evs[0].Detail["type"] != "bool" {
		t.Errorf("events %+v", evs)
	}
	for v, want := range map[string]any{`[1,"a<b"]`: []any{1, "a<b"}, `{"k":2.5}`: map[string]any{"k": 2.5}, "1000000": 1000000.0, "": ""} {
		must(t, sim.Set(map[string]any{"loud": want}))
		if l := level(t, sim, engine.KindFactValue, "loud"); l.State != v {
			t.Errorf("%v reads %q, want %q", want, l.State, v)
		}
	}
}

// A source whose error text changes on every read reports the change at
// most once a minute; the newest text is reported when the minute is up,
// and Levels always agrees with the events.
func TestEventsErrorTextRateLimit(t *testing.T) {
	comp, outs := compile(t, "[fact.n]\ntype = \"int\"\ncommand = \"true\"\n")
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"n": 1}))
	fail := func(i int) {
		t.Helper()
		must(t, sim.Apply(plugin.Update{Fact: "n", Err: fmt.Errorf("attempt %d", i)}))
	}
	sim.Events()
	fail(1) // a change of state: reported
	fail(2) // the first change of text alone: reported
	for i := 3; i < 10; i++ {
		must(t, sim.Advance(time.Second))
		fail(i) // held back
	}
	evs := only(sim.Events(), engine.KindFactHealth)
	if len(evs) != 2 || evs[0].State != "error" || evs[1].State != "error" || evs[1].Detail["error"] != "attempt 2" {
		t.Fatalf("events %+v", evs)
	}
	if l := level(t, sim, engine.KindFactHealth, "n"); l.Detail["error"] != evs[1].Detail["error"] {
		t.Errorf("level %+v", l)
	}
	must(t, sim.Advance(time.Minute))
	evs = only(sim.Events(), engine.KindFactHealth)
	if len(evs) != 1 || evs[0].Detail["error"] != "attempt 9" {
		t.Fatalf("after a minute %+v", evs)
	}
	// A change of state is never held back.
	must(t, sim.Set(map[string]any{"n": 2}))
	if evs := only(sim.Events(), engine.KindFactHealth); len(evs) != 1 || evs[0].State != "ok" {
		t.Errorf("recovery %+v", evs)
	}
}

// A rule with on has only a health track, unknown until an occurrence
// evaluates its condition; its runs are rule.fired edges, after the
// event.occurred edge.
func TestEventsOnRule(t *testing.T) {
	comp, outs := compile(t, `
[fact.button]
dbus_signal = {}
event = true

[[rule]]
name = "press"
on = "button"
enter = [{ notify = "pressed" }]
`)
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	if h := level(t, sim, engine.KindRuleHealth, "press"); h.State != "unknown" {
		t.Fatalf("health %+v", h)
	}
	for _, l := range sim.Levels() {
		if l.Name == "press" && l.Kind != engine.KindRuleHealth {
			t.Errorf("unexpected track %+v", l)
		}
	}
	must(t, sim.Set(map[string]any{"button": "x"}))
	evs := sim.Events()
	wantTexts(t, "press", only(evs, engine.KindEventOccurred, engine.KindRuleFired, engine.KindRuleHealth),
		"event.occurred:button", "rule.fired:press", "rule.health:press=unknown>ok")
	for _, e := range evs {
		switch e.Kind {
		case engine.KindEventOccurred:
			if e.Detail["value"] != "x" || e.Detail["type"] != "string" {
				t.Errorf("occurred %+v", e)
			}
		case engine.KindRuleFired:
			if e.Detail["on"] != "button" || e.Detail["occurrences"] != 1 || e.Detail["pass"] != 1 || e.Cause == "" {
				t.Errorf("fired %+v", e)
			}
		}
	}
}

// A temporary rule's tracks carry its id; released, its match track reports
// unmatched and then removed in the same projection.
func TestEventsTempRuleTracks(t *testing.T) {
	comp, outs := compile(t, "[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n")
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"ac": true}))
	id, err := sim.Engine().Ensure(engine.TempSpec{Name: "x", While: "ac", Outputs: map[string]any{"inhibit": []any{"sleep"}}}, "")
	must(t, err)
	sim.Events()
	must(t, sim.Advance(0))
	evs := only(sim.Events(), engine.KindRuleMatch)
	if len(evs) != 1 || evs[0].ID != id || evs[0].Name != "ensure:x" || evs[0].State != "matched" || evs[0].Prev != "" {
		t.Fatalf("events %+v", evs)
	}
	sim.Engine().Release(id)
	must(t, sim.Advance(0))
	wantTexts(t, "released", sim.Events(),
		"temp.ended:ensure:x#"+id,
		"rule.match:ensure:x#"+id+"=matched>unmatched", "rule.match:ensure:x#"+id+"=unmatched>removed",
		"rule.phase:ensure:x#"+id+"=condition>off", "rule.phase:ensure:x#"+id+"=off>removed",
		"rule.health:ensure:x#"+id+"=ok>removed",
		"output.held:inhibit:sleep=held>released", "output.held:inhibit:sleep=released>removed",
		"output.health:inhibit:sleep=ok>removed")
}

// Detail values a reader cannot change behind the engine's back: Levels
// hands out copies.
func TestEventsLevelsAreCopies(t *testing.T) {
	comp, outs := compile(t, machineChain)
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	must(t, sim.Set(map[string]any{"go": true}))
	l := level(t, sim, engine.KindMachineHealth, "m")
	l.Detail["transitions"].([]string)[0] = "changed"
	if level(t, sim, engine.KindMachineHealth, "m").Detail["transitions"].([]string)[0] != "broken" {
		t.Error("Levels shares its Detail")
	}
}
