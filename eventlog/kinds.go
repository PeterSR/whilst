package eventlog

import "path"

// LevelKinds lists the kinds whose events change a level (a state that
// lasts). Events of these kinds have a State.
var LevelKinds = []string{
	"rule.match",
	"rule.phase",
	"rule.health",
	"machine.state",
	"machine.health",
	"fact.value",
	"fact.quality",
	"fact.health",
	"output.held",
	"output.health",
	"engine.config",
}

// EdgeKinds lists the kinds of edges (moments a diff cannot see). Events of
// these kinds have no State, except machine.moved, whose State is the new
// state.
var EdgeKinds = []string{
	"rule.fired",
	"rule.flipped",
	"machine.moved",
	"event.occurred",
	"temp.added",
	"temp.ended",
	"engine.started",
	"engine.reloaded",
	"engine.stopping",
}

// kindHasState reports whether a glob can match a kind whose events carry a
// State: any level kind, or machine.moved.
func kindHasState(glob string) bool {
	for _, k := range LevelKinds {
		if ok, _ := path.Match(glob, k); ok {
			return true
		}
	}
	ok, _ := path.Match(glob, "machine.moved")
	return ok
}
