package config_test

import (
	"strings"
	"testing"
)

const namedMachine = `
[fact.go]
type = "bool"
command = "true"

[fact.m]
state_machine = ["a", "b"]
transitions = [
  %s
]
`

// A transition's optional name is kept, checked, and used in errors.
func TestTransitionNames(t *testing.T) {
	cfg, err := parse(strings.Replace(namedMachine, "%s",
		`{ name = "go on", from = "a", to = "b", when = "go" }, { from = "b", to = "a", after = "1m" },`, 1))
	if err != nil {
		t.Fatal(err)
	}
	trs := cfg.Facts["m"].Transitions
	if trs[0].Name != "go on" || trs[0].ID(0) != "go on" || trs[1].ID(1) != "#2" {
		t.Errorf("names %q %q", trs[0].ID(0), trs[1].ID(1))
	}
	if trs[0].Label(0) != `transition "go on"` || trs[1].Label(1) != "transition 2" {
		t.Errorf("labels %q %q", trs[0].Label(0), trs[1].Label(1))
	}
	for _, c := range []struct{ trs, want string }{
		{`{ name = " ", from = "a", to = "b", when = "go" },`, "transition 1: name must not be blank"},
		{`{ name = "#1", from = "a", to = "b", when = "go" },`, `transition 1: name must not start with "#"`},
		{`{ name = 3, from = "a", to = "b", when = "go" },`, "transition 1: name must be a string"},
		{`{ name = "x", from = "a", to = "b", when = "go" }, { name = "x", from = "b", to = "a", when = "go" },`, `transition "x": two transitions are named "x"`},
		{`{ from = "a", to = "b", when = "go" }, { name = "back", from = "b", to = "z", when = "go" },`, `transition "back": to must be one of the states`},
		{`{ name = "s", from = "a", to = "b", when = "go", do = { set = { nope = 1 } } },`, `fact m: transition "s": set: no fact named nope`},
	} {
		_, err := parse(strings.Replace(namedMachine, "%s", c.trs, 1))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.trs, err, c.want)
		}
	}
}

// log_changes is a bool on facts whose value is not always logged anyway.
func TestLogChanges(t *testing.T) {
	cfg, err := parse("[fact.a]\ncommand = \"x\"\nlog_changes = true\n[fact.b]\nexpr = \"true\"\nlog_changes = false\n")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Facts["a"].LogChanges || cfg.Facts["b"].LogChanges {
		t.Errorf("a %v b %v", cfg.Facts["a"].LogChanges, cfg.Facts["b"].LogChanges)
	}
	for src, want := range map[string]string{
		"[fact.a]\ncommand = \"x\"\nlog_changes = \"yes\"\n":                                                                           "log_changes must be true or false",
		"[fact.s]\nstate = [\"x\"]\nlog_changes = true\n":                                                                              "always logged",
		"[fact.m]\nstate_machine = [\"a\", \"b\"]\nlog_changes = true\ntransitions = [{ from = \"a\", to = \"b\", after = \"1m\" }]\n": "always logged",
	} {
		if _, err := parse(src); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", src, err, want)
		}
	}
}
