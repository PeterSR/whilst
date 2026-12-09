package engine

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PeterSR/whilst/plugin"
)

func recordRules(h *harness) *[]RuleChange {
	var got []RuleChange
	h.e.deps.OnRule = func(c RuleChange) { got = append(got, c) }
	return &got
}

func TestOnRuleFlapWithinOneSecond(t *testing.T) {
	h := newHarness(t, "[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n[[rule]]\nname = \"r\"\nwhile = \"ac\"\n", "")
	got := recordRules(h)
	h.set("ac", false)
	*got = nil
	t0 := h.now
	h.set("ac", true)
	h.advance(300 * time.Millisecond)
	h.set("ac", false)
	if len(*got) != 2 {
		t.Fatalf("changes = %+v", *got)
	}
	on, off := (*got)[0], (*got)[1]
	if on.Name != "r" || !on.Matched || on.Fired || !on.At.Equal(t0) || on.Cause == "" {
		t.Errorf("on = %+v", on)
	}
	if off.Matched || !off.At.Equal(t0.Add(300*time.Millisecond)) {
		t.Errorf("off = %+v", off)
	}
}

func TestOnRuleFiredOncePerOccurrence(t *testing.T) {
	h := newHarness(t, eventConfig, "")
	got := recordRules(h)
	h.apply("docked", true)
	*got = nil
	h.apply("button", "x")
	h.advance(5 * time.Second)
	h.apply("button", "x")
	var fired []RuleChange
	for _, c := range *got {
		if c.Fired {
			if c.Matched {
				t.Errorf("fired change is matched: %+v", c)
			}
			fired = append(fired, c)
		}
	}
	// "press" and "flip" both have on = "button": two runs per occurrence.
	n := map[string]int{}
	for _, c := range fired {
		n[c.Name]++
	}
	if n["press"] != 2 || n["flip"] != 2 || len(fired) != 4 {
		t.Fatalf("fired = %+v", fired)
	}
	if !fired[len(fired)-1].At.Equal(h.now) {
		t.Errorf("At = %v, want %v", fired[len(fired)-1].At, h.now)
	}
}

func TestOnRuleHoldAndLingerEndOnlyWhenRuleEnds(t *testing.T) {
	h := newHarness(t, `
[fact.a]
type = "bool"
command = "true"
[fact.b]
type = "bool"
command = "true"
[[rule]]
name = "r"
while = "a"
hold = "b"
linger = "1m"
`, "")
	h.set("a", false)
	h.set("b", false)
	got := recordRules(h)
	t0 := h.now
	h.set("a", true)
	h.set("b", true)
	h.advance(time.Second)
	h.set("a", false) // held by b
	h.advance(time.Second)
	h.set("b", false) // now lingers
	h.advance(30 * time.Second)
	if len(*got) != 1 || !(*got)[0].Matched || !(*got)[0].At.Equal(t0) {
		t.Fatalf("before the linger ends: %+v", *got)
	}
	h.advance(31 * time.Second)
	if len(*got) != 2 || (*got)[1].Matched || (*got)[1].At != h.now {
		t.Fatalf("after the linger ends: %+v", *got)
	}
	if (*got)[1].Cause == "" {
		t.Error("no cause for the end of the linger")
	}
}

func TestOnRuleReloadRemoval(t *testing.T) {
	h := newHarness(t, "[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n[[rule]]\nname = \"r\"\nwhile = \"ac\"\n", "")
	got := recordRules(h)
	h.set("ac", true)
	*got = nil
	cfg, err := parseConfig("[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n")
	if err != nil {
		t.Fatal(err)
	}
	comp, err := Compile(cfg, []plugin.Output{h.locker})
	if err != nil {
		t.Fatal(err)
	}
	h.e.Reload(comp)
	h.eval()
	if len(*got) != 1 || (*got)[0].Name != "r" || (*got)[0].Matched || (*got)[0].Cause == "" {
		t.Fatalf("changes = %+v", *got)
	}
}

