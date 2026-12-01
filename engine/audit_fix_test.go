package engine

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/PeterSR/whilst/plugin"
)

func (h *harness) reload(src string) {
	h.t.Helper()
	cfg, err := parseConfig(src)
	if err != nil {
		h.t.Fatal(err)
	}
	comp, err := Compile(cfg, []plugin.Output{h.locker})
	if err != nil {
		h.t.Fatal(err)
	}
	h.e.Reload(comp)
}

// A rule with on names its own event as the cause.
func TestOnRuleCause(t *testing.T) {
	h := newHarness(t, eventConfig, "")
	h.apply("docked", true)
	h.apply("button", "x")
	if got := h.cause("press"); got != `button occurred: "x"` {
		t.Fatalf("cause %q", got)
	}
}

// A missing input that does not stop the condition from evaluating does not
// stop an on rule (as for level rules).
func TestOnRuleMissingInputThatDoesNotMatter(t *testing.T) {
	h := newHarness(t, `
[fact.button]
dbus_signal = {}
event = true
[fact.docked]
type = "bool"
command = "true"
[fact.override]
type = "bool"
dbus_signal = {}
[[rule]]
name  = "press"
on    = "button"
while = "docked || override"
enter = [{ notify = "n" }]
`, "")
	h.apply("docked", true)
	h.apply("button", 1)
	if countOf(h.actions.ran, "press:enter:notify") != 1 {
		t.Fatalf("ran %v", h.actions.ran)
	}
}

// An on rule's condition sees what set actions of the same evaluation did.
func TestOnRuleSeesSetActions(t *testing.T) {
	h := newHarness(t, `
[fact.button]
dbus_signal = {}
event = true
[fact.x]
type = "bool"
command = "true"
[fact.mode]
state = ["a", "b"]
[[rule]]
name  = "lvl"
while = "x"
enter = [{ set = { mode = "b" } }]
[[rule]]
name  = "press"
on    = "button"
while = "mode == 'b'"
enter = [{ notify = "n" }]
`, "")
	h.apply("x", false)
	h.e.Apply(plugin.Update{Fact: "x", Value: true}, h.now)
	h.e.Apply(plugin.Update{Fact: "button", Value: 1}, h.now)
	h.eval()
	if countOf(h.actions.ran, "press:enter:notify") != 1 {
		t.Fatalf("ran %v", h.actions.ran)
	}
}

// A matching rule that a reload turns into one with on runs its exit
// actions and does not stay matched.
func TestReloadRuleBecomesOn(t *testing.T) {
	const before = `
[fact.button]
dbus_signal = {}
event = true
[fact.x]
type = "bool"
command = "true"
[fact.mode]
state = ["a", "b"]
[[rule]]
name  = "r"
while = "x"
enter = [{ set = { mode = "b" } }]
exit  = [{ set = { mode = "a" } }]
`
	h := newHarness(t, before, "")
	h.apply("x", true)
	if h.value("mode") != "b" {
		t.Fatal("setup")
	}
	h.reload(`
[fact.button]
dbus_signal = {}
event = true
[fact.x]
type = "bool"
command = "true"
[fact.mode]
state = ["a", "b"]
[[rule]]
name  = "r"
on    = "button"
enter = [{ set = { mode = "b" } }]
`)
	h.eval()
	if h.matched("r") || h.value("mode") != "a" {
		t.Fatalf("matched=%v mode=%v", h.matched("r"), h.value("mode"))
	}
}

// A reload keeps each rule's cause and when an on rule last ran.
func TestReloadKeepsCauses(t *testing.T) {
	h := newHarness(t, eventConfig, "")
	h.apply("docked", true)
	h.apply("button", "x")
	h.reload(eventConfig)
	h.eval()
	if h.cause("press") == "" {
		t.Fatal("cause lost on reload")
	}
	for _, r := range h.e.rules {
		if r.Def.Name == "press" && r.Fired.IsZero() {
			t.Fatal("fired time lost on reload")
		}
	}
}

const waitConfig = `
[fact.m]
state_machine = ["a", "b"]
transitions = [{ from = "a", to = "b", after = "10m" }]
`

// The time a machine that has not moved has spent in its state survives a
// reload and a restart within the boot.
func TestMachineEnteredSurvives(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	h := newHarness(t, waitConfig, path)
	h.eval()
	h.advance(9 * time.Minute)
	h.reload(waitConfig)
	h.eval()
	h.e.save(true)

	h2 := newHarness(t, waitConfig, path)
	h2.now = h.now
	h2.eval()
	h2.advance(2 * time.Minute)
	if h2.value("m") != "b" {
		t.Fatalf("m = %v after 11 minutes across a reload and a restart", h2.value("m"))
	}
}

