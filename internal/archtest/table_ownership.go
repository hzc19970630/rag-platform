package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// CoreTableOwners declares the authoritative write-owner package prefixes for
// high-risk governance tables. Any package outside these prefixes writing to
// an owned table via GORM or raw SQL bypasses domain invariants (index sync,
// audit chain sealing, ACL version bumps, or legal holds) and is rejected
// unless frozen in TableOwnershipAllowlist.
var CoreTableOwners = map[string][]string{
	"documents":               {"internal/ingestion"},
	"document_versions":       {"internal/ingestion"},
	"chunks":                  {"internal/ingestion", "internal/platform/evidenceindex", "internal/platform/vector"},
	"folder_acl_entries":      {"internal/knowledgebase", "internal/authz"},
	"document_source_acls":    {"internal/ingestion", "internal/knowledgebase", "internal/authz"},
	"knowledge_bases":         {"internal/knowledgebase"},
	"knowledge_base_members":  {"internal/knowledgebase"},
	"memberships":             {"internal/identity", "internal/authz"},
	"auth_sessions":           {"internal/identity", "internal/authz"},
	"users":                   {"internal/identity"},
	"audit_logs":              {"internal/authz", "internal/platform/persistence"},
	"audit_chain_heads":       {"internal/authz", "internal/platform/persistence"},
	"audit_chain_checkpoints": {"internal/authz", "internal/platform/persistence"},
}

// appendOnlyCrossDomainTables allow domain transactions to append rows (GORM
// Create/CreateInBatches without updating OnConflict clauses, or plain SQL
// INSERT without ON CONFLICT DO UPDATE) so audit entries commit atomically with
// the business mutation via GORM's audit-chain hook, while strictly banning
// UPDATE/UPSERT/DELETE/TRUNCATE/MERGE outside CoreTableOwners.
var appendOnlyCrossDomainTables = map[string]bool{
	"audit_logs": true,
}

var tableOwnershipExemptPackages = []string{
	"cmd/migrate",
	"cmd/seed",
}

// TableOwnershipAllowlistEntry freezes one legacy cross-domain write site.
// Adding entries requires updating table_ownership_test.go; entries must be
// removed as soon as the cross-domain write is routed through the owning domain.
type TableOwnershipAllowlistEntry struct {
	File   string
	Table  string
	Reason string
}

