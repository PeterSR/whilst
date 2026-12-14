package eventlog

import (
	"strings"
	"testing"
)

func TestParseCursor(t *testing.T) {
	good := []struct {
		in  string
		out Cursor
	}{
		{"abc:0", Cursor{"abc", 0}},
		{"abc:12", Cursor{"abc", 12}},
		{"a:b:3", Cursor{"a:b", 3}},
		{"x:18446744073709551615", Cursor{"x", 18446744073709551615}},
		{"x:007", Cursor{"x", 7}},
	}
	for _, tt := range good {
		c, err := ParseCursor(tt.in)
		if err != nil || c != tt.out {
			t.Errorf("%q = %v, %v", tt.in, c, err)
		}
	}
	if s := (Cursor{"r", 5}).String(); s != "r:5" {
		t.Errorf("String = %q", s)
	}
	bad := []string{"", ":", "abc", "abc:", ":1", "x:-1", "x:+1", "x:1 ", "x: 1", "x:1.5", "x:0x10",
		"x:18446744073709551616", "x:99999999999999999999999", "x:\u0663", "x:1\x00",
		"@5", strings.Repeat("a", 300) + ":1"}
	for _, in := range bad {
		if c, err := ParseCursor(in); err == nil {
			t.Errorf("%q parsed as %v", in, c)
		}
	}
}

