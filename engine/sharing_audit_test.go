package engine_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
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

// A: transform hides an exporter change, yet since() resets on the importer.
func TestTransformedImportKeepsSince(t *testing.T) {
	down := compileSharing(t, `
[fact.low]
import = { from = "up", fact = "battery" }
type = "bool"
transform = "value < 20"
[[rule]]
name = "low_long"
while = "low && since('low') > duration('5m')"
`)
	dst := engine.New(down, engine.Deps{})
	t0 := auditT0
	dst.Apply(share.Update("low", engine.Exported{Name: "battery", Has: true, Value: int64(15), Changed: t0, Type: "int"}), t0)
	dst.Evaluate(t0)
	t1 := t0.Add(10 * time.Minute)
	dst.Evaluate(t1)
	if !sharedFact(t, dst, "low").Value.(bool) {
		t.Fatal("not low")
	}
	matched := func() bool {
		for _, r := range dst.Snapshot().Rules {
			if r.Name == "low_long" {
				return r.Matched
			}
		}
		return false
	}
	if !matched() {
		t.Fatal("rule should match after 10m low")
	}
	// battery 15 -> 14 at exporter: importer's value stays true.
	dst.Apply(share.Update("low", engine.Exported{Name: "battery", Has: true, Value: int64(14), Changed: t1, Type: "int"}), t1)
	dst.Evaluate(t1)
	t.Logf("low changed = %v, matched = %v", sharedFact(t, dst, "low").Changed, matched())
	if !sharedFact(t, dst, "low").Changed.Equal(t0) || !matched() {
		t.Errorf("BUG: importer since('low') reset although its value did not change; rule dropped")
	}
}

// B: a Snapshot on a local (non-import) event fact with zero Changed wipes its change time.
func TestSnapshotOnLocalEventKeepsChanged(t *testing.T) {
	comp := compileSharing(t, `
[fact.button]
dbus_signal = { member = "Press" }
event = true
`)
	e := engine.New(comp, engine.Deps{})
	e.Apply(plugin.Update{Fact: "button", Value: "p"}, auditT0)
	e.Evaluate(auditT0)
	t1 := auditT0.Add(time.Second)
	e.Apply(plugin.Update{Fact: "button", Value: "p", Snapshot: true}, t1)
	e.Evaluate(t1)
	if f := sharedFact(t, e, "button"); f.Changed.IsZero() {
		t.Errorf("BUG: snapshot without change time on a local event made since() never: %+v", f)
	}
}

func TestImportNumericConversions(t *testing.T) {
	comp := compileSharing(t, `
[fact.i]
import = "up"
type = "int"
[fact.d]
import = "up"
type = "double"
[fact.u]
import = "up"
type = "uint"
[fact.ts]
import = "up"
[fact.local]
command = "x"
[[rule]]
name = "ts_str"
while = "ts == '2026-12-08T20:00:00Z'"
[[rule]]
name = "local_str"
while = "local == '2026-12-08T20:00:00Z'"
`)
	e := engine.New(comp, engine.Deps{})
	e.Apply(plugin.Update{Fact: "i", Value: uint8(5)}, auditT0)
	e.Apply(plugin.Update{Fact: "d", Value: int64(80)}, auditT0)
	e.Apply(plugin.Update{Fact: "u", Value: float64(7)}, auditT0)
	e.Apply(plugin.Update{Fact: "ts", Value: auditT0}, auditT0)
	e.Apply(plugin.Update{Fact: "local", Value: auditT0}, auditT0)
	e.Evaluate(auditT0)
	if f := sharedFact(t, e, "i"); f.Value != int64(5) {
		t.Errorf("i = %+v", f)
	}
	if f := sharedFact(t, e, "d"); f.Value != float64(80) {
		t.Errorf("d = %+v", f)
	}
	if f := sharedFact(t, e, "u"); f.Value != uint64(7) {
		t.Errorf("u = %+v", f)
	}
	for _, r := range e.Snapshot().Rules {
		if !r.Matched {
			t.Errorf("rule %s did not match: %s", r.Name, r.Error)
		}
	}
	e.Apply(plugin.Update{Fact: "i", Value: 2.5}, auditT0)
	if f := sharedFact(t, e, "i"); f.HasValue || f.Error == "" {
		t.Errorf("2.5 into int should go gone: %+v", f)
	}
	e.Apply(plugin.Update{Fact: "i", Value: "5"}, auditT0)
	if f := sharedFact(t, e, "i"); f.HasValue {
		t.Errorf("a string into int should go gone: %+v", f)
	}
}

