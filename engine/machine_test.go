package engine

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PeterSR/whilst/plugin"
)

// The commute machine from a real config: idle on a base network, waiting on
// the hotspot while a base network is in range, commuting once none is,
// settled back on a base network.
const tripConfig = `
[fact.ssid]
type = "string"
command = "true"
[fact.base_seen]
type = "bool"
command = "true"
[fact.phone_seen]
type = "bool"
command = "true"
initial = true
[fact.hotspot]
expr = "ssid == 'phone'"
[fact.on_base]
expr = "ssid == 'home' || ssid == 'work'"

[fact.trip]
state_machine = ["idle", "waiting", "commuting", "settled"]
transitions = [
  { from = "idle", to = "waiting", when = "hotspot" },
  { from = ["idle", "waiting", "settled"], to = "commuting", when = "hotspot && !base_seen", do = [{ notify = "commuting" }] },
  { from = ["waiting", "commuting"], to = "settled", when = "on_base" },
  { from = "waiting", to = "settled", after = "15m", when = "hotspot && base_seen", do = [{ notify = "not commuting" }] },
  { from = "settled", to = "idle", when = "!hotspot && !phone_seen" },
]

[fact.band]
expr = "trip == 'commuting' ? 'commuting' : ''"

[[rule]]
name    = "commute"
while   = "trip == 'waiting' || trip == 'commuting'"
inhibit = ["handle-lid-switch"]
`

func (h *harness) value(fact string) any { return h.e.facts[fact].Value }

func TestStateMachineTrip(t *testing.T) {
	h := newHarness(t, tripConfig, "")
	h.apply("phone_seen", true)
	h.apply("base_seen", true)
	h.apply("ssid", "home")
	if h.value("trip") != "idle" || h.matched("commute") {
		t.Fatalf("at home: trip=%v", h.value("trip"))
	}

	h.apply("ssid", "phone")
	if h.value("trip") != "waiting" || !h.matched("commute") {
		t.Fatalf("on the hotspot: trip=%v", h.value("trip"))
	}

	// Left home: commuting. An expr fact reading the machine follows in
	// the same evaluation.
	h.advance(time.Minute)
	h.apply("base_seen", false)
	if h.value("trip") != "commuting" || h.value("band") != "commuting" {
		t.Fatalf("left: trip=%v band=%v", h.value("trip"), h.value("band"))
	}
	if countOf(h.actions.ran, "trip:waiting->commuting:transition:notify") != 1 {
		t.Fatalf("transition actions: %v", h.actions.ran)
	}

	h.apply("ssid", "work")
	if h.value("trip") != "settled" || h.matched("commute") {
		t.Fatalf("at work: trip=%v", h.value("trip"))
	}
	h.apply("phone_seen", false) // hotspot gone: settled -> idle
	if h.value("trip") != "idle" {
		t.Fatalf("re-arm: trip=%v", h.value("trip"))
	}
}

// A timed transition fires exactly when its time is up, with a wake-up
// scheduled for it.
func TestStateMachineAfter(t *testing.T) {
	h := newHarness(t, tripConfig, "")
	h.apply("base_seen", true)
	h.apply("ssid", "home")
	h.apply("ssid", "phone")
	entered := h.now
	if want := entered.Add(15 * time.Minute); !h.e.nextWake.Equal(want) {
		t.Fatalf("next wake %v, want %v", h.e.nextWake, want)
	}
	h.advance(15*time.Minute - time.Second)
	if h.value("trip") != "waiting" {
		t.Fatalf("moved early: %v", h.value("trip"))
	}
	h.now = entered.Add(15 * time.Minute)
	h.eval()
	if h.value("trip") != "settled" {
		t.Fatalf("after 15m: %v", h.value("trip"))
	}
	if countOf(h.actions.ran, "trip:waiting->settled:transition:notify") != 1 {
		t.Fatalf("give-up actions: %v", h.actions.ran)
	}
	st := h.e.Snapshot()
	for _, r := range st.Rules {
		if r.Name == "commute" {
			if len(r.Cause) == 0 || !strings.Contains(r.Cause[len(r.Cause)-1].String(), "trip: \"waiting\" -> \"settled\"") {
				t.Fatalf("commute cause: %v", r.Cause)
			}
		}
	}
}

