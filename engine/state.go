package engine

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/plugin"
	"github.com/PeterSR/whilst/share"
	"github.com/PeterSR/whilst/value"
)

// stateFile is what is persisted between runs:
//
//   - Fact values and when they last changed, so since() survives a restart
//     of whilst. After a reboot the values are only kept as provisional
//     guesses (except state facts), because whatever happened while the
//     machine was off was not observed.
//   - Whether each rule matched, so restarting whilst does not re-run enter
//     actions.
//   - Output state that outlives the process, such as which services an
//     output started.
//   - Temporary rules that are not attached to a caller.
type stateFile struct {
	Version int                        `json:"version"`
	BootID  string                     `json:"boot_id,omitempty"`
	Facts   map[string]factState       `json:"facts,omitempty"`
	Rules   map[string]ruleState       `json:"rules,omitempty"`
	Outputs map[string]json.RawMessage `json:"outputs,omitempty"`
	Temps   []tempState                `json:"temps,omitempty"`
	TempSeq int                        `json:"temp_seq,omitempty"`
}

type factState struct {
	Value   any       `json:"value"`
	Changed time.Time `json:"changed,omitzero"`
	// Shared preserves the kinds inside a saved import's value.
	Shared json.RawMessage `json:"shared,omitempty"`
	// Def identifies the fact's definition (source, type, transform). A
	// value remembered under another definition is only a guess.
	Def string `json:"def,omitempty"`
	// Entered is when a state machine that has not moved was first
	// evaluated (see fact.entered).
	Entered time.Time `json:"entered,omitzero"`
}

type ruleState struct {
	Matched    bool      `json:"matched"`
	Since      time.Time `json:"since,omitzero"`
	FalseSince time.Time `json:"false_since,omitzero"`
	// Fired is when a rule with on last ran its actions.
	Fired time.Time `json:"fired,omitzero"`
}

type tempState struct {
	ID      string    `json:"id"`
	Spec    TempSpec  `json:"spec"`
	Created time.Time `json:"created"`
	Matched bool      `json:"matched"`
}

// Restore loads persisted state. Call it after New and before Run, on the
// goroutine that then calls Run (or before starting it). With an empty
// Deps.StatePath it does nothing.
func (e *Engine) Restore() error {
	if e.deps.StatePath == "" {
		return nil
	}
	b, err := os.ReadFile(e.deps.StatePath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var st stateFile
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&st); err != nil {
		// Keep the broken file for inspection instead of overwriting it.
		bad := e.deps.StatePath + ".corrupt"
		if rerr := os.Rename(e.deps.StatePath, bad); rerr == nil {
			return fmt.Errorf("%s: %w (moved to %s)", e.deps.StatePath, err, bad)
		}
		return fmt.Errorf("%s: %w", e.deps.StatePath, err)
	}
	e.restored = true
	sameBoot := st.BootID != "" && st.BootID == e.deps.BootID
	for name, fs := range st.Facts {
		f, ok := e.facts[name]
		if !ok {
			continue
		}
		v := value.FromJSON(fs.Value)
		if f.Def.Kind == config.SrcImport {
			if !defMatches(fs.Def, f.Def) {
				continue // a guess must not come from another exporter
			}
			changed := fs.Changed
			if len(fs.Shared) > 0 {
				entry, err := share.Decode(fs.Shared)
				if err != nil {
					slog.Warn("cannot restore import", "fact", name, "error", err)
					continue
				}
				if !entry.Has {
					continue
				}
				v, changed = entry.Value, entry.Changed
			}
			if n, ok := fitImport(f.Def.Type, value.Normalize(v)); ok {
				v = n
				// The importer may have missed updates while it was
				// stopped, even within the same boot.
				f.Value, f.Has, f.Provisional, f.Changed = v, true, true, changed
			}
			continue
		}
		if f.Def.Kind == config.SrcStateMachine {
			// A machine keeps its state within a boot; after a reboot it
			// starts over in its initial state, since its timed
			// transitions would otherwise count time it never saw.
			if st, ok := v.(string); ok && sameBoot && slices.Contains(f.Def.States, st) {
				f.Value, f.Has, f.Provisional, f.Changed = st, true, false, fs.Changed
				f.entered = fs.Entered
			}
			continue
		}
		if f.Def.Kind == config.SrcState {
			if cv, err := value.Coerce(v, f.Def.Type); err == nil {
				v = cv
			}
			if f.Def.CheckState(v) != nil {
				continue
			}
			f.Value, f.Has, f.Provisional, f.Changed = v, true, false, fs.Changed
			continue
		}
		if !f.Def.Rereadable() {
			// A signal fact is never read, so a remembered value would stay
			// a guess forever. Within a boot it is still right; after a
			// reboot the configured initial value applies.
			if cv, err := value.Coerce(v, f.Def.Type); sameBoot && defMatches(fs.Def, f.Def) && err == nil {
				f.Value, f.Has, f.Provisional, f.Changed = cv, true, false, fs.Changed
			}
			continue
		}
		if cv, err := value.Coerce(v, f.Def.Type); err == nil {
			v = cv
		} else {
			continue
		}
		f.Value, f.Has = v, true
		if sameBoot && !defMatches(fs.Def, f.Def) {
			// Edited while whilst was stopped: keep since() running, but
			// treat the value as a guess, like a reload would.
			f.Provisional, f.Changed = true, fs.Changed
		} else if sameBoot {
			f.Provisional, f.Changed = false, fs.Changed
		} else {
			f.Provisional, f.Changed = true, time.Time{}
		}
	}
	// Rule state and output state only make sense within one boot: a reboot
	// undoes what enter actions did and stops what outputs started, so
	// after one, rules start fresh and enter actions run again.
	if !sameBoot {
		e.tempSeq = st.TempSeq
		e.restoreTemps(st.Temps)
		return nil
	}
	for _, r := range e.rules {
		rs, ok := st.Rules[r.Def.Name]
		switch {
		case !ok:
		case r.Def.On != "":
			// A rule with on never matches, also when the config was
			// edited while whilst was stopped and it used to.
			r.Fired = rs.Fired
		default:
			r.Matched, r.Since, r.FalseSince = rs.Matched, rs.Since, rs.FalseSince
		}
	}
	for _, o := range e.outputs {
		if raw, ok := st.Outputs[o.Name()]; ok {
			if err := o.Load(raw); err != nil {
				slog.Warn("cannot restore output state", "output", o.Name(), "error", err)
			}
		}
	}
	e.tempSeq = st.TempSeq
	e.restoreTemps(st.Temps)
	return nil
}