func TestSnapshotEventRecordsCause(t *testing.T) {
	comp := compileSharing(t, "[fact.button]\ndbus_signal = { member = \"Press\" }\nevent = true\n")
	e := engine.New(comp, engine.Deps{})
	e.Apply(plugin.Update{Fact: "button", Value: "a", Snapshot: true, Provisional: true}, auditT0)
	e.Evaluate(auditT0)
	e.Apply(plugin.Update{Fact: "button", Value: "a", Snapshot: true}, auditT0.Add(time.Second))
	e.Evaluate(auditT0.Add(time.Second))
	if f := sharedFact(t, e, "button"); f.Provisional || f.Value != "a" {
		t.Fatalf("not confirmed: %+v", f)
	}
}

func TestImportSourceErrorSurvivesSettle(t *testing.T) {
	comp := compileSharing(t, "settle = \"20ms\"\n[fact.x]\nimport = \"up\"\n")
	e := engine.New(comp, engine.Deps{NewSource: func(*config.Fact) (plugin.Source, error) { return nil, errors.New("no such exporter") }})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.Run(ctx) }()
	time.Sleep(200 * time.Millisecond)
	var f engine.FactStatus
	e.Do(func() { f = sharedFact(t, e, "x") })
	cancel()
	<-done
	if f.Error != "no such exporter" {
		t.Fatalf("error = %q", f.Error)
	}
}

func TestTransformedInitialKeepsExporterTime(t *testing.T) {
	e := engine.New(compileSharing(t, `
[fact.with]
import = { from = "up", fact = "ac" }
type = "bool"
transform = "!value"
initial = true
[fact.plain]
import = { from = "up", fact = "ac" }
type = "bool"
initial = false
`), engine.Deps{})
	exp := auditT0.Add(-10 * time.Minute)
	e.Apply(plugin.Update{Fact: "with", Value: false, Changed: exp}, auditT0)
	e.Apply(plugin.Update{Fact: "plain", Value: false, Changed: exp}, auditT0)
	e.Evaluate(auditT0)
	for _, n := range []string{"with", "plain"} {
		if f := sharedFact(t, e, n); !f.Changed.Equal(exp) || f.Provisional {
			t.Errorf("%s: %+v", n, f)
		}
	}
	// After the first real reading an equal transformed value keeps it.
	later := auditT0.Add(time.Minute)
	e.Apply(plugin.Update{Fact: "with", Value: false, Changed: later}, later)
	if f := sharedFact(t, e, "with"); !f.Changed.Equal(exp) {
		t.Errorf("equal transformed value moved Changed: %+v", f)
	}
}

func TestLocalProvisionalChangeSetsChanged(t *testing.T) {
	e := engine.New(compileSharing(t, "[fact.x]\ncommand='x'\n"), engine.Deps{})
	e.Apply(plugin.Update{Fact: "x", Value: "a"}, auditT0)
	t2 := auditT0.Add(time.Hour)
	e.Apply(plugin.Update{Fact: "x", Value: "c", Provisional: true}, t2)
	e.Apply(plugin.Update{Fact: "x", Value: "c"}, t2.Add(5*time.Second))
	if f := sharedFact(t, e, "x"); !f.Changed.Equal(t2) || f.Provisional {
		t.Fatalf("%+v", f)
	}
}

