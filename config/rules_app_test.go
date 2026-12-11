package config_test

import (
	"strings"
	"testing"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/internal/fake"
	"github.com/PeterSR/whilst/plugin"
	"github.com/PeterSR/whilst/whilsttest"
)

// ruleRegistry adds, for each [resource.NAME], a fact NAME_in_use and a
// rule from rule(name), the way a lifecycle application would turn its own
// entries into rules.
func ruleRegistry(rule func(name string) map[string]any) *config.Registry {
	reg := tableRegistry()
	reg.AddCheck(func(c *config.Config) error {
		for _, e := range c.Table("resource") {
			if _, err := c.AddFact("(test app)", e.Name+"_in_use", map[string]any{"command": "pushed:" + e.Name, "type": "int"}); err != nil {
				return err
			}
			if _, err := c.AddRule("(test app)", rule(e.Name)); err != nil {
				return err
			}
		}
		return nil
	})
	return reg
}

func busyRule(name string) map[string]any {
	// Go values, not TOML ones: int, []string and []map[string]any.
	return map[string]any{
		"name":     "busy:" + name,
		"while":    name + "_in_use > 5",
		"priority": 5,
		"inhibit":  []string{"sleep"},
		"enter":    []map[string]any{{"notify": "busy"}},
		"doc":      "Too many users of " + name + ".",
		"labels":   map[string]string{"app/resource": name},
	}
}

func TestCheckAddsRules(t *testing.T) {
	cfg, err := config.Parse("[resource.pg]\ncapacity = 10\n", ruleRegistry(busyRule))
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.Rules[0]
	if r.Origin != "(test app)" || r.Priority != 5 || r.Doc() != "Too many users of pg." || r.Labels["app/resource"] != "pg" {
		t.Fatalf("rule: %+v", r)
	}
	outs := []plugin.Output{&fake.Locks{}}
	comp, err := engine.Compile(cfg, outs)
	if err != nil {
		t.Fatal(err)
	}
	sim := whilsttest.New(comp, outs, whilsttest.DefaultStart())
	if err := sim.Set(map[string]any{"pg_in_use": 7}); err != nil {
		t.Fatal(err)
	}
	if got, _ := sim.Held("inhibit"); strings.Join(got, ",") != "sleep" {
		t.Fatalf("held %v", got)
	}
	if acts := sim.Actions(); len(acts) != 1 || acts[0].String() != "busy:pg:enter:notify" {
		t.Fatalf("actions %v", acts)
	}
	st := sim.Status().Rules[0]
	if st.Origin != "(test app)" || st.Doc != "Too many users of pg." || st.Labels["app/resource"] != "pg" {
		t.Fatalf("status %+v", st)
	}
}

func TestAddRuleErrors(t *testing.T) {
	with := func(k string, v any) func(string) map[string]any {
		return func(name string) map[string]any {
			r := busyRule(name)
			r[k] = v
			return r
		}
	}
	src := "[resource.pg]\ncapacity = 10\n"
	for _, tc := range []struct {
		name string
		src  string
		rule func(string) map[string]any
		want string
	}{
		{"duplicate", src + "[[rule]]\nname = 'busy:pg'\nwhile = 'true'\n", busyRule, `two rules are named "busy:pg", in (inline) and in (test app)`},
		{"ensure", src, with("name", "ensure:x"), "(test app): rule ensure:x: names starting with ensure: are reserved"},
		{"bad priority", src, with("priority", "high"), "(test app): rule busy:pg: priority must be an integer"},
		{"doc twice", src, with("annotations", map[string]string{"doc": "x"}), "(test app): rule busy:pg: doc is set both as doc and under annotations"},
	} {
		_, err := config.Parse(tc.src, ruleRegistry(tc.rule))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %s", tc.name, err, tc.want)
		}
	}
	// Conditions and outputs are checked when the engine compiles the
	// config, as for rules from files, and the error names the origin.
	for _, tc := range []struct {
		name string
		rule func(string) map[string]any
		want string
	}{
		{"bad while", with("while", "pg_in_use >"), "(test app): rule busy:pg: while: "},
		{"unknown key", with("typo", 1), `(test app): rule busy:pg: unknown key "typo"`},
	} {
		cfg, err := config.Parse(src, ruleRegistry(tc.rule))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		_, err = engine.Compile(cfg, []plugin.Output{&fake.Locks{}})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %s", tc.name, err, tc.want)
		}
	}
}

func TestMetadata(t *testing.T) {
	src := `
[fact.mode]
state = ["home", "away"]
doc = "Where I am."
annotations = { "app/source" = "phone" }

[fact.door]
state_machine = ["shut", "open"]
labels = { area = "hall" }
transitions = [
  { from = "shut", to = "open", when = "mode == 'home'", doc = "Opens when I am home.", labels = { kind = "auto" } },
]

[[rule]]
while = "mode == 'away'"
annotations = { doc = "Lock up when away.", "app/owner" = "me" }
labels = { area = "hall" }
inhibit = ["sleep"]
`
	cfg, err := config.Parse(src, fake.Registry())
	if err != nil {
		t.Fatal(err)
	}
	mode, door, r := cfg.Facts["mode"], cfg.Facts["door"], cfg.Rules[0]
	switch {
	case mode.Doc() != "Where I am." || mode.Annotations["app/source"] != "phone":
		t.Errorf("mode: %+v", mode.Metadata)
	case door.Labels["area"] != "hall" || door.Doc() != "":
		t.Errorf("door: %+v", door.Metadata)
	case door.Transitions[0].Doc() != "Opens when I am home." || door.Transitions[0].Labels["kind"] != "auto":
		t.Errorf("transition: %+v", door.Transitions[0].Metadata)
	case r.Doc() != "Lock up when away." || r.Annotations["app/owner"] != "me" || r.Labels["area"] != "hall":
		t.Errorf("rule: %+v", r.Metadata)
	}
	for _, k := range []string{"doc", "annotations", "labels"} {
		if !config.IsRuleKey(k) {
			t.Errorf("%s is not a rule key", k)
		}
	}

	// Editing metadata does not rename an unnamed rule, so it does not
	// count as a new rule.
	edited := strings.Replace(src, `doc = "Lock up when away.", "app/owner" = "me"`, `doc = "Lock the door."`, 1)
	edited = strings.Replace(edited, "labels = { area = \"hall\" }\ninhibit", "inhibit", 1)
	cfg2, err := config.Parse(edited, fake.Registry())
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.Rules[0].Doc() != "Lock the door." || cfg2.Rules[0].Name != r.Name {
		t.Errorf("edited rule %s (%q), want name %s", cfg2.Rules[0].Name, cfg2.Rules[0].Doc(), r.Name)
	}

	for _, tc := range []struct{ src, want string }{
		{"[fact.x]\nexpr = 'true'\ndoc = 1", "doc must be a string"},
		{"[fact.x]\nexpr = 'true'\nlabels = { a = 1 }", "labels: a must be a string"},
		{"[fact.x]\nexpr = 'true'\nannotations = 'x'", "annotations: must be a table of strings"},
		{"[fact.x]\nexpr = 'true'\ndoc = 'a'\nannotations = { doc = 'b' }", "doc is set both as doc and under annotations"},
		{"[[rule]]\nwhile = 'true'\nlabels = { '' = 'x' }", "labels: keys must not be empty"},
	} {
		if _, err := config.Parse(tc.src, fake.Registry()); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: got %v, want %s", tc.src, err, tc.want)
		}
	}
}