// TableOwnershipAllowlist is locked by table_ownership_test.go.
var TableOwnershipAllowlist = []TableOwnershipAllowlistEntry{
	{
		File:   "internal/accessreview/revocation.go",
		Table:  "folder_acl_entries",
		Reason: "legacy access-review revocation deletes folder grants directly",
	},
	{
		File:   "internal/accessreview/revocation.go",
		Table:  "knowledge_base_members",
		Reason: "legacy access-review revocation deletes KB memberships directly",
	},
	{
		File:   "internal/accessreview/revocation.go",
		Table:  "knowledge_bases",
		Reason: "legacy access-review revocation bumps knowledge_bases.acl_version directly",
	},
	{
		File:   "internal/authz/deprovision.go",
		Table:  "knowledge_base_members",
		Reason: "legacy user deprovisioning cleans KB memberships inside tenant revocation tx",
	},
	{
		File:   "internal/authz/deprovision.go",
		Table:  "knowledge_bases",
		Reason: "legacy user deprovisioning bumps knowledge_bases.acl_version directly",
	},
	{
		File:   "internal/compliance/service.go",
		Table:  "users",
		Reason: "KMS credential rotation re-encrypts users.mfa_totp_secret_encrypted with CAS guard",
	},
	{
		File:   "internal/datasource/acl_mapping.go",
		Table:  "document_source_acls",
		Reason: "legacy connector sync maintains document source ACL rows directly",
	},
	{
		File:   "internal/datasource/acl_mapping.go",
		Table:  "documents",
		Reason: "legacy connector sync flips documents.source_acl_enforced directly",
	},
	{
		File:   "internal/datasource/acl_mapping.go",
		Table:  "folder_acl_entries",
		Reason: "legacy connector sync reconciles synced folder ACL entries directly",
	},
	{
		File:   "internal/datasource/worker.go",
		Table:  "document_source_acls",
		Reason: "legacy connector deletion clears document source ACL rows directly",
	},
	{
		File:   "internal/datasource/worker.go",
		Table:  "knowledge_bases",
		Reason: "legacy connector sync bumps knowledge_bases.acl_version directly",
	},
	{
		File:   "internal/embeddingmigration/service.go",
		Table:  "knowledge_bases",
		Reason: "embedding migration cutover updates knowledge_bases embedding binding columns",
	},
	{
		File:   "internal/identity/departments.go",
		Table:  "document_source_acls",
		Reason: "legacy department deletion cleans department-bound source ACLs directly",
	},
	{
		File:   "internal/identity/departments.go",
		Table:  "folder_acl_entries",
		Reason: "legacy department deletion cleans department folder ACL entries directly",
	},
	{
		File:   "internal/identity/departments_sync.go",
		Table:  "document_source_acls",
		Reason: "legacy SCIM/IdP department sync cleans removed department source ACLs directly",
	},
	{
		File:   "internal/identity/departments_sync.go",
		Table:  "folder_acl_entries",
		Reason: "legacy SCIM/IdP department sync cleans removed department folder ACLs directly",
	},
	{
		File:   "internal/ingestion/folders.go",
		Table:  "folder_acl_entries",
		Reason: "legacy folder deletion removes folder ACL rows directly inside delete tx",
	},
	{
		File:   "internal/ingestion/rebuild.go",
		Table:  "knowledge_bases",
		Reason: "legacy corpus rebuild updates knowledge_bases embedding metadata directly",
	},
	{
		File:   "internal/platform/evidenceindex/postgres.go",
		Table:  "document_versions",
		Reason: "legacy evidence index writer updates document_versions embedding status directly",
	},
}

// TableOwnershipViolation is one write to a core governance table outside its
// authoritative owner package.
type TableOwnershipViolation struct {
	File   string
	Line   int
	Table  string
	Op     string
	Owners []string
}

func (v TableOwnershipViolation) String() string {
	return fmt.Sprintf("%s:%d: cross-domain write (%s) to %s; owned by [%s] (route through owning service instead of writing table directly)",
		v.File, v.Line, v.Op, v.Table, strings.Join(v.Owners, ", "))
}

// TableOwnershipReport holds both unallowlisted violations and stale legacy
// allowlist entries computed in a single AST pass.
type TableOwnershipReport struct {
	Violations []TableOwnershipViolation
	Stale      []TableOwnershipAllowlistEntry
}

// CheckTableOwnershipReport computes unallowlisted cross-domain writes and
// stale allowlist entries in a single pass over files.
func CheckTableOwnershipReport(files []TenancyFile) (TableOwnershipReport, error) {
	strict, err := CheckTableOwnershipStrict(files)
	if err != nil {
		return TableOwnershipReport{}, err
	}
	present := map[string]bool{}
	var report TableOwnershipReport
	for _, v := range strict {
		present[v.File+"|"+v.Table] = true
		if !tableOwnershipAllowlisted(v.File, v.Table) {
			report.Violations = append(report.Violations, v)
		}
	}
	for _, entry := range TableOwnershipAllowlist {
		if !present[entry.File+"|"+entry.Table] {
			report.Stale = append(report.Stale, entry)
		}
	}
	return report, nil
}

// CheckTableOwnership inspects GORM write chains and raw SQL DML statements
// and rejects unallowlisted cross-domain writes to CoreTableOwners tables.
func CheckTableOwnership(files []TenancyFile) ([]TableOwnershipViolation, error) {
	report, err := CheckTableOwnershipReport(files)
	return report.Violations, err
}

// FindStaleTableOwnershipAllowlist returns entries in TableOwnershipAllowlist
// that no longer correspond to any cross-domain write in files.
func FindStaleTableOwnershipAllowlist(files []TenancyFile) ([]TableOwnershipAllowlistEntry, error) {
	report, err := CheckTableOwnershipReport(files)
	return report.Stale, err
}

