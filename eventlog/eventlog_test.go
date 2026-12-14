package eventlog

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// fakeClock is a settable clock for a Log.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

var t0 = time.UnixMilli(1_700_000_000_000)

// newLog makes a log of the given size whose clock starts at t0.
func newLog(size int) (*Log, *fakeClock) {
	c := &fakeClock{t: t0}
	l := New(size)
	l.now = c.now
	l.start = t0
	l.tmax = t0
	return l, c
}

// fill appends n events of kind k with names n1..nn, one second apart.
func fill(l *Log, c *fakeClock, n int, kind string) {
	for i := 1; i <= n; i++ {
		c.set(c.now().Add(time.Second))
		l.Append(Event{Kind: kind, Name: fmt.Sprintf("n%d", i), At: c.now()})
	}
}

func seqs(r Reply) []uint64 {
	out := []uint64{}
	for _, e := range r.Events {
		out = append(out, e.Seq)
	}
	return out
}

func eqSeqs(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestEventsRules(t *testing.T) {
	// A ring of 5 holding Seq 6..10 after 10 appends, one second apart:
	// event s has Time t0+s seconds.
	type tc struct {
		name   string
		total  int // events appended
		since  func(run string) string
		sel    []Selector
		limit  int
		seqs   []uint64
		next   uint64
		gap    bool
		more   bool
		errSub string
	}
	cur := func(seq uint64) func(string) string {
		return func(run string) string { return Cursor{run, seq}.String() }
	}
	lit := func(s string) func(string) string { return func(string) string { return s } }
	ms := func(sec int) func(string) string {
		return func(string) string { return fmt.Sprintf("@%d", t0.Add(time.Duration(sec)*time.Second).UnixMilli()) }
	}
	name := func(n string) []Selector { return []Selector{{Name: &n}} }

	tests := []tc{
		{name: "empty ring, empty since", total: 0, since: lit(""), seqs: []uint64{}, next: 0},
		{name: "empty ring, cursor 0", total: 0, since: cur(0), seqs: []uint64{}, next: 0},
		{name: "empty ring, other run", total: 0, since: lit("zzz:5"), seqs: []uint64{}, next: 0, gap: true},
		{name: "empty ring, cursor past newest", total: 0, since: cur(1), errSub: "past the newest"},
		{name: "empty ring, @time before start", total: 0, since: lit("@1"), seqs: []uint64{}, next: 0, gap: true},
		{name: "empty ring, @time after start", total: 0, since: ms(5), seqs: []uint64{}, next: 0},
		{name: "all kept, empty since", total: 3, since: lit(""), seqs: []uint64{1, 2, 3}, next: 3},
		{name: "same run, middle cursor", total: 3, since: cur(1), seqs: []uint64{2, 3}, next: 3},
		{name: "same run, at newest: nothing examined keeps since", total: 3, since: cur(3), seqs: []uint64{}, next: 3},
		{name: "same run, past newest", total: 3, since: cur(4), errSub: "past the newest"},
		{name: "same run, cursor 0 with nothing dropped", total: 3, since: cur(0), seqs: []uint64{1, 2, 3}, next: 3},
		{name: "overflow, empty since is a gap", total: 10, since: lit(""), seqs: []uint64{6, 7, 8, 9, 10}, next: 10, gap: true},
		{name: "overflow, exactly oldest-1 is no gap", total: 10, since: cur(5), seqs: []uint64{6, 7, 8, 9, 10}, next: 10},
		{name: "overflow, older than oldest-1 is a gap", total: 10, since: cur(4), seqs: []uint64{6, 7, 8, 9, 10}, next: 10, gap: true},
		{name: "overflow, cursor 0 is a gap", total: 10, since: cur(0), seqs: []uint64{6, 7, 8, 9, 10}, next: 10, gap: true},
		{name: "overflow, inside the ring", total: 10, since: cur(8), seqs: []uint64{9, 10}, next: 10},
		{name: "other run", total: 3, since: lit("other:2"), seqs: []uint64{1, 2, 3}, next: 3, gap: true},
		{name: "run with colons uses last colon", total: 3, since: lit("a:b:2"), seqs: []uint64{1, 2, 3}, next: 3, gap: true},
		{name: "filter examines non-matches", total: 3, since: lit(""), sel: name("n2"), seqs: []uint64{2}, next: 3},
		{name: "filter matches nothing advances next", total: 3, since: cur(1), sel: name("none"), seqs: []uint64{}, next: 3},
		{name: "filter nothing examined keeps since", total: 3, since: cur(3), sel: name("n1"), seqs: []uint64{}, next: 3},
		{name: "limit truncation", total: 5, since: lit(""), limit: 2, seqs: []uint64{1, 2}, next: 2, more: true},
		{name: "limit exactly reaches the end", total: 2, since: lit(""), limit: 2, seqs: []uint64{1, 2}, next: 2},
		{name: "limit with trailing non-matches is not more", total: 4, since: lit(""),
			sel: []Selector{{Name: ptr("n1")}, {Name: ptr("n2")}}, limit: 2, seqs: []uint64{1, 2}, next: 4},
		{name: "limit cut, next stops at the last returned", total: 5, since: lit(""),
			sel: []Selector{{Name: ptr("n1")}, {Name: ptr("n3")}, {Name: ptr("n5")}}, limit: 2, seqs: []uint64{1, 3}, next: 4, more: true},
		{name: "time: all before", total: 3, since: ms(0), seqs: []uint64{1, 2, 3}, next: 3},
		{name: "time: skipped events are examined", total: 3, since: ms(2), seqs: []uint64{3}, next: 3},
		{name: "time: equal is not after", total: 3, since: ms(3), seqs: []uint64{}, next: 3},
		{name: "time: after all, next advances", total: 3, since: ms(100), seqs: []uint64{}, next: 3},
		{name: "time: before run start is a gap", total: 3, since: lit("@1000"), seqs: []uint64{1, 2, 3}, next: 3, gap: true},
		{name: "time: after run start, ring complete", total: 3, since: ms(1), seqs: []uint64{2, 3}, next: 3},
		{name: "time: ring dropped, oldest newer than time", total: 10, since: ms(2), seqs: []uint64{6, 7, 8, 9, 10}, next: 10, gap: true},
		{name: "time: ring dropped, time inside ring", total: 10, since: ms(7), seqs: []uint64{8, 9, 10}, next: 10},
		{name: "time: ring dropped, time equal to oldest", total: 10, since: ms(6), seqs: []uint64{7, 8, 9, 10}, next: 10},
		{name: "time with limit", total: 10, since: ms(6), limit: 1, seqs: []uint64{7}, next: 7, more: true},
		{name: "limit 0 means default", total: 3, since: lit(""), limit: 0, seqs: []uint64{1, 2, 3}, next: 3},
		{name: "bad since garbage", total: 1, since: lit("garbage"), errSub: "RUN:SEQ"},
		{name: "bad since negative", total: 1, since: lit("x:-1"), errSub: "not a number"},
		{name: "bad since empty seq", total: 1, since: lit("RUN:"), errSub: "not a number"},
		{name: "bad since empty run", total: 1, since: lit(":3"), errSub: "empty run"},
		{name: "bad since overflow", total: 1, since: lit("x:99999999999999999999"), errSub: "out of range"},
		{name: "bad since plus", total: 1, since: lit("x:+1"), errSub: "not a number"},
		{name: "bad since @ alone", total: 1, since: lit("@"), errSub: "Unix"},
		{name: "bad since @ garbage", total: 1, since: lit("@abc"), errSub: "Unix"},
		{name: "bad since @ negative", total: 1, since: lit("@-5"), errSub: "Unix"},
		{name: "bad since @ overflow", total: 1, since: lit("@99999999999999999999"), errSub: "out of range"},
		{name: "bad since @ max int64 is fine", total: 1, since: lit("@9223372036854775807"), seqs: []uint64{}, next: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, c := newLog(5)
			fill(l, c, tt.total, "rule.match")
			r, err := l.Events(tt.since(l.Run()), tt.sel, tt.limit)
			if tt.errSub != "" {
				if err == nil || !strings.Contains(err.Error(), tt.errSub) {
					t.Fatalf("err = %v, want containing %q", err, tt.errSub)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !eqSeqs(seqs(r), tt.seqs) {
				t.Errorf("seqs = %v, want %v", seqs(r), tt.seqs)
			}
			if want := (Cursor{l.Run(), tt.next}).String(); r.Next != want {
				t.Errorf("next = %s, want %s", r.Next, want)
			}
			if r.Gap != tt.gap {
				t.Errorf("gap = %v, want %v", r.Gap, tt.gap)
			}
			if r.More != tt.more {
				t.Errorf("more = %v, want %v", r.More, tt.more)
			}
			if r.Run != l.Run() || r.Events == nil {
				t.Errorf("run = %q, events nil = %v", r.Run, r.Events == nil)
			}
		})
	}
}

func ptr(s string) *string { return &s }

func TestClampKeepsAt(t *testing.T) {
	l, c := newLog(10)
	c.set(t0.Add(10 * time.Second))
	a := l.Append(Event{Kind: "k", At: c.now()})
	// The wall clock steps back by an hour.
	c.set(t0.Add(-time.Hour))
	at := c.now()
	b := l.Append(Event{Kind: "k", At: at})
	c.set(t0.Add(20 * time.Second))
	d := l.Append(Event{Kind: "k", At: c.now()})
	if !b.Time.Equal(a.Time) {
		t.Errorf("clamped time = %v, want %v", b.Time, a.Time)
	}
	if !b.At.Equal(at) {
		t.Errorf("at = %v, want it kept as %v", b.At, at)
	}
	if !d.Time.Equal(t0.Add(20 * time.Second)) {
		t.Errorf("time after recovery = %v", d.Time)
	}
	// A time filter sees the clamped time, so the log stays ordered.
	r, err := l.Events(fmt.Sprintf("@%d", t0.Add(15*time.Second).UnixMilli()), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !eqSeqs(seqs(r), []uint64{3}) {
		t.Errorf("seqs = %v", seqs(r))
	}
}

func TestAppendStamps(t *testing.T) {
	l, _ := newLog(3)
	if got := l.Cursor(); got != (Cursor{l.Run(), 0}) {
		t.Errorf("empty cursor = %v", got)
	}
	d := map[string]any{"a": 1}
	e := l.Append(Event{Run: "evil", Seq: 99, Time: time.Unix(1, 0), Kind: "k", Detail: d})
	if e.Run != l.Run() || e.Seq != 1 || !e.Time.Equal(t0) {
		t.Errorf("stamps: %+v", e)
	}
	d["a"] = 2
	r, _ := l.Events("", nil, 0)
	if r.Events[0].Detail["a"] != 1 {
		t.Error("detail not copied")
	}
	if l.Cursor() != (Cursor{l.Run(), 1}) {
		t.Errorf("cursor = %v", l.Cursor())
	}
	if len(l.Run()) != 16 || New(0).Run() == New(0).Run() {
		t.Error("run should be random hex")
	}
	if len(New(-1).buf) != DefaultSize {
		t.Error("default size")
	}
}

func TestCaps(t *testing.T) {
	l, _ := newLog(3)
	// 3-byte runes: 400 is not a multiple of 3, so the cut backs up to 399.
	long := strings.Repeat("\u20ac", 300)
	// 4-byte runes after one ASCII byte: the byte 400 is inside a rune.
	four := "a" + strings.Repeat("\U0001F600", 200)
	bad := "ok\xff\xfe" + strings.Repeat("x", 1000)
	big := map[string]any{}
	for i := 0; i < 40; i++ {
		big[fmt.Sprintf("k%02d", i)] = i
	}
	list := make([]any, 100)
	for i := range list {
		list[i] = long
	}
	deep := any("leaf")
	for i := 0; i < 10; i++ {
		deep = []any{deep}
	}
	e := l.Append(Event{
		Kind: long, Name: four, ID: bad, State: strings.Repeat("s", 5000), Prev: long, Cause: four,
		Detail: map[string]any{
			"str":  long,
			"list": list,
			"strs": make([]string, 50),
			"map":  big,
			"deep": deep,
			"nan":  math.NaN(),
			"inf":  float32(math.Inf(1)),
			"dur":  time.Second,
			"chan": make(chan int),
			long:   1,
		},
	})
	for _, s := range []string{e.Kind, e.Name, e.ID, e.State, e.Prev, e.Cause, e.Detail["str"].(string)} {
		if len(s) > MaxString || !utf8.ValidString(s) {
			t.Errorf("bad string len=%d valid=%v", len(s), utf8.ValidString(s))
		}
	}
	if len(e.Kind) != 399 {
		t.Errorf("kind len = %d, want 399", len(e.Kind))
	}
	if len(e.Name) != 397 { // 1 + 99*4
		t.Errorf("name len = %d, want 397", len(e.Name))
	}
	if len(e.State) != 400 {
		t.Errorf("state len = %d", len(e.State))
	}
	if !strings.HasPrefix(e.ID, "ok") {
		t.Errorf("id = %q", e.ID)
	}
	if n := len(e.Detail["list"].([]any)); n != MaxEntries {
		t.Errorf("list = %d", n)
	}
	if n := len(e.Detail["strs"].([]any)); n != MaxEntries {
		t.Errorf("strs = %d", n)
	}
	if n := len(e.Detail["map"].(map[string]any)); n != MaxEntries {
		t.Errorf("map = %d", n)
	}
	if _, ok := e.Detail["map"].(map[string]any)["k15"]; !ok {
		t.Error("first 16 sorted keys should be kept")
	}
	if len(e.Detail) != 10 {
		t.Errorf("detail = %d", len(e.Detail))
	}
	if _, err := json.Marshal(e); err != nil {
		t.Errorf("event does not marshal: %v", err)
	}
	if !strings.Contains(fmt.Sprint(e.Detail["deep"]), "...") {
		t.Errorf("deep = %v", e.Detail["deep"])
	}

	// A detail map over the cap keeps 16 keys.
	many := map[string]any{}
	for i := 0; i < 100; i++ {
		many[fmt.Sprintf("k%03d", i)] = true
	}
	e = l.Append(Event{Kind: "k", Detail: many})
	if len(e.Detail) != MaxEntries {
		t.Errorf("detail = %d", len(e.Detail))
	}
}

func TestEventJSON(t *testing.T) {
	l, _ := newLog(3)
	l.Append(Event{Kind: "rule.match", Name: "r", State: "matched", At: t0})
	r, _ := l.Events("", nil, 0)
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"run", "events", "next", "gap", "more"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing %q in %s", k, b)
		}
	}
	ev := m["events"].([]any)[0].(map[string]any)
	for _, k := range []string{"run", "seq", "time", "at", "kind", "name", "state"} {
		if _, ok := ev[k]; !ok {
			t.Errorf("missing event %q in %s", k, b)
		}
	}
	empty, _ := newLog(3)
	r, _ = empty.Events("", nil, 0)
	b, _ = json.Marshal(r)
	if !strings.Contains(string(b), `"events":[]`) {
		t.Errorf("empty events should be []: %s", b)
	}
}

func TestEventsInvalidSelector(t *testing.T) {
	l, _ := newLog(3)
	if _, err := l.Events("", make([]Selector, MaxSelectors+1), 0); err == nil {
		t.Error("want an error for too many selectors")
	}
	if _, err := l.Events("", make([]Selector, MaxSelectors), 0); err != nil {
		t.Errorf("MaxSelectors selectors: %v", err)
	}
	if _, err := l.Events("", []Selector{{Kind: "[a"}}, 0); err == nil {
		t.Error("want an error for a bad glob")
	}
	if _, err := l.Events("", []Selector{{Kind: "rule.fired", State: ptr("x")}}, 0); err == nil {
		t.Error("want an error for a state on an edge kind")
	}
}

func TestSelectorMatching(t *testing.T) {
	l, _ := newLog(10)
	l.Append(Event{Kind: "rule.match", Name: "a", State: "matched"})
	l.Append(Event{Kind: "rule.phase", Name: "a", State: "holding"})
	l.Append(Event{Kind: "machine.moved", Name: "trip", State: "home", Prev: "away"})
	l.Append(Event{Kind: "rule.fired", Name: "a"})
	l.Append(Event{Kind: "output.held", Name: "inhibit:sleep", State: "held"})
	l.Append(Event{Kind: "temp.added", Name: "ensure:x", ID: "7"})
	tests := []struct {
		sel  string
		want []uint64
	}{
		{"rule.*", []uint64{1, 2, 4}},
		{"rule.match", []uint64{1}},
		{"rule.match:a", []uint64{1}},
		{"rule.match:b", nil},
		{"rule.match:a=matched", []uint64{1}},
		{"rule.match:a=unmatched", nil},
		{"*:a", []uint64{1, 2, 4}},
		{"*", []uint64{1, 2, 3, 4, 5, 6}},
		{"*=holding", []uint64{2}},
		{"machine.moved:trip=home", []uint64{3}},
		{"machine.moved=home", []uint64{3}},
		{"output.held:inhibit:sleep=held", []uint64{5}},
		{"temp.*:ensure:x", []uint64{6}},
		{"?????.???", nil},
		{"rule.[mp]*", []uint64{1, 2}},
	}
	for _, tt := range tests {
		s, err := ParseSelector(tt.sel)
		if err != nil {
			t.Errorf("%s: %v", tt.sel, err)
			continue
		}
		r, err := l.Events("", []Selector{s}, 0)
		if err != nil {
			t.Errorf("%s: %v", tt.sel, err)
			continue
		}
		if !eqSeqs(seqs(r), append([]uint64{}, tt.want...)) {
			t.Errorf("%s: seqs = %v, want %v", tt.sel, seqs(r), tt.want)
		}
	}
	// ORed selectors.
	a, _ := ParseSelector("rule.match")
	b, _ := ParseSelector("rule.fired")
	r, _ := l.Events("", []Selector{a, b}, 0)
	if !eqSeqs(seqs(r), []uint64{1, 4}) {
		t.Errorf("or: %v", seqs(r))
	}
}

func TestConcurrent(t *testing.T) {
	l := New(50)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 5000; i++ {
			l.Append(Event{Kind: "rule.match", Name: "r", Detail: map[string]any{"i": i}})
		}
	}()
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			since := ""
			var prev uint64
			for i := 0; i < 2000; i++ {
				r, err := l.Events(since, nil, 7)
				if err != nil {
					t.Error(err)
					return
				}
				for _, e := range r.Events {
					if e.Seq <= prev && !r.Gap {
						t.Errorf("seq %d after %d", e.Seq, prev)
						return
					}
					prev = e.Seq
				}
				since = r.Next
				l.Cursor()
			}
		}()
	}
	wg.Wait()
	if c := l.Cursor(); c.Seq != 5000 {
		t.Errorf("cursor = %v", c)
	}
}

