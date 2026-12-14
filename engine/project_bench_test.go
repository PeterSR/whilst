package engine

import (
	"fmt"
	"strings"
	"testing"
)

// BenchmarkProject measures one projection of a large config: 350 facts and
// 300 rules, about 2100 tracks.
func BenchmarkProject(b *testing.B) {
	var src strings.Builder
	for i := range 350 {
		fmt.Fprintf(&src, "[fact.f%03d]\ntype = \"bool\"\ncommand = \"true\"\n", i)
	}
	for i := range 300 {
		fmt.Fprintf(&src, "[[rule]]\nname = \"r%03d\"\nwhile = \"f%03d\"\ninhibit = [\"idle\"]\n", i, i)
	}
	h := newHarness(b, src.String(), "")
	for i := range 150 {
		h.set(fmt.Sprintf("f%03d", i), i%2 == 0)
	}
	var buf []level
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		buf = h.e.build(buf)
	}
	b.StopTimer()
	if len(buf) < 1500 {
		b.Fatalf("%d tracks", len(buf))
	}
}