func TestOnRuleNoCallbackOnNoOpReload(t *testing.T) {
	src := "[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n[[rule]]\nname = \"r\"\nwhile = \"ac\"\n"
	h := newHarness(t, src, "")
	got := recordRules(h)
	h.set("ac", true)
	*got = nil
	cfg, err := parseConfig(src)
	if err != nil {
		t.Fatal(err)
	}
	comp, err := Compile(cfg, []plugin.Output{h.locker})
	if err != nil {
		t.Fatal(err)
	}
	h.e.Reload(comp)
	h.advance(time.Second)
	if len(*got) != 0 {
		t.Fatalf("changes = %+v", *got)
	}
}

func TestOnRuleEnsure(t *testing.T) {
	h := newHarness(t, sleepConfig, "")
	got := recordRules(h)
	id, err := h.e.Ensure(TempSpec{Outputs: map[string]any{"inhibit": []any{"sleep"}}}, "")
	if err != nil {
		t.Fatal(err)
	}
	h.eval()
	if len(*got) == 0 || !(*got)[0].Matched || (*got)[0].Name != "ensure:"+id {
		t.Fatalf("after ensure: %+v", *got)
	}
	*got = nil
	h.e.Release(id)
	h.eval()
	if len(*got) != 1 || (*got)[0].Matched || (*got)[0].Name != "ensure:"+id {
		t.Fatalf("after release: %+v", *got)
	}
}

func TestStatusContextStuckEngine(t *testing.T) {
	h := newHarness(t, "[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n", "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.e.Run(ctx) }()
	if _, err := h.e.StatusContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := runtime.NumGoroutine()
	block, started := make(chan struct{}), make(chan struct{})
	go h.e.Do(func() { close(started); <-block })
	<-started
	for range 20 {
		c, cc := context.WithTimeout(context.Background(), 20*time.Millisecond)
		_, err := h.e.StatusContext(c)
		cc()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want deadline exceeded", err)
		}
	}
	close(block)
	st, err := h.e.StatusContext(context.Background())
	if err != nil || len(st.Facts) != 1 {
		t.Fatalf("after unblocking: %v %+v", err, st)
	}
	ran := false
	if !h.e.Do(func() { ran = true }) || !ran {
		t.Fatal("Do does not work after unblocking")
	}
	time.Sleep(50 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("goroutines: %d before, %d after", before, after)
	}
	cancel()
	<-done
	if _, err := h.e.StatusContext(context.Background()); !errors.Is(err, ErrStopped) {
		t.Fatalf("after stop: %v", err)
	}
}

// A context that ends while fn runs does not turn a completed call into an
// error.
func TestDoContextReturnsNilWhenFnCancels(t *testing.T) {
	h := newHarness(t, "[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n", "")
	ctx, stop := context.WithCancel(context.Background())
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.e.Run(runCtx) }()
	defer func() { cancel(); <-done }()
	for range 50 {
		c, cancelCall := context.WithCancel(ctx)
		ran := false
		err := h.e.DoContext(c, func() { ran = true; cancelCall() })
		if err != nil || !ran {
			t.Fatalf("err = %v, ran = %v", err, ran)
		}
	}
	stop()
}

func TestDoContextAbandonedNeverRuns(t *testing.T) {
	h := newHarness(t, "[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n", "")
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.e.Run(runCtx) }()
	defer func() { cancel(); <-done }()
	block, blocked := make(chan struct{}), make(chan struct{})
	go h.e.Do(func() { close(blocked); <-block })
	<-blocked
	var ran atomic.Int32
	for range 20 {
		c, stop := context.WithTimeout(context.Background(), 5*time.Millisecond)
		if err := h.e.DoContext(c, func() { ran.Add(1) }); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
		stop()
	}
	close(block)
	if err := h.e.DoContext(context.Background(), func() {}); err != nil {
		t.Fatal(err)
	}
	if n := ran.Load(); n != 0 {
		t.Fatalf("%d abandoned calls ran", n)
	}
}