// CheckTableOwnershipStrict returns every cross-domain write ignoring
// TableOwnershipAllowlist.
func CheckTableOwnershipStrict(files []TenancyFile) ([]TableOwnershipViolation, error) {
	modelTables, err := collectModelTables(files)
	if err != nil {
		return nil, err
	}
	var violations []TableOwnershipViolation
	seen := map[string]struct{}{}
	record := func(file string, line int, table, op string, isAppendOnly bool) {
		owners, guarded := CoreTableOwners[table]
		if !guarded {
			return
		}
		if isAppendOnly && appendOnlyCrossDomainTables[table] {
			return
		}
		if packageOwnsTable(path.Dir(file), owners) || isTableOwnershipExempt(path.Dir(file)) {
			return
		}
		key := fmt.Sprintf("%s:%d:%s:%s", file, line, table, op)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		violations = append(violations, TableOwnershipViolation{
			File:   file,
			Line:   line,
			Table:  table,
			Op:     op,
			Owners: owners,
		})
	}
	if err := scanGormTableWrites(files, modelTables, record); err != nil {
		return nil, err
	}
	if err := scanRawSQLTableWrites(files, record); err != nil {
		return nil, err
	}
	sort.Slice(violations, func(i, j int) bool {
		if violations[i].File != violations[j].File {
			return violations[i].File < violations[j].File
		}
		if violations[i].Line != violations[j].Line {
			return violations[i].Line < violations[j].Line
		}
		return violations[i].Table < violations[j].Table
	})
	return violations, nil
}

type tableWriteRecorder func(file string, line int, table, op string, isAppendOnly bool)

type ownershipScope struct {
	parent       *ownershipScope
	varModels    map[string]string // variable name -> model table name
	queryTargets map[string]string // GORM builder variable -> bound table name
}

func newOwnershipScope(parent *ownershipScope) *ownershipScope {
	return &ownershipScope{
		parent:       parent,
		varModels:    map[string]string{},
		queryTargets: map[string]string{},
	}
}

func (s *ownershipScope) lookupVar(name string) string {
	for cur := s; cur != nil; cur = cur.parent {
		if t, ok := cur.varModels[name]; ok {
			return t
		}
	}
	return ""
}

func (s *ownershipScope) lookupQuery(name string) string {
	for cur := s; cur != nil; cur = cur.parent {
		if t, ok := cur.queryTargets[name]; ok {
			return t
		}
	}
	return ""
}

type gormOwnershipScanner struct {
	file         string
	fset         *token.FileSet
	modelTables  map[string]string
	modelAliases map[string]bool
	allowBare    bool
	inner        map[*ast.CallExpr]struct{}
	record       tableWriteRecorder
}

func scanGormTableWrites(files []TenancyFile, modelTables map[string]string, record tableWriteRecorder) error {
	for _, file := range files {
		normalized := path.Clean(strings.ReplaceAll(file.Path, "\\", "/"))
		if strings.HasSuffix(normalized, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, normalized, file.Source, parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("parse %s: %w", normalized, err)
		}
		importsGorm, modelAliases := fileOwnershipImports(parsed)
		allowBare := path.Dir(normalized) == "internal/platform/persistence/models"
		if !importsGorm && len(modelAliases) == 0 && !allowBare {
			continue
		}
		inner := collectInnerCalls(parsed)
		scanner := &gormOwnershipScanner{
			file:         normalized,
			fset:         fset,
			modelTables:  modelTables,
			modelAliases: modelAliases,
			allowBare:    allowBare,
			inner:        inner,
			record:       record,
		}
		root := newOwnershipScope(nil)
		for _, decl := range parsed.Decls {
			switch typed := decl.(type) {
			case *ast.GenDecl:
				scanner.scanGenDecl(typed, root)
			case *ast.FuncDecl:
				if typed.Body == nil {
					continue
				}
				fnScope := newOwnershipScope(root)
				scanner.bindFieldList(typed.Type.Params, fnScope)
				scanner.scanBlock(typed.Body, fnScope)
			}
		}
	}
	return nil
}