func TestParseSelector(t *testing.T) {
	type want struct {
		kind  string
		name  *string
		state *string
	}
	ok := []struct {
		in string
		w  want
	}{
		{"rule.match", want{"rule.match", nil, nil}},
		{"rule.*", want{"rule.*", nil, nil}},
		{"*", want{"*", nil, nil}},
		{"rule.match:home-on-mains=matched", want{"rule.match", ptr("home-on-mains"), ptr("matched")}},
		{"rule.match=matched", want{"rule.match", nil, ptr("matched")}},
		{"output.held:inhibit:sleep=held", want{"output.held", ptr("inhibit:sleep"), ptr("held")}},
		{"output.held:units:system:foo.service", want{"output.held", ptr("units:system:foo.service"), nil}},
		{"output.health:units:system:foo.service=ok", want{"output.health", ptr("units:system:foo.service"), ptr("ok")}},
		{"fact.value:env=A=b", want{"fact.value", ptr("env"), ptr("A=b")}},
		{"fact.value:env==", want{"fact.value", ptr("env"), ptr("=")}},
		{"fact.value:env=a:b", want{"fact.value", ptr("env"), ptr("a:b")}},
		{"fact.value:env=", want{"fact.value", ptr("env"), ptr("")}},
		{"machine.moved:trip=home", want{"machine.moved", ptr("trip"), ptr("home")}},
		{"machine.moved=home", want{"machine.moved", nil, ptr("home")}},
		{"*=x", want{"*", nil, ptr("x")}},
		{"rule.[mp]*:a b=c d", want{"rule.[mp]*", ptr("a b"), ptr("c d")}},
		{"temp.added:ensure:x", want{"temp.added", ptr("ensure:x"), nil}},
		{"rule.fired:r", want{"rule.fired", ptr("r"), nil}},
	}
	eq := func(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
	for _, tt := range ok {
		s, err := ParseSelector(tt.in)
		if err != nil {
			t.Errorf("%q: %v", tt.in, err)
			continue
		}
		if s.Kind != tt.w.kind || !eq(s.Name, tt.w.name) || !eq(s.State, tt.w.state) {
			t.Errorf("%q = %+v", tt.in, s)
		}
	}
	bad := []string{
		"", ":", "=", ":name", "=state", ":a=b",
		"rule.match:", "rule.match:=matched",
		"rule.fired=x", "rule.fired:r=x", "temp.*=x", "engine.started=ok", "event.occurred:e=1",
		"[", "rule.[", "rule.match\\", "[a:b",
		strings.Repeat("a", 5000),
	}
	for _, in := range bad {
		if s, err := ParseSelector(in); err == nil {
			t.Errorf("%q parsed as %+v", in, s)
		}
	}
}

func TestParseSelectorsJSON(t *testing.T) {
	for _, in := range []string{"", "  ", "null", "[]", " [ ] "} {
		s, err := ParseSelectorsJSON(in)
		if err != nil || len(s) != 0 {
			t.Errorf("%q = %v, %v", in, s, err)
		}
	}
	s, err := ParseSelectorsJSON(`[{"kind":"rule.match","name":"a=b","state":"x"},{"name":"n"},{},{"kind":"fact.value","state":""}]`)
	if err != nil || len(s) != 4 {
		t.Fatalf("%v %v", s, err)
	}
	if *s[0].Name != "a=b" || *s[0].State != "x" || s[1].Kind != "" || *s[1].Name != "n" ||
		s[2].Name != nil || s[3].State == nil || *s[3].State != "" {
		t.Errorf("%+v", s)
	}
	bad := []string{
		`{}`, `"x"`, `[1]`, `[null]x`, `[{"kind":"rule.fired","state":"x"}]`, `[{"kind":"["}]`,
		`[{"name":""}]`, `[{"bogus":1}]`, `[{"kind":5}]`, `[{}] []`, `[{}`, `garbage`,
		`[{"kind":"` + strings.Repeat("a", 5000) + `"}]`,
		"[" + strings.Repeat("{},", 64) + "{}]",
		`[null]`, `[{}, null]`,
	}
	for _, in := range bad {
		if s, err := ParseSelectorsJSON(in); err == nil {
			t.Errorf("%q parsed as %+v", in, s)
		}
	}
	if _, err := ParseSelectorsJSON("[" + strings.Repeat("{},", 63) + "{}]"); err != nil {
		t.Errorf("64 selectors: %v", err)
	}
}

func TestMatchesLevel(t *testing.T) {
	lv := Level{Kind: "rule.match", Name: "a", ID: "a#3", State: "matched"}
	tests := []struct {
		sel  Selector
		want bool
	}{
		{Selector{}, true},
		{Selector{Kind: "rule.*"}, true},
		{Selector{Kind: "rule.match", Name: ptr("a"), State: ptr("matched")}, true},
		{Selector{Name: ptr("a#3")}, false},
		{Selector{Kind: "fact.*"}, false},
		{Selector{Name: ptr("b")}, false},
		{Selector{State: ptr("unmatched")}, false},
	}
	for i, tt := range tests {
		if got := tt.sel.MatchesLevel(lv); got != tt.want {
			t.Errorf("%d: %+v = %v, want %v", i, tt.sel, got, tt.want)
		}
	}
}

func TestKindLists(t *testing.T) {
	seen := map[string]bool{}
	for _, k := range append(append([]string{}, LevelKinds...), EdgeKinds...) {
		if seen[k] {
			t.Errorf("duplicate kind %s", k)
		}
		seen[k] = true
	}
	if len(LevelKinds) != 11 || len(EdgeKinds) != 9 {
		t.Errorf("kinds: %d levels, %d edges", len(LevelKinds), len(EdgeKinds))
	}
}

func TestSelectorRemovalEvents(t *testing.T) {
	removal := Event{Kind: "fact.value", Name: "mode", Prev: "a", State: "removed", Detail: map[string]any{"removed": true}}
	real := Event{Kind: "fact.value", Name: "mode", Prev: "a", State: "removed"}
	tests := []struct {
		sel         Selector
		removal, ok bool
	}{
		{Selector{Kind: "fact.value"}, true, true},
		{Selector{Kind: "fact.value", Name: ptr("mode")}, true, true},
		{Selector{Kind: "fact.value", Name: ptr("mode"), State: ptr("removed")}, false, true},
		{Selector{Kind: "fact.value", State: ptr("a")}, false, false},
		{Selector{Kind: "fact.value", State: ptr("")}, false, false},
	}
	for i, tt := range tests {
		if got := tt.sel.Matches(removal); got != tt.removal {
			t.Errorf("%d: removal event: %+v = %v, want %v", i, tt.sel, got, tt.removal)
		}
		if got := tt.sel.Matches(real); got != tt.ok {
			t.Errorf("%d: value event: %+v = %v, want %v", i, tt.sel, got, tt.ok)
		}
	}
}
