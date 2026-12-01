package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/PeterSR/whilst/internal/fake"
	"github.com/PeterSR/whilst/plugin"
)

// apply delivers a source value at the harness clock, as a source would,
// and evaluates.
func (h *harness) apply(fact string, v any) {
	h.t.Helper()
	h.e.Apply(plugin.Update{Fact: fact, Value: v}, h.now)
	h.eval()
}

const eventConfig = `
[fact.button]
dbus_signal = { member = "Pressed" }
event = true

[fact.docked]
type = "bool"
command = "true"

[fact.mode]
state = ["a", "b"]

[[rule]]
name  = "press"
on    = "button"
while = "docked"
enter = [{ notify = "pressed" }]

[[rule]]
name  = "flip"
on    = "button"
enter = [{ set = { mode = "b" } }]

[[rule]]
name    = "recent"
while   = "since('button') < duration('2s')"
inhibit = ["idle"]
`

// Every arrival of an event fact counts, also with the same value, and
// moves since().
func TestEventRepeatsCount(t *testing.T) {
	h := newHarness(t, eventConfig, "")
	h.apply("docked", true)
	h.apply("button", "x")
	h.advance(5 * time.Second)
	h.apply("button", "x") // same payload: still an occurrence
	if got := countOf(h.actions.ran, "press:enter:notify"); got != 2 {
		t.Fatalf("press fired %d times, want 2: %v", got, h.actions.ran)
	}
	if !h.matched("recent") {
		t.Fatal("since('button') did not move on a repeated value")
	}
	h.advance(3 * time.Second)
	if h.matched("recent") {
		t.Fatal("recent still matches 3s after the press")
	}
}

// An on rule fires only while its condition holds, once per evaluation,
// and its set actions apply.
func TestOnRuleCondition(t *testing.T) {
	h := newHarness(t, eventConfig, "")
	h.apply("docked", false)
	h.apply("button", "x")
	if got := countOf(h.actions.ran, "press:enter:notify"); got != 0 {
		t.Fatalf("fired while undocked: %v", h.actions.ran)
	}
	if h.e.facts["mode"].Value != "b" {
		t.Fatalf("set action of an on rule without while did not apply: mode = %v", h.e.facts["mode"].Value)
	}
	if h.matched("press") || h.matched("flip") {
		t.Fatal("an on rule counts as matching")
	}

	// Two occurrences evaluated together fire once.
	h.apply("docked", true)
	h.actions.ran = nil
	h.e.Apply(plugin.Update{Fact: "button", Value: 1}, h.now)
	h.e.Apply(plugin.Update{Fact: "button", Value: 2}, h.now)
	h.eval()
	if got := countOf(h.actions.ran, "press:enter:notify"); got != 1 {
		t.Fatalf("fired %d times for two occurrences in one evaluation, want 1", got)
	}
	// Nothing fires again without a new occurrence.
	h.actions.ran = nil
	h.advance(time.Minute)
	if len(h.actions.ran) != 0 {
		t.Fatalf("fired without an occurrence: %v", h.actions.ran)
	}
	st := h.e.Snapshot()
	for _, r := range st.Rules {
		if r.Name == "press" && (r.On != "button" || !r.Fired.Equal(h.now.Add(-time.Minute))) {
			t.Fatalf("status of press: on=%q fired=%v", r.On, r.Fired)
		}
	}
}

// An on rule whose condition reads a guess drops the occurrence.
func TestOnRuleIgnoresGuess(t *testing.T) {
	h := newHarness(t, `
[fact.button]
dbus_signal = { member = "Pressed" }
event = true
[fact.docked]
type = "bool"
command = "true"
initial = true
[[rule]]
name  = "press"
on    = "button"
while = "docked"
enter = [{ notify = "pressed" }]
`, "")
	h.apply("button", "x")
	if len(h.actions.ran) != 0 {
		t.Fatalf("fired on a guess: %v", h.actions.ran)
	}
}

func TestEventConfigErrors(t *testing.T) {
	for _, tc := range []struct{ name, src string }{
		{"event on a read fact", "[fact.x]\ncommand = \"a\"\nevent = true\n"},
		{"event with debounce", "[fact.x]\ndbus_signal = {}\nevent = true\ndebounce = \"1s\"\n"},
		{"event on expr", "[fact.x]\nexpr = \"1\"\nevent = true\n"},
		{"on a non-event fact", "[fact.x]\ndbus_signal = {}\n[[rule]]\non = \"x\"\nenter = [{ notify = \"n\" }]\n"},
		{"on an unknown fact", "[[rule]]\non = \"x\"\nenter = [{ notify = \"n\" }]\n"},
		{"on with outputs", "[fact.x]\ndbus_signal = {}\nevent = true\n[[rule]]\non = \"x\"\nenter = [{ notify = \"n\" }]\ninhibit = [\"sleep\"]\n"},
		{"on with exit", "[fact.x]\ndbus_signal = {}\nevent = true\n[[rule]]\non = \"x\"\nenter = [{ notify = \"n\" }]\nexit = [{ notify = \"n\" }]\n"},
		{"on with linger", "[fact.x]\ndbus_signal = {}\nevent = true\n[[rule]]\non = \"x\"\nlinger = \"1m\"\nenter = [{ notify = \"n\" }]\n"},
		{"on without enter", "[fact.x]\ndbus_signal = {}\nevent = true\n[[rule]]\non = \"x\"\n"},
		{"no while without on", "[[rule]]\nenter = [{ notify = \"n\" }]\n"},
	} {
		if _, err := parseConfig(tc.src); err == nil {
			t.Errorf("%s: no error", tc.name)
		}
	}
}

// Occurrences pending when the config is reloaded still fire.
func TestReloadKeepsPendingOccurrences(t *testing.T) {
	h := newHarness(t, eventConfig, "")
	h.apply("docked", true)
	h.actions.ran = nil
	h.e.Apply(plugin.Update{Fact: "button", Value: 1}, h.now)
	cfg, err := parseConfig(eventConfig)
	if err != nil {
		t.Fatal(err)
	}
	comp, err := Compile(cfg, []plugin.Output{h.locker})
	if err != nil {
		t.Fatal(err)
	}
	h.e.Reload(comp)
	h.eval()
	if countOf(h.actions.ran, "press:enter:notify") != 1 {
		t.Fatalf("occurrence lost on reload: %v", h.actions.ran)
	}
}

func countOf(list []string, s string) int {
	n := 0
	for _, x := range list {
		if x == s {
			n++
		}
	}
	return n
}

// Reading an event fact's value outside an on rule gets a warning.
func TestEventValueWarning(t *testing.T) {
	cfg, err := parseConfig(`
[fact.button]
dbus_signal = {}
event = true
[[rule]]
name    = "level"
while   = "button == 'x'"
inhibit = ["idle"]
[[rule]]
name    = "fine"
while   = "since('button') < duration('1s')"
inhibit = ["idle"]
[[rule]]
name  = "also-fine"
on    = "button"
while = "button == 'x'"
enter = [{ notify = "n" }]
`)
	if err != nil {
		t.Fatal(err)
	}
	comp, err := Compile(cfg, []plugin.Output{&fake.Locks{}})
	if err != nil {
		t.Fatal(err)
	}
	if len(comp.Warnings) != 1 || !strings.Contains(comp.Warnings[0], "rule level reads the value of event fact button") {
		t.Fatalf("warnings %q", comp.Warnings)
	}
}
