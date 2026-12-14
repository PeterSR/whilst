# Config reference

This is everything the library itself defines in a config. An application adds fact kinds (a key that names where a fact's value comes from), action kinds and outputs (rule keys), and documents those itself; [systemd-whilst](https://github.com/PeterSR/systemd-whilst) is an example.

Configs are [TOML](https://toml.io). Every key is checked: an unknown key anywhere is an error, so a typo is caught at load rather than silently ignored.

## Top level

```toml
include = ["preset:power", "more.toml"]  # optional
tick    = "30s"                          # optional, main file only
settle  = "3s"                           # optional, main file only
export  = ["ac", "rule:quiet"]            # optional, any file

[fact.NAME]
# ...

[[rule]]
# ...
```

- `include`: a string or a list of strings. A path is read relative to the including file, and a leading `~` is the home directory. `preset:NAME` reads `NAME.toml` from the presets the application registered. Included files can include others (up to 8 levels deep), but no file may be included twice, and they may not set `tick` or `settle`.
- `tick`: how often expressions that use the clock in a way the engine cannot schedule exactly (see [Time](#time)) are re-evaluated. Default `"30s"`.
- `settle`: how long the engine waits at start for every fact source to report before the first evaluation. Default `"3s"`.
- `export` lists the entries to share with other engines. See [Exports](#exports).
- `[import.NAME]` declares facts to read from another engine. See [Import facts](#import-facts).

An application may add top-level tables of its own (such as `[resource.NAME]`), which its own documentation describes. They follow the same merge rules as facts: any file, included ones and presets too, may contribute, and a name given twice is an error.

An application may also add facts and rules of its own while the config loads, for example one rule per entry of its own table. These are checked exactly like facts and rules from a file. Status and error messages name the application or its own file as their origin, such as `lifecycle.yaml: move merge: rule may:merge: while: ...`. A rule the application adds comes after every rule from files, so with equal priorities it is evaluated last, and its name must not clash with a rule from a file.

Durations are Go duration strings and always need a unit: `"500ms"`, `"30s"`, `"5m"`, `"1h30m"`.

## Facts

A fact is a named value that the engine keeps current, together with the time it last changed. Each `[fact.NAME]` table names exactly one built-in kind or one kind the application registered.

Fact names are identifiers (letters, digits and `_`, not starting with a digit) and cannot be a [reserved name](#reserved-names).

Keys every fact accepts:

| Key | Meaning |
|---|---|
| `type` | `bool`, `int`, `uint`, `double`, `string`, `list`, `map` or `dyn` (the default: any value). Values are converted where that is lossless or obvious (`"1"`, `"yes"` or `1` to `true`; `"42"` to `42`), and expressions are type-checked against it. A value that cannot be converted is an error on that fact. An import is checked against `type` and converts only losslessly between numbers (a whole double to `int` or `uint`, an `int` to `double`, a small `uint` to `int` or `double`); any other mismatch, or a number that would lose precision, makes it gone. |
| `initial` | The value before the first reading. For `expr`, `import` and registered rereadable facts it is a guess. Rules that read the fact wait for a real reading before acting. Other facts use it as the real value. |
| `debounce` | A duration: a new value must hold this long before it counts, so shorter blips are ignored. |
| `transform` | For imports and registered kinds. A CEL expression applied to the raw value, which it sees as `value`, such as `"!value"` or `"value / 1000"`. The result is then checked against `type`: for imports only lossless number conversions are accepted (as in the `type` row), while registered kinds convert as usual. |
| `event` | For imports and registered kinds whose source reports occurrences, such as a signal. `true` makes every arrival count as an occurrence, including repeats. See [Event facts](#event-facts). Cannot be combined with `debounce`. |
| `log_changes` | `true` makes the application's event log report every change of the fact's value (a `fact.value` event). Off by default, so a fact that changes often, such as a battery percentage, does not flood the log. The value of a `state` fact and the state of a `state_machine` are always reported, so they do not accept this key. Nothing in evaluation reads it. |
| `doc`, `annotations`, `labels` | Text that is never evaluated. See [Metadata](#metadata). |

A registered kind may accept more keys of its own.

### Import facts

```toml
[fact.ac]
import = "whilst"  # reads ac from the exporter called whilst
type = "bool"

[fact.low_power]
import = { from = "whilst", fact = "on_battery" }
type = "bool"

[import.whilst]
facts = { lid_closed = "bool", charge = "double" }
```

An `import` fact reads one entry shared by another engine. The string form uses the local fact name at the exporter. The table form names both the exporter and its entry, which can also be a `rule:NAME` export. Two local facts can read the same entry. `[import.NAME]` declares several same-name facts at once, with their types. A local fact name can be declared only once across all files and import tables.

An import accepts `type` (default `dyn`), `transform`, `initial` and `event`. The received value, after any transform, must have the declared kind. A mismatch clears the value and status names the exporter, the remote fact and the expected and actual kinds. Imports accept every pushed occurrence when `event = true`. They cannot use `debounce`. If building the import's source fails, the fact is gone and the error is kept as the reason. An event import of an export that is not an event counts every update the transport delivers as an occurrence, so a transport must deliver resyncs (initial reads, reconnects, redelivery) with `Snapshot` set; `share.Update` sets it only for event exports, so the transport sets it for resyncs itself.

An import keeps the exporter's reported change time and guess state. Without a transform, the import's change time is exactly the exporter's: if the exporter reports none (a first reading, or a rule that has not changed since it started), the import has never changed and `since()` gives never. With a transform, the import adopts the exporter's change time only when its transformed value changes; an equal transformed value keeps the current change time and records no cause. The exception is a guess restored after a restart: the first equal reading that confirms it adopts the exporter's change time, since the importer may have missed updates while it was stopped. A transport applies exported entries with `share.Update` and event occurrences with `share.Occurrence`; an exported event delivered as a snapshot is recorded without counting an occurrence. `since()` treats a change time ahead of the local clock as zero elapsed time. A remembered import starts as a guess after a restart. Reloading an unchanged import keeps its current reading.

When the exporter disappears, its source reports that the fact is gone. The import loses its value and change time, and status shows the reason. Rules reading a gone import keep their current state, as for any fact without a value: a rule that matched stays matched, and status shows it waiting for the fact. A normal read error leaves the previous value in place. If an import has supplied neither a value nor a gone reason by the end of `settle` (a read error does not count), it goes away with the last read error if there was one, otherwise the reason `<from> has not reported`. A reload starts a new settle period for new or unreported imports, while the engine continues evaluating rules.

### expr facts

```toml
[fact.home]
expr = "ssid == 'home-net'"
type = "bool"        # optional
```

An `expr` fact is a CEL expression over other facts (the same language as rule conditions, see [Expressions](#expressions)). It is re-evaluated whenever its inputs change. `expr` facts may read each other, as long as they do not form a cycle. A value computed from a guess is itself a guess. `debounce` on an `expr` fact is often the best place for it, since it debounces the meaning rather than the raw reading.

### state facts

```toml
[fact.mode]
state = ["normal", "away"]   # allowed values; the first is the default

[fact.count]
state   = true               # any value
type    = "int"
initial = 0                  # required with state = true
```

A `state` fact is never read: only `set` actions in rules change it (see [Actions](#actions)). With a list, the value must be one of the listed strings, `type` defaults to `string`, and `initial` defaults to the first entry. With `state = true` any value of the fact's `type` is allowed, and `initial` is required. `state = false` is an error.

A state fact's value survives restarts and reboots (as long as it is still allowed), and a reload keeps it if it is still allowed by the new definition.

### state_machine facts

```toml
[fact.trip]
state_machine = ["idle", "waiting", "commuting", "settled"]  # the states; the first is the initial one
transitions = [
  { from = "idle", to = "waiting", when = "hotspot" },
  { from = ["idle", "waiting"], to = "commuting", when = "hotspot && !base_seen",
    do = [{ set = { mode = "away" } }] },
  { from = ["waiting", "commuting"], to = "settled", when = "on_base" },
  { from = "waiting", to = "settled", after = "15m" },
]
```

A `state_machine` fact holds one of its states, as a string, and only its transitions move it. `initial` may name another state to start in; `debounce` and `transform` are not allowed, and a `set` action cannot write it.

| Transition key | Meaning |
|---|---|
| `from` | A state, a list of states, or `"*"` for any state other than `to`. Required. |
| `to` | The state it moves to. Required; it may not be one of the `from` states. |
| `when` | A CEL condition. |
| `after` | A duration: the machine must have been in its current state at least this long. |
| `do` | Actions to run once each time the transition is taken: one action table or a list, as for rule `enter`. |
| `name` | Optional. Any string that is not blank and does not start with `#`, unique within the machine. It identifies the transition in status, in config errors and in the event log. Nothing in evaluation reads it. |
| `doc`, `annotations`, `labels` | Text that is never evaluated. See [Metadata](#metadata). |

A transition without a `name` is identified by its position from 1, as `#2` in the event log and `transition 2` in errors. A position shifts when transitions are added or removed, so give a transition that something watches a name:

```toml
transitions = [
  { name = "timeout", from = "waiting", to = "settled", after = "15m" },
]
```

Like `doc`, a name does not affect what is kept across a reload: a machine keeps its state as long as the state still exists.

A transition needs `when`, `after` or both. In each evaluation, the first transition in file order that leaves the current state and whose `when` and `after` hold is taken; then the transitions are checked again from the new state, so a chain of transitions whose conditions already hold happens at once (each one runs its own `do`). A machine takes at most as many transitions in one evaluation as it has states; one that keeps moving stops there with an error in status and goes on at the next `tick`.

State machines are computed in the same order as `expr` facts: an `expr` fact may read a machine, and a machine's `when` may read `expr` facts, but not both ways round (that is a cycle, and an error). So a fact computed from a machine already has the machine's new state in the evaluation where it moved. `after` is scheduled exactly, like a `since()` comparison. A `when` that reads a fact whose value is still a guess, or that cannot be evaluated, does not hold.

`since('trip')` is the time since the machine last moved; `after` counts from the same moment, or, before the machine has moved, from when whilst first evaluated it. A machine keeps its state across a restart of whilst and across a reload (as long as the state still exists), and starts over in its initial state after a reboot.

### Event facts

Most facts are values: an update with the same value as before changes nothing. A fact with `event = true` is a stream of occurrences instead, for sources such as a button press or a signal that says "something happened". Every arrival counts, even with the same value:

- `since('button')` counts from the last occurrence, using the exporter's time for an imported event.
- The fact's value is the value of the last occurrence. Reading it in a condition is rarely what you want, since it stays that way; compiling the config warns about it outside `on` rules.
- A rule with `on` runs its actions once per occurrence (see [Rules](#rules)).

## Exports

```toml
export = ["ac", "rule:quiet"]
```

All files can contribute to this list. Repeated entries are included once. A name refers to a fact, or to a rule when prefixed with `rule:`. Unknown names and temporary rule names starting with `ensure:` are errors. A rule export is a boolean with the rule's last match change time. A rule counts as matched while it holds or lingers. A rule with `on` never matches, so exporting it is an error. A rule export is a guess (provisional) while the rule waits for a first reading of a fact and before its first evaluation, and importers treat it like any other guess.

An export cannot depend on an import. The compiler traces expression and state machine inputs, rule conditions and event triggers, and every rule `enter` or `exit` or transition `do` that sets a state fact. If it finds a path to an import, the error shows the chain. For example, exporting `mode` fails if a rule reads an import and sets `mode`.

## Rules

```toml
[[rule]]
name     = "focus"            # optional
while    = "mode == 'focus'"  # required, except with on
on       = "button"           # optional: see below
hold     = "busy"             # optional
linger   = "1m"               # optional
priority = 10                 # optional
enter    = [{ set = { mode = "away" } }]   # optional
exit     = [{ set = { mode = "normal" } }] # optional
# any other key is an output the application registered
```

| Key | Meaning |
|---|---|
| `name` | A non-empty string, unique among rules. Rule state is kept by name. Names starting with `ensure:` are reserved for temporary rules. Without a name, the rule is [named after its content](#unnamed-rules). |
| `while` | A CEL condition (it must be a `bool`). While it is true the rule matches: its outputs are held. Required, except in a rule with `on`. |
| `on` | The name of an [event fact](#event-facts). The rule then runs its `enter` actions when the event occurs and `while` (if given) holds at that moment. See below. |
| `hold` | A CEL condition that keeps a matching rule matching while it is true, even when `while` is not. The rule starts only on `while`. This gives hysteresis: `while = "battery < 20"` with `hold = "battery < 30"`. |
| `linger` | A positive duration: the rule keeps matching this long after its condition (`while`, or `hold` if it has one) turns false. If the condition turns true again within that time, the rule simply carries on, with no exit or enter actions. |
| `priority` | An integer. Rules are evaluated and listed highest first, ties in file order. Temporary rules come before every config rule. |
| `enter`, `exit` | Actions to run once when the rule starts or stops matching: one action table, or a list of them. |
| `doc`, `annotations`, `labels` | Text that is never evaluated. See [Metadata](#metadata). |

Every other key is an output. The application registers outputs by name and parses their values; a key that is neither one of the above nor an output is an error that lists the outputs there are.

When several rules match, each output gets the claims of all of them and holds their union.

### Rules with on

```toml
[[rule]]
name  = "dock-button"
on    = "button"
while = "docked"
enter = [{ set = { mode = "away" } }]
```

A rule with `on` reacts to occurrences of an event fact rather than holding something while a condition is true. It needs `enter` actions and can have nothing to undo: no `exit`, `hold`, `linger` or outputs. Its `while` is checked against the facts at the moment the occurrence is evaluated; if it reads a fact whose value is still a guess, the occurrence is ignored. Occurrences that arrive before the engine has settled at start are evaluated once it has. Occurrences that arrive before the engine next evaluates run the actions once. Usually that means only occurrences a few milliseconds apart, but the gap can be longer while the engine is busy or holding back evaluation for a batch of updates (up to a second).

### Causes

When a rule starts or stops matching, a rule with `on` fires, or a state machine takes a transition, the engine records why: the facts it depends on that changed (directly, or through `expr` facts and state machines it reads), with their old and new values and who changed them (a rule's `set` action, a transition), or else something like `since('ac') passed 30m0s`, `linger of 1m0s ended`, `the time of day`, `config reloaded`. Status shows the cause of each rule's last change, logs include it, and the application's action runner may receive it with the actions.

If a condition cannot be evaluated (a fact it reads has no value yet, say), the rule keeps its current state and status shows the error. A rule whose condition reads a fact whose value is still a guess also keeps its state until the fact has really been read.

### Actions

An action is a table with exactly one key naming its kind, plus that kind's own keys. The library defines one kind, `set`; the application registers the others.

```toml
enter = [{ set = { mode = "away", count = 1 } }]
```

`set` writes state facts: each key must be a `state` fact, and each value must be allowed for it (it is converted to the fact's type first). Set actions are applied immediately, before the rule's other actions are handed to the application, so the next evaluation already sees the new state. A change made by a set action can start or stop other rules in the same evaluation; this repeats up to 8 times, so rules that keep flipping each other cannot hang the engine.

The other actions of a rule run in the order listed, and one rule's exit actions are queued before the next rule's enter actions.

### Unnamed rules

A rule without a `name` is named `rule-` followed by the first 8 hex digits of a SHA-256 hash of its content: `while`, `on`, `hold`, its outputs and its `enter` and `exit` actions (not `priority`, `linger`, `doc`, `annotations` or `labels`). Two rules with the same content get `-2`, `-3` and so on after the first. Because the name follows the content rather than the position, reordering rules keeps each rule's state, but editing a rule's content makes it a new rule (the old one stops matching and runs its exit actions). Give rules with actions a name.

## Metadata

Facts, rules and state machine transitions accept three keys whose values whilst never evaluates:

```toml
[[rule]]
name        = "may:merge"
while       = "gate_fast && gate_checks_green"
doc         = "Merge is allowed once every merge gate holds at the head commit."
annotations = { "caterflow/move" = "merge" }
labels      = { group = "lifecycle" }
```

| Key | Meaning |
|---|---|
| `doc` | Prose for people: what the fact, rule or transition is for, or what to do when it does not hold. Status shows it. Shorthand for the annotation `doc`; setting both is an error. |
| `annotations` | A table of strings, for people and tools. Unprefixed keys (such as `doc`) are reserved for whilst; an application or user should prefix its own, like `"caterflow/move"`. |
| `labels` | A table of strings that identify the fact, rule or transition. Whilst parses and keeps them but does not use them yet. |

Status carries all three, and an application can read them from the config. Editing them never changes behaviour, and it does not rename an [unnamed rule](#unnamed-rules).

## Expressions

Conditions, `hold`, `expr` facts and transforms are [CEL](https://github.com/google/cel-spec/blob/master/doc/langdef.md). Facts are variables, typed by their `type`. A fact without a value is absent, which makes an expression that reads it fail to evaluate (and a rule keep its state) rather than read a default.

On top of standard CEL (which includes `duration('30m')` and `timestamp('...')`):

| Name | Meaning |
|---|---|
| `since('fact')` | How long ago the fact last changed, as a duration. The argument must be a literal fact name. A fact never seen to change (since it was first read) counts as having changed about a hundred years ago, so every "within the last X" test is false. |
| `now` | The current time, as a timestamp. |
| `hour`, `minute` | The local time of day, as integers. |
| `weekday` | The local day of the week: 1 for Monday through 7 for Sunday. |

Transforms see only `value`, the raw value from the source; they cannot read facts or the clock.

### Time

A comparison of `since('fact')` with a literal duration, such as `since('ac') < duration('30m')` (with `<`, `<=`, `>` or `>=`, either way round), is scheduled exactly: the engine works out when it will flip and wakes up then, so nothing polls. Any other use of the clock (`now`, `hour`, `minute`, `weekday`, or `since()` used some other way) is re-evaluated every `tick`, and compiling the config gives a warning that says so.

### Reserved names

These cannot be used as fact names: `now`, `hour`, `minute`, `weekday`, `value`, `since`, `duration`, `timestamp`, and CEL's keywords and literals: `true`, `false`, `null`, `in`, `as`, `break`, `const`, `continue`, `else`, `for`, `function`, `if`, `import`, `let`, `loop`, `package`, `namespace`, `return`, `var`, `void`, `while`.

Rule keys (`name`, `while`, `on`, `hold`, `priority`, `linger`, `enter`, `exit`, `doc`, `annotations`, `labels`) cannot be output names. Neither can a name containing a colon: the event log names an output item `OUTPUT:KEY` (such as `inhibit:sleep`), and the key may itself contain colons, so the first colon must end the output name. Compile rejects such an output.

## Persistence

With a state path set, the engine remembers fact values and when they last changed (so `since()` survives a restart), whether each rule matched, what each output saved, and temporary rules that are not tied to a caller. After a reboot (a different boot id), remembered values of facts that are read are only guesses until read again, those of other facts (except state facts) are dropped in favour of `initial`, and rule and output state starts fresh, so enter actions run again. An application that gives no boot id never restores rule or output state.