// Transitions whose conditions all hold chain within one evaluation, up to
// one per state; a machine that keeps moving then waits for the next tick.
func TestStateMachineChainAndLoop(t *testing.T) {
	h := newHarness(t, `
[fact.go]
type = "bool"
command = "true"
[fact.m]
state_machine = ["a", "b", "c"]
transitions = [
  { from = "a", to = "b", when = "go", do = [{ notify = "ab" }] },
  { from = "b", to = "c", when = "go", do = [{ notify = "bc" }] },
  { from = "c", to = "a", when = "go", do = [{ notify = "ca" }] },
]
`, "")
	h.apply("go", true)
	if h.value("m") != "a" || len(h.actions.ran) != 3 {
		t.Fatalf("m=%v actions=%v, want a after three transitions", h.value("m"), h.actions.ran)
	}
	if !strings.Contains(h.e.facts["m"].Err, "stopped") {
		t.Fatalf("no error: %q", h.e.facts["m"].Err)
	}
	if want := h.now.Add(30 * time.Second); !h.e.nextWake.Equal(want) {
		t.Fatalf("next wake %v, want the next tick %v", h.e.nextWake, want)
	}
	h.actions.ran = nil
	h.advance(30 * time.Second)
	if len(h.actions.ran) != 3 {
		t.Fatalf("next tick: actions %v", h.actions.ran)
	}

	// Going back and forth is fine as long as it settles.
	h2 := newHarness(t, `
[fact.x]
type = "int"
command = "true"
[fact.m]
state_machine = ["a", "b"]
transitions = [
  { from = "a", to = "b", when = "x == 1" },
  { from = "b", to = "a", when = "x == 2" },
]
`, "")
	h2.apply("x", 1)
	h2.apply("x", 2)
	h2.apply("x", 1)
	if h2.value("m") != "b" || h2.e.facts["m"].Err != "" {
		t.Fatalf("m=%v err=%q", h2.value("m"), h2.e.facts["m"].Err)
	}
}

// A state machine keeps its state across a restart in the same boot and
// starts over after a reboot.
func TestStateMachinePersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	h := newHarness(t, tripConfig, path)
	h.apply("base_seen", true)
	h.apply("ssid", "phone")
	if h.value("trip") != "waiting" {
		t.Fatalf("trip = %v", h.value("trip"))
	}
	h.e.save(true)

	h2 := newHarness(t, tripConfig, path)
	if h2.value("trip") != "waiting" {
		t.Fatalf("same boot: trip = %v", h2.value("trip"))
	}

	h3 := newHarness(t, tripConfig, "")
	h3.e.deps.StatePath, h3.e.deps.BootID = path, "boot-2"
	for _, f := range h3.e.facts {
		h3.e.initial(f)
	}
	if err := h3.e.Restore(); err != nil {
		t.Fatal(err)
	}
	if h3.value("trip") != "idle" {
		t.Fatalf("after a reboot: trip = %v", h3.value("trip"))
	}
}

func TestStateMachineConfigErrors(t *testing.T) {
	for _, tc := range []struct{ name, src string }{
		{"no transitions", "[fact.m]\nstate_machine = [\"a\", \"b\"]\n"},
		{"unknown state", "[fact.m]\nstate_machine = [\"a\"]\ntransitions = [{ from = \"a\", to = \"z\", when = \"true\" }]\n"},
		{"to itself", "[fact.m]\nstate_machine = [\"a\", \"b\"]\ntransitions = [{ from = [\"a\", \"b\"], to = \"b\", when = \"true\" }]\n"},
		{"no when or after", "[fact.m]\nstate_machine = [\"a\", \"b\"]\ntransitions = [{ from = \"a\", to = \"b\" }]\n"},
		{"set on a machine", "[fact.m]\nstate_machine = [\"a\", \"b\"]\ntransitions = [{ from = \"a\", to = \"b\", after = \"1m\" }]\n[[rule]]\nwhile = \"true\"\nenter = [{ set = { m = \"b\" } }]\n"},
		{"debounce", "[fact.m]\nstate_machine = [\"a\", \"b\"]\ndebounce = \"1s\"\ntransitions = [{ from = \"a\", to = \"b\", after = \"1m\" }]\n"},
		{"bad initial", "[fact.m]\nstate_machine = [\"a\", \"b\"]\ninitial = \"c\"\ntransitions = [{ from = \"a\", to = \"b\", after = \"1m\" }]\n"},
	} {
		if _, err := parseConfig(tc.src); err == nil {
			t.Errorf("%s: no error", tc.name)
		}
	}
	// A cycle through an expr fact and a machine.
	cfg, err := parseConfig(`
[fact.x]
expr = "m == 'a'"
[fact.m]
state_machine = ["a", "b"]
transitions = [{ from = "a", to = "b", when = "x" }]
`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Compile(cfg, []plugin.Output{}); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("cycle not rejected: %v", err)
	}
}

// A timed transition from a state the machine has been in since it was
// first evaluated counts from then, while since() still says "never".
func TestStateMachineAfterFromStart(t *testing.T) {
	h := newHarness(t, `
[fact.m]
state_machine = ["a", "b"]
transitions = [{ from = "a", to = "b", after = "10m" }]
[[rule]]
name    = "fresh"
while   = "since('m') < duration('1h')"
inhibit = ["idle"]
`, "")
	h.eval()
	if h.matched("fresh") {
		t.Fatal("since('m') counts the first evaluation as a change")
	}
	h.advance(10 * time.Minute)
	if h.value("m") != "b" || !h.matched("fresh") {
		t.Fatalf("after 10m: m=%v", h.value("m"))
	}
}
