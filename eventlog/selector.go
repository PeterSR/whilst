package eventlog

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

const (
	// MaxSelectors bounds the selectors in one filter.
	MaxSelectors = 64
	// maxSelectorField bounds each selector string.
	maxSelectorField = 4096
	// maxSelectorsJSON bounds the JSON text ParseSelectorsJSON accepts.
	maxSelectorsJSON = 1 << 20
)

// Selector picks events. Kind is a path.Match glob over the event kind ("" is
// the same as "*"). Name and State, when not nil, must equal the event's Name
// and State exactly. A temporary rule's name matches all its ids. Several
// selectors in a filter are ORed.
//
// A removal event (Detail "removed" is true: a track that disappeared) is
// picked only by a selector without a State. Its State field reads "removed"
// but that is not a state the track had, so "=removed" never matches a removal
// event; it matches a track whose value really is "removed".
type Selector struct {
	Kind  string  `json:"kind,omitempty"`
	Name  *string `json:"name,omitempty"`
	State *string `json:"state,omitempty"`
}

// Validate checks the glob and the fields. A State on a kind glob that
// matches only edge kinds is an error, except machine.moved, whose events
// have a State. A Name is never empty.
func (s Selector) Validate() error {
	if len(s.Kind) > maxSelectorField || (s.Name != nil && len(*s.Name) > maxSelectorField) ||
		(s.State != nil && len(*s.State) > maxSelectorField) {
		return errors.New("selector field too long")
	}
	if _, err := path.Match(s.Kind, ""); err != nil {
		return fmt.Errorf("kind glob %q: %w", s.Kind, err)
	}
	if s.Name != nil && *s.Name == "" {
		return errors.New("selector has an empty name")
	}
	if s.State != nil && !kindHasState(s.globOrAll()) {
		return fmt.Errorf("kind %q only matches edge events, which have no state", s.Kind)
	}
	return nil
}

func (s Selector) globOrAll() string {
	if s.Kind == "" {
		return "*"
	}
	return s.Kind
}

// MatchesLevel reports whether the level is picked by the selector: the kind
// glob matches the level's kind, and the name and state, when set, match
// exactly. A level's ID is ignored.
func (s Selector) MatchesLevel(l Level) bool {
	return s.Matches(Event{Kind: l.Kind, Name: l.Name, State: l.State})
}

// Matches reports whether the event is picked by the selector. A selector
// with a bad glob matches nothing.
func (s Selector) Matches(e Event) bool {
	if ok, err := path.Match(s.globOrAll(), e.Kind); err != nil || !ok {
		return false
	}
	if s.Name != nil && *s.Name != e.Name {
		return false
	}
	if s.State != nil {
		if removed, _ := e.Detail["removed"].(bool); removed || *s.State != e.State {
			return false
		}
	}
	return true
}

// ParseSelector parses "KIND[:NAME][=STATE]". The kind is a glob and never
// contains ':' or '=', so the first ':' starts the name. The first '=' after
// the name starts the state, so a state may contain '='. The kind and a name
// that is present must not be empty. An empty state ("KIND=") matches events
// whose state is empty. A name containing '=' needs the JSON form.
func ParseSelector(str string) (Selector, error) {
	var s Selector
	if len(str) > maxSelectorField {
		return s, errors.New("selector too long")
	}
	rest := str
	// The kind ends at the first ':' or '='.
	i := strings.IndexAny(rest, ":=")
	if i < 0 {
		s.Kind, rest = rest, ""
	} else {
		s.Kind, rest = rest[:i], rest[i:]
	}
	if s.Kind == "" {
		return Selector{}, fmt.Errorf("selector %q: empty kind", str)
	}
	if strings.HasPrefix(rest, ":") {
		rest = rest[1:]
		name := rest
		if j := strings.IndexByte(rest, '='); j >= 0 {
			name, rest = rest[:j], rest[j:]
		} else {
			rest = ""
		}
		s.Name = &name
	}
	if strings.HasPrefix(rest, "=") {
		state := rest[1:]
		s.State = &state
	}
	if err := s.Validate(); err != nil {
		return Selector{}, fmt.Errorf("selector %q: %w", str, err)
	}
	return s, nil
}

// ParseSelectorsJSON parses a filter: a JSON list of selector objects
// {"kind": GLOB, "name": NAME, "state": STATE}, each field optional. Blank
// text, "null" and "[]" give no selectors, which select every event. Unknown
// fields are errors. At most MaxSelectors selectors are accepted.
func ParseSelectorsJSON(str string) ([]Selector, error) {
	if len(str) > maxSelectorsJSON {
		return nil, errors.New("filter too long")
	}
	if strings.TrimSpace(str) == "" {
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(str))
	dec.DisallowUnknownFields()
	var raw []*Selector
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("filter: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("filter: trailing data after the list")
	}
	if len(raw) > MaxSelectors {
		return nil, fmt.Errorf("filter: more than %d selectors", MaxSelectors)
	}
	var sels []Selector
	for i, p := range raw {
		if p == nil {
			return nil, fmt.Errorf("filter entry %d: null selector", i)
		}
		sels = append(sels, *p)
	}
	for i, s := range sels {
		if err := s.Validate(); err != nil {
			return nil, fmt.Errorf("filter entry %d: %w", i, err)
		}
	}
	return sels, nil
}