func TestTimeClampStartsAtRunStart(t *testing.T) {
	l, c := newLog(5)
	raw := t0.Add(-10 * time.Second)
	c.set(raw)
	e := l.Append(Event{Kind: "k"})
	if e.Time.Before(t0) {
		t.Fatalf("Time %v is before the run start %v", e.Time, t0)
	}
	r, err := l.Events(fmt.Sprintf("@%d", raw.Add(5*time.Second).UnixMilli()), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The run started after that time, so a gap is right; the clamped event
	// is still after it and must be returned.
	if !r.Gap {
		t.Error("@UNIXMS before the run start should report a gap")
	}
	if len(r.Events) != 1 {
		t.Errorf("events = %d, want 1", len(r.Events))
	}
}

func TestCapDetailKeyCollision(t *testing.T) {
	long := strings.Repeat("k", MaxString)
	d := map[string]any{long + "d": 4, long + "a": 1, long + "c": 3, long + "b": 2}
	got := capDetail(d)
	if len(got) != 1 || got[long] != 1 {
		t.Errorf("got %v, want one key with the first in sorted order", got)
	}
}

func TestCapLevel(t *testing.T) {
	long := strings.Repeat("é", 400)
	src := map[string]any{"s": long}
	for i := 0; i < 40; i++ {
		src[fmt.Sprintf("k%02d", i)] = i
	}
	in := Level{Kind: "fact.value", Name: long, ID: long, State: long, Detail: src}
	out := CapLevel(in)
	for _, s := range []string{out.Name, out.ID, out.State} {
		if len(s) > MaxString || !utf8.ValidString(s) {
			t.Errorf("not capped: %d bytes", len(s))
		}
	}
	if len(out.Detail) != MaxEntries {
		t.Errorf("detail has %d keys, want %d", len(out.Detail), MaxEntries)
	}
	if got, ok := out.Detail["s"].(string); ok && len(got) > MaxString {
		t.Errorf("detail string %d bytes", len(got))
	}
	// The same cap as an event gets.
	l := New(4)
	ev := l.Append(Event{Kind: "fact.value", Name: long, State: long, Detail: src})
	if ev.Name != out.Name || ev.State != out.State || !reflect.DeepEqual(ev.Detail, out.Detail) {
		t.Errorf("level and event caps differ")
	}
	// A deep copy: the input is untouched.
	if len(in.Detail) != 41 {
		t.Errorf("input modified")
	}
	if CapLevel(Level{}).Detail != nil {
		t.Errorf("nil detail became non-nil")
	}
}