func fileOwnershipImports(file *ast.File) (bool, map[string]bool) {
	importsGorm := false
	aliases := map[string]bool{}
	for _, imp := range file.Imports {
		impPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if impPath == "gorm.io/gorm" {
			importsGorm = true
		}
		if strings.HasSuffix(impPath, "/internal/platform/persistence/models") {
			alias := "models"
			if imp.Name != nil && imp.Name.Name != "_" && imp.Name.Name != "." {
				alias = imp.Name.Name
			}
			aliases[alias] = true
		}
	}
	return importsGorm, aliases
}

func collectInnerCalls(file *ast.File) map[*ast.CallExpr]struct{} {
	inner := map[*ast.CallExpr]struct{}{}
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		if selector, ok := call.Fun.(*ast.SelectorExpr); ok {
			if nested, ok := selector.X.(*ast.CallExpr); ok {
				inner[nested] = struct{}{}
			}
		}
		return true
	})
	return inner
}

func (s *gormOwnershipScanner) bindFieldList(fields *ast.FieldList, scope *ownershipScope) {
	if fields == nil {
		return
	}
	for _, field := range fields.List {
		table := s.typeExprModelTable(field.Type)
		if table == "" {
			continue
		}
		for _, name := range field.Names {
			if name.Name != "_" {
				scope.varModels[name.Name] = table
			}
		}
	}
}

func (s *gormOwnershipScanner) scanGenDecl(gen *ast.GenDecl, scope *ownershipScope) {
	if gen.Tok != token.VAR {
		return
	}
	for _, spec := range gen.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for i, name := range vs.Names {
			if vs.Type != nil {
				if table := s.typeExprModelTable(vs.Type); table != "" && name.Name != "_" {
					scope.varModels[name.Name] = table
				}
			}
			if i < len(vs.Values) {
				s.scanExpr(vs.Values[i], scope)
				s.bindExpr(name.Name, vs.Values[i], scope)
			}
		}
	}
}

func (s *gormOwnershipScanner) scanBlock(block *ast.BlockStmt, scope *ownershipScope) {
	if block == nil {
		return
	}
	for _, stmt := range block.List {
		s.scanStmt(stmt, scope)
	}
}

func (s *gormOwnershipScanner) scanStmt(stmt ast.Stmt, scope *ownershipScope) {
	if stmt == nil {
		return
	}
	switch typed := stmt.(type) {
	case *ast.BlockStmt:
		s.scanBlock(typed, newOwnershipScope(scope))
	case *ast.DeclStmt:
		if gen, ok := typed.Decl.(*ast.GenDecl); ok {
			s.scanGenDecl(gen, scope)
		}
	case *ast.AssignStmt:
		for _, rhs := range typed.Rhs {
			s.scanExpr(rhs, scope)
		}
		for i := 0; i < len(typed.Lhs) && i < len(typed.Rhs); i++ {
			if id, ok := typed.Lhs[i].(*ast.Ident); ok && id.Name != "_" {
				s.bindExpr(id.Name, typed.Rhs[i], scope)
			}
		}
	case *ast.ExprStmt:
		s.scanExpr(typed.X, scope)
	case *ast.ReturnStmt:
		for _, r := range typed.Results {
			s.scanExpr(r, scope)
		}
	case *ast.DeferStmt:
		s.scanExpr(typed.Call, scope)
	case *ast.GoStmt:
		s.scanExpr(typed.Call, scope)
	case *ast.IfStmt:
		ifScope := newOwnershipScope(scope)
		s.scanStmt(typed.Init, ifScope)
		s.scanExpr(typed.Cond, ifScope)
		s.scanBlock(typed.Body, newOwnershipScope(ifScope))
		s.scanStmt(typed.Else, ifScope)
	case *ast.ForStmt:
		forScope := newOwnershipScope(scope)
		s.scanStmt(typed.Init, forScope)
		s.scanExpr(typed.Cond, forScope)
		s.scanStmt(typed.Post, forScope)
		s.scanBlock(typed.Body, newOwnershipScope(forScope))
	case *ast.RangeStmt:
		s.scanExpr(typed.X, scope)
		rangeScope := newOwnershipScope(scope)
		if table := s.exprModelTable(typed.X, scope); table != "" {
			if id, ok := typed.Value.(*ast.Ident); ok && id.Name != "_" {
				rangeScope.varModels[id.Name] = table
			}
		}
		s.scanBlock(typed.Body, rangeScope)
	case *ast.SwitchStmt:
		swScope := newOwnershipScope(scope)
		s.scanStmt(typed.Init, swScope)
		s.scanExpr(typed.Tag, swScope)
		s.scanBlock(typed.Body, swScope)
	case *ast.TypeSwitchStmt:
		swScope := newOwnershipScope(scope)
		s.scanStmt(typed.Init, swScope)
		s.scanStmt(typed.Assign, swScope)
		s.scanBlock(typed.Body, swScope)
	case *ast.CaseClause:
		for _, e := range typed.List {
			s.scanExpr(e, scope)
		}
		caseScope := newOwnershipScope(scope)
		for _, st := range typed.Body {
			s.scanStmt(st, caseScope)
		}
	case *ast.SelectStmt:
		s.scanBlock(typed.Body, newOwnershipScope(scope))
	case *ast.CommClause:
		commScope := newOwnershipScope(scope)
		s.scanStmt(typed.Comm, commScope)
		for _, st := range typed.Body {
			s.scanStmt(st, commScope)
		}
	case *ast.LabeledStmt:
		s.scanStmt(typed.Stmt, scope)
	}
}