func TestRestoredGuessWithSourceError(t *testing.T) {
	comp := compileSharing(t, "settle = \"20ms\"\n[fact.x]\nimport = \"up\"\n")
	path := filepath.Join(t.TempDir(), "s.json")
	e := engine.New(comp, engine.Deps{StatePath: path, BootID: "b"})
	e.Apply(plugin.Update{Fact: "x", Value: "a", Changed: auditT0}, auditT0)
	e.Evaluate(auditT0)
	e = engine.New(comp, engine.Deps{StatePath: path, BootID: "b",
		NewSource: func(*config.Fact) (plugin.Source, error) { return nil, errors.New("no such exporter") }})
	if err := e.Restore(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.Run(ctx) }()
	time.Sleep(200 * time.Millisecond)
	var f engine.FactStatus
	e.Do(func() { f = sharedFact(t, e, "x") })
	cancel()
	<-done
	if f.HasValue || f.Error != "no such exporter" {
		t.Fatalf("%+v", f)
	}
}

func TestRestoreIgnoresGuessFromOtherExporter(t *testing.T) {
	a := compileSharing(t, "[fact.x]\nimport = \"one\"\n")
	b := compileSharing(t, "[fact.x]\nimport = \"two\"\n")
	path := filepath.Join(t.TempDir(), "s.json")
	e := engine.New(a, engine.Deps{StatePath: path, BootID: "b"})
	e.Apply(plugin.Update{Fact: "x", Value: "a", Changed: auditT0}, auditT0)
	e.Evaluate(auditT0)
	e = engine.New(b, engine.Deps{StatePath: path, BootID: "b"})
	if err := e.Restore(); err != nil {
		t.Fatal(err)
	}
	if f := sharedFact(t, e, "x"); f.HasValue {
		t.Fatalf("guess from another exporter restored: %+v", f)
	}
}

func TestReloadImportGuessMustFitStrictly(t *testing.T) {
	old := compileSharing(t, "[fact.x]\nimport = \"up\"\n")
	next := compileSharing(t, "[fact.x]\nimport = \"up\"\ntype = \"bool\"\n")
	e := engine.New(old, engine.Deps{})
	e.Apply(plugin.Update{Fact: "x", Value: "yes"}, auditT0)
	e.Reload(next)
	if f := sharedFact(t, e, "x"); f.HasValue {
		t.Fatalf("a string was coerced to bool across a reload: %+v", f)
	}
}

func TestNeverOccurredEventIsNeutral(t *testing.T) {
	u := share.Update("b", engine.Exported{Name: "b", Event: true})
	if u.Gone != "b has not occurred yet" {
		t.Fatalf("gone = %q", u.Gone)
	}
	if u := share.Update("b", engine.Exported{Name: "b"}); u.Gone == "b has not occurred yet" || u.Gone == "" {
		t.Fatalf("non-event gone = %q", u.Gone)
	}
}

type failSource struct{}

func (failSource) Start(context.Context, func(plugin.Update)) error {
	return plugin.Permanent(errors.New("boom"), "give up")
}
func (failSource) Refresh()         {}
func (failSource) Describe() string { return "fail" }

func TestImportStartErrorSurvivesSettle(t *testing.T) {
	comp := compileSharing(t, "settle = \"20ms\"\n[fact.x]\nimport = \"up\"\n")
	e := engine.New(comp, engine.Deps{NewSource: func(*config.Fact) (plugin.Source, error) { return failSource{}, nil }})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.Run(ctx) }()
	time.Sleep(200 * time.Millisecond)
	var f engine.FactStatus
	e.Do(func() { f = sharedFact(t, e, "x") })
	cancel()
	<-done
	if !strings.Contains(f.Error, "cannot start source") {
		t.Fatalf("error = %q", f.Error)
	}
}

type nopSource struct{}

func (nopSource) Start(context.Context, func(plugin.Update)) error { return nil }
func (nopSource) Refresh()                                         {}
func (nopSource) Describe() string                                 { return "nop" }

const lowSrc = `
[fact.low]
import = { from = "up", fact = "battery" }
type = "bool"
transform = "value < 20"
`

func batteryUpdate(v int64, changed time.Time) plugin.Update {
	return share.Update("low", engine.Exported{Name: "battery", Has: true, Value: v, Changed: changed, Type: "int"})
}

