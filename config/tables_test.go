package config_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/internal/fake"
)

type resource struct{ Capacity int64 }

// tableRegistry adds tables the way an application such as sluice would:
// [resource.NAME], [root] and [[job]], each checked strictly.
func tableRegistry() *config.Registry {
	reg := fake.Registry()
	reg.AddTable(config.TableKind{Name: "resource", Shape: config.NamedTables, Parse: func(_ string, t map[string]any) (any, error) {
		r := &resource{}
		for k, v := range t {
			if k != "capacity" {
				return nil, fmt.Errorf("unknown key %q (expected capacity)", k)
			}
			n, ok := v.(int64)
			if !ok || n <= 0 {
				return nil, fmt.Errorf("capacity must be a positive integer")
			}
			r.Capacity = n
		}
		return r, nil
	}})
	reg.AddTable(config.TableKind{Name: "root", Shape: config.OneTable, Parse: func(_ string, t map[string]any) (any, error) {
		return t, nil
	}})
	reg.AddTable(config.TableKind{Name: "job", Shape: config.TableArray, Parse: func(_ string, t map[string]any) (any, error) {
		s, ok := t["match"].(string)
		if !ok {
			return nil, fmt.Errorf("match is required")
		}
		return s, nil
	}})
	return reg
}

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestTablesMergeAcrossIncludes(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"main.toml": "include = [\"more.toml\"]\n[resource.pg]\ncapacity = 100\n[root]\nbudget = 1\n[[job]]\nmatch = \"a\"\n",
		"more.toml": "[resource.e2e]\ncapacity = 1\n[[job]]\nmatch = \"b\"\n",
	})
	c, err := config.Load(filepath.Join(dir, "main.toml"), tableRegistry())
	if err != nil {
		t.Fatal(err)
	}
	if got := len(c.Table("resource")); got != 2 {
		t.Fatalf("resources: %d", got)
	}
	v, ok := c.TableValue("resource", "e2e")
	if !ok || v.(*resource).Capacity != 1 || c.Table("resource")[0].Origin != filepath.Join(dir, "more.toml") {
		t.Errorf("e2e: %v %v %+v", v, ok, c.Table("resource"))
	}
	if root, ok := c.TableValue("root", ""); !ok || root.(map[string]any)["budget"] != int64(1) {
		t.Errorf("root: %v", root)
	}
	var jobs []string
	for _, e := range c.Table("job") {
		jobs = append(jobs, e.Value.(string))
	}
	if strings.Join(jobs, ",") != "b,a" { // the include is read where it is named, before the rest
		t.Errorf("jobs: %v", jobs)
	}
}

func TestTableErrors(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"dup.toml":  "include = [\"dup2.toml\"]\n[resource.pg]\ncapacity = 1\n",
		"dup2.toml": "[resource.pg]\ncapacity = 2\n",
		"one.toml":  "include = [\"one2.toml\"]\n[root]\n",
		"one2.toml": "[root]\n",
	})
	reg := tableRegistry()
	for file, want := range map[string]string{
		"dup.toml": "dup.toml: resource.pg is already declared in ", // the include is read first
		"one.toml": "one.toml: root is already set in ",
	} {
		_, err := config.Load(filepath.Join(dir, file), reg)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", file, err)
		}
	}
	for src, want := range map[string]string{
		"[resource.pg]\ncapcity = 1\n":                    `(inline): resource.pg: unknown key "capcity" (expected capacity)`,
		"[[job]]\nmatch = \"a\"\n[[job]]\nmtch = \"b\"\n": "(inline): job 2: match is required",
		"resource = 1\n":                                  "(inline): resource must be a table of tables, like [resource.NAME]",
		"resource = [1]\n":                                "(inline): resource must be a table of tables",
		"root = 1\n":                                      "(inline): root must be a table, like [root]",
		"job = [1, 2]\n":                                  "(inline): job must be an array of tables, like [[job]]",
		"[resource]\npg = 1":                              "(inline): resource.pg must be a table",
		"bogus = 1\n":                                     `(inline): unknown key "bogus" (expected include, fact, rule, tick, settle, export, import, resource, root or job)`,
	} {
		_, err := config.Parse(src, reg)
		if err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%q: got %v, want %s", src, err, want)
		}
	}
}

func TestAddTablePanics(t *testing.T) {
	for _, name := range []string{"fact", "rule", "include", "tick", "settle", "resource"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			tableRegistry().AddTable(config.TableKind{Name: name, Parse: func(string, map[string]any) (any, error) { return nil, nil }})
		}()
	}
}

// A check sees every table and can add the facts the application pushes,
// so that rules can read them and the engine compiles them.
func TestCheckAddsFacts(t *testing.T) {
	reg := tableRegistry()
	reg.AddCheck(func(c *config.Config) error {
		for _, e := range c.Table("resource") {
			f, err := c.AddFact(e.Name+"_in_use", map[string]any{"command": "pushed:" + e.Name, "type": "int"})
			if err != nil {
				return err
			}
			f.Origin = "(test app)"
		}
		return nil
	})
	src := "[resource.pg]\ncapacity = 10\n[[rule]]\nname = \"busy\"\nwhile = \"pg_in_use > 5\"\n"
	c, err := config.Parse(src, reg)
	if err != nil {
		t.Fatal(err)
	}
	f := c.Facts["pg_in_use"]
	if f == nil || f.Origin != "(test app)" || f.Type != "int" || !f.Rereadable() {
		t.Fatalf("pg_in_use: %+v", f)
	}
	if _, err := engine.Compile(c, nil); err != nil {
		t.Fatal(err)
	}
	_, err = config.Parse(src+"[fact.pg_in_use]\nexpr = \"1\"\n", reg)
	if err == nil || err.Error() != "fact pg_in_use is already declared in (inline)" {
		t.Errorf("clash: %v", err)
	}
	_, err = config.Parse("[resource.pg]\ncapacity = 1\n[resource.x-y]\ncapacity = 1\n", reg)
	if err == nil || !strings.Contains(err.Error(), "fact x-y_in_use: ") {
		t.Errorf("bad name: %v", err)
	}
}