func (s *gormOwnershipScanner) bindExpr(name string, expr ast.Expr, scope *ownershipScope) {
	if table := s.exprModelTable(expr, scope); table != "" {
		scope.varModels[name] = table
		delete(scope.queryTargets, name)
		return
	}
	if call, ok := unwrapParens(expr).(*ast.CallExpr); ok {
		calls := flattenGormChain(call)
		if table, _, ok := s.gormChainTarget(calls, scope); ok {
			scope.queryTargets[name] = table
			return
		}
	}
	delete(scope.varModels, name)
	delete(scope.queryTargets, name)
}

func (s *gormOwnershipScanner) scanExpr(expr ast.Expr, scope *ownershipScope) {
	if expr == nil {
		return
	}
	ast.Inspect(expr, func(node ast.Node) bool {
		switch typed := node.(type) {
		case *ast.FuncLit:
			litScope := newOwnershipScope(scope)
			s.bindFieldList(typed.Type.Params, litScope)
			s.scanBlock(typed.Body, litScope)
			return false
		case *ast.CallExpr:
			if _, nested := s.inner[typed]; !nested {
				s.inspectTopCall(typed, scope)
			}
			return true
		}
		return true
	})
}

func (s *gormOwnershipScanner) inspectTopCall(call *ast.CallExpr, scope *ownershipScope) {
	calls := flattenGormChain(call)
	if !gormWriteTerminal(calls) {
		return
	}
	table, source, ok := s.gormWriteTable(calls, scope)
	if !ok {
		return
	}
	term := calls[len(calls)-1].name
	isAppend := (term == "Create" || term == "CreateInBatches") && !gormChainHasUpdatingConflict(calls)
	s.record(s.file, s.fset.Position(source.Pos()).Line, table, "GORM "+chainName(calls), isAppend)
}

func gormChainHasUpdatingConflict(calls []gormCall) bool {
	for _, call := range calls {
		if call.name != "Clauses" {
			continue
		}
		updating := false
		for _, arg := range call.call.Args {
			ast.Inspect(arg, func(node ast.Node) bool {
				switch typed := node.(type) {
				case *ast.KeyValueExpr:
					if key, ok := typed.Key.(*ast.Ident); ok {
						if key.Name == "UpdateAll" || key.Name == "DoUpdates" {
							updating = true
							return false
						}
					}
				case *ast.SelectorExpr:
					if typed.Sel.Name == "AssignmentColumns" || typed.Sel.Name == "Assignments" {
						updating = true
						return false
					}
				}
				return true
			})
		}
		if updating {
			return true
		}
	}
	return false
}