func TestReloadKeepsFirstReadingFlag(t *testing.T) {
	e := engine.New(compileSharing(t, lowSrc), engine.Deps{})
	t0 := auditT0
	e.Apply(batteryUpdate(15, t0), t0)
	e.Evaluate(t0)
	t1 := t0.Add(time.Minute)
	e.Apply(batteryUpdate(14, t1), t1)
	e.Reload(compileSharing(t, lowSrc+"\n[fact.other]\nstate = ['a']\n"))
	e.Evaluate(t1)
	t2 := t1.Add(time.Minute)
	e.Apply(batteryUpdate(13, t2), t2)
	if c := sharedFact(t, e, "low").Changed; !c.Equal(t0) {
		t.Errorf("after reload changed = %v, want %v", c, t0)
	}
}

func TestProvisionalBlipEndsAtConfirmation(t *testing.T) {
	e := engine.New(compileSharing(t, "[fact.ac]\ncommand = 'r'\ntype = 'bool'\n"), engine.Deps{})
	t0 := auditT0
	e.Apply(plugin.Update{Fact: "ac", Value: false}, t0)
	t1 := t0.Add(time.Minute)
	e.Apply(plugin.Update{Fact: "ac", Value: true}, t1)
	t2 := t1.Add(time.Minute)
	e.Apply(plugin.Update{Fact: "ac", Value: false, Provisional: true}, t2)
	t3 := t2.Add(time.Minute)
	e.Apply(plugin.Update{Fact: "ac", Value: true}, t3)
	if f := sharedFact(t, e, "ac"); !f.Changed.Equal(t3) || f.Value != true {
		t.Fatalf("%+v", f)
	}
}

func TestStaleSourceErrorClearedAfterReload(t *testing.T) {
	src := "settle = \"20ms\"\n[fact.x]\nimport = \"up\"\n"
	fail := true
	e := engine.New(compileSharing(t, src), engine.Deps{NewSource: func(*config.Fact) (plugin.Source, error) {
		if fail {
			return nil, errors.New("no such exporter")
		}
		return nopSource{}, nil
	}})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.Run(ctx) }()
	time.Sleep(100 * time.Millisecond)
	e.Do(func() {
		fail = false
		e.Reload(compileSharing(t, src+"[fact.y]\nstate=['a']\n"))
	})
	time.Sleep(200 * time.Millisecond)
	var f engine.FactStatus
	e.Do(func() { f = sharedFact(t, e, "x") })
	cancel()
	<-done
	if f.Error != "up has not reported" {
		t.Fatalf("error = %q", f.Error)
	}
}

func TestExprSinceAcrossInputReload(t *testing.T) {
	src := func(cmd string) string {
		return "[fact.a]\ncommand = '" + cmd + "'\ntype = 'int'\n[fact.e]\nexpr = 'a > 5'\ntype = 'bool'\n"
	}
	e := engine.New(compileSharing(t, src("r")), engine.Deps{})
	e.Apply(plugin.Update{Fact: "a", Value: int64(1)}, auditT0)
	e.Evaluate(auditT0)
	t1 := auditT0.Add(time.Minute)
	e.Reload(compileSharing(t, src("r2")))
	e.Evaluate(t1)
	t2 := t1.Add(time.Minute)
	e.Apply(plugin.Update{Fact: "a", Value: int64(9)}, t2)
	e.Evaluate(t2)
	a, x := sharedFact(t, e, "a"), sharedFact(t, e, "e")
	if !x.Changed.Equal(a.Changed) {
		t.Errorf("e.changed=%v but a.changed=%v", x.Changed, a.Changed)
	}
}

func debouncedExpr(cmd, ex string) string {
	return "[fact.a]\ncommand = '" + cmd + "'\ntype = 'int'\n[fact.e]\nexpr = '" + ex + "'\ntype = 'bool'\ndebounce = '1m'\n"
}

func evalSteps(e *engine.Engine, from time.Time) {
	for i := 0; i < 5; i++ {
		e.Evaluate(from.Add(time.Duration(i) * 30 * time.Second))
	}
}

