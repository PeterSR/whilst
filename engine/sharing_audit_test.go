package engine_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/plugin"
	"github.com/PeterSR/whilst/share"
)

var auditT0 = time.Date(2026, 12, 8, 20, 0, 0, 0, time.UTC)

type countRunner struct{ n int }

func (r *countRunner) Run(rule, event string, actions []config.Action) { r.n++ }

// An exported event reaches the importer through OnOccurrence and again in
// OnExport snapshots; only the occurrence counts.
func TestEventExportCountsOnce(t *testing.T) {
	up := compileSharing(t, `
export = ["button"]
[fact.button]
dbus_signal = { member = "Press" }
event = true
`)
	down := compileSharing(t, `
[fact.button]
import = "up"
event = true
[[rule]]
name = "pressed"
on = "button"
enter = { notify = "x" }
`)
	runner := &countRunner{}
	dst := engine.New(down, engine.Deps{Actions: runner})
	var src *engine.Engine
	src = engine.New(up, engine.Deps{
		OnOccurrence: func(e engine.Exported) { dst.Apply(share.Occurrence("button", e), auditT0) },
		OnExport: func(es []engine.Exported) {
			for _, e := range es {
				dst.Apply(share.Update("button", e), auditT0.Add(time.Second))
			}
		},
	})
	src.Apply(plugin.Update{Fact: "button", Value: "p"}, auditT0)
	src.Evaluate(auditT0)
	dst.Evaluate(auditT0.Add(time.Second))
	counts := func() int { return runner.n }
	if got := counts(); got != 1 {
		t.Fatalf("occurrences after one press = %d", got)
	}
	// A resync of the whole export list does not count again.
	for _, e := range src.Exports() {
		dst.Apply(share.Update("button", e), auditT0.Add(2*time.Second))
	}
	dst.Evaluate(auditT0.Add(2 * time.Second))
	if got := counts(); got != 1 {
		t.Fatalf("occurrences after resync = %d", got)
	}
	if f := sharedFact(t, dst, "button"); !f.HasValue || f.Value != "p" {
		t.Fatalf("snapshot did not record the value: %+v", f)
	}
}

func TestSnapshotUpdateSetsFlag(t *testing.T) {
	if u := share.Update("x", share.Exported{Name: "x", Has: true, Event: true}); !u.Snapshot {
		t.Fatal("event update is not a snapshot")
	}
	if u := share.Update("x", share.Exported{Name: "x", Has: true}); u.Snapshot {
		t.Fatal("plain update is a snapshot")
	}
	if u := share.Occurrence("x", share.Exported{Name: "x", Has: true, Event: true}); u.Snapshot {
		t.Fatal("occurrence is a snapshot")
	}
}

// The exporter's first reading has no change time, so since() is never on
// the importer too.
func TestFirstReadingChangeTimeIsNever(t *testing.T) {
	up := compileSharing(t, `
export = ["ac", "rule:r"]
[fact.ac]
command = "read"
type = "bool"
[[rule]]
name = "r"
while = "ac"
`)
	down := compileSharing(t, `
[fact.ac]
import = "up"
type = "bool"
[fact.rr]
import = { from = "up", fact = "rule:r" }
type = "bool"
[[rule]]
name = "recent"
while = "since('ac') < duration('30m')"
[[rule]]
name = "recent_rule"
while = "since('rr') < duration('30m')"
`)
	src := engine.New(up, engine.Deps{})
	dst := engine.New(down, engine.Deps{})
	src.Apply(plugin.Update{Fact: "ac", Value: false}, auditT0)
	src.Evaluate(auditT0)
	t1 := auditT0.Add(time.Second)
	for _, e := range src.Exports() {
		name := e.Name
		if name == "rule:r" {
			name = "rr"
		}
		dst.Apply(share.Update(name, e), t1)
	}
	dst.Evaluate(t1)
	for _, name := range []string{"ac", "rr"} {
		if f := sharedFact(t, dst, name); !f.Changed.IsZero() {
			t.Errorf("%s changed = %v, want never", name, f.Changed)
		}
	}
	for _, r := range dst.Snapshot().Rules {
		if r.Matched {
			t.Errorf("rule %s matched on a value that never changed", r.Name)
		}
	}
}

