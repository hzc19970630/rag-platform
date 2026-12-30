package identity

import (
	"fmt"
	"net/http"
	"strings"
)

const (
	scimMaxFilterLength = 4096
	scimMaxFilterTokens = 64
	scimMaxFilterDepth  = 8
)

type scimColumnSpec struct {
	column          string
	caseInsensitive bool
	isBool          bool
}

var scimUserFilterColumns = map[string]scimColumnSpec{
	"username":        {column: "user_name", caseInsensitive: true},
	"externalid":      {column: "external_id"},
	"id":              {column: "user_id"},
	"displayname":     {column: "display_name", caseInsensitive: true},
	"emails":          {column: "email", caseInsensitive: true},
	"emails.value":    {column: "email", caseInsensitive: true},
	"name.givenname":  {column: "given_name", caseInsensitive: true},
	"name.familyname": {column: "family_name", caseInsensitive: true},
	"active":          {column: "active", isBool: true},
}

var scimGroupFilterColumns = map[string]scimColumnSpec{
	"displayname": {column: "display_name", caseInsensitive: true},
	"externalid":  {column: "external_id"},
	"id":          {column: "id"},
}

type scimTokenKind int

const (
	scimTokWord scimTokenKind = iota
	scimTokString
	scimTokLParen
	scimTokRParen
)

type scimToken struct {
	kind  scimTokenKind
	value string
}

// buildSCIMFilterSQL parses an RFC 7644 §3.4.2.2 filter into a strictly
// parameterized SQL clause using a closed column allowlist.
func buildSCIMFilterSQL(raw string, allowed map[string]scimColumnSpec) (string, []any, error) {
	if len(raw) > scimMaxFilterLength {
		return "", nil, newSCIMError(http.StatusBadRequest, "invalidFilter", "filter expression exceeds maximum length")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil, nil
	}
	tokens, err := tokenizeSCIMFilter(trimmed)
	if err != nil {
		return "", nil, err
	}
	if len(tokens) == 0 {
		return "", nil, nil
	}
	parser := &scimFilterParser{tokens: tokens, allowed: allowed}
	sqlExpr, args, err := parser.parseOr(0)
	if err != nil {
		return "", nil, err
	}
	if parser.pos != len(parser.tokens) {
		return "", nil, newSCIMError(http.StatusBadRequest, "invalidFilter", fmt.Sprintf("unexpected filter token %q", parser.tokens[parser.pos].value))
	}
	return sqlExpr, args, nil
}

func tokenizeSCIMFilter(input string) ([]scimToken, error) {
	if len(input) > scimMaxFilterLength {
		return nil, newSCIMError(http.StatusBadRequest, "invalidFilter", "filter expression exceeds maximum length")
	}
	var tokens []scimToken
	for i := 0; i < len(input); {
		ch := input[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
			i++
			continue
		}
		if len(tokens) >= scimMaxFilterTokens {
			return nil, newSCIMError(http.StatusBadRequest, "invalidFilter", "filter expression is too complex")
		}
		switch ch {
		case '(':
			tokens = append(tokens, scimToken{kind: scimTokLParen, value: "("})
			i++
		case ')':
			tokens = append(tokens, scimToken{kind: scimTokRParen, value: ")"})
			i++
		case '"', '\'':
			quote := ch
			i++
			var sb strings.Builder
			closed := false
			for i < len(input) {
				c := input[i]
				if c == '\\' && i+1 < len(input) {
					sb.WriteByte(input[i+1])
					i += 2
					continue
				}
				if c == quote {
					closed = true
					i++
					break
				}
				sb.WriteByte(c)
				i++
			}
			if !closed {
				return nil, newSCIMError(http.StatusBadRequest, "invalidFilter", "unterminated quoted string in filter")
			}
			tokens = append(tokens, scimToken{kind: scimTokString, value: sb.String()})
		default:
			start := i
			inBracket := false
			var quote byte
			for i < len(input) {
				c := input[i]
				if quote != 0 {
					if c == '\\' && i+1 < len(input) {
						i += 2
						continue
					}
					if c == quote {
						quote = 0
					}
					i++
					continue
				}
				if inBracket {
					if c == '"' || c == '\'' {
						quote = c
					} else if c == ']' {
						inBracket = false
					}
					i++
					continue
				}
				if c == '[' {
					inBracket = true
					i++
					continue
				}
				if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '(' || c == ')' {
					break
				}
				i++
			}
			if inBracket || quote != 0 {
				return nil, newSCIMError(http.StatusBadRequest, "invalidFilter", "unterminated valuePath bracket in filter")
			}
			tokens = append(tokens, scimToken{kind: scimTokWord, value: input[start:i]})
		}
	}
	return tokens, nil
}

type scimFilterParser struct {
	tokens  []scimToken
	pos     int
	allowed map[string]scimColumnSpec
}

func (p *scimFilterParser) parseOr(depth int) (string, []any, error) {
	if depth > scimMaxFilterDepth {
		return "", nil, newSCIMError(http.StatusBadRequest, "invalidFilter", "filter nesting exceeds limit")
	}
	leftSQL, args, err := p.parseAnd(depth)
	if err != nil {
		return "", nil, err
	}
	for p.pos < len(p.tokens) && p.tokens[p.pos].kind == scimTokWord && strings.EqualFold(p.tokens[p.pos].value, "or") {
		p.pos++
		rightSQL, rightArgs, err := p.parseAnd(depth)
		if err != nil {
			return "", nil, err
		}
		leftSQL = "(" + leftSQL + " OR " + rightSQL + ")"
		args = append(args, rightArgs...)
	}
	return leftSQL, args, nil
}

