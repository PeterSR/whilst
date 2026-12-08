package config_test

import (
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/PeterSR/whilst/config"
)

func TestSharingConfig(t *testing.T) {
	reg := config.NewRegistry()
	reg.Presets = fstest.MapFS{"shared.toml": {Data: []byte(`
export = ["local", "rule:quiet"]
[import.whilst]
facts = { ac = "bool", charge = "double" }
[fact.local]
state = ["awake", "quiet"]
`)}}
	cfg, err := config.Parse(`
include = "preset:shared"
export = ["local", "rule:quiet", "other"]
[fact.other]
state = ["ready"]
[fact.change]
import = { from = "whilst", fact = "ac" }
type = "bool"
event = true
transform = "!value"
initial = false
[fact.alias]
import = { from = "whilst", fact = "ac" }
[[rule]]
name = "quiet"
while = "local == 'quiet'"
`, reg)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"local", "rule:quiet", "other"}; !slices.Equal(cfg.Exports, want) {
		t.Fatalf("exports = %v, want %v", cfg.Exports, want)
	}
	ac, change, alias := cfg.Facts["ac"], cfg.Facts["change"], cfg.Facts["alias"]
	spec := config.ImportSpec{From: "whilst", Fact: "ac"}
	for _, f := range []*config.Fact{ac, change, alias} {
		if f.Kind != config.SrcImport || !f.Rereadable() || f.Spec != spec || f.SourceKey() != ac.SourceKey() {
			t.Errorf("import %s = %+v", f.Name, f)
		}
	}
	if ac.Type != "bool" || cfg.Facts["charge"].Type != "double" || !change.Event ||
		change.Transform != "!value" || !change.HasInitial || change.Initial != false {
		t.Fatalf("bulk ac = %+v, explicit change = %+v", ac, change)
	}
}

func TestSharingConfigErrors(t *testing.T) {
	for _, tc := range []struct{ name, src, want string }{
		{"export scalar", `export = "x"`, "list of strings"},
		{"unknown fact", `export = ["x"]`, "no fact named"},
		{"unknown rule", `export = ["rule:x"]`, "no rule named"},
		{"on rule", "export = ['rule:r']\n[fact.e]\nimport = 'app'\nevent = true\n[[rule]]\nname = 'r'\non = 'e'\nenter = { set = { s = 'a' } }\n[fact.s]\nstate = ['a', 'b']\n", "never matches"},
		{"temporary rule", `export = ["rule:ensure:x"]`, "reserved for temporary rules"},
		{"debounce", "[fact.x]\nimport = 'app'\ndebounce = '1s'", `unknown key "debounce"`},
		{"key", "[fact.x]\nimport = { from = 'app', fact = 'x', typo = 'y' }", `unknown key "typo"`},
		{"empty exporter", "[fact.x]\nimport = ''", "non-empty"},
		{"missing remote name", "[fact.x]\nimport = { from = 'app' }", "fact is required"},
		{"bulk wrong key", "[import.app]\nvalues = { x = 'bool' }", `unknown key "values"`},
		{"bulk wrong type", "[import.app]\nfacts = { x = 'unknown' }", "type must be one of"},
		{"duplicate", "[import.app]\nfacts = { x = 'bool' }\n[fact.x]\nimport = 'another'", "fact x is already declared"},
		{"multiple kinds", "[fact.x]\nimport = 'app'\nexpr = 'true'", "more than one source"},
		{"set from rule", "[fact.x]\nimport = 'app'\n[[rule]]\nwhile = 'true'\nenter = { set = { x = true } }", "not a state fact"},
		{"set from transition", "[fact.x]\nimport = 'app'\n[fact.machine]\nstate_machine = ['a', 'b']\ntransitions = [{ from = 'a', to = 'b', when = 'true', do = { set = { x = true } } }]", "not a state fact"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := config.Parse(tc.src, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestSharingKeysAreReserved(t *testing.T) {
	for _, name := range []string{"export", "import"} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("reserved key was registered")
				}
			}()
			config.NewRegistry().AddTable(config.TableKind{
				Name: name, Shape: config.NamedTables,
				Parse: func(string, map[string]any) (any, error) { return nil, nil },
			})
		})
	}
}
