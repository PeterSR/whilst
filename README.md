# whilst

A rule engine that keeps a system in the state its rules ask for, for as long as their conditions hold.

You give it facts (named values that change over time) and rules written in [CEL](https://cel.dev). While a rule's condition holds, its outputs are held; when it starts or stops holding, its enter and exit actions run. The engine reconciles rather than reacting to transitions: after every change it works out what should be held right now and makes it so, so a missed event, a crash or a restart is corrected on the next evaluation.

whilst has no platform of its own. An application registers where facts come from, what outputs do and which actions exist. [systemd-whilst](https://github.com/PeterSR/systemd-whilst) is the application for Linux desktops: facts from D-Bus and systemd, inhibitor locks and user units as outputs, desktop notifications as actions. Its README is the full reference for the rule language from a user's point of view.

```sh
go get github.com/PeterSR/whilst
```

## What the engine provides

- **Facts** with types, transforms, debounce and an `initial` value. Built-in kinds include `expr` for a CEL expression over other facts, `state` for values changed by `set` actions, `state_machine` for guarded and timed transitions, and `import` for facts shared by another engine. Push sources can report **events**, where every occurrence counts.
- **Fact sharing** between applications. An engine can publish selected facts and rule match states, and another can read them with their original change times and guess state.
- **Rules** with a CEL `while` condition, optional `hold` (hysteresis: once on, stay on while this is true), `linger` (stay on for a while after the condition ends), `priority`, `enter` and `exit` actions, and any number of outputs. A rule with `on` runs actions once per occurrence of an event.
- **Causes**: each rule's last change records why, from the fact that moved (through any `expr` facts and state machines in between) to time passing; status and logs show it, and an action runner can receive it.
- **Time**: `since('fact')` in conditions, and exact wake-ups for comparisons like `since('ac') < duration('30m')`, so nothing polls. Other clock use (`hour >= 21`) is re-checked on a tick.
- **Guesses**: values remembered from before a reboot, and initial values, are provisional. Replacing a guess is not a change, and rules do not act on a guess.
- **Persistence**: fact values and change times, rule state, output state and temporary rules survive a restart, and the engine knows when the machine itself restarted.
- **Scenario tests**: package `whilsttest` plays fact changes against a config on a virtual clock, from Go or from TOML scenario files, and checks which rules match, what outputs hold and which actions ran.
- **Temporary rules** added at run time (for a duration, until a time, while a condition holds, or tied to the life of a caller), and status snapshots that explain why each rule and output is in its state.

[CONFIG.md](CONFIG.md) covers the config language, including fact sharing, expressions, rule actions, and persistence.

## Plugging in an application

```go
reg := config.NewRegistry()
reg.AddFactKind(config.FactKind{
	Name:       "file",            // [fact.x] file = "PATH"
	Rereadable: true,              // reports on its own soon after start
	Parse: func(v any, t map[string]any) (config.FactSpec, error) {
		p, ok := v.(string)
		if !ok || p == "" {
			return nil, fmt.Errorf("file must be a path")
		}
		return fileSpec{Path: p}, nil // FactSpec has SourceKey() string
	},
})
reg.AddActionKind(config.ActionKind{Name: "beep", Parse: parseBeep})
reg.Presets = myPresets // optional fs.FS: include = ["preset:NAME"]
reg.Messages = config.Messages{ActionExample: `{ beep = "..." }`} // optional wording

cfg, err := config.Load(path, reg)
if err != nil {
	return err
}
comp, err := engine.Compile(cfg, outputs) // outputs: []plugin.Output
if err != nil {
	return err
}

e := engine.New(comp, engine.Deps{
	NewSource: newSource,   // *config.Fact -> (plugin.Source, error)
	Outputs:   outputs,
	Actions:   runner,      // plugin.Runner: runs enter/exit actions in order
	Lifetimes: lifetimes,   // optional: ends temporary rules when their caller leaves
	StatePath: statePath,   // optional: where state is persisted
	BootID:    bootID,      // optional: changes when the machine restarts
})
if err := e.Restore(); err != nil {
	log.Printf("cannot restore state; starting fresh: %v", err)
}
return e.Run(ctx) // returns when ctx is cancelled
```

The interfaces an application implements are in package `plugin`:

| Interface | Job |
|---|---|
| `Source` | Reads one fact: `Start(ctx, emit)`, `Refresh()`, `Describe()`. |
| `Output` | Holds something while rules want it: parses a rule's value, reconciles to the union of all matching rules' wants, reports status, persists its own state. |
| `Runner` | Runs a rule's enter or exit actions, in order. `set` actions are handled by the engine. A runner that also implements `CauseRunner` receives the causes. |
| `Lifetimes` | Tells the engine when the holder of a temporary rule has gone. |

### The application's own config

An application can keep its own settings in the same file, beside `[fact.*]` and `[[rule]]`, by registering top-level tables. They are read from included files and presets too, and every key in them is checked by the application's parser:

```go
reg.AddTable(config.TableKind{
	Name:  "resource",             // [resource.NAME]
	Shape: config.NamedTables,     // or OneTable ([root]) or TableArray ([[job]])
	Parse: func(name string, t map[string]any) (any, error) { return parseResource(name, t) },
})
reg.AddCheck(func(c *config.Config) error {
	// Runs on every load once all files are read: check tables against
	// each other, and declare the facts the application pushes itself.
	for _, e := range c.Table("resource") {
		if _, err := c.AddFact(e.Name+"_in_use", map[string]any{"pushed": e.Name, "type": "int"}); err != nil {
			return err
		}
	}
	return nil
})
```

A name given twice across files is an error, as for facts, and a table set in two files is too. The parsed values are in `cfg.Tables` (`cfg.Table("resource")`, `cfg.TableValue("resource", "pg")`), and a reload carries them in the new `Compiled.Config`. A fact added with `AddFact` is parsed like one in a file, so its kind (here an application kind `pushed`, whose source sends the values) must be registered.

Packages `config`, `plugin`, `value`, `ident` and `share` can be used without loading CEL. Packages `engine` and `expr` load it.

[example_test.go](example_test.go) is a complete small application, run as a test: a fact kind whose values the application pushes in over a channel, an output that prints what it holds, and a status read while the engine runs.

`BootID` matters for persistence: rule state and output state are restored only when the saved boot id equals it, so with an empty `BootID` they are never restored, and rules start fresh (and run their enter actions again) after every restart.

### Sharing facts between engines

The config's `export` list names facts and rule match states to publish. Applications supply the transport and use these engine APIs:

| API | What it provides |
|---|---|
| `(*engine.Engine).Exports() []engine.Exported` | A snapshot with name, presence, value, change time, guess flag, declared type and event flag for each configured export. Call through `Do` from outside the engine goroutine. A rule export is a guess while the rule waits for a first reading and before its first evaluation. Entries describe the exporter's state: a transport applies them with `share.Update`. |
| `engine.Deps.OnExport func([]engine.Exported)` | The first evaluated snapshot, then just the entries whose value, availability, change time, guess flag, type or event flag changed. A removal is sent with `Has: false`. A transport applies the entries with `share.Update`, which for an event fact records the value and change time without counting an occurrence. |
| `engine.Deps.OnOccurrence func(engine.Exported)` | Every occurrence of an exported event fact as it arrives, including repeats and occurrences grouped into one rule evaluation. Use this callback to forward live occurrences. A transport applies each one with `share.Occurrence`, which counts it on the importer. |
| `engine.Deps.OnRule func(engine.RuleChange)` | Every change of a rule's matched state (true while it holds or lingers, as in the status), including rules added with `Ensure`, and one call with `Fired` set per run of an `on` rule. A rule removed by a reload while it matched reports false; a reload that keeps its state, and restoring state, report nothing. `At` is the engine's time of the change and `Cause` the text status shows. Calls come in the order the engine applies the changes, after the state is updated. Like `OnExport` it runs on the engine goroutine and must not block or call `Do`. |

All three callbacks (`OnExport`, `OnOccurrence` and `OnRule`), like `OnEvent` (see [Events](#events)), run on the engine goroutine. They must return promptly and must not call `Do`. Queue any transport I/O for another goroutine.

An application supplies import sources through `Deps.NewSource`. The fact's `Spec` is a `config.ImportSpec` with `From` and `Fact`. The CEL-free `share` package exposes `Encode(share.Exported) ([]byte, error)` and `Decode([]byte) (share.Exported, error)`. `engine.Exported` is an alias of `share.Exported`. The codec preserves integers, doubles, booleans, strings, timestamps, durations, lists, maps and null, keeping their kinds on the wire. The importing engine stores values in its normal form, so durations and timestamps are held as local facts hold them (a duration string such as `2m0s`, an RFC 3339 timestamp string). The codec rejects NaN and infinities.

Use `share.Update(localName string, e share.Exported) plugin.Update` to feed snapshot entries (from `Exports` and `OnExport`) to an import, and `share.Occurrence(localName string, e share.Exported) plugin.Update` for occurrences received from `OnOccurrence`. Applying an exported event with `share.Update` never counts an occurrence, so a resync cannot fire `on` rules twice. An event import of a non-event export counts every update the transport delivers as an occurrence, so a transport must deliver resyncs (initial reads, reconnects, redelivery) with `Snapshot` set itself; `share.Update` sets it only for event exports. A source may supply the fields directly:

- `Changed time.Time` supplies the source's change time, even on a first or equal reading. For an import without a transform it is exactly the exporter's change time, and zero means never changed (`since()` is then never); an import with a transform adopts it only when the transformed value changes. For an ordinary fact, zero follows the usual local change tracking, and an event occurrence with zero happens at its arrival time.
- `Snapshot bool` says the value comes from a snapshot of the exporter's state, not a new arrival. For an event fact it records the value and change time without counting an occurrence, and a cause is recorded when the value changes, a guess is confirmed or the value becomes provisional. A non-zero Changed is always taken; a zero one replaces the change time only for an import (an ordinary fact keeps its own). For other facts it has no effect. `share.Update` sets it for event facts.
- `Provisional bool` marks a guess. An equal confirmed reading clears the guess without counting as a value change.
- `Gone string` clears the value and shows the reason in status. Use it when an exporter disconnects. `Err` alone reports a read error and preserves the last value.

In tests, `(*whilsttest.Sim).Apply(...plugin.Update) error` feeds source updates at the virtual clock. TOML scenarios can use `step.import` to supply a reading with a change time, a guess, or a `gone` reason.

### Events

`engine.Deps.OnEvent func(engine.Event)` reports what the engine does as it happens, for an event log, a dashboard or a statusline. There are two sorts of event:

- **Levels** are states that last. Each track has a kind, a name (a rule or a fact), for a temporary rule its id, a state and a `Since` time. The engine projects its state into tracks at the end of every iteration of `Run` (not while a `Batch` is open), compares the projection with the last one, and reports one event per difference with the old state in `Prev`. `(*engine.Engine).Levels()` returns the last projection, so it agrees with the events reported so far.
- **Edges** are moments the diff cannot see, reported as they happen: `rule.fired` (a rule with `on` ran), `rule.flipped` (a rule's match changed more than once between two projections), `machine.moved` (each transition taken), `event.occurred`, `temp.added` (`Ensure` added a temporary rule; Detail `until`, `attached`; Name is the rule name `ensure:NAME` and ID the temporary rule id), `temp.ended` (Detail `reason`: `released`, `caller gone` or `expired`; reported once per temporary rule; one added before the baseline or restored from the state file gets no `temp.added`, but does get `temp.ended`), `engine.started` (after the first projection, the baseline, which is not reported), `engine.reloaded` and `engine.stopping` (after a last projection).

| Level kind | States |
|---|---|
| `rule.match` | `matched`, `unmatched` (not for rules with `on`) |
| `rule.phase` | `off` when not matched; `unknown` while its health is not `ok`; `holding`; `lingering` (Detail `until`); `condition` (not for rules with `on`) |
| `rule.health` | `unknown` until first evaluated, `ok`, `waiting` (for a first reading of an input), `error` (Detail `error`) |
| `machine.state` | the machine's state (Detail `via: reload` after a reload reset it) |
| `machine.health` | `ok`, `waiting`, `error`, over the transitions evaluated in the machine's latest step (Detail `transitions`, their ids, and `error`) |
| `fact.value` | the value: a string as is, anything else as compact JSON (Detail `type`); for `state` facts and facts with `log_changes = true` |
| `fact.quality` | `none`, `guess`, `known` |
| `fact.health` | `ok`, `waiting` (an import or source not reported yet at start), `error` (Detail `error`) |
| `output.held` | `held`, `released` (Detail `wanted_by`: the rules that want the item, sorted, the first 16 only, with `wanted_by_count` giving the full count when there are more); if an output reports a key twice, the first item in its `Status` order counts; one track per output item, named `OUTPUT:KEY` as in `inhibit:sleep` or `units:system:foo.service` |
| `output.health` | `ok`, `error` (Detail `error`, the item's error); named `OUTPUT:KEY`, and like the other health kinds a change of the text alone is reported at most once a minute |
| `engine.config` | `ok`, `error` (Detail `error`) |

Kinds never contain a user string. A track that appears reports its first state with an empty `Prev`; one that disappears (a rule or fact removed by a reload, a temporary rule dropped, an output item that is no longer listed) reports `removed`, with Detail `removed: true`, and a `rule.match`, `rule.phase` or `output.held` track first reports its resting state (`unmatched`, `off`, `released`), so waiting for `output.held:inhibit:sleep=released` does not hang when the item disappears while held. A change of Detail alone is reported with `State` equal to `Prev`; for health tracks at most once a minute, the last one when the minute is up. Within one projection, events come by kind in the table order, then by name, then by temporary rule id; edges come before the diff, and edges from an evaluation carry its `pass` in Detail. `OnEvent` runs on the engine goroutine and must not block or call `Do`. `OnRule` is unchanged.

Only `Run` projects: an application that drives `Evaluate` itself, without `Run`, gets no events at all, and `Levels()` builds the current state fresh. Without `OnEvent`, `Run` does not project at all, and `Levels()` builds the current state on each call, with a zero `Since`. `whilsttest` reaches the projection through an internal hook, and checks after every evaluation that the levels rebuilt from the events equal `Levels()`.

## Talking to a running engine

The engine's state belongs to one goroutine, the one running `Run`. Anything else, such as a request handler, a signal handler or a file watcher, reaches it through `Do`, which runs a function on that goroutine and waits for it:

```go
// Read the state, for a status command.
var st engine.Status
if !e.Do(func() { st = e.Snapshot() }) {
	return errors.New("stopping")
}

// The same with a deadline: a stuck engine gives ctx.Err() and leaves
// nothing blocked behind. DoContext is Do the same way: an error means fn
// never runs; once fn has started, it waits for fn to finish.
st, ctxErr := e.StatusContext(ctx)

// Add a temporary rule and wait until its outputs are applied.
var id string
var problems []string
var err error
e.Do(func() {
	id, problems, _, err = e.EnsureNow(engine.TempSpec{
		Name:    "build",
		Until:   time.Now().Add(2 * time.Hour),
		Outputs: map[string]any{"lock": "sleep"},
	}, "") // a sender is needed only with Attach (see plugin.Lifetimes)
})
if err != nil {
	return err
}
// problems lists outputs that could not be applied yet; they are retried.

// Drop it again.
e.Do(func() { e.Release(id) })

// Reload: load and compile anywhere, then apply on the engine goroutine.
cfg, err := config.Load(path, reg)
if err == nil {
	var comp *engine.Compiled
	if comp, err = engine.Compile(cfg, e.Outputs()); err == nil {
		e.Do(func() { e.Reload(comp) })
	}
}
if err != nil {
	e.Do(func() { e.SetConfigError(err) }) // shown in status
}
```

- **Through `Do` only**: `Ensure`, `EnsureNow`, `Release`, `Snapshot`, `Exports`, `Levels`, `Reload`, `SetConfigError`, `RefreshAll`, `Apply` and `Evaluate` must run on the engine goroutine.
- **From any goroutine**: `Do`, `Wake` (evaluate soon), `Resumed` (the machine woke from sleep; every source re-reads) and `Batch` (hold back evaluation while updates that belong together arrive, such as two properties from one D-Bus signal reaching two sources; call the returned function when done).
- **Before `Run`**: `Restore`. `Do` called before `Run` starts waits for it.
- **After `Run` returns**, `Do` runs nothing and returns `false` at once, so a late request cannot hang; `Wake`, `Resumed` and the `emit` functions of sources drop what they get.
- Never call `Do` from the engine goroutine itself: not inside a `Do` function, and not from a plugin method the engine calls (`Output.Reconcile`, `Runner.Run`, `Source.Refresh` and so on), or it deadlocks.

Package `engine`'s documentation lists which goroutine calls each plugin method: `Source.Start` on its own goroutine, `Output.Parse` on the goroutine that runs `Compile` (and, for temporary rules, in `Restore` or on the engine goroutine), `Output.Load` in `Restore`, the other `Output` methods, `Runner.Run`, `Source.Refresh` and `Lifetimes.Watch` on the engine goroutine, and `emit` and the `Lifetimes` gone callback from any goroutine.

Unnamed rules are named after a hash of their content, so their state follows them when the file is reordered. Registering a new action kind never renames rules that do not use it.

## Design

The engine keeps no platform dependencies: no D-Bus, no `golang.org/x/sys`, no processes or signals. A test (`internal/boundary`) fails if any other package in the module, tests included, imports one. Its only dependencies are [cel-go](https://github.com/google/cel-go) and [BurntSushi/toml](https://github.com/BurntSushi/toml).

## License

MIT
