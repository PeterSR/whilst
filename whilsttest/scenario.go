package whilsttest

import (
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/plugin"
	"github.com/PeterSR/whilst/value"
)

// DefaultStart is when a scenario starts unless it says otherwise: a Monday
// at 09:00 UTC. hour, minute and weekday in conditions use the local time
// zone, so a scenario that depends on them should give start with an
// offset.
func DefaultStart() time.Time { return time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC) }

// Scenario is a timeline of fact changes with what to expect along the way.
//
//	start = "2026-11-18T08:00:00+01:00"   # optional, RFC 3339
//
//	[[step]]
//	at   = "0s"                 # time since start; never goes back
//	set  = { ac = false, lid = true }
//	fail = ["battery"]          # facts whose reading fails
//	import = { busy = { value = true, changed = "2026-11-18T07:59:55+01:00", provisional = true } }
//	[step.expect]
//	matched = ["just-unplugged"]                # exactly these rules match
//	actions = ["just-unplugged:enter:notify"]   # exactly these ran in this step (set actions are not listed)
//	[step.expect.held]
//	inhibit = ["handle-lid-switch"]             # exactly these items are held
//	[step.expect.facts]
//	trip = "waiting"
//
// Setting an import with set sends no change time, so since() stays never;
// use import with changed to give one. An import reading takes a value, an optional RFC 3339 change time,
// provisional flag and snapshot flag (for an event fact, record without
// counting an occurrence), or a gone reason in place of the value. A step first
// advances the clock to its time (evaluating at every wake-up
// on the way), then sets its facts together and evaluates, then checks.
// Expectations a step leaves out are not checked.
type Scenario struct {
	Start time.Time
	Steps []Step
}

// Step is one step of a scenario.
type Step struct {
	At      time.Duration
	Set     map[string]any
	Fail    []string
	Updates []plugin.Update // applied after Set and Fail, before evaluation
	// The expectations; nil means not checked.
	Matched []string
	Actions []string
	Held    map[string][]string
	Facts   map[string]any
}

type scenarioFile struct {
	Start string     `toml:"start"`
	Step  []stepFile `toml:"step"`
}

type stepFile struct {
	At     string                `toml:"at"`
	Set    map[string]any        `toml:"set"`
	Fail   []string              `toml:"fail"`
	Import map[string]importFile `toml:"import"`
	Expect *expectFile           `toml:"expect"`
}

type importFile struct {
	Value       any    `toml:"value"`
	Changed     any    `toml:"changed"` // an RFC 3339 string or a TOML datetime
	Provisional bool   `toml:"provisional"`
	Snapshot    bool   `toml:"snapshot"`
	Gone        string `toml:"gone"`
}

type expectFile struct {
	Matched *[]string           `toml:"matched"`
	Actions *[]string           `toml:"actions"`
	Held    map[string][]string `toml:"held"`
	Facts   map[string]any      `toml:"facts"`
}

// LoadScenario reads a scenario file.
func LoadScenario(path string) (*Scenario, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	sc, err := ParseScenario(string(b))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return sc, nil
}