func (s *gormOwnershipScanner) gormChainTarget(calls []gormCall, scope *ownershipScope) (string, *ast.CallExpr, bool) {
	for _, call := range calls {
		switch call.name {
		case "Model":
			if len(call.call.Args) == 0 {
				continue
			}
			if table := s.exprModelTable(call.call.Args[0], scope); table != "" {
				return table, call.call, true
			}
		case "Table":
			if len(call.call.Args) == 0 {
				continue
			}
			if table := normalizeTableLiteral(literalString(call.call.Args[0])); table != "" {
				return table, call.call, true
			}
		}
	}
	if len(calls) > 0 {
		if rootIdent := chainRootIdent(calls[0].call); rootIdent != "" {
			if table := scope.lookupQuery(rootIdent); table != "" {
				return table, calls[len(calls)-1].call, true
			}
		}
	}
	return "", nil, false
}

func (s *gormOwnershipScanner) gormWriteTable(calls []gormCall, scope *ownershipScope) (string, *ast.CallExpr, bool) {
	if table, source, ok := s.gormChainTarget(calls, scope); ok {
		return table, source, true
	}
	for _, call := range calls {
		switch call.name {
		case "Create", "CreateInBatches", "Save", "Delete", "Updates", "FirstOrCreate":
			if len(call.call.Args) == 0 {
				continue
			}
			if table := s.exprModelTable(call.call.Args[0], scope); table != "" {
				return table, call.call, true
			}
		}
	}
	return "", nil, false
}