// A debounced expr value committed while its input is a guess is no real
// reading, so replacing it later is not a change.
func TestDebouncedGuessCommitIsNotReal(t *testing.T) {
	e := engine.New(compileSharing(t, debouncedExpr("r", "a > 5")), engine.Deps{})
	e.Apply(plugin.Update{Fact: "a", Value: int64(1)}, auditT0)
	e.Evaluate(auditT0)
	t1 := auditT0.Add(time.Minute)
	e.Reload(compileSharing(t, debouncedExpr("r2", "a > 0")))
	evalSteps(e, t1)
	t2 := t1.Add(10 * time.Minute)
	e.Apply(plugin.Update{Fact: "a", Value: int64(0)}, t2)
	evalSteps(e, t2)
	if f := sharedFact(t, e, "e"); !f.Changed.IsZero() {
		t.Fatalf("e changed = %v, want never (%+v)", f.Changed, f)
	}
}

func TestDebouncedExprGenuineChangeRecorded(t *testing.T) {
	e := engine.New(compileSharing(t, debouncedExpr("r", "a > 5")), engine.Deps{})
	e.Apply(plugin.Update{Fact: "a", Value: int64(1)}, auditT0)
	evalSteps(e, auditT0)
	t2 := auditT0.Add(10 * time.Minute)
	e.Apply(plugin.Update{Fact: "a", Value: int64(9)}, t2)
	evalSteps(e, t2)
	f := sharedFact(t, e, "e")
	if f.Value != true || f.Changed.IsZero() {
		t.Fatalf("genuine change not recorded: %+v", f)
	}
}

// A derived value that turns into a guess never counts as a change, even
// when an earlier value of it was computed from confirmed inputs by
// short-circuiting.
func TestDerivedGuessAfterShortCircuitIsNotChange(t *testing.T) {
	src := `
[fact.a]
command = 'a'
type = 'int'
[fact.b]
command = 'b'
type = 'int'
[fact.g]
command = 'g'
type = 'bool'
initial = true
[fact.x]
expr = 'a > 5'
[fact.z]
expr = 'g && b > 0'
[fact.w]
expr = 'x && z'
`
	e := engine.New(compileSharing(t, src), engine.Deps{})
	e.Apply(plugin.Update{Fact: "a", Value: int64(1)}, auditT0)
	e.Evaluate(auditT0)
	t1 := auditT0.Add(time.Minute)
	e.Apply(plugin.Update{Fact: "a", Value: int64(9)}, t1)
	e.Evaluate(t1)
	t2 := t1.Add(time.Minute)
	e.Apply(plugin.Update{Fact: "b", Value: int64(1)}, t2)
	e.Evaluate(t2)
	if f := sharedFact(t, e, "w"); !f.Changed.IsZero() || f.Value != true {
		t.Fatalf("at t2: %+v", f)
	}
	t3 := t2.Add(time.Minute)
	e.Apply(plugin.Update{Fact: "g", Value: true}, t3)
	e.Evaluate(t3)
	if f := sharedFact(t, e, "w"); !f.Changed.IsZero() || f.Provisional {
		t.Fatalf("after confirmation: %+v", f)
	}
}

// A restored whole number comes back as an int and the reading is a double;
// that is the same value, so it is not a change to publish.
func TestExportCompareNumbersAcrossKinds(t *testing.T) {
	comp := compileSharing(t, "export = ['x']\n[fact.x]\ncommand = 'read'\n")
	path := filepath.Join(t.TempDir(), "s.json")
	e := engine.New(comp, engine.Deps{StatePath: path, BootID: "b"})
	at := time.Date(2026, 12, 8, 20, 0, 0, 0, time.UTC)
	e.Apply(plugin.Update{Fact: "x", Value: float64(80), Changed: at}, at)
	e.Evaluate(at)
	var calls [][]engine.Exported
	e = engine.New(comp, engine.Deps{StatePath: path, BootID: "b", OnExport: func(es []engine.Exported) {
		calls = append(calls, es)
	}})
	if err := e.Restore(); err != nil {
		t.Fatal(err)
	}
	e.Evaluate(at)
	if got := e.Exports()[0].Value; got != int64(80) {
		t.Fatalf("restored value = %#v, want int 80", got)
	}
	calls = nil
	e.Apply(plugin.Update{Fact: "x", Value: float64(80), Changed: at}, at.Add(time.Second))
	e.Evaluate(at.Add(time.Second))
	for _, c := range calls {
		t.Errorf("OnExport called for the same number: %+v", c)
	}
}