// A set action in a transition's do is seen by everything computed in the
// same evaluation, including expr facts computed before the machine.
func TestTransitionSetRecomputes(t *testing.T) {
	h := newHarness(t, `
[fact.go]
type = "bool"
command = "true"
[fact.flag]
state = ["off", "on"]
[fact.flagged]
expr = "flag == 'on'"
[fact.first]
state_machine = ["a", "b"]
transitions = [{ from = "a", to = "b", when = "go", do = [{ set = { flag = "on" } }] }]
[fact.second]
state_machine = ["x", "y", "z"]
transitions = [
  { from = "x", to = "y", when = "go && flagged" },
  { from = "x", to = "z", when = "go && !flagged", do = [{ notify = "wrong" }] },
]
`, "")
	h.apply("go", true)
	if h.value("second") != "y" || countOf(h.actions.ran, "second:x->z:transition:notify") != 0 {
		t.Fatalf("second = %v, actions %v", h.value("second"), h.actions.ran)
	}
}

// A rule that became one with on while whilst was stopped does not come
// back matched after a restart in the same boot; Fired survives a restart.
func TestRestoreRuleBecameOn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	const level = `
[fact.button]
dbus_signal = {}
event = true
[fact.docked]
type = "bool"
command = "true"
[[rule]]
name    = "r"
while   = "docked"
inhibit = ["idle"]
`
	h := newHarness(t, level, path)
	h.apply("docked", true)
	h.e.save(true)
	const on = `
[fact.button]
dbus_signal = {}
event = true
[fact.docked]
type = "bool"
command = "true"
[[rule]]
name  = "r"
on    = "button"
enter = [{ notify = "n" }]
`
	h2 := newHarness(t, on, path)
	if h2.matched("r") {
		t.Fatal("an on rule came back matched")
	}
	h2.apply("button", 1)
	fired := h2.e.rules[0].Fired
	h2.e.save(true)
	h3 := newHarness(t, on, path)
	if !h3.e.rules[0].Fired.Equal(fired) {
		t.Fatalf("fired %v after a restart, want %v", h3.e.rules[0].Fired, fired)
	}
}

// An expr fact that reads itself is a cycle.
func TestExprReadsItself(t *testing.T) {
	cfg, err := parseConfig("[fact.x]\nexpr = \"!x\"\ntype = \"bool\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Compile(cfg, nil); err == nil {
		t.Fatal("no error")
	}
}

// An on rule's error clears once its inputs have been read.
func TestOnRuleErrorClears(t *testing.T) {
	h := newHarness(t, eventConfig, "")
	h.apply("button", 1) // docked has no value yet
	if h.e.rules[0].Def.Name != "press" || h.e.rules[0].Err == "" {
		t.Fatalf("setup: %+v", h.e.rules[0].Err)
	}
	h.apply("docked", true)
	if h.e.rules[0].Err != "" {
		t.Fatalf("error stayed: %q", h.e.rules[0].Err)
	}
}

// A fact that recovers from a read error with a new value has one cause.
func TestRecoveryCause(t *testing.T) {
	h := newHarness(t, lingerConfig, "")
	h.apply("ac", true)
	h.advance(time.Hour)
	h.e.Apply(plugin.Update{Fact: "ac", Err: errTest}, h.now)
	h.eval()
	h.apply("ac", false)
	if got := h.cause("on-mains"); got != "ac: true -> false" {
		t.Fatalf("cause %q", got)
	}
}

var errTest = testErr("read failed")

type testErr string

func (e testErr) Error() string { return string(e) }

// A real evaluation error of an on rule stays until the rule evaluates
// cleanly; only waiting for inputs clears on its own.
func TestOnRuleRealErrorStays(t *testing.T) {
	h := newHarness(t, `
[fact.button]
dbus_signal = {}
event = true
[fact.zero]
type = "int"
command = "true"
[fact.other]
type = "int"
command = "true"
[[rule]]
name  = "press"
on    = "button"
while = "10 / zero > 1"
enter = [{ notify = "n" }]
`, "")
	h.apply("zero", 0)
	h.apply("button", 1)
	if h.e.rules[0].Err == "" {
		t.Fatal("no error")
	}
	h.apply("other", 5)
	if h.e.rules[0].Err == "" {
		t.Fatal("a real error was cleared by an unrelated change")
	}
}
