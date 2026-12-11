package config

import "fmt"

// Keys every fact, rule and transition accepts for text whilst does not
// evaluate. doc is shorthand for the annotation "doc".
const (
	KeyDoc         = "doc"
	KeyAnnotations = "annotations"
	KeyLabels      = "labels"
)

// metadataKeys are the keys parseMetadata reads.
var metadataKeys = []string{KeyDoc, KeyAnnotations, KeyLabels}

// Metadata holds the text attached to a fact, rule or transition that whilst
// does not evaluate.
type Metadata struct {
	// Annotations are free text for people and tools, by key. The key
	// "doc" is the prose status shows (see Doc); other unprefixed keys are
	// reserved for whilst, and applications prefix theirs, like
	// "caterflow/move".
	Annotations map[string]string
	// Labels are identifying key/value pairs. Whilst reads them for
	// nothing yet; they are parsed and kept so that configs can carry them.
	Labels map[string]string
}

// Doc returns the annotation "doc" (set by the doc key or under
// annotations), or "".
func (m Metadata) Doc() string { return m.Annotations[KeyDoc] }

// parseMetadata reads doc, annotations and labels from t.
func parseMetadata(t map[string]any) (Metadata, error) {
	var m Metadata
	var err error
	if v, ok := t[KeyAnnotations]; ok {
		if m.Annotations, err = stringMap(v); err != nil {
			return m, fmt.Errorf("annotations: %w", err)
		}
	}
	if v, ok := t[KeyLabels]; ok {
		if m.Labels, err = stringMap(v); err != nil {
			return m, fmt.Errorf("labels: %w", err)
		}
	}
	if v, ok := t[KeyDoc]; ok {
		s, ok := v.(string)
		if !ok {
			return m, fmt.Errorf("doc must be a string")
		}
		if _, dup := m.Annotations[KeyDoc]; dup {
			return m, fmt.Errorf("doc is set both as doc and under annotations; use one")
		}
		if m.Annotations == nil {
			m.Annotations = map[string]string{}
		}
		m.Annotations[KeyDoc] = s
	}
	return m, nil
}

// stringMap accepts a table of strings with non-empty keys. Empty tables
// give nil.
func stringMap(v any) (map[string]string, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("must be a table of strings, like { \"app/key\" = \"value\" }")
	}
	if len(m) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(m))
	for _, k := range sortedKeys(m) {
		if k == "" {
			return nil, fmt.Errorf("keys must not be empty")
		}
		s, ok := m[k].(string)
		if !ok {
			return nil, fmt.Errorf("%s must be a string", k)
		}
		out[k] = s
	}
	return out, nil
}