// ParseScenario parses a scenario (see Scenario for the format). Unknown
// keys are errors.
func ParseScenario(src string) (*Scenario, error) {
	var f scenarioFile
	md, err := toml.Decode(src, &f)
	if err != nil {
		return nil, err
	}
	if un := md.Undecoded(); len(un) > 0 {
		keys := make([]string, len(un))
		for i, k := range un {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("unknown keys: %s", strings.Join(keys, ", "))
	}
	sc := &Scenario{Start: DefaultStart()}
	if f.Start != "" {
		if sc.Start, err = time.Parse(time.RFC3339, f.Start); err != nil {
			return nil, fmt.Errorf("start: %w", err)
		}
	}
	if len(f.Step) == 0 {
		return nil, fmt.Errorf("a scenario needs at least one [[step]]")
	}
	var last time.Duration
	for i, sf := range f.Step {
		st := Step{Set: sf.Set, Fail: sf.Fail}
		for _, name := range sortedKeys(sf.Import) {
			im := sf.Import[name]
			u := plugin.Update{Fact: name, Value: im.Value, Provisional: im.Provisional, Snapshot: im.Snapshot, Gone: im.Gone}
			switch {
			case im.Gone != "" && (im.Value != nil || im.Changed != nil || im.Provisional || im.Snapshot):
				return nil, fmt.Errorf("step %d: import %s: gone cannot be combined with a reading", i+1, name)
			case im.Gone == "" && im.Value == nil:
				return nil, fmt.Errorf("step %d: import %s: needs a value or gone reason", i+1, name)
			}
			switch c := im.Changed.(type) {
			case nil:
			case time.Time:
				u.Changed = c
			case string:
				if u.Changed, err = time.Parse(time.RFC3339, c); err != nil {
					return nil, fmt.Errorf("step %d: import %s: changed: %w", i+1, name, err)
				}
			default:
				return nil, fmt.Errorf("step %d: import %s: changed must be an RFC 3339 string or a datetime", i+1, name)
			}
			st.Updates = append(st.Updates, u)
		}
		if sf.At != "" {
			if st.At, err = config.Duration(sf.At); err != nil {
				return nil, fmt.Errorf("step %d: at: %w", i+1, err)
			}
		} else {
			st.At = last
		}
		if st.At < last {
			return nil, fmt.Errorf("step %d: at %s is before the step before it (%s)", i+1, st.At, last)
		}
		last = st.At
		if ex := sf.Expect; ex != nil {
			if ex.Matched != nil {
				st.Matched = append([]string{}, *ex.Matched...)
			}
			if ex.Actions != nil {
				st.Actions = append([]string{}, *ex.Actions...)
			}
			st.Held, st.Facts = ex.Held, ex.Facts
		}
		sc.Steps = append(sc.Steps, st)
	}
	return sc, nil
}

// Failure is an expectation that did not hold.
type Failure struct {
	Step int // from 1
	At   time.Duration
	What string
	Got  string
	Want string
}

func (f Failure) String() string {
	return fmt.Sprintf("step %d (at %s): %s: got %s, want %s", f.Step, f.At, f.What, f.Got, f.Want)
}

// Run plays the scenario against a compiled config. The error is for a
// scenario that does not fit the config (an unknown fact or output); a
// failed expectation is a Failure, and the run goes on to the end.
func (sc *Scenario) Run(comp *engine.Compiled, outputs []plugin.Output) ([]Failure, error) {
	sim := New(comp, outputs, sc.Start)
	var fails []Failure
	for i, st := range sc.Steps {
		n := i + 1
		fail := func(what, got, want string) {
			fails = append(fails, Failure{Step: n, At: st.At, What: what, Got: got, Want: want})
		}
		sim.Actions() // only this step's actions count
		// Time passes first (with an evaluation at every wake-up on the
		// way), then the step's changes apply; a step evaluates once
		// after its changes, never in between.
		if d := sc.Start.Add(st.At).Sub(sim.Now()); d > 0 {
			if err := sim.AdvanceTo(sc.Start.Add(st.At)); err != nil {
				return fails, fmt.Errorf("step %d: %w", n, err)
			}
		}
		if err := sim.change(st.Set, st.Fail, st.Updates); err != nil {
			return fails, fmt.Errorf("step %d: %w", n, err)
		}
		if st.Matched != nil {
			want := slices.Sorted(slices.Values(st.Matched))
			if got := sim.Matched(); !slices.Equal(got, want) {
				fail("matched", list(got), list(want))
			}
		}
		if st.Actions != nil {
			var got []string
			for _, a := range sim.Actions() {
				got = append(got, a.String())
			}
			if !slices.Equal(got, st.Actions) {
				fail("actions", list(got), list(st.Actions))
			}
		}
		for _, o := range sortedKeys(st.Held) {
			got, err := sim.Held(o)
			if err != nil {
				return fails, fmt.Errorf("step %d: held: %w", n, err)
			}
			want := slices.Sorted(slices.Values(st.Held[o]))
			if !slices.Equal(got, want) {
				fail("held "+o, list(got), list(want))
			}
		}
		for _, name := range sortedKeys(st.Facts) {
			d, ok := comp.Facts[name]
			if !ok {
				return fails, fmt.Errorf("step %d: facts: no fact named %s", n, name)
			}
			want := value.Normalize(st.Facts[name])
			if cv, err := value.Coerce(want, d.Type); err == nil {
				want = cv
			}
			got, has := sim.Value(name)
			if !has {
				fail("fact "+name, "no value", value.Format(want))
			} else if !value.Equal(got, want) {
				fail("fact "+name, value.Format(got), value.Format(want))
			}
		}
	}
	return fails, nil
}

func list(s []string) string { return "[" + strings.Join(s, ", ") + "]" }

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
