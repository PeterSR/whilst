package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/plugin"
)

func (h *harness) cause(rule string) string {
	h.t.Helper()
	for _, r := range h.e.allRules() {
		if r.Def.Name == rule {
			return causeText(r.Cause)
		}
	}
	h.t.Fatalf("no rule %s", rule)
	return ""
}

func TestCauses(t *testing.T) {
	h := newHarness(t, lingerConfig, "")
	h.set("ac", true)
	if got := h.cause("on-mains"); got != "ac read: true" {
		t.Fatalf("first reading: %q", got)
	}
	h.advance(time.Hour)
	h.set("ac", false)
	if got := h.cause("on-mains"); got != "ac: true -> false" {
		t.Fatalf("unplugged: %q", got)
	}
	if got := h.cause("just-unplugged"); got != "ac: true -> false" {
		t.Fatalf("just-unplugged: %q", got)
	}
	// 30 minutes later the since() threshold passes; the rule lingers,
	// and when the linger ends its cause is the threshold plus the linger.
	h.advance(30*time.Minute + time.Millisecond)
	h.advance(time.Minute)
	if h.matched("just-unplugged") {
		t.Fatal("still matching")
	}
	if got := h.cause("just-unplugged"); got != "since('ac') passed 30m0s; linger of 1m0s ended" {
		t.Fatalf("after linger: %q", got)
	}
}

// A rule reading an expr fact gets the change of the fact underneath, and a
// change made by a set action names the rule.
func TestCausesThroughExprAndSet(t *testing.T) {
	h := newHarness(t, `
[fact.ssid]
type = "string"
command = "true"
[fact.home]
expr = "ssid == 'h'"
[fact.mode]
state = ["out", "in"]

[[rule]]
name  = "arrive"
while = "home"
enter = [{ set = { mode = "in" } }]

[[rule]]
name    = "inside"
while   = "mode == 'in'"
inhibit = ["idle"]
`, "")
	h.set("ssid", "x")
	h.advance(time.Minute)
	h.set("ssid", "h")
	if got := h.cause("arrive"); got != `ssid: "x" -> "h"; home: false -> true` {
		t.Fatalf("arrive: %q", got)
	}
	if got := h.cause("inside"); got != `mode: "out" -> "in" (by rule arrive)` {
		t.Fatalf("inside: %q", got)
	}
}

type causeRunner struct {
	fakeActions
	causes [][]plugin.Cause
}

func (c *causeRunner) RunCause(rule, event string, acts []config.Action, cause []plugin.Cause) {
	c.Run(rule, event, acts)
	c.causes = append(c.causes, cause)
}

// A runner that implements CauseRunner gets the causes with the actions.
func TestCauseRunner(t *testing.T) {
	h := newHarness(t, lingerConfig, "")
	cr := &causeRunner{}
	h.e.deps.Actions = cr
	h.set("ac", true)
	h.advance(time.Hour)
	h.set("ac", false)
	if len(cr.ran) != 1 || len(cr.causes) != 1 || causeText(cr.causes[0]) != "ac: true -> false" {
		t.Fatalf("ran %v with causes %v", cr.ran, cr.causes)
	}
}

// A reload that removes a matching rule runs its exit actions with that as
// the cause.
func TestCauseOfReloadExit(t *testing.T) {
	h := newHarness(t, lingerConfig, "")
	cr := &causeRunner{}
	h.e.deps.Actions = cr
	h.set("ac", true)
	h.advance(time.Hour)
	h.set("ac", false)
	cfg, err := parseConfig("[fact.ac]\ntype = \"bool\"\ncommand = \"true\"\n")
	if err != nil {
		t.Fatal(err)
	}
	comp, err := Compile(cfg, []plugin.Output{h.locker})
	if err != nil {
		t.Fatal(err)
	}
	h.e.Reload(comp)
	last := cr.causes[len(cr.causes)-1]
	if !strings.Contains(causeText(last), "reload") {
		t.Fatalf("reload exit cause: %v", last)
	}
}