func TestRestoredImportTakesExporterChangeTime(t *testing.T) {
	comp := compileSharing(t, "[fact.x]\nimport = 'up'\n")
	path := filepath.Join(t.TempDir(), "s.json")
	e := engine.New(comp, engine.Deps{StatePath: path, BootID: "b"})
	old := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	e.Apply(plugin.Update{Fact: "x", Value: "a", Changed: old}, old)
	e.Evaluate(old)
	e = engine.New(comp, engine.Deps{StatePath: path, BootID: "b2"})
	if err := e.Restore(); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	e.Apply(plugin.Update{Fact: "x", Value: "b"}, now)
	e.Evaluate(now)
	if f := sharedFact(t, e, "x"); !f.Changed.IsZero() || f.Value != "b" {
		t.Fatalf("replaced guess kept the old change time: %+v", f)
	}
	// Confirming with a zero time also takes the exporter's time.
	e.Apply(plugin.Update{Fact: "x", Value: "b", Changed: now}, now)
	e.Apply(plugin.Update{Fact: "x", Value: "b"}, now)
	if f := sharedFact(t, e, "x"); !f.Changed.IsZero() {
		t.Fatalf("confirmation kept a change time: %+v", f)
	}
}

func TestRuleExportProvisionalWhileWaiting(t *testing.T) {
	up := compileSharing(t, `
export = ["rule:r", "ac"]
[fact.ac]
command = "read"
type = "bool"
initial = true
[[rule]]
name = "r"
while = "!ac"
`)
	var got []engine.Exported
	e := engine.New(up, engine.Deps{OnExport: func(es []engine.Exported) { got = append(got, es...) }})
	find := func(es []engine.Exported) engine.Exported {
		for _, x := range es {
			if x.Name == "rule:r" {
				return x
			}
		}
		t.Fatal("no rule export")
		return engine.Exported{}
	}
	if r := find(e.Exports()); !r.Provisional {
		t.Fatalf("before the first evaluation: %+v", r)
	}
	e.Evaluate(auditT0)
	if r := find(e.Exports()); !r.Provisional {
		t.Fatalf("while waiting: %+v", r)
	}
	got = nil
	e.Apply(plugin.Update{Fact: "ac", Value: false}, auditT0.Add(time.Second))
	e.Evaluate(auditT0.Add(time.Second))
	if r := find(got); r.Provisional || !r.Value.(bool) {
		t.Fatalf("after the reading, OnExport reported %+v", r)
	}
}

func TestImportNormalizesGoKinds(t *testing.T) {
	comp := compileSharing(t, `
[fact.u]
import = "up"
type = "uint"
[fact.i]
import = "up"
type = "int"
[fact.d]
import = "up"
[fact.local]
command = "read"
[[rule]]
name = "uu"
while = "u > 3u"
[[rule]]
name = "dd"
while = "duration(d) > duration('1m')"
`)
	e := engine.New(comp, engine.Deps{})
	for _, v := range []any{uint(5), uint32(5), uint16(5), uint8(5), uint64(5)} {
		e.Apply(plugin.Update{Fact: "u", Value: v}, auditT0)
		if f := sharedFact(t, e, "u"); !f.HasValue || f.Value != "5" && f.Value != uint64(5) {
			t.Errorf("%T: %+v", v, f)
		}
	}
	for _, v := range []any{int(5), int8(5), int16(5), int32(5), int64(5)} {
		e.Apply(plugin.Update{Fact: "i", Value: v}, auditT0)
		if f := sharedFact(t, e, "i"); !f.HasValue {
			t.Errorf("%T: %+v", v, f)
		}
	}
	e.Apply(plugin.Update{Fact: "d", Value: 2 * time.Minute}, auditT0)
	e.Apply(plugin.Update{Fact: "local", Value: 2 * time.Minute}, auditT0)
	e.Evaluate(auditT0)
	if a, b := sharedFact(t, e, "d"), sharedFact(t, e, "local"); a.Value != b.Value {
		t.Errorf("imported duration %#v differs from local %#v", a.Value, b.Value)
	}
	for _, r := range e.Snapshot().Rules {
		if !r.Matched {
			t.Errorf("rule %s did not match: %s", r.Name, r.Error)
		}
	}
}
