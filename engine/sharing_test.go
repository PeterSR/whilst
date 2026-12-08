package engine_test

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/internal/fake"
	"github.com/PeterSR/whilst/plugin"
	"github.com/PeterSR/whilst/share"
)

func compileSharing(t *testing.T, src string) *engine.Compiled {
	t.Helper()
	cfg, err := config.Parse(src, fake.Registry())
	if err != nil {
		t.Fatal(err)
	}
	comp, err := engine.Compile(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	return comp
}

func sharedFact(t *testing.T, e *engine.Engine, name string) engine.FactStatus {
	t.Helper()
	for _, f := range e.Snapshot().Facts {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("no fact %s", name)
	return engine.FactStatus{}
}

func TestExportImportChangeTimeAndLoss(t *testing.T) {
	first := time.Date(2026, 12, 8, 20, 0, 0, 0, time.UTC)
	now := first.Add(3 * time.Second)
	upstream := compileSharing(t, `
export = ["ac", "rule:charging"]
[fact.ac]
command = "read"
type = "bool"
[[rule]]
name = "charging"
while = "ac"
linger = "1s"
`)
	downstream := compileSharing(t, `
[fact.power]
import = { from = "upstream", fact = "ac" }
type = "bool"
[fact.second]
import = { from = "upstream", fact = "ac" }
type = "bool"
transform = "!value"
[[rule]]
name = "recent"
while = "since('power') < duration('5s')"
`)
	var changes [][]engine.Exported
	var src *engine.Engine
	src = engine.New(upstream, engine.Deps{OnExport: func(entries []engine.Exported) {
		// The callback can read engine state directly. It runs after rules
		// are evaluated and before Evaluate returns.
		snapshot := src.Exports()
		if !reflect.DeepEqual(snapshot, entries) {
			t.Fatalf("first callback state = %+v, entries = %+v", snapshot, entries)
		}
		changes = append(changes, entries)
	}})
	dst := engine.New(downstream, engine.Deps{})
	src.Apply(plugin.Update{Fact: "ac", Value: true, Changed: first, Provisional: true}, first)
	src.Evaluate(first)
	if len(changes) != 1 || !changes[0][0].Provisional || changes[0][1].Value != false || changes[0][1].Event {
		t.Fatalf("first export = %+v", changes)
	}
	// Forward a decoded export to two distinct local facts.
	encoded, err := share.Encode(changes[0][0])
	if err != nil {
		t.Fatal(err)
	}
	entry, err := share.Decode(encoded)
	if err != nil {
		t.Fatal(err)
	}
	dst.Apply(share.Update("power", entry), now)
	dst.Apply(share.Update("second", entry), now)
	dst.Evaluate(now)
	if f := sharedFact(t, dst, "power"); !f.HasValue || !f.Provisional || !f.Changed.Equal(first) {
		t.Fatalf("guess = %+v", f)
	}
	if f := sharedFact(t, dst, "second"); f.Value != false || !f.Changed.Equal(first) {
		t.Fatalf("transformed alias = %+v", f)
	}
	if dst.Snapshot().Rules[0].Matched {
		t.Fatal("rule matched on a guess")
	}
	src.Apply(plugin.Update{Fact: "ac", Value: true}, now)
	src.Evaluate(now)
	if len(changes) != 2 || changes[1][0].Provisional || !changes[1][0].Changed.Equal(first) ||
		changes[1][1].Value != true || !changes[1][1].Changed.Equal(now) {
		t.Fatalf("confirmation = %+v", changes)
	}
	dst.Apply(share.Update("power", changes[1][0]), now)
	dst.Evaluate(now)
	if !dst.Snapshot().Rules[0].Matched {
		t.Fatal("confirming the guess did not make the recent rule match")
	}
	dst.Apply(plugin.Update{Fact: "power", Err: errors.New("temporary read error")}, now)
	if f := sharedFact(t, dst, "power"); !f.HasValue || f.Error != "temporary read error" {
		t.Fatalf("read error = %+v", f)
	}

	// A string that would be coercible on an ordinary source is the wrong
	// kind for a typed import.
	dst.Apply(plugin.Update{Fact: "power", Value: "true"}, now)
	dst.Evaluate(now)
	f := sharedFact(t, dst, "power")
	for _, part := range []string{"upstream", "ac", "bool", "string"} {
		if !strings.Contains(f.Error, part) {
			t.Errorf("type error %q does not mention %q", f.Error, part)
		}
	}
	if f.HasValue || f.Value != nil || f.Provisional || !f.Changed.IsZero() {
		t.Fatalf("wrong kind left a value: %+v", f)
	}
	rule := dst.Snapshot().Rules[0]
	if rule.Matched || len(rule.Cause) == 0 || rule.Cause[0].Fact != "power" || rule.Cause[0].Reason != f.Error {
		t.Fatalf("loss cause = %+v", rule)
	}
	dst.Apply(plugin.Update{Fact: "power", Gone: "peer left", Seq: 3}, now)
	dst.Apply(plugin.Update{Fact: "power", Value: true, Changed: first, Seq: 4}, now)
	dst.Apply(plugin.Update{Fact: "power", Gone: "peer left again", Seq: 5}, now)
	dst.Apply(plugin.Update{Fact: "power", Value: true, Seq: 4}, now)
	dst.Evaluate(now)
	if f := sharedFact(t, dst, "power"); f.HasValue || f.Error != "peer left again" {
		t.Fatalf("final disconnect = %+v", f)
	}
	dst.Reload(downstream)
	if f := sharedFact(t, dst, "power"); f.HasValue || f.Error != "peer left again" {
		t.Fatalf("reload lost disconnect: %+v", f)
	}
	if f := sharedFact(t, dst, "second"); f.Value != false || !f.Changed.Equal(first) || !f.Provisional {
		t.Fatalf("reload lost alias: %+v", f)
	}
}

func TestImportClockAndEventOccurrence(t *testing.T) {
	comp := compileSharing(t, `
[fact.press]
import = "upstream"
event = true
[fact.power]
import = "upstream"
type = "bool"
[[rule]]
name = "recent"
while = "power && since('power') <= duration('0s')"
[[rule]]
name = "pressed"
on = "press"
enter = { notify = "pressed" }
`)
	e := engine.New(comp, engine.Deps{})
	now := time.Date(2026, 12, 8, 20, 0, 0, 0, time.UTC)
	future := now.Add(time.Second)
	e.Apply(plugin.Update{Fact: "power", Value: true, Changed: future}, now)
	e.Evaluate(now.Add(-time.Hour))
	if f := sharedFact(t, e, "power"); !f.Changed.Equal(future) || !e.Snapshot().Rules[0].Matched {
		t.Fatalf("clock moved backwards: %+v, rules = %+v", f, e.Snapshot().Rules)
	}
	e.Apply(plugin.Update{Fact: "press", Value: "again", Changed: now}, now)
	e.Evaluate(now)
	if f := sharedFact(t, e, "press"); !f.Changed.Equal(now) {
		t.Fatalf("first event = %+v", f)
	}
	later := now.Add(time.Second)
	e.Apply(plugin.Update{Fact: "press", Value: "again", Changed: now}, later)
	e.Evaluate(later)
	if f := sharedFact(t, e, "press"); !f.Changed.Equal(now) || !e.Snapshot().Rules[1].Fired.Equal(later) {
		t.Fatalf("equal event was lost: %+v, rules = %+v", f, e.Snapshot().Rules)
	}
	e.Apply(plugin.Update{Fact: "power", Gone: "gone"}, later)
	e.Apply(plugin.Update{Fact: "power", Value: true}, later)
	if f := sharedFact(t, e, "power"); !f.Changed.Equal(later) {
		t.Fatalf("zero remote change time = %+v", f)
	}
}

func TestGoneAndDebounce(t *testing.T) {
	comp := compileSharing(t, `
[fact.other]
import = "upstream"
[fact.x]
command = "read"
type = "bool"
initial = false
debounce = "1s"
`)
	e := engine.New(comp, engine.Deps{})
	now := time.Date(2026, 12, 8, 20, 0, 0, 0, time.UTC)
	before := now.Add(-time.Minute)
	e.Apply(plugin.Update{Fact: "x", Value: true, Changed: before, Provisional: true}, now)
	e.Apply(plugin.Update{Fact: "other", Gone: "peer left"}, now)
	e.Evaluate(now)
	if f := sharedFact(t, e, "x"); f.Value != false || f.Pending != true || !f.PendingDue.Equal(now.Add(time.Second)) {
		t.Fatalf("other fact's disappearance affected debounce: %+v", f)
	}
	e.Evaluate(now.Add(time.Second))
	if f := sharedFact(t, e, "x"); f.Value != true || !f.Provisional || !f.Changed.Equal(before) {
		t.Fatalf("debounce lost reading metadata: %+v", f)
	}
	e.Apply(plugin.Update{Fact: "x", Value: false}, now.Add(2*time.Second))
	e.Apply(plugin.Update{Fact: "x", Gone: "source left"}, now.Add(2*time.Second))
	e.Evaluate(now.Add(4 * time.Second))
	if f := sharedFact(t, e, "x"); f.HasValue || f.Pending != nil || f.Error != "source left" {
		t.Fatalf("a pending reading survived Gone: %+v", f)
	}
}

func TestExportEventsAndReloadDeltas(t *testing.T) {
	old := compileSharing(t, `
export = ["button", "mode", "rule:before", "rule:pressed"]
[fact.button]
dbus_signal = { member = "Press" }
event = true
[fact.mode]
state = ["awake", "quiet"]
[[rule]]
name = "pressed"
on = "button"
enter = { set = { mode = "quiet" } }
[[rule]]
name = "before"
while = "mode == 'quiet'"
`)
	next := compileSharing(t, `export = ["rule:after"]
[[rule]]
name = "after"
while = "true"
`)
	var occurred []engine.Exported
	var changed [][]engine.Exported
	e := engine.New(old, engine.Deps{
		OnOccurrence: func(event engine.Exported) {
			event.Value.([]any)[0] = "callback mutation"
			occurred = append(occurred, event)
		},
		OnExport: func(entries []engine.Exported) {
			changed = append(changed, entries)
			for _, entry := range entries {
				if list, ok := entry.Value.([]any); ok {
					list[0] = "callback mutation"
				}
			}
		},
	})
	t1 := time.Date(2026, 12, 8, 20, 0, 0, 0, time.UTC)
	for range 2 {
		e.Apply(plugin.Update{Fact: "button", Value: []any{"press"}, Changed: t1}, t1)
	}
	if len(occurred) != 2 || !occurred[0].Changed.Equal(t1) || !occurred[1].Event || len(changed) != 0 {
		t.Fatalf("occurrences = %+v, state notifications = %+v", occurred, changed)
	}
	e.Evaluate(t1)
	entries := e.Exports()
	if len(changed) != 1 || entries[0].Value.([]any)[0] != "press" || entries[1].Value != "quiet" ||
		entries[2].Value != true || entries[3].Value != false || entries[3].Event {
		t.Fatalf("evaluated exports = %+v, changes = %+v", entries, changed)
	}
	entries[0].Value.([]any)[0] = "snapshot mutation"
	e.Reload(old)
	e.Evaluate(t1)
	if len(changed) != 1 || e.Exports()[0].Value.([]any)[0] != "press" {
		t.Fatalf("unchanged reload sent updates or retained a mutation: %+v", changed)
	}
	e.Reload(next)
	e.Evaluate(t1)
	if len(changed) != 2 || len(changed[1]) != 5 || changed[1][0].Name != "rule:after" || changed[1][0].Value != true {
		t.Fatalf("reload deltas = %+v", changed)
	}
	for _, entry := range changed[1][1:] {
		if entry.Has || entry.Value != nil {
			t.Errorf("removed export = %+v, want unavailable", entry)
		}
	}
	if got := e.Exports(); len(got) != 1 || got[0].Name != "rule:after" {
		t.Fatalf("snapshot after removal = %+v", got)
	}
}

func TestExportedRuleKeepsChangeTimeThroughHoldAndLinger(t *testing.T) {
	comp := compileSharing(t, `
export = ["level", "rule:busy"]
[fact.level]
command = "read"
type = "int"
[[rule]]
name = "busy"
while = "level > 10"
hold = "level > 5"
linger = "2s"
`)
	var changes [][]engine.Exported
	e := engine.New(comp, engine.Deps{OnExport: func(entries []engine.Exported) {
		changes = append(changes, entries)
	}})
	start := time.Date(2026, 12, 8, 20, 0, 0, 0, time.UTC)
	e.Apply(plugin.Update{Fact: "level", Value: int64(11)}, start)
	e.Evaluate(start)
	if len(changes) != 1 || !changes[0][0].Changed.IsZero() || changes[0][1].Value != true ||
		!changes[0][1].Changed.Equal(start) {
		t.Fatalf("first export = %+v", changes)
	}
	hold := start.Add(time.Second)
	e.Apply(plugin.Update{Fact: "level", Value: int64(7)}, hold)
	e.Evaluate(hold)
	linger := hold.Add(time.Second)
	e.Apply(plugin.Update{Fact: "level", Value: int64(3)}, linger)
	e.Evaluate(linger)
	if len(changes) != 3 || len(changes[1]) != 1 || len(changes[2]) != 1 ||
		e.Exports()[1].Value != true || !e.Exports()[1].Changed.Equal(start) {
		t.Fatalf("hold and linger sent rule deltas: %+v", changes)
	}
	end := linger.Add(2 * time.Second)
	e.Apply(plugin.Update{Fact: "level", Value: int64(3), Changed: hold}, end)
	e.Evaluate(end)
	if len(changes) != 4 || len(changes[3]) != 2 || !changes[3][0].Changed.Equal(hold) ||
		changes[3][1].Value != false || !changes[3][1].Changed.Equal(end) {
		t.Fatalf("change time and linger end = %+v", changes)
	}
}

func TestImportPersistenceAndSettle(t *testing.T) {
	comp := compileSharing(t, `
settle = "20ms"
[fact.x]
import = "upstream"
`)
	path := filepath.Join(t.TempDir(), "state.json")
	e := engine.New(comp, engine.Deps{StatePath: path, BootID: "boot"})
	at := time.Date(2026, 12, 8, 20, 0, 0, 0, time.UTC)
	e.Apply(plugin.Update{Fact: "x", Value: float64(80), Changed: at}, at)
	e.Evaluate(at)
	e = engine.New(comp, engine.Deps{StatePath: path, BootID: "boot"})
	if err := e.Restore(); err != nil {
		t.Fatal(err)
	}
	if f := sharedFact(t, e, "x"); !f.HasValue || !f.Provisional || f.Value != float64(80) || !f.Changed.Equal(at) {
		t.Fatalf("same-boot restore = %+v", f)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	awaitGone := func(name, reason string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			var f engine.FactStatus
			if !e.Do(func() { f = sharedFact(t, e, name) }) {
				t.Fatal("engine stopped")
			}
			if !f.HasValue && f.Error == reason {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("fact did not go Gone: %+v", f)
			}
			time.Sleep(time.Millisecond)
		}
	}
	awaitGone("x", "upstream has not reported")
	reloaded := compileSharing(t, `
settle = "20ms"
[fact.x]
import = "upstream"
[fact.y]
import = "new_exporter"
initial = "guess"
`)
	if !e.Do(func() {
		e.Apply(plugin.Update{Fact: "x", Value: "here", Changed: at}, at)
		e.Reload(reloaded)
	}) {
		t.Fatal("engine stopped before reload")
	}
	awaitGone("y", "new_exporter has not reported")
	e.Do(func() {
		if f := sharedFact(t, e, "x"); f.Value != "here" || f.Provisional || !f.Changed.Equal(at) {
			t.Errorf("reload lost the reported value: %+v", f)
		}
	})
}

func TestExportDependencyChains(t *testing.T) {
	const facts = `
[fact.remote]
import = "upstream"
type = "bool"
[fact.derived]
expr = "remote"
type = "bool"
[fact.mode]
state = ["a", "b"]
`
	for _, tc := range []struct {
		root, extra string
		chain       []string
	}{
		{"remote", "", []string{"remote"}},
		{"derived", "", []string{"derived", "remote"}},
		{"rule:r", "[[rule]]\nname = 'r'\nwhile = 'true'\nhold = 'derived'", []string{"rule:r", "derived", "remote"}},
		{"rule:r", "[[rule]]\nname = 'r'\nwhile = 'mode == \"b\"'\n[[rule]]\nname = 'setter'\nwhile = 'derived'\nexit = { set = { mode = 'b' } }", []string{"rule:r", "mode", "rule:setter", "derived", "remote"}},
		{"machine", "[fact.machine]\nstate_machine = ['a', 'b']\ntransitions = [{ from = 'a', to = 'b', when = 'derived' }]", []string{"machine", "derived", "remote"}},
		{"mode", "[fact.machine]\nstate_machine = ['a', 'b']\ntransitions = [{ from = 'a', to = 'b', when = 'derived' }, { from = 'b', to = 'a', after = '1s', do = { set = { mode = 'b' } } }]", []string{"mode", "transition machine #2", "machine", "derived", "remote"}},
		{"mode", "[fact.trigger]\nimport = 'upstream'\nevent = true\n[[rule]]\nname = 'setter'\non = 'trigger'\nenter = { set = { mode = 'b' } }", []string{"mode", "rule:setter", "trigger"}},
		{"mode", "[[rule]]\nname = 'setter'\nwhile = 'mode == \"a\" && derived'\nenter = { set = { mode = 'b' } }", []string{"mode", "rule:setter", "derived", "remote"}},
	} {
		t.Run(strings.Join(tc.chain, "/"), func(t *testing.T) {
			cfg, err := config.Parse("export = ['"+tc.root+"']\n"+facts+tc.extra, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = engine.Compile(cfg, nil)
			if want := strings.Join(tc.chain, " -> "); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("compile error = %v, want chain %q", err, want)
			}
		})
	}
	comp := compileSharing(t, "export = ['mode']\n"+facts+`
[[rule]]
name = "setter"
while = "mode == 'a'"
enter = { set = { mode = 'b' } }
`)
	if !slices.Equal(comp.Config.Exports, []string{"mode"}) {
		t.Fatalf("independent export = %v", comp.Config.Exports)
	}
}