func (e *Engine) restoreTemps(temps []tempState) {
	for _, ts := range temps {
		if !ts.Spec.Until.IsZero() && !ts.Spec.Until.After(now()) {
			e.dropTemp(ts)
			continue
		}
		r, err := e.compileTemp(ts.ID, ts.Spec)
		if err != nil {
			slog.Warn("dropping temporary rule that no longer compiles", "id", ts.ID, "error", err)
			e.dropTemp(ts)
			continue
		}
		r.Temp.Created = ts.Created
		r.Matched = ts.Matched
		e.temps = append(e.temps, r)
	}
	e.invalidateOrder()
}

// dropTemp notes a temporary rule Restore did not restore, for
// engine.started.
func (e *Engine) dropTemp(ts tempState) {
	if len(e.droppedTemps) < maxDetailList {
		e.droppedTemps = append(e.droppedTemps, "ensure:"+cmp.Or(ts.Spec.Name, ts.ID))
	}
}

// defMatches compares a stored definition key with a fact's definition. A
// state file from before keys were stored has none; it is taken as a match
// rather than turning every remembered value into a guess on upgrade.
func defMatches(stored string, d *FactDef) bool {
	return stored == "" || stored == defKey(d)
}

// save persists state when it changed. force writes even if unchanged.
func (e *Engine) save(force bool) {
	if e.deps.StatePath == "" {
		return
	}
	st := stateFile{
		Version: 1,
		BootID:  e.deps.BootID,
		Facts:   map[string]factState{},
		Rules:   map[string]ruleState{},
		Outputs: map[string]json.RawMessage{},
		TempSeq: e.tempSeq,
	}
	for name, f := range e.facts {
		if f.Has && (!f.Provisional || f.Def.Kind == config.SrcState) {
			fs := factState{Value: f.Value, Changed: f.Changed, Def: defKey(f.Def), Entered: f.entered}
			if f.Def.Kind == config.SrcImport {
				var err error
				fs.Shared, err = share.Encode(exportedFact(f))
				if err != nil {
					slog.Error("cannot encode import state", "fact", name, "error", err)
					continue
				}
				fs.Value = nil
			}
			st.Facts[name] = fs
		}
	}
	for _, r := range e.rules {
		st.Rules[r.Def.Name] = ruleState{Matched: r.Matched, Since: r.Since, FalseSince: r.FalseSince, Fired: r.Fired}
	}
	for _, o := range e.outputs {
		if raw := o.Save(); len(raw) > 0 {
			st.Outputs[o.Name()] = raw
		}
	}
	for _, r := range e.temps {
		if r.Temp.Spec.Attach || r.Temp.gone {
			continue
		}
		st.Temps = append(st.Temps, tempState{ID: r.Temp.ID, Spec: r.Temp.Spec, Created: r.Temp.Created, Matched: r.Matched})
	}
	sort.Slice(st.Temps, func(i, j int) bool { return st.Temps[i].ID < st.Temps[j].ID })
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		slog.Error("cannot encode state", "error", err)
		return
	}
	if !force && bytes.Equal(b, e.lastSaved) {
		return
	}
	if err := writeAtomic(e.deps.StatePath, b); err != nil {
		slog.Error("cannot save state", "path", e.deps.StatePath, "error", err)
		return
	}
	e.lastSaved = b
}

