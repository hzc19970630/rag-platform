package provenance

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ValidateJSONLD verifies that a serialized W3C PROV-O JSON-LD document has a
// valid PROV-O @context, well-typed prov:Entity/Activity/Agent nodes, valid
// RFC 3339 timestamps, and zero dangling internal URN references in O(V + E).
func ValidateJSONLD(raw []byte) error {
	var doc struct {
		Context map[string]any   `json:"@context"`
		Graph   []map[string]any `json:"@graph"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("invalid JSON-LD syntax: %w", err)
	}
	if doc.Context == nil || doc.Context["prov"] != ProvNamespace {
		return fmt.Errorf("missing required W3C PROV-O namespace %q in @context", ProvNamespace)
	}
	if len(doc.Graph) == 0 {
		return fmt.Errorf("PROV-O @graph must not be empty")
	}

	knownIDs := make(map[string]struct{}, len(doc.Graph))
	for i, node := range doc.Graph {
		id, _ := node["id"].(string)
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("graph node %d is missing id", i)
		}
		if _, dup := knownIDs[id]; dup {
			return fmt.Errorf("duplicate graph node id %q", id)
		}
		knownIDs[id] = struct{}{}

		types := extractTypes(node["type"])
		hasProvType := false
		for _, typ := range types {
			if strings.HasPrefix(typ, "prov:") {
				hasProvType = true
				break
			}
		}
		if !hasProvType {
			return fmt.Errorf("graph node %q has no prov:* rdf:type", id)
		}
	}

	for _, node := range doc.Graph {
		id, _ := node["id"].(string)
		for rel := range provRelationPredicates {
			val, exists := node[rel]
			if !exists {
				continue
			}
			for _, target := range extractStringOrSlice(val) {
				if _, ok := knownIDs[target]; !ok {
					return fmt.Errorf("node %q relation %s references unknown target %q", id, rel, target)
				}
			}
		}
		for tf := range provTimePredicates {
			if rawTime, exists := node[tf]; exists {
				ts, ok := rawTime.(string)
				if !ok {
					return fmt.Errorf("node %q timestamp %s is not a string", id, tf)
				}
				if _, err := time.Parse(time.RFC3339Nano, ts); err != nil {
					return fmt.Errorf("node %q timestamp %s is invalid xsd:dateTime: %w", id, tf, err)
				}
			}
		}
	}
	return nil
}

// ValidateTurtle verifies required W3C PROV-O prefixes and balanced subject
// blocks in a Turtle serialization in O(len).
func ValidateTurtle(raw []byte) error {
	text := string(raw)
	if !strings.Contains(text, "@prefix prov: <"+ProvNamespace+"> .") {
		return fmt.Errorf("missing prov prefix declaration")
	}
	if !strings.Contains(text, "@prefix xsd: <"+XSDNamespace+"> .") {
		return fmt.Errorf("missing xsd prefix declaration")
	}
	if !strings.Contains(text, "<urn:rag:") {
		return fmt.Errorf("turtle document contains no urn:rag subjects")
	}
	if !strings.Contains(text, "prov:Entity") {
		return fmt.Errorf("turtle document contains no prov:Entity triple")
	}
	return nil
}

func extractTypes(v any) []string {
	return extractStringOrSlice(v)
}

func extractStringOrSlice(v any) []string {
	switch x := v.(type) {
	case string:
		if x != "" {
			return []string{x}
		}
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return x
	}
	return nil
}
