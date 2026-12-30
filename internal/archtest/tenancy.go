// Package archtest also hosts the static tenancy gate. The gate scans raw SQL
// passed to Raw/Exec/Query/QueryRow and fails when a tenant-owned table is
// referenced without a tenant predicate. GORM chains are covered by code review
// and the tenantdb helpers; this check exists because raw SQL bypasses them.
package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
)

// TenantTables own a tenant_id column. The runtime catalog is the single
// source of truth so the callback, migration arrays and this gate cannot drift.
var TenantTables = tenantdb.TenantTables()

// tenantChildTables have no tenant_id and are scoped through their parent.
// A raw statement touching one of them must reference the parent table in the
// same statement (an EXISTS or JOIN).
var tenantChildTables = map[string][]string{
	"stage_runs":             {"pipeline_runs"},
	"projection_stage_runs":  {"projection_runs"},
	"projection_units":       {"projection_runs"},
	"knowledge_base_members": {"knowledge_bases"},
}

// TenancyFile is one Go source file handed to CheckTenancy. Path is
// repo-relative and uses forward slashes so allowlist entries are portable.
type TenancyFile struct {
	Path   string
	Source []byte
}

// TenancyViolation is one raw statement that can cross tenant boundaries.
type TenancyViolation struct {
	File   string
	Line   int
	Method string
	Tables []string
}

func (v TenancyViolation) String() string {
	return fmt.Sprintf("%s:%d: %s() on %s: add tenant_id or an allowlist entry with a reason",
		v.File, v.Line, v.Method, strings.Join(v.Tables, ", "))
}

// CheckTenancy scans the supplied files. Test files are ignored: synthetic
// fixtures and acceptance helpers are allowed to build deliberately unsafe SQL.
func CheckTenancy(files []TenancyFile) ([]TenancyViolation, error) {
	groups := map[string][]TenancyFile{}
	for _, file := range files {
		normalized := path.Clean(strings.ReplaceAll(file.Path, "\\", "/"))
		if strings.HasSuffix(normalized, "_test.go") {
			continue
		}
		groups[path.Dir(normalized)] = append(groups[path.Dir(normalized)], TenancyFile{Path: normalized, Source: file.Source})
	}
	directories := make([]string, 0, len(groups))
	for directory := range groups {
		directories = append(directories, directory)
	}
	sort.Strings(directories)

	var violations []TenancyViolation
	for _, directory := range directories {
		pkg, err := parsePackage(groups[directory])
		if err != nil {
			return nil, err
		}
		violations = append(violations, pkg.check()...)
	}
	return violations, nil
}

// LoadTenancyFiles reads every non-test Go file below the given directories.
// Paths in the result are relative to root and slash-separated, matching the
// tenancy allowlist keys.
func LoadTenancyFiles(root string, directories ...string) ([]TenancyFile, error) {
	var files []TenancyFile
	for _, directory := range directories {
		base := filepath.Join(root, filepath.FromSlash(directory))
		err := filepath.WalkDir(base, func(current string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				switch entry.Name() {
				case "vendor", "testdata", "node_modules":
					return filepath.SkipDir
				}
				if current != base && strings.HasPrefix(entry.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				return nil
			}
			relative, err := filepath.Rel(root, current)
			if err != nil {
				return err
			}
			source, err := os.ReadFile(current)
			if err != nil {
				return err
			}
			files = append(files, TenancyFile{Path: filepath.ToSlash(relative), Source: source})
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk %s: %w", base, err)
		}
	}
	return files, nil
}

type fileSource struct {
	path string
	file *ast.File
}

type callSite struct {
	args []string
}

type rawStatement struct {
	file   string
	line   int
	method string
	sql    string
}

type packageInfo struct {
	fset       *token.FileSet
	files      []*fileSource
	consts     map[string]string
	funcs      map[string]*ast.FuncDecl
	callSites  map[string][]callSite
	statements []rawStatement
	collecting bool
}

func parsePackage(files []TenancyFile) (*packageInfo, error) {
	fset := token.NewFileSet()
	pkg := &packageInfo{
		fset:      fset,
		consts:    map[string]string{},
		funcs:     map[string]*ast.FuncDecl{},
		callSites: map[string][]callSite{},
	}
	for _, source := range files {
		file, err := parser.ParseFile(fset, source.Path, source.Source, parser.SkipObjectResolution)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", source.Path, err)
		}
		pkg.files = append(pkg.files, &fileSource{path: source.Path, file: file})
	}
	pkg.consts = collectPackageStrings(pkg.files)
	for _, source := range pkg.files {
		for _, declaration := range source.file.Decls {
			if function, ok := declaration.(*ast.FuncDecl); ok && function.Body != nil {
				pkg.funcs[function.Name.Name] = function
			}
		}
	}

	pkg.collecting = true
	for _, source := range pkg.files {
		for _, declaration := range source.file.Decls {
			if function, ok := declaration.(*ast.FuncDecl); ok && function.Body != nil {
				newWalker(pkg, function.Name.Name).run(function)
			}
		}
	}
	pkg.collecting = false
	for _, source := range pkg.files {
		for _, declaration := range source.file.Decls {
			if function, ok := declaration.(*ast.FuncDecl); ok && function.Body != nil {
				newWalker(pkg, function.Name.Name).run(function)
			}
		}
	}
	return pkg, nil
}

