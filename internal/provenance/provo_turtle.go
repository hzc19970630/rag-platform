package provenance

import (
	"bytes"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// RenderAnswerTurtle renders an AnswerProvenance into deterministic W3C PROV-O
// RDF/Turtle in O(N) time directly from the canonical graph representation.
func RenderAnswerTurtle(p AnswerProvenance) ([]byte, int, error) {
	nodes := buildAnswerGraphNodes(p)
	return renderNodesTurtle(nodes), len(nodes), nil
}

// RenderSnapshotTurtle renders a PointInTimeSnapshot into deterministic W3C
// PROV-O RDF/Turtle in O(N) time.
func RenderSnapshotTurtle(s PointInTimeSnapshot) ([]byte, int, error) {
	nodes := buildSnapshotGraphNodes(s)
	return renderNodesTurtle(nodes), len(nodes), nil
}

var provRelationPredicates = map[string]string{
	"wasGeneratedBy":    "prov:wasGeneratedBy",
	"used":              "prov:used",
	"wasDerivedFrom":    "prov:wasDerivedFrom",
	"wasAttributedTo":   "prov:wasAttributedTo",
	"wasAssociatedWith": "prov:wasAssociatedWith",
	"hadPrimarySource":  "prov:hadPrimarySource",
	"wasInformedBy":     "prov:wasInformedBy",
	"hadMember":         "prov:hadMember",
}

var provTimePredicates = map[string]string{
	"startedAtTime":   "prov:startedAtTime",
	"endedAtTime":     "prov:endedAtTime",
	"generatedAtTime": "prov:generatedAtTime",
}

func renderNodesTurtle(nodes []map[string]any) []byte {
	var buf bytes.Buffer
	buf.WriteString("@prefix prov: <" + ProvNamespace + "> .\n")
	buf.WriteString("@prefix xsd: <" + XSDNamespace + "> .\n")
	buf.WriteString("@prefix rag: <" + RAGNamespace + "> .\n\n")

	for _, node := range nodes {
		id, _ := node["id"].(string)
		if id == "" {
			continue
		}
		buf.WriteString("<" + id + ">")
		preds := make([]string, 0, len(node))

		// Emit rdf:type first for readable Turtle.
		if types, ok := node["type"].([]string); ok && len(types) > 0 {
			preds = append(preds, "a "+strings.Join(types, ", "))
		}

		// Collect remaining keys in deterministic sorted order.
		keys := make([]string, 0, len(node))
		for k := range node {
			if k == "id" || k == "type" {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)

		for _, k := range keys {
			val := node[k]
			if pred, isRel := provRelationPredicates[k]; isRel {
				switch v := val.(type) {
				case string:
					if v != "" {
						preds = append(preds, fmt.Sprintf("%s <%s>", pred, v))
					}
				case []string:
					if len(v) > 0 {
						uris := make([]string, 0, len(v))
						for _, u := range v {
							uris = append(uris, "<"+u+">")
						}
						preds = append(preds, fmt.Sprintf("%s %s", pred, strings.Join(uris, ", ")))
					}
				}
				continue
			}
			if pred, isTime := provTimePredicates[k]; isTime {
				if s, ok := val.(string); ok && s != "" {
					preds = append(preds, fmt.Sprintf(`%s "%s"^^xsd:dateTime`, pred, escapeTurtleString(s)))
				}
				continue
			}
			if strings.HasPrefix(k, "rag:") {
				if formatted, ok := formatTurtleValue(val); ok {
					preds = append(preds, fmt.Sprintf("%s %s", k, formatted))
				}
			}
		}

		if len(preds) == 0 {
			buf.WriteString(" a prov:Entity .\n\n")
			continue
		}
		for i, line := range preds {
			if i == 0 {
				buf.WriteString(" " + line)
			} else {
				buf.WriteString(" ;\n    " + line)
			}
		}
		buf.WriteString(" .\n\n")
	}
	return buf.Bytes()
}

func formatTurtleValue(val any) (string, bool) {
	switch v := val.(type) {
	case string:
		if v == "" {
			return "", false
		}
		return `"` + escapeTurtleString(v) + `"`, true
	case []string:
		if len(v) == 0 {
			return "", false
		}
		parts := make([]string, 0, len(v))
		for _, item := range v {
			parts = append(parts, `"`+escapeTurtleString(item)+`"`)
		}
		return strings.Join(parts, ", "), true
	case bool:
		return strconv.FormatBool(v), true
	case int:
		return strconv.Itoa(v), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case uint64:
		return strconv.FormatUint(v, 10), true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	default:
		return "", false
	}
}

func escapeTurtleString(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}
