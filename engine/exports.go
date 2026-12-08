package engine

import (
	"cmp"
	"reflect"
	"time"

	"github.com/PeterSR/whilst/share"
	"github.com/PeterSR/whilst/value"
)

// Exported describes a shared fact or rule. The alias lets applications
// use the share codec without importing the engine and CEL.
type Exported = share.Exported

// Exports returns a snapshot of the configured exports, in config order.
// Call it on the engine goroutine, using Do from other goroutines.
func (e *Engine) Exports() []Exported {
	var out []Exported
	for _, name := range e.comp.Config.Exports {
		if f := e.facts[name]; f != nil {
			out = append(out, exportedFact(f))
		} else if r := e.exportRules[name]; r != nil {
			// Until the rule has been evaluated, and while it waits for a
			// first reading, its state is a guess.
			out = append(out, Exported{
				Name: name, Has: true, Value: r.Matched, Changed: r.Since, Type: "bool",
				Provisional: r.Waiting || (!r.evaluated && r.Def.On == ""),
			})
		}
	}
	return out
}

func exportedFact(f *fact) Exported {
	return Exported{
		Name: f.Def.Name, Has: f.Has, Value: copySharedValue(f.Value, nil),
		Changed: f.Changed, Provisional: f.Provisional,
		Type: cmp.Or(f.Def.Type, "dyn"), Event: f.Def.Event,
	}
}

func (e *Engine) publishExports() {
	if e.deps.OnExport == nil {
		return
	}
	previous := make(map[string]Exported, len(e.lastExports))
	for _, entry := range e.lastExports {
		previous[entry.Name] = entry
	}
	current := e.Exports()
	var changed []Exported
	for _, entry := range current {
		old, ok := previous[entry.Name]
		if !ok || old.Has != entry.Has || !reflect.DeepEqual(old.Value, entry.Value) ||
			!old.Changed.Equal(entry.Changed) || old.Provisional != entry.Provisional ||
			old.Type != entry.Type || old.Event != entry.Event {
			update := entry
			update.Value = copySharedValue(entry.Value, nil)
			changed = append(changed, update)
		}
		delete(previous, entry.Name)
	}
	for _, old := range e.lastExports {
		if _, removed := previous[old.Name]; removed {
			changed = append(changed, Exported{Name: old.Name, Type: old.Type, Event: old.Event})
		}
	}
	e.lastExports = current
	if len(changed) > 0 {
		e.deps.OnExport(changed)
	}
}

// copySharedValue copies the list and map types shared by the engine. A
// leaf conversion is used for imports submitted as plain Go values.
func copySharedValue(v any, leaf func(any) any) any {
	switch x := v.(type) {
	case []any:
		list := make([]any, len(x))
		for i, entry := range x {
			list[i] = copySharedValue(entry, leaf)
		}
		return list
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, entry := range x {
			m[k] = copySharedValue(entry, leaf)
		}
		return m
	default:
		if leaf != nil {
			return leaf(v)
		}
		return v
	}
}

func normalizeImportLeaf(v any) any {
	switch x := v.(type) {
	case time.Time:
		return x.UTC()
	case time.Duration:
		return value.Normalize(x)
	case uint, uint8, uint16, uint32, uint64, uintptr:
		return reflect.ValueOf(x).Uint()
	case int, int8, int16, int32, int64:
		return reflect.ValueOf(x).Int()
	default:
		return value.Normalize(v)
	}
}
