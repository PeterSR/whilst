package whilsttest_test

import (
	"strings"
	"testing"
	"time"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/internal/fake"
	"github.com/PeterSR/whilst/plugin"
	"github.com/PeterSR/whilst/whilsttest"
)

const lidConfig = `
[fact.ac]
type = "bool"
command = "true"

[[rule]]
name    = "just-unplugged"
while   = "!ac && since('ac') < duration('30m')"
linger  = "1m"
inhibit = ["handle-lid-switch"]
enter   = [{ notify = "unplugged" }]
exit    = [{ notify = "over" }]
`

func compile(t *testing.T, src string) (*engine.Compiled, []plugin.Output) {
	t.Helper()
	cfg, err := config.Parse(src, fake.Registry())
	if err != nil {
		t.Fatal(err)
	}
	outs := []plugin.Output{&fake.Locks{}}
	comp, err := engine.Compile(cfg, outs)
	if err != nil {
		t.Fatal(err)
	}
	return comp, outs
}

func TestSim(t *testing.T) {
	comp, outs := compile(t, lidConfig)
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	if err := sim.Set(map[string]any{"ac": true}); err != nil {
		t.Fatal(err)
	}
	if err := sim.Advance(time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := sim.Set(map[string]any{"ac": false}); err != nil {
		t.Fatal(err)
	}
	if got, _ := sim.Held("inhibit"); strings.Join(got, ",") != "handle-lid-switch" {
		t.Fatalf("held %v", got)
	}
	sim.Actions()
	// The threshold passes at 30m, the linger ends a minute later; Advance
	// evaluates at both on the way.
	if err := sim.Advance(2 * time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := sim.Matched(); len(got) != 0 {
		t.Fatalf("matched %v", got)
	}
	acts := sim.Actions()
	if len(acts) != 1 || acts[0].String() != "just-unplugged:exit:notify" {
		t.Fatalf("actions %v", acts)
	}
	st := sim.Status()
	if st.Rules[0].Since != whilsttest.DefaultStart().Add(time.Hour+31*time.Minute+time.Millisecond) {
		t.Fatalf("ended at %v, want 31m after unplugging", st.Rules[0].Since)
	}
	if err := sim.Set(map[string]any{"nope": 1}); err == nil {
		t.Fatal("setting an unknown fact worked")
	}
}

func TestImportScenario(t *testing.T) {
	comp, outs := compile(t, `
[fact.power]
import = "upstream"
type = "bool"
[[rule]]
name = "recent"
while = "since('power') < duration('5s')"
`)
	sc, err := whilsttest.ParseScenario(`
start = "2026-12-08T20:00:00Z"

[[step]]
import = { power = { value = true, changed = "2026-12-08T19:59:57Z", provisional = true } }
expect = { matched = [] }

[[step]]
at = "1s"
import = { power = { value = true, changed = "2026-12-08T19:59:57Z" } }
expect = { matched = ["recent"] }

[[step]]
at = "1500ms"
import = { power = { gone = "upstream disconnected" } }
expect = { matched = [] }

[[step]]
at = "1700ms"
import = { power = { value = true, changed = "2026-12-08T19:59:57Z" } }
expect = { matched = ["recent"] }

[[step]]
at = "2100ms"
expect = { matched = [] }
`)
	if err != nil {
		t.Fatal(err)
	}
	if fails, err := sc.Run(comp, outs); err != nil || len(fails) > 0 {
		t.Fatalf("scenario failures = %v, error = %v", fails, err)
	}
}

func TestImportSnapshotScenario(t *testing.T) {
	comp, outs := compile(t, `
[fact.press]
import = "upstream"
event = true
[[rule]]
name = "pressed"
on = "press"
enter = { notify = "pressed" }
`)
	sc, err := whilsttest.ParseScenario(`
start = "2026-12-08T20:00:00Z"

[[step]]
import = { press = { value = "a", changed = "2026-12-08T19:59:57Z", snapshot = true } }
expect = { actions = [] }

[[step]]
at = "1s"
import = { press = { value = "a", changed = "2026-12-08T19:59:58Z" } }
expect = { actions = ["pressed:enter:notify"] }
`)
	if err != nil {
		t.Fatal(err)
	}
	if fails, err := sc.Run(comp, outs); err != nil || len(fails) > 0 {
		t.Fatalf("scenario failures = %v, error = %v", fails, err)
	}
}

func TestImportChangedAcceptsDatetime(t *testing.T) {
	comp, outs := compile(t, `
[fact.power]
import = "upstream"
type = "bool"
[[rule]]
name = "recent"
while = "since('power') < duration('5s')"
`)
	sc, err := whilsttest.ParseScenario(`
start = "2026-12-08T20:00:00Z"

[[step]]
import = { power = { value = true, changed = 2026-12-08T19:59:57Z } }
expect = { matched = ["recent"] }
`)
	if err != nil {
		t.Fatal(err)
	}
	if fails, err := sc.Run(comp, outs); err != nil || len(fails) > 0 {
		t.Fatalf("scenario failures = %v, error = %v", fails, err)
	}
}

const tripConfig = `
[fact.ssid]
type = "string"
command = "true"
[fact.base_seen]
type = "bool"
command = "true"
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
]

[[rule]]
name    = "commute"
while   = "trip == 'waiting' || trip == 'commuting'"
inhibit = ["handle-lid-switch", "sleep"]
`

const tripScenario = `
start = "2026-11-18T08:00:00+01:00"

[[step]]
at  = "0s"
set = { ssid = "home", base_seen = true }
[step.expect]
matched = []
facts   = { trip = "idle" }

[[step]]
at  = "1m"
set = { ssid = "phone" }
[step.expect]
matched = ["commute"]
facts   = { trip = "waiting" }
[step.expect.held]
inhibit = ["handle-lid-switch", "sleep"]

[[step]]
at  = "16m"
[step.expect]
matched = []
actions = ["trip:waiting->settled:transition:notify"]
facts   = { trip = "settled" }
[step.expect.held]
inhibit = []
`

func TestScenario(t *testing.T) {
	comp, outs := compile(t, tripConfig)
	sc, err := whilsttest.ParseScenario(tripScenario)
	if err != nil {
		t.Fatal(err)
	}
	fails, err := sc.Run(comp, outs)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fails {
		t.Error(f)
	}
}

func TestScenarioReportsFailures(t *testing.T) {
	comp, outs := compile(t, tripConfig)
	sc, err := whilsttest.ParseScenario(`
[[step]]
set = { ssid = "phone", base_seen = false }
[step.expect]
matched = []
actions = []
facts   = { trip = "idle" }
`)
	if err != nil {
		t.Fatal(err)
	}
	fails, err := sc.Run(comp, outs)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range fails {
		got = append(got, f.What)
	}
	if strings.Join(got, ",") != "matched,actions,fact trip" {
		t.Fatalf("failures %v", fails)
	}
}

func TestScenarioErrors(t *testing.T) {
	for _, src := range []string{
		"",
		"[[step]]\nbogus = 1\n",
		"[[step]]\nat = \"5m\"\n[[step]]\nat = \"1m\"\n",
		"[[step]]\n[step.expect]\nnope = []\n",
		"start = \"tomorrow\"\n[[step]]\n",
	} {
		if _, err := whilsttest.ParseScenario(src); err == nil {
			t.Errorf("no error for %q", src)
		}
	}
	comp, outs := compile(t, tripConfig)
	for _, src := range []string{
		"[[step]]\nset = { hotspot = true }\n",     // expr fact
		"[[step]]\nset = { trip = \"moon\" }\n",    // not a state
		"[[step]]\n[step.expect.held]\nlog = []\n", // no such output
	} {
		sc, err := whilsttest.ParseScenario(src)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sc.Run(comp, outs); err == nil {
			t.Errorf("no error running %q", src)
		}
	}
}

// A step's set is the starting point: nothing is evaluated before it.
func TestScenarioFirstStepSet(t *testing.T) {
	comp, outs := compile(t, `
[fact.mode]
state = ["home", "away"]
[[rule]]
name  = "at-home"
while = "mode == 'home'"
enter = [{ notify = "in" }]
exit  = [{ notify = "out" }]
`)
	sc, err := whilsttest.ParseScenario(`
[[step]]
set = { mode = "away" }
[step.expect]
actions = []
matched = []
[[step]]
at = "1m"
[step.expect]
actions = []
[[step]]
at  = "2m"
set = { mode = "home" }
[step.expect]
actions = ["at-home:enter:notify"]
`)
	if err != nil {
		t.Fatal(err)
	}
	fails, err := sc.Run(comp, outs)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fails {
		t.Error(f)
	}
}