func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Reload replaces the config. It must run on the engine goroutine. Fact values,
// rule state and temporary rules carry over by name; temporary rules that no
// longer compile against the new facts keep their state until released. A
// rule's error and hold state carry over only while its conditions are the
// same (see Deps.OnEvent).
func (e *Engine) Reload(comp *Compiled) {
	oldTemps, oldFacts, oldRules := e.temps, e.facts, e.rules
	e.stopSources()
	e.install(comp, oldFacts, oldRules)
	e.temps = nil
	t := now()
	for _, r := range oldTemps {
		if r.Temp.gone {
			if r.Temp.unwatch != nil {
				r.Temp.unwatch()
			}
			if r.Matched {
				// Released or orphaned, and not yet evaluated since: it
				// stops matching here, as Evaluate would have reported.
				r.Cause = []plugin.Cause{{Reason: "temporary rule ended"}}
				r.Matched, r.Since, r.FalseSince = false, t, time.Time{}
				e.ruleChanged(r, false, false, t)
				e.runActions(r.Def.Name, "exit", r.Def.Exit, r.Cause, "rule "+r.Def.Name, t)
			}
			continue
		}
		nr, err := e.compileTemp(r.Temp.ID, r.Temp.Spec)
		if err != nil {
			// Fail closed: keep the rule as it was. Its condition now
			// refers to facts that do not exist, so it cannot be
			// evaluated and keeps its current state until released.
			slog.Warn("temporary rule does not compile against the new config; keeping its current state", "rule", r.Def.Name, "error", err)
			r.Err = err.Error()
			r.Waiting = false // a stale wait must not read as a wait for a fact
			e.temps = append(e.temps, r)
			continue
		}
		nr.Temp = r.Temp
		nr.Matched, nr.Since = r.Matched, r.Since
		nr.evaluated, nr.Cause, nr.Fired = r.evaluated, r.Cause, r.Fired
		nr.carryHealth(r)
		e.temps = append(e.temps, nr)
	}
	e.invalidateOrder()
	// Rules that matched and are gone from the new config get their exit
	// actions, as if they had stopped matching.
	kept := map[string]bool{}
	for _, r := range e.rules {
		if r.Def.On == "" {
			// A rule that became one with on no longer matches.
			kept[r.Def.Name] = true
		}
	}
	for _, r := range oldRules {
		if r.Matched && !kept[r.Def.Name] {
			slog.Info("rule removed by reload while it matched; running its exit actions", "rule", r.Def.Name)
			r.Cause = []plugin.Cause{{Reason: "removed from the config by a reload"}}
			r.Matched, r.Since = false, t
			e.ruleChanged(r, false, false, t)
			e.runActions(r.Def.Name, "exit", r.Def.Exit, r.Cause, "rule "+r.Def.Name, t)
		}
	}
	e.settleBy = t.Add(comp.Config.Settle)
	e.startSources()
	for name := range e.waiting {
		if e.facts[name].Def.Kind != config.SrcImport {
			delete(e.waiting, name)
		}
	}
	e.settled = true
	e.dirty = true
	e.configError = ""
	e.reasons = append(e.reasons, "config reloaded")
	slog.Info("config reloaded", "facts", len(comp.Facts), "rules", len(comp.Rules))
	e.emitEdge(KindEngineReloaded, "", "", "", "", "", map[string]any{"facts": len(comp.Facts), "rules": len(comp.Rules)}, t)
}

func (e *Engine) outputIndex() (map[string]plugin.Output, []string) {
	byName := map[string]plugin.Output{}
	var names []string
	for _, o := range e.outputs {
		byName[o.Name()] = o
		names = append(names, o.Name())
	}
	return byName, names
}

// Outputs returns the engine's outputs, for compiling configs against them.
// It may be called from any goroutine.
func (e *Engine) Outputs() []plugin.Output { return e.outputs }

// SetConfigError records a failed reload so status can show it. It must run
// on the engine goroutine.
func (e *Engine) SetConfigError(err error) {
	if err == nil {
		e.configError = ""
	} else {
		e.configError = err.Error()
	}
}
