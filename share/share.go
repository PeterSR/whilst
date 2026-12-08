// Package share defines the values shared between engines and their JSON
// representation. Applications choose how to transport them.
package share

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/PeterSR/whilst/plugin"
)

// Exported is the snapshot of one exported fact or rule. Value is valid
// when Has is true, including when Value is nil. Changed is zero if the
// engine has no change time. Type is the declared kind (dyn by default).
type Exported struct {
	Name        string
	Has         bool
	Value       any
	Changed     time.Time
	Provisional bool
	Type        string
	Event       bool
}

type record[V any] struct {
	Name        string    `json:"name"`
	Has         *bool     `json:"has"`
	Value       V         `json:"value,omitempty"`
	Changed     time.Time `json:"changed,omitzero"`
	Provisional bool      `json:"provisional,omitempty"`
	Type        string    `json:"type"`
	Event       bool      `json:"event,omitempty"`
}

type tagged[V any] struct {
	Kind string `json:"kind"`
	Data V      `json:"data"`
}

// Encode writes one export as JSON. Each value carries a kind tag, so
// numerically equal ints and doubles stay distinct, including in containers.
// NaN, infinities and unsupported Go types return errors.
func Encode(e Exported) ([]byte, error) {
	r := record[*tagged[any]]{
		Name: e.Name, Has: &e.Has, Changed: e.Changed,
		Provisional: e.Provisional, Type: e.Type, Event: e.Event,
	}
	if e.Has {
		v, err := encodeValue(e.Value, 0)
		if err != nil {
			return nil, err
		}
		r.Value = &v
	}
	return json.Marshal(r)
}

// A bound on nesting also catches Go containers that contain themselves.
const maxDepth = 100

func encodeValue(v any, depth int) (out tagged[any], err error) {
	if depth > maxDepth {
		return out, errors.New("shared value is nested too deeply")
	}
	out.Data = v
	switch x := v.(type) {
	case nil:
		out.Kind = "null"
	case bool:
		out.Kind = "bool"
	case string:
		out.Kind = "string"
	case int64:
		out.Kind = "int"
	case uint64:
		out.Kind = "uint"
	case float64:
		out.Kind = "double"
	case time.Time:
		out.Kind = "timestamp"
	case time.Duration:
		out.Kind, out.Data = "duration", int64(x)
	case []any:
		list := make([]tagged[any], len(x))
		for i, v := range x {
			if list[i], err = encodeValue(v, depth+1); err != nil {
				return out, fmt.Errorf("list index %d: %w", i, err)
			}
		}
		out.Kind, out.Data = "list", list
	case map[string]any:
		m := make(map[string]tagged[any], len(x))
		for k, v := range x {
			entry, err := encodeValue(v, depth+1)
			if err != nil {
				return out, fmt.Errorf("map key %q: %w", k, err)
			}
			m[k] = entry
		}
		out.Kind, out.Data = "map", m
	default:
		return out, fmt.Errorf("unsupported shared value type %T", v)
	}
	return out, nil
}

// Decode reads an export written by Encode.
func Decode(data []byte) (Exported, error) {
	var r record[json.RawMessage]
	if err := json.Unmarshal(data, &r); err != nil {
		return Exported{}, err
	}
	if r.Has == nil {
		return Exported{}, errors.New("shared export is missing its has flag")
	}
	e := Exported{
		Name: r.Name, Has: *r.Has, Changed: r.Changed,
		Provisional: r.Provisional, Type: r.Type, Event: r.Event,
	}
	if e.Has {
		v, err := decodeValue(r.Value, 0)
		if err != nil {
			return Exported{}, fmt.Errorf("export %q: %w", r.Name, err)
		}
		e.Value = v
	}
	return e, nil
}

func decodeValue(data json.RawMessage, depth int) (any, error) {
	if depth > maxDepth {
		return nil, errors.New("shared value is nested too deeply")
	}
	var v tagged[json.RawMessage]
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, err
	}
	if len(v.Data) == 0 || (v.Kind != "null" && string(v.Data) == "null") {
		return nil, fmt.Errorf("missing data for shared value of kind %q", v.Kind)
	}
	switch v.Kind {
	case "null":
		if string(v.Data) != "null" {
			return nil, errors.New("shared null value must have null data")
		}
		return nil, nil
	case "bool":
		return unmarshal[bool](v.Data)
	case "string":
		return unmarshal[string](v.Data)
	case "int":
		return unmarshal[int64](v.Data)
	case "uint":
		return unmarshal[uint64](v.Data)
	case "double":
		return unmarshal[float64](v.Data)
	case "timestamp":
		return unmarshal[time.Time](v.Data)
	case "duration":
		n, err := unmarshal[int64](v.Data)
		return time.Duration(n), err
	case "list":
		raw, err := unmarshal[[]json.RawMessage](v.Data)
		if err != nil {
			return nil, err
		}
		list := make([]any, len(raw))
		for i, entry := range raw {
			if list[i], err = decodeValue(entry, depth+1); err != nil {
				return nil, fmt.Errorf("list index %d: %w", i, err)
			}
		}
		return list, nil
	case "map":
		raw, err := unmarshal[map[string]json.RawMessage](v.Data)
		if err != nil {
			return nil, err
		}
		m := make(map[string]any, len(raw))
		for k, entry := range raw {
			if m[k], err = decodeValue(entry, depth+1); err != nil {
				return nil, fmt.Errorf("map key %q: %w", k, err)
			}
		}
		return m, nil
	default:
		return nil, fmt.Errorf("unknown shared value kind %q", v.Kind)
	}
}

func unmarshal[T any](data json.RawMessage) (T, error) {
	var v T
	err := json.Unmarshal(data, &v)
	return v, err
}

// Update converts an export to an update for a local import fact. The
// application supplies the local name, which may differ from the remote one.
//
// Use it for entries that describe the exporter's current state (what
// Exports and OnExport deliver). For an event fact the update is a snapshot:
// it records the value and change time but does not count an occurrence.
// Occurrences delivered through OnOccurrence go through Occurrence instead.
func Update(fact string, e Exported) plugin.Update {
	if !e.Has && e.Event {
		// An event that has not occurred is a state, not a failure.
		return plugin.Update{Fact: fact, Gone: e.Name + " has not occurred yet"}
	}
	if !e.Has {
		return plugin.Update{Fact: fact, Gone: fmt.Sprintf("export %q has no value", e.Name)}
	}
	return plugin.Update{Fact: fact, Value: e.Value, Changed: e.Changed, Provisional: e.Provisional, Snapshot: e.Event}
}

// Occurrence converts an occurrence of an exported event fact, as delivered
// through OnOccurrence, to an update that counts as one occurrence on the
// importer.
func Occurrence(fact string, e Exported) plugin.Update {
	return plugin.Update{Fact: fact, Value: e.Value, Changed: e.Changed, Provisional: e.Provisional}
}