func chainRootIdent(firstCall *ast.CallExpr) string {
	sel, ok := firstCall.Fun.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	if id, ok := unwrapParens(sel.X).(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

func (s *gormOwnershipScanner) typeExprModelTable(expr ast.Expr) string {
	for {
		switch typed := expr.(type) {
		case *ast.StarExpr:
			expr = typed.X
		case *ast.ArrayType:
			expr = typed.Elt
		case *ast.SelectorExpr:
			pkg, ok := typed.X.(*ast.Ident)
			if !ok || !s.modelAliases[pkg.Name] {
				return ""
			}
			return s.modelTables[typed.Sel.Name]
		case *ast.Ident:
			if !s.allowBare {
				return ""
			}
			return s.modelTables[typed.Name]
		default:
			return ""
		}
	}
}

func (s *gormOwnershipScanner) exprModelTable(expr ast.Expr, scope *ownershipScope) string {
	for {
		switch typed := expr.(type) {
		case *ast.ParenExpr:
			expr = typed.X
		case *ast.UnaryExpr:
			expr = typed.X
		case *ast.IndexExpr:
			expr = typed.X
		case *ast.SliceExpr:
			expr = typed.X
		case *ast.CompositeLit:
			return s.typeExprModelTable(typed.Type)
		case *ast.Ident:
			return scope.lookupVar(typed.Name)
		case *ast.CallExpr:
			id, ok := unwrapParens(typed.Fun).(*ast.Ident)
			if !ok {
				return ""
			}
			switch id.Name {
			case "new":
				if len(typed.Args) == 1 {
					return s.typeExprModelTable(typed.Args[0])
				}
			case "make":
				if len(typed.Args) >= 1 {
					return s.typeExprModelTable(typed.Args[0])
				}
			case "append":
				if len(typed.Args) >= 1 {
					return s.exprModelTable(typed.Args[0], scope)
				}
			}
			return ""
		default:
			return ""
		}
	}
}

func normalizeTableLiteral(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	// Strip alias: "documents AS d" or "documents d" -> first whitespace token.
	first := strings.Fields(trimmed)[0]
	if idx := strings.LastIndex(first, "."); idx >= 0 {
		first = first[idx+1:]
	}
	first = strings.Trim(first, `"`+"`")
	return strings.ToLower(first)
}

func scanRawSQLTableWrites(files []TenancyFile, record tableWriteRecorder) error {
	groups := map[string][]TenancyFile{}
	for _, file := range files {
		normalized := path.Clean(strings.ReplaceAll(file.Path, "\\", "/"))
		if strings.HasSuffix(normalized, "_test.go") {
			continue
		}
		groups[path.Dir(normalized)] = append(groups[path.Dir(normalized)], TenancyFile{Path: normalized, Source: file.Source})
	}
	dirs := make([]string, 0, len(groups))
	for dir := range groups {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	for _, dir := range dirs {
		pkg, err := parsePackage(groups[dir])
		if err != nil {
			return err
		}
		for _, stmt := range pkg.statements {
			for _, write := range rawSQLWriteTargets(stmt.sql) {
				record(stmt.file, stmt.line, write.table, "SQL "+write.verb, write.verb == "INSERT")
			}
		}
	}
	return nil
}

func packageOwnsTable(pkgDir string, owners []string) bool {
	for _, owner := range owners {
		if pkgDir == owner || strings.HasPrefix(pkgDir, owner+"/") {
			return true
		}
	}
	return false
}

func isTableOwnershipExempt(pkgDir string) bool {
	for _, prefix := range tableOwnershipExemptPackages {
		if pkgDir == prefix || strings.HasPrefix(pkgDir, prefix+"/") {
			return true
		}
	}
	return false
}

func tableOwnershipAllowlisted(file, table string) bool {
	for _, entry := range TableOwnershipAllowlist {
		if entry.File == file && entry.Table == table {
			return true
		}
	}
	return false
}

func gormWriteTerminal(calls []gormCall) bool {
	if len(calls) == 0 {
		return false
	}
	switch calls[len(calls)-1].name {
	case "Create", "CreateInBatches", "Save", "Update", "Updates", "UpdateColumn", "UpdateColumns", "Delete", "FirstOrCreate":
		return true
	default:
		return false
	}
}

type sqlWriteTarget struct {
	verb  string
	table string
}

var (
	rawSQLSingleWritePattern = regexp.MustCompile(
		`(?i)\b(?:(INSERT)\s+INTO|(UPDATE)(?:\s+ONLY)?|(DELETE)\s+FROM(?:\s+ONLY)?|(MERGE)\s+INTO(?:\s+ONLY)?)\s+(?:"?[a-z_][a-z0-9_]*"?\.)?"?([a-z_][a-z0-9_]*)"?`,
	)
	rawSQLOnConflictUpdatePattern = regexp.MustCompile(`(?i)\bON\s+CONFLICT\b[\s\S]*\bDO\s+UPDATE\b`)
	rawSQLTruncatePattern         = regexp.MustCompile(`(?i)\bTRUNCATE(?:\s+TABLE)?\s+([^;]+)`)
	rawSQLTruncateStopKeyword     = map[string]bool{
		"restart": true, "continue": true, "identity": true, "cascade": true, "restrict": true,
	}
)

func rawSQLWriteTargets(sql string) []sqlWriteTarget {
	cleaned := stripSQLCommentsAndStrings(sql)
	var out []sqlWriteTarget
	for _, stmt := range splitSQLStatements(cleaned) {
		hasConflictUpdate := rawSQLOnConflictUpdatePattern.MatchString(stmt)
		for _, m := range rawSQLSingleWritePattern.FindAllStringSubmatch(stmt, -1) {
			verb := strings.ToUpper(firstNonEmpty(m[1], m[2], m[3], m[4]))
			table := strings.ToLower(m[5])
			if verb == "INSERT" && hasConflictUpdate {
				verb = "UPSERT"
			}
			out = append(out, sqlWriteTarget{verb: verb, table: table})
		}
		for _, tm := range rawSQLTruncatePattern.FindAllStringSubmatch(stmt, -1) {
			for _, part := range strings.Split(tm[1], ",") {
				fields := strings.Fields(part)
				if len(fields) == 0 {
					continue
				}
				idx := 0
				if strings.EqualFold(fields[idx], "ONLY") {
					idx++
				}
				if idx >= len(fields) {
					continue
				}
				tok := strings.ToLower(strings.Trim(fields[idx], `"`+"`"))
				if rawSQLTruncateStopKeyword[tok] {
					break
				}
				table := normalizeTableLiteral(fields[idx])
				if table != "" {
					out = append(out, sqlWriteTarget{verb: "TRUNCATE", table: table})
				}
			}
		}
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