// collectPackageStrings resolves package-level string constants and variables,
// including concatenations such as neighbourChunksQuery. Unresolvable parts
// contribute an empty string; the statement is still checked on what is known.
func collectPackageStrings(files []*fileSource) map[string]string {
	expressions := map[string]ast.Expr{}
	for _, source := range files {
		for _, declaration := range source.file.Decls {
			gen, ok := declaration.(*ast.GenDecl)
			if !ok || (gen.Tok != token.CONST && gen.Tok != token.VAR) {
				continue
			}
			for _, spec := range gen.Specs {
				values, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for index, name := range values.Names {
					switch {
					case index < len(values.Values):
						expressions[name.Name] = values.Values[index]
					case len(values.Values) == 1:
						expressions[name.Name] = values.Values[0]
					}
				}
			}
		}
	}
	resolved := map[string]string{}
	for pass := 0; pass < 8; pass++ {
		changed := false
		for name, expression := range expressions {
			value := evalStaticString(expression, resolved)
			if resolved[name] != value {
				resolved[name] = value
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return resolved
}

func evalStaticString(expression ast.Expr, resolved map[string]string) string {
	switch value := expression.(type) {
	case *ast.BasicLit:
		if value.Kind == token.STRING {
			unquoted, err := strconv.Unquote(value.Value)
			if err == nil {
				return unquoted
			}
		}
	case *ast.Ident:
		return resolved[value.Name]
	case *ast.ParenExpr:
		return evalStaticString(value.X, resolved)
	case *ast.BinaryExpr:
		if value.Op == token.ADD {
			return evalStaticString(value.X, resolved) + evalStaticString(value.Y, resolved)
		}
	case *ast.CallExpr:
		if isFmtSprintf(value) && len(value.Args) > 0 {
			return evalStaticString(value.Args[0], resolved)
		}
		if isStringConversion(value) {
			return evalStaticString(value.Args[0], resolved)
		}
	}
	return ""
}

func isFmtSprintf(call *ast.CallExpr) bool {
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != "Sprintf" {
		return false
	}
	pkg, ok := selector.X.(*ast.Ident)
	return ok && pkg.Name == "fmt"
}

func isStringConversion(call *ast.CallExpr) bool {
	function, ok := call.Fun.(*ast.Ident)
	return ok && function.Name == "string" && len(call.Args) == 1
}

type walker struct {
	pkg    *packageInfo
	fnName string
	params map[string]int
	locals map[string][]string
}

func newWalker(pkg *packageInfo, fnName string) *walker {
	return &walker{pkg: pkg, fnName: fnName, params: map[string]int{}, locals: map[string][]string{}}
}

func (w *walker) run(function *ast.FuncDecl) {
	index := 0
	if function.Type.Params != nil {
		for _, field := range function.Type.Params.List {
			if len(field.Names) == 0 {
				index++
				continue
			}
			for _, name := range field.Names {
				w.params[name.Name] = index
				index++
			}
		}
	}
	w.statement(function.Body)
}

func (w *walker) statement(statement ast.Stmt) {
	if statement == nil {
		return
	}
	switch node := statement.(type) {
	case *ast.AssignStmt:
		for _, expression := range node.Rhs {
			w.expression(expression)
		}
		w.assign(node)
	case *ast.DeclStmt:
		w.declStatement(node)
	case *ast.ExprStmt:
		w.expression(node.X)
	case *ast.ReturnStmt:
		for _, expression := range node.Results {
			w.expression(expression)
		}
	case *ast.BlockStmt:
		for _, child := range node.List {
			w.statement(child)
		}
	case *ast.IfStmt:
		w.statement(node.Init)
		w.expression(node.Cond)
		w.statement(node.Body)
		w.statement(node.Else)
	case *ast.ForStmt:
		w.statement(node.Init)
		w.expression(node.Cond)
		w.statement(node.Body)
		w.statement(node.Post)
	case *ast.RangeStmt:
		w.expression(node.X)
		w.statement(node.Body)
	case *ast.SwitchStmt:
		w.statement(node.Init)
		w.expression(node.Tag)
		w.clauses(node.Body)
	case *ast.TypeSwitchStmt:
		w.statement(node.Init)
		w.statement(node.Assign)
		w.clauses(node.Body)
	case *ast.SelectStmt:
		w.clauses(node.Body)
	case *ast.LabeledStmt:
		w.statement(node.Stmt)
	case *ast.GoStmt:
		w.expression(node.Call)
	case *ast.DeferStmt:
		w.expression(node.Call)
	case *ast.SendStmt:
		w.expression(node.Chan)
		w.expression(node.Value)
	case *ast.IncDecStmt:
		w.expression(node.X)
	}
}

func (w *walker) clauses(block *ast.BlockStmt) {
	if block == nil {
		return
	}
	for _, statement := range block.List {
		switch clause := statement.(type) {
		case *ast.CaseClause:
			for _, expression := range clause.List {
				w.expression(expression)
			}
			for _, child := range clause.Body {
				w.statement(child)
			}
		case *ast.CommClause:
			w.statement(clause.Comm)
			for _, child := range clause.Body {
				w.statement(child)
			}
		default:
			w.statement(statement)
		}
	}
}

func (w *walker) assign(assignment *ast.AssignStmt) {
	if assignment.Tok == token.ADD_ASSIGN && len(assignment.Lhs) == 1 && len(assignment.Rhs) == 1 {
		if target, ok := assignment.Lhs[0].(*ast.Ident); ok {
			w.locals[target.Name] = combineCandidates(w.locals[target.Name], w.evalCandidates(assignment.Rhs[0]))
		}
		return
	}
	if assignment.Tok != token.ASSIGN && assignment.Tok != token.DEFINE {
		return
	}
	if len(assignment.Lhs) != len(assignment.Rhs) {
		return
	}
	for index, target := range assignment.Lhs {
		identifier, ok := target.(*ast.Ident)
		if !ok {
			continue
		}
		w.locals[identifier.Name] = w.evalCandidates(assignment.Rhs[index])
	}
}

func (w *walker) declStatement(declaration *ast.DeclStmt) {
	gen, ok := declaration.Decl.(*ast.GenDecl)
	if !ok || gen.Tok != token.VAR {
		return
	}
	for _, spec := range gen.Specs {
		values, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for index, name := range values.Names {
			if index < len(values.Values) {
				w.locals[name.Name] = w.evalCandidates(values.Values[index])
			} else {
				w.locals[name.Name] = nil
			}
		}
	}
}

func (w *walker) expression(expression ast.Expr) {
	if expression == nil {
		return
	}
	ast.Inspect(expression, func(node ast.Node) bool {
		switch value := node.(type) {
		case *ast.FuncLit:
			w.functionLiteral(value)
			return false
		case *ast.CallExpr:
			w.call(value)
		}
		return true
	})
}

func (w *walker) functionLiteral(literal *ast.FuncLit) {
	child := newWalker(w.pkg, w.fnName)
	for name, value := range w.locals {
		copied := make([]string, len(value))
		copy(copied, value)
		child.locals[name] = copied
	}
	index := 0
	if literal.Type.Params != nil {
		for _, field := range literal.Type.Params.List {
			if len(field.Names) == 0 {
				index++
				continue
			}
			for _, name := range field.Names {
				child.params[name.Name] = index
				index++
			}
		}
	}
	child.statement(literal.Body)
}

func (w *walker) call(call *ast.CallExpr) {
	if name := localFunctionName(call); name != "" && w.pkg.collecting {
		if _, known := w.pkg.funcs[name]; known {
			args := make([]string, len(call.Args))
			for index, argument := range call.Args {
				args[index] = strings.TrimSpace(w.eval(argument))
			}
			w.pkg.callSites[name] = append(w.pkg.callSites[name], callSite{args: args})
		}
	}
	if w.pkg.collecting {
		return
	}
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return
	}
	sqlArgIdx, tracked := rawSQLArgIndex[selector.Sel.Name]
	if !tracked || len(call.Args) <= sqlArgIdx {
		return
	}
	// Evaluate each call-site candidate independently so a DDL or tenant-scoped
	// call site to the same helper cannot mask an unscoped DML call site.
	candidates := w.evalCandidates(call.Args[sqlArgIdx])
	position := w.pkg.fset.Position(call.Pos())
	for _, candidate := range candidates {
		sql := strings.TrimSpace(candidate)
		if sql == "" {
			// The statement was built from a value this gate cannot follow (for
			// example a function parameter with no local call sites). Keeping the
			// skip narrow is deliberate: a guessed violation would be noise.
			continue
		}
		w.pkg.statements = append(w.pkg.statements, rawStatement{
			file: position.Filename, line: position.Line, method: selector.Sel.Name, sql: sql,
		})
	}
}

// localFunctionName resolves both direct calls (load(...)) and method calls on
// a package type (e.load(...)), so a helper that receives SQL as a parameter
// can still be checked against its call sites.
func localFunctionName(call *ast.CallExpr) string {
	switch function := call.Fun.(type) {
	case *ast.Ident:
		return function.Name
	case *ast.SelectorExpr:
		return function.Sel.Name
	}
	return ""
}

var rawSQLArgIndex = map[string]int{
	"Raw":             0,
	"Exec":            0,
	"ExecContext":     1,
	"Query":           0,
	"QueryContext":    1,
	"QueryRow":        0,
	"QueryRowContext": 1,
}

const maxSQLCandidates = 64

func (w *walker) eval(expression ast.Expr) string {
	candidates := w.evalCandidates(expression)
	if len(candidates) == 0 {
		return ""
	}
	return candidates[0]
}

func (w *walker) evalCandidates(expression ast.Expr) []string {
	switch value := expression.(type) {
	case *ast.BasicLit:
		if value.Kind == token.STRING {
			unquoted, err := strconv.Unquote(value.Value)
			if err == nil {
				return []string{unquoted}
			}
		}
	case *ast.Ident:
		if local, ok := w.locals[value.Name]; ok {
			return local
		}
		if index, ok := w.params[value.Name]; ok {
			if w.pkg.collecting {
				return nil
			}
			var parts []string
			seen := map[string]struct{}{}
			for _, site := range w.pkg.callSites[w.fnName] {
				if index < len(site.args) && site.args[index] != "" {
					if _, dup := seen[site.args[index]]; dup {
						continue
					}
					seen[site.args[index]] = struct{}{}
					parts = append(parts, site.args[index])
					if len(parts) >= maxSQLCandidates {
						break
					}
				}
			}
			return parts
		}
		if constant, ok := w.pkg.consts[value.Name]; ok && constant != "" {
			return []string{constant}
		}
	case *ast.ParenExpr:
		return w.evalCandidates(value.X)
	case *ast.BinaryExpr:
		if value.Op == token.ADD {
			return combineCandidates(w.evalCandidates(value.X), w.evalCandidates(value.Y))
		}
	case *ast.CallExpr:
		if isFmtSprintf(value) && len(value.Args) > 0 {
			return w.evalCandidates(value.Args[0])
		}
		if isStringConversion(value) {
			return w.evalCandidates(value.Args[0])
		}
	}
	return nil
}

func combineCandidates(left, right []string) []string {
	if len(left) == 0 && len(right) == 0 {
		return nil
	}
	if len(left) == 0 {
		left = []string{""}
	}
	if len(right) == 0 {
		right = []string{""}
	}
	seen := make(map[string]struct{}, min(len(left)*len(right), maxSQLCandidates))
	out := make([]string, 0, min(len(left)*len(right), maxSQLCandidates))
	for _, l := range left {
		for _, r := range right {
			combined := l + r
			if _, dup := seen[combined]; dup {
				continue
			}
			seen[combined] = struct{}{}
			out = append(out, combined)
			if len(out) >= maxSQLCandidates {
				return out
			}
		}
	}
	return out
}

func (p *packageInfo) check() []TenancyViolation {
	var violations []TenancyViolation
	seen := map[string]struct{}{}
	for _, statement := range p.statements {
		stripped := stripSQLCommentsAndStrings(statement.sql)
		missing := map[string]bool{}
		for _, stmt := range splitSQLStatements(stripped) {
			// DDL names a table but does not read or write rows, so a tenant
			// predicate has no meaning (for example CREATE INDEX ... ON chunks).
			if isDDLStripped(stmt) {
				continue
			}
			for _, branch := range splitTopLevelSetOps(stmt) {
				tokens := sqlIdentifiersStripped(branch)
				hasTenantID := sqlHasScopedTenantIDStripped(branch)
				for _, table := range TenantTables {
					if !tokens[table] || hasTenantID {
						continue
					}
					if !tenancyAllowed(statement.file, table) {
						missing[table] = true
					}
				}
				for table, parents := range tenantChildTables {
					if !tokens[table] || hasTenantID {
						continue
					}
					parentReferenced := false
					for _, parent := range parents {
						if tokens[parent] {
							parentReferenced = true
							break
						}
					}
					if !parentReferenced && !tenancyAllowed(statement.file, table) {
						missing[table] = true
					}
				}
			}
		}
		if len(missing) == 0 {
			continue
		}
		tables := make([]string, 0, len(missing))
		for table := range missing {
			tables = append(tables, table)
		}
		sort.Strings(tables)
		key := fmt.Sprintf("%s:%d:%s:%s", statement.file, statement.line, statement.method, strings.Join(tables, ","))
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		violations = append(violations, TenancyViolation{
			File: statement.file, Line: statement.line, Method: statement.method, Tables: tables,
		})
	}
	return violations
}

var identifierPattern = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

var ddlPrefixes = []string{"create ", "alter ", "drop ", "comment ", "vacuum ", "analyze "}

func isDDLStatement(sql string) bool {
	return isDDLStripped(stripSQLCommentsAndStrings(sql))
}

func isDDLStripped(stripped string) bool {
	normalized := strings.ToLower(strings.TrimSpace(stripped))
	for _, prefix := range ddlPrefixes {
		if strings.HasPrefix(normalized, prefix) {
			return true
		}
	}
	return false
}

func sqlIdentifiers(sql string) map[string]bool {
	return sqlIdentifiersStripped(stripSQLCommentsAndStrings(sql))
}

func sqlIdentifiersStripped(stripped string) map[string]bool {
	tokens := map[string]bool{}
	for _, token := range identifierPattern.FindAllString(stripped, -1) {
		tokens[strings.ToLower(token)] = true
	}
	return tokens
}

// splitSQLStatements splits stripped SQL on top-level ';' separators so a
// leading DDL or scoped statement cannot mask a following unscoped statement.
func splitSQLStatements(stripped string) []string {
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(stripped); i++ {
		switch stripped[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ';':
			if depth == 0 {
				if part := strings.TrimSpace(stripped[start:i]); part != "" {
					parts = append(parts, part)
				}
				start = i + 1
			}
		}
	}
	if part := strings.TrimSpace(stripped[start:]); part != "" {
		parts = append(parts, part)
	}
	return parts
}

// splitTopLevelSetOps splits a single stripped statement on top-level UNION,
// INTERSECT, and EXCEPT operators so a scoped branch cannot mask an unscoped
// branch while preserving parenthesized subqueries filtered by an outer WHERE.
func splitTopLevelSetOps(stripped string) []string {
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(stripped); {
		ch := stripped[i]
		switch {
		case ch == '(':
			depth++
			i++
		case ch == ')':
			if depth > 0 {
				depth--
			}
			i++
		case isSQLIdentStart(ch):
			wordStart := i
			i++
			for i < len(stripped) && isSQLIdentPart(stripped[i]) {
				i++
			}
			if depth == 0 {
				word := strings.ToLower(stripped[wordStart:i])
				if word == "union" || word == "intersect" || word == "except" {
					if part := strings.TrimSpace(stripped[start:wordStart]); part != "" {
						parts = append(parts, part)
					}
					start = i
				}
			}
		default:
			i++
		}
	}
	if part := strings.TrimSpace(stripped[start:]); part != "" {
		parts = append(parts, part)
	}
	return parts
}

// sqlHasScopedTenantID reports whether tenant_id appears inside a filtering,
// join, or INSERT/MERGE target clause (WHERE, ON, USING, or INSERT/MERGE INTO)
// after stripping SQL comments and string literals. Mentioning tenant_id only
// in SELECT projections, UPDATE SET assignments, VALUES, ORDER BY, GROUP BY,
// or RETURNING does not scope which rows are read or modified.
func sqlHasScopedTenantID(sql string) bool {
	return sqlHasScopedTenantIDStripped(stripSQLCommentsAndStrings(sql))
}

func sqlHasScopedTenantIDStripped(stripped string) bool {
	inScope := false
	var stack []bool
	prevWord := ""

	for i := 0; i < len(stripped); {
		ch := stripped[i]
		switch {
		case ch == '(':
			stack = append(stack, inScope)
			i++
		case ch == ')':
			if len(stack) > 0 {
				inScope = stack[len(stack)-1]
				stack = stack[:len(stack)-1]
			}
			i++
		case ch == ';':
			inScope = false
			stack = stack[:0]
			prevWord = ""
			i++
		case isSQLIdentStart(ch):
			start := i
			i++
			for i < len(stripped) && isSQLIdentPart(stripped[i]) {
				i++
			}
			word := strings.ToLower(stripped[start:i])
			switch word {
			case "where", "using":
				inScope = true
			case "on":
				if prevWord != "distinct" {
					inScope = true
				}
			case "into":
				if prevWord == "insert" || prevWord == "merge" {
					inScope = true
				}
			case "select", "from", "join", "group", "order", "having", "limit",
				"offset", "fetch", "union", "intersect", "except", "returning",
				"window", "with", "delete", "update", "insert", "set", "values", "for":
				inScope = false
			default:
				if word == "tenant_id" && inScope {
					return true
				}
			}
			prevWord = word
		default:
			i++
		}
	}
	return false
}

func isSQLIdentStart(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
}

func isSQLIdentPart(ch byte) bool {
	return isSQLIdentStart(ch) || (ch >= '0' && ch <= '9')
}

// stripSQLCommentsAndStrings blanks out SQL comments (-- and /* */) as well as
// single-quoted and PostgreSQL dollar-quoted string literals so neither
// comments nor literal strings like 'tenant_id' can spoof tenancy checks.
func stripSQLCommentsAndStrings(sql string) string {
	var builder strings.Builder
	builder.Grow(len(sql))
	for index := 0; index < len(sql); index++ {
		if sql[index] == '-' && index+1 < len(sql) && sql[index+1] == '-' {
			for index < len(sql) && sql[index] != '\n' {
				index++
			}
			if index < len(sql) {
				builder.WriteByte('\n')
			}
			continue
		}
		if sql[index] == '/' && index+1 < len(sql) && sql[index+1] == '*' {
			depth := 1
			index += 2
			for index < len(sql) && depth > 0 {
				if sql[index] == '/' && index+1 < len(sql) && sql[index+1] == '*' {
					depth++
					index += 2
					continue
				}
				if sql[index] == '*' && index+1 < len(sql) && sql[index+1] == '/' {
					depth--
					index += 2
					continue
				}
				index++
			}
			index--
			builder.WriteByte(' ')
			continue
		}
		if sql[index] == '\'' {
			escapeBackslash := index > 0 && (sql[index-1] == 'e' || sql[index-1] == 'E') &&
				(index == 1 || !isSQLIdentPart(sql[index-2]))
			index++
			for index < len(sql) {
				if escapeBackslash && sql[index] == '\\' && index+1 < len(sql) {
					index += 2
					continue
				}
				if sql[index] == '\'' {
					if index+1 < len(sql) && sql[index+1] == '\'' {
						index += 2
						continue
					}
					break
				}
				index++
			}
			builder.WriteByte(' ')
			continue
		}
		if sql[index] == '$' {
			if tag, ok := matchDollarQuoteTag(sql[index:]); ok {
				index += len(tag)
				if end := strings.Index(sql[index:], tag); end >= 0 {
					index += end + len(tag) - 1
				} else {
					index = len(sql)
				}
				builder.WriteByte(' ')
				continue
			}
		}
		builder.WriteByte(sql[index])
	}
	return builder.String()
}

func matchDollarQuoteTag(rest string) (string, bool) {
	if len(rest) < 2 || rest[0] != '$' {
		return "", false
	}
	if rest[1] == '$' {
		return "$$", true
	}
	if !isSQLIdentStart(rest[1]) {
		return "", false
	}
	for i := 2; i < len(rest); i++ {
		if rest[i] == '$' {
			return rest[:i+1], true
		}
		if !isSQLIdentPart(rest[i]) {
			return "", false
		}
	}
	return "", false
}
