package engine

import (
	"testing"
	"time"

	"github.com/PeterSR/whilst/plugin"
)

const batchConfig = `
[fact.a]
type = "int"
command = "true"
[fact.b]
type = "int"
command = "true"

[[rule]]
name  = "apart"
while = "a != b"
enter = [{ notify = "apart" }]
`

// emit delivers an update the way a source's emit does.
func emit(h *harness, fact string, v any) {
	h.e.post(func() { h.e.onUpdate(plugin.Update{Fact: fact, Value: v}) })
}

func ran(h *harness) []string {
	var out []string
	h.e.Do(func() { out = append(out, h.actions.ran...) })
	return out
}

// Two values that belong together are evaluated together: a rule never
// sees one without the other, even with a pause between them.
func TestBatchEvaluatesUpdatesTogether(t *testing.T) {
	h := newHarness(t, batchConfig, "")
	stop := runEngine(t, h)
	defer stop()
	emit(h, "a", 0)
	emit(h, "b", 0)
	if got := ran(h); len(got) != 0 {
		t.Fatalf("actions before the batch: %v", got)
	}

	end := h.e.Batch()
	emit(h, "a", 1)
	time.Sleep(50 * time.Millisecond) // the loop would evaluate here without the batch
	emit(h, "b", 1)
	end()
	end() // a second call does nothing
	if got := ran(h); len(got) != 0 {
		t.Fatalf("a rule saw a without b: %v", got)
	}
	var a, b any
	h.e.Do(func() { a, b = h.e.facts["a"].Value, h.e.facts["b"].Value })
	if a != int64(1) || b != int64(1) {
		t.Fatalf("a=%v b=%v after the batch, want 1 and 1", a, b)
	}
}

// A batch that is never ended stops holding back evaluation after a second.
func TestBatchLeftOpenRunsOut(t *testing.T) {
	h := newHarness(t, batchConfig, "")
	stop := runEngine(t, h)
	defer stop()
	emit(h, "a", 0)
	emit(h, "b", 0)
	h.e.Batch() // never ended
	emit(h, "a", 1)
	time.Sleep(200 * time.Millisecond)
	if got := ran(h); len(got) != 0 {
		t.Fatalf("evaluated while the batch was open: %v", got)
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(ran(h)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("still not evaluated two seconds after the batch ran out")
		}
		time.Sleep(20 * time.Millisecond)
	}
	var open int
	h.e.Do(func() { open = len(h.e.batches) })
	if open != 0 {
		t.Fatalf("%d batches still open", open)
	}
}

// After Run returns, Batch and end do not block.
func TestBatchAfterStop(t *testing.T) {
	h := newHarness(t, batchConfig, "")
	stop := runEngine(t, h)
	stop()
	done := make(chan struct{})
	go func() {
		h.e.Batch()()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Batch blocked after Run returned")
	}
}
