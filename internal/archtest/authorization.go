package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"sort"
	"strings"
)

// AuthorizationBypass is one production statement that reaches around the
// resource-authorization seam.
type AuthorizationBypass struct {
	File   string
	Line   int
	Reason string
}

func (v AuthorizationBypass) String() string {
	return fmt.Sprintf("%s:%d: %s", v.File, v.Line, v.Reason)
}

// CheckAuthorization enforces the B6-b seam using Go AST inspection:
// handler-facing services resolve resource checks through
// authz.AuthorizeResource, which owns the target→policy-path mapping.
// Parsing the AST closes multiline selector, parenthesized call, inline block
// comment, and method-value capture bypasses while ignoring comments and
// string literals.
// Collection checks (AuthorizeKnowledgeBases), BuildScope, CanRead and
// FilterReadable are separate, allowed surfaces.
func CheckAuthorization(files []TenancyFile) []AuthorizationBypass {
	var violations []AuthorizationBypass
	for _, file := range files {
		normalized := path.Clean(strings.ReplaceAll(file.Path, "\\", "/"))
		if strings.HasSuffix(normalized, "_test.go") {
			continue
		}
		if strings.HasPrefix(normalized, "internal/authz/") {
			continue
		}
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, normalized, file.Source, parser.SkipObjectResolution)
		if err != nil {
			violations = append(violations, AuthorizationBypass{
				File:   normalized,
				Line:   1,
				Reason: fmt.Sprintf("failed to parse Go source for authorization check: %v", err),
			})
			continue
		}
		seen := map[string]struct{}{}
		add := func(pos token.Pos, reason string) {
			line := fset.Position(pos).Line
			key := fmt.Sprintf("%s:%d:%s", normalized, line, reason)
			if _, dup := seen[key]; dup {
				return
			}
			seen[key] = struct{}{}
			violations = append(violations, AuthorizationBypass{
				File:   normalized,
				Line:   line,
				Reason: reason,
			})
		}
		ast.Inspect(parsed, func(node ast.Node) bool {
			switch typed := node.(type) {
			case *ast.SelectorExpr:
				switch typed.Sel.Name {
				case "AuthorizeKnowledgeBase":
					add(typed.Sel.Pos(), "use authz.AuthorizeResource with an authz.ResourceTarget")
				case "Authorize":
					add(typed.Sel.Pos(), "resource checks must use authz.AuthorizeResource; only the authz package may call Authorize")
				case "resourcePath":
					add(typed.Sel.Pos(), "policy paths are built inside authz.AuthorizeResource")
				}
			case *ast.CallExpr:
				fun := unwrapParens(typed.Fun)
				if id, ok := fun.(*ast.Ident); ok {
					switch id.Name {
					case "AuthorizeKnowledgeBase":
						add(id.Pos(), "use authz.AuthorizeResource with an authz.ResourceTarget")
					case "resourcePath":
						add(id.Pos(), "policy paths are built inside authz.AuthorizeResource")
					}
				}
			}
			return true
		})
	}
	sort.Slice(violations, func(i, j int) bool {
		if violations[i].File != violations[j].File {
			return violations[i].File < violations[j].File
		}
		return violations[i].Line < violations[j].Line
	})
	return violations
}

func unwrapParens(expr ast.Expr) ast.Expr {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = paren.X
	}
}
