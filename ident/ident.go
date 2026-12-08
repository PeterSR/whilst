// Package ident holds the rules for fact names: which names are valid and
// which are reserved. It is separate from package expr so that checking a
// name does not load the expression language.
package ident

import (
	"fmt"
	"regexp"
)

// ClockVars lists the clock variables available in every expression. It
// returns a new slice on every call.
func ClockVars() []string { return []string{"now", "hour", "minute", "weekday"} }

// IsReserved reports whether name is reserved, so it cannot be used as a
// fact name: the clock variables, value (the input of a transform), the
// functions since, duration and timestamp, and CEL's keywords and literals.
func IsReserved(name string) bool { return reserved[name] }

var reserved = map[string]bool{
	"now": true, "hour": true, "minute": true, "weekday": true, "value": true,
	"since": true, "duration": true, "timestamp": true,
	// CEL keywords and literals.
	"true": true, "false": true, "null": true, "in": true, "as": true, "break": true,
	"const": true, "continue": true, "else": true, "for": true, "function": true,
	"if": true, "import": true, "let": true, "loop": true, "package": true,
	"namespace": true, "return": true, "var": true, "void": true, "while": true,
}

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Valid reports whether name can be used as a fact name.
func Valid(name string) error {
	if !identRe.MatchString(name) {
		return fmt.Errorf("%q is not a valid name (letters, digits and _, not starting with a digit)", name)
	}
	if reserved[name] {
		return fmt.Errorf("%q is a reserved name", name)
	}
	return nil
}