func (p *scimFilterParser) parseAnd(depth int) (string, []any, error) {
	leftSQL, args, err := p.parseTerm(depth)
	if err != nil {
		return "", nil, err
	}
	for p.pos < len(p.tokens) && p.tokens[p.pos].kind == scimTokWord && strings.EqualFold(p.tokens[p.pos].value, "and") {
		p.pos++
		rightSQL, rightArgs, err := p.parseTerm(depth)
		if err != nil {
			return "", nil, err
		}
		leftSQL = "(" + leftSQL + " AND " + rightSQL + ")"
		args = append(args, rightArgs...)
	}
	return leftSQL, args, nil
}

func (p *scimFilterParser) parseTerm(depth int) (string, []any, error) {
	if p.pos >= len(p.tokens) {
		return "", nil, newSCIMError(http.StatusBadRequest, "invalidFilter", "unexpected end of filter")
	}
	if p.tokens[p.pos].kind == scimTokLParen {
		p.pos++
		expr, args, err := p.parseOr(depth + 1)
		if err != nil {
			return "", nil, err
		}
		if p.pos >= len(p.tokens) || p.tokens[p.pos].kind != scimTokRParen {
			return "", nil, newSCIMError(http.StatusBadRequest, "invalidFilter", "missing closing parenthesis in filter")
		}
		p.pos++
		return "(" + expr + ")", args, nil
	}
	attrTok := p.tokens[p.pos]
	if attrTok.kind != scimTokWord {
		return "", nil, newSCIMError(http.StatusBadRequest, "invalidFilter", "expected attribute name in filter")
	}
	p.pos++
	normalizedAttr := normalizeSCIMFilterAttr(attrTok.value)
	spec, ok := p.allowed[normalizedAttr]
	if !ok {
		return "", nil, newSCIMError(http.StatusBadRequest, "invalidFilter", fmt.Sprintf("unsupported filter attribute %q", attrTok.value))
	}
	if p.pos >= len(p.tokens) || p.tokens[p.pos].kind != scimTokWord {
		return "", nil, newSCIMError(http.StatusBadRequest, "invalidFilter", "expected operator in filter")
	}
	op := strings.ToLower(p.tokens[p.pos].value)
	p.pos++
	if op == "pr" {
		if spec.isBool {
			return spec.column + " IS NOT NULL", nil, nil
		}
		return "(" + spec.column + " IS NOT NULL AND " + spec.column + " <> '')", nil, nil
	}
	if p.pos >= len(p.tokens) {
		return "", nil, newSCIMError(http.StatusBadRequest, "invalidFilter", "expected comparison value in filter")
	}
	valTok := p.tokens[p.pos]
	if valTok.kind != scimTokString && valTok.kind != scimTokWord {
		return "", nil, newSCIMError(http.StatusBadRequest, "invalidFilter", "invalid comparison value in filter")
	}
	p.pos++
	if spec.isBool {
		boolVal, ok := parseSCIMBoolString(valTok.value)
		if !ok {
			return "", nil, newSCIMError(http.StatusBadRequest, "invalidFilter", fmt.Sprintf("attribute %q requires a boolean value", attrTok.value))
		}
		switch op {
		case "eq":
			return spec.column + " = ?", []any{boolVal}, nil
		case "ne":
			return spec.column + " <> ?", []any{boolVal}, nil
		default:
			return "", nil, newSCIMError(http.StatusBadRequest, "invalidFilter", fmt.Sprintf("unsupported boolean operator %q", op))
		}
	}
	return buildSCIMStringPredicate(spec, op, valTok.value)
}

func buildSCIMStringPredicate(spec scimColumnSpec, op, value string) (string, []any, error) {
	col := spec.column
	cmp := value
	if spec.caseInsensitive {
		col = "LOWER(" + spec.column + ")"
		cmp = strings.ToLower(value)
	}
	switch op {
	case "eq":
		return col + " = ?", []any{cmp}, nil
	case "ne":
		return col + " <> ?", []any{cmp}, nil
	case "co":
		return col + ` LIKE ? ESCAPE '\'`, []any{"%" + escapeLikeLiteral(cmp) + "%"}, nil
	case "sw":
		return col + ` LIKE ? ESCAPE '\'`, []any{escapeLikeLiteral(cmp) + "%"}, nil
	case "ew":
		return col + ` LIKE ? ESCAPE '\'`, []any{"%" + escapeLikeLiteral(cmp)}, nil
	default:
		return "", nil, newSCIMError(http.StatusBadRequest, "invalidFilter", fmt.Sprintf("unsupported filter operator %q", op))
	}
}

func escapeLikeLiteral(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(value)
}

func normalizeSCIMFilterAttr(raw string) string {
	attr := stripSCIMSchemaPrefix(strings.TrimSpace(raw))
	lower := strings.ToLower(attr)
	// Collapse valuePath forms such as emails[type eq "work"].value -> emails.value.
	if open := strings.IndexByte(lower, '['); open >= 0 {
		if closeIdx := strings.IndexByte(lower[open:], ']'); closeIdx >= 0 {
			lower = lower[:open] + lower[open+closeIdx+1:]
		}
	}
	return lower
}

func stripSCIMSchemaPrefix(attr string) string {
	prefixes := []string{
		"urn:ietf:params:scim:schemas:core:2.0:User:",
		"urn:ietf:params:scim:schemas:core:2.0:Group:",
	}
	for _, prefix := range prefixes {
		if len(attr) > len(prefix) && strings.EqualFold(attr[:len(prefix)], prefix) {
			return attr[len(prefix):]
		}
	}
	return attr
}

func parseSCIMBoolString(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}
