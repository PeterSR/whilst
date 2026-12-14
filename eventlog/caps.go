package eventlog

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// MaxString is the longest string kept, in bytes.
	MaxString = 400
	// MaxEntries is the most entries kept in a list or a map.
	MaxEntries = 16
	// maxDepth bounds the nesting kept in Detail values.
	maxDepth = 4
)

// capString makes s valid UTF-8 and cuts it to MaxString bytes on a rune
// boundary.
func capString(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
	}
	if len(s) <= MaxString {
		return s
	}
	n := MaxString
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// capDetail returns a deep, capped copy of a Detail map: the first
// MaxEntries keys in sorted order, strings capped, lists and maps capped. A
// key whose capped form is already present is skipped, so the first in sorted
// order wins. Typed collections other than []any, []string, map[string]any
// and map[string]string become their fmt.Sprint text.
func capDetail(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	return capMap(m, 0)
}

func capMap(m map[string]any, depth int) map[string]any {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > MaxEntries {
		keys = keys[:MaxEntries]
	}
	out := make(map[string]any, len(keys))
	for _, k := range keys {
		ck := capString(k)
		if _, dup := out[ck]; dup {
			continue
		}
		out[ck] = capValue(m[k], depth+1)
	}
	return out
}

// capValue copies v into a JSON-safe form. Types outside the JSON basics
// become their printed text, and values nested deeper than maxDepth are
// replaced by "...".
func capValue(v any, depth int) any {
	switch x := v.(type) {
	case nil, bool:
		return x
	case string:
		return capString(x)
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return x
	case float32:
		return capFloat(float64(x))
	case float64:
		return capFloat(x)
	case time.Time:
		return capString(x.Format(time.RFC3339Nano))
	case time.Duration:
		return capString(x.String())
	}
	if depth >= maxDepth {
		return "..."
	}
	switch x := v.(type) {
	case []string:
		n := min(len(x), MaxEntries)
		out := make([]any, n)
		for i := range n {
			out[i] = capString(x[i])
		}
		return out
	case []any:
		n := min(len(x), MaxEntries)
		out := make([]any, n)
		for i := range n {
			out[i] = capValue(x[i], depth+1)
		}
		return out
	case map[string]any:
		return capMap(x, depth)
	case map[string]string:
		m := make(map[string]any, len(x))
		for k, s := range x {
			m[k] = s
		}
		return capMap(m, depth)
	}
	return capString(fmt.Sprint(v))
}

func capFloat(f float64) any {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return capString(fmt.Sprint(f))
	}
	return f
}

// CapLevel returns l with its strings and Detail capped as Append caps an
// event, so a Level and the events that rebuild it agree. The Detail is a
// deep copy.
func CapLevel(l Level) Level {
	l.Kind = capString(l.Kind)
	l.Name = capString(l.Name)
	l.ID = capString(l.ID)
	l.State = capString(l.State)
	l.Since = l.Since.Round(0)
	l.Detail = capDetail(l.Detail)
	return l
}
