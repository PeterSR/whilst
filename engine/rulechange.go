package engine

import "time"

// RuleChange reports a change of a rule's matched state, or a run of a rule
// with on. See Deps.OnRule.
type RuleChange struct {
	Name string
	// Matched is the new state, the same as RuleStatus.Matched: true while
	// the rule holds or lingers. It is false for the run of a rule with on.
	Matched bool
	// Fired is set when a rule with on ran its actions, once per run.
	Fired bool
	// At is the engine's time of the change (the rule's Since, or when it
	// fired), not the wall clock at delivery.
	At time.Time
	// Cause is the text status and why show for the change, if any.
	Cause string
}

// ruleChanged reports a change to Deps.OnRule, and counts it for
// rule.flipped events.
func (e *Engine) ruleChanged(r *rule, matched, fired bool, t time.Time) {
	if !fired {
		e.noteFlip(r, matched, t)
	}
	if e.deps.OnRule == nil {
		return
	}
	e.deps.OnRule(RuleChange{Name: r.Def.Name, Matched: matched, Fired: fired, At: t, Cause: causeText(r.Cause)})
}
