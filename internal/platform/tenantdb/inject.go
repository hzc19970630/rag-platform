package tenantdb

import (
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// bypassSetting marks a statement built through Unscoped. The tenant injection
// callback skips it; the reason is already logged by Unscoped.
const bypassSetting = "tenantdb:bypass"

// ErrTenantScopeMismatch is returned when a row already carries another
// tenant's id. The callback fails closed instead of silently rewriting it.
var ErrTenantScopeMismatch = errors.New("row tenant does not match the request tenant")

var scopeInjections atomic.Int64

// ScopeInjectionCount reports how many statements the callback had to scope.
// It is used by tests and can back an operator metric later.
func ScopeInjectionCount() int64 { return scopeInjections.Load() }

// ResetScopeInjectionCount resets the counter. Tests use it to isolate runs.
func ResetScopeInjectionCount() { scopeInjections.Store(0) }

// InstallTenantScopeCallbacks adds tenant_id to GORM statements that run with
// a tenant context. It is defense in depth for the GORM half of the query
// surface: callers should still use Scoped/MustScoped, and the static gate
// covers direct chains. Maintenance code that must cross tenants opts out with
// Unscoped.
func InstallTenantScopeCallbacks(db *gorm.DB) {
	if db == nil {
		return
	}
	db.Callback().Query().Before("gorm:query").Register("tenant:scope", injectTenantQuery)
	db.Callback().Update().Before("gorm:update").Register("tenant:scope", injectTenantWrite)
	db.Callback().Delete().Before("gorm:delete").Register("tenant:scope", injectTenantWrite)
	db.Callback().Create().Before("gorm:create").Register("tenant:scope", injectTenantCreate)
}

func injectTenantQuery(tx *gorm.DB) {
	tenant, table, ok := scopeTarget(tx)
	if !ok || hasTenantPredicate(tx.Statement) {
		return
	}
	addTenantPredicate(tx, table, tenant)
}

func injectTenantWrite(tx *gorm.DB) {
	injectTenantQuery(tx)
}

func injectTenantCreate(tx *gorm.DB) {
	tenant, _, ok := scopeTarget(tx)
	if !ok || tx.Statement.Schema == nil {
		return
	}
	field := tx.Statement.Schema.LookUpField("TenantID")
	if field == nil {
		return
	}
	value := tx.Statement.ReflectValue
	if !value.IsValid() {
		tx.Statement.SetColumn("TenantID", tenant)
		scopeInjections.Add(1)
		return
	}
	for value.Kind() == reflect.Ptr {
		if value.IsNil() {
			return
		}
		value = value.Elem()
	}
	var err error
	switch value.Kind() {
	case reflect.Slice, reflect.Array:
		for index := 0; index < value.Len(); index++ {
			if err = setTenantValue(tx, field, value.Index(index), tenant); err != nil {
				break
			}
		}
	default:
		err = setTenantValue(tx, field, value, tenant)
	}
	if err != nil {
		_ = tx.AddError(err)
		return
	}
	scopeInjections.Add(1)
	slog.Debug("tenant_scope_create", "table", tx.Statement.Schema.Table, "tenant", tenant)
}

func setTenantValue(tx *gorm.DB, field *schema.Field, value reflect.Value, tenant string) error {
	for value.Kind() == reflect.Ptr {
		if value.IsNil() {
			return nil
		}
		value = value.Elem()
	}
	current, _ := field.ValueOf(tx.Statement.Context, value)
	switch typed := current.(type) {
	case string:
		if typed != "" && typed != tenant {
			return fmt.Errorf("%w: %s has %q", ErrTenantScopeMismatch, field.DBName, typed)
		}
	case *string:
		if typed != nil && *typed != "" && *typed != tenant {
			return fmt.Errorf("%w: %s has %q", ErrTenantScopeMismatch, field.DBName, *typed)
		}
	}
	return field.Set(tx.Statement.Context, value, tenant)
}

// scopeTarget reports whether this statement should be tenant-scoped. It
// requires a tenant in context, a tenant-owned model/table and no bypass.
func scopeTarget(tx *gorm.DB) (tenant, table string, ok bool) {
	if tx == nil || tx.Statement == nil {
		return "", "", false
	}
	if CurrentRLSMode() == RLSModeOff {
		return "", "", false
	}
	tenant, ok = TenantFrom(tx.Statement.Context)
	if !ok {
		return "", "", false
	}
	if bypassed(tx.Statement) {
		return "", "", false
	}
	table, owned := tenantOwnedTable(tx.Statement)
	if !owned {
		return "", "", false
	}
	return tenant, table, true
}

func bypassed(statement *gorm.Statement) bool {
	if statement == nil {
		return false
	}
	value, ok := statement.Settings.Load(bypassSetting)
	if !ok {
		return false
	}
	flag, _ := value.(bool)
	return flag
}

// tenantOwnedTable resolves the statement's primary table. Schema inspection
// handles Model/Find/Save chains; the table catalog covers Table(...) chains
// whose destination struct does not embed TenantID (including aliased tables
// such as db.Table("chunks c"), where GORM stores the alias "c" in Table and
// the full "chunks c" expression in TableExpr).
func tenantOwnedTable(statement *gorm.Statement) (string, bool) {
	exprSQL := ""
	if statement.TableExpr != nil {
		exprSQL = strings.TrimSpace(statement.TableExpr.SQL)
	}
	table := strings.TrimSpace(statement.Table)
	if statement.Schema != nil {
		if statement.Schema.LookUpField("TenantID") != nil {
			if exprSQL != "" {
				if _, ok := tenantTableSet[catalogName(exprSQL)]; ok {
					return exprSQL, true
				}
			}
			return tableName(table, statement.Schema.Table), true
		}
		if exprSQL != "" {
			if _, ok := tenantTableSet[catalogName(exprSQL)]; ok {
				return exprSQL, true
			}
		}
		if table != "" {
			if _, ok := tenantTableSet[catalogName(table)]; ok {
				return table, true
			}
		}
		return tableName(table, statement.Schema.Table), false
	}
	if exprSQL != "" {
		if _, ok := tenantTableSet[catalogName(exprSQL)]; ok {
			return exprSQL, true
		}
	}
	if table == "" {
		return "", false
	}
	name := tableName(table, "")
	if _, ok := tenantTableSet[catalogName(name)]; ok {
		return name, true
	}
	return name, false
}

// tableName keeps a caller-supplied alias (for example "memberships m") and
// falls back to the schema table when no explicit table was set.
func tableName(explicit, fallback string) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	return fallback
}

// catalogName strips an optional alias ("chunks c" -> "chunks"), quoting
// ("`chunks`" / "\"chunks\"" -> "chunks"), and schema qualifier
// ("public.chunks" -> "chunks") so explicit Table clauses can be matched
// against the tenant table catalog.
func catalogName(table string) string {
	fields := strings.Fields(table)
	if len(fields) == 0 {
		return ""
	}
	name := strings.Trim(fields[0], "\"`")
	if idx := strings.LastIndex(name, "."); idx >= 0 {
		name = strings.Trim(name[idx+1:], "\"`")
	}
	return name
}

// qualifier returns the identifier to prefix tenant_id with. A table clause may
// carry an alias ("chunks c", "chunks AS c"); qualifying with the alias keeps
// joins unambiguous while ignoring trailing SQL keywords if a raw join appears.
func qualifier(table string) string {
	fields := strings.Fields(table)
	switch len(fields) {
	case 0:
		return ""
	case 1:
		return catalogName(fields[0])
	default:
		if len(fields) >= 3 && strings.EqualFold(fields[1], "AS") {
			return strings.Trim(fields[2], "\"`")
		}
		candidate := strings.Trim(fields[1], "\"`,")
		if candidate != "" && !isSQLClauseKeyword(candidate) {
			return candidate
		}
		return catalogName(fields[0])
	}
}

func isSQLClauseKeyword(token string) bool {
	switch strings.ToUpper(token) {
	case "JOIN", "INNER", "LEFT", "RIGHT", "FULL", "OUTER", "CROSS", "NATURAL", "USING", "ON", "WHERE", "SET", "ORDER", "GROUP", "HAVING", "LIMIT", "OFFSET":
		return true
	default:
		return false
	}
}

type groupedWhere struct {
	exprs []clause.Expression
}

func (g groupedWhere) Build(builder clause.Builder) {
	builder.WriteByte('(')
	clause.Where{Exprs: g.exprs}.Build(builder)
	builder.WriteByte(')')
}

func whereNeedsGrouping(exprs []clause.Expression) bool {
	for _, expression := range exprs {
		switch typed := expression.(type) {
		case clause.OrConditions:
			return true
		case clause.Expr:
			if len(splitTopLevelKeyword(stripOuterParens(typed.SQL), "OR")) > 1 {
				return true
			}
		case clause.NamedExpr:
			if len(splitTopLevelKeyword(stripOuterParens(typed.SQL), "OR")) > 1 {
				return true
			}
		}
	}
	return false
}

func addTenantPredicate(tx *gorm.DB, table, tenant string) {
	column := clause.Column{Name: "tenant_id"}
	if alias := qualifier(table); alias != "" {
		column.Table = alias
	}
	tenantEq := clause.Eq{Column: column, Value: tenant}
	if whereClause, ok := tx.Statement.Clauses["WHERE"]; ok {
		if existing, ok := whereClause.Expression.(clause.Where); ok && len(existing.Exprs) > 0 && whereNeedsGrouping(existing.Exprs) {
			// Parenthesize any existing WHERE containing top-level OR / OrConditions
			// before AND-ing tenant_id so SQL AND-over-OR precedence can never let
			// an earlier OR branch bypass tenant isolation.
			whereClause.Expression = clause.Where{
				Exprs: []clause.Expression{
					groupedWhere{exprs: existing.Exprs},
					tenantEq,
				},
			}
			tx.Statement.Clauses["WHERE"] = whereClause
			scopeInjections.Add(1)
			slog.Warn("tenant_scope_injected", "table", table, "tenant", tenant, "mode", string(CurrentRLSMode()))
			return
		}
	}
	tx.Statement.AddClause(clause.Where{Exprs: []clause.Expression{tenantEq}})
	scopeInjections.Add(1)
	slog.Warn("tenant_scope_injected", "table", table, "tenant", tenant, "mode", string(CurrentRLSMode()))
}

func hasTenantPredicate(statement *gorm.Statement) bool {
	if statement == nil {
		return false
	}
	where, ok := statement.Clauses["WHERE"]
	if !ok || where.Expression == nil {
		return false
	}
	conditions, ok := where.Expression.(clause.Where)
	if !ok {
		return false
	}
	return expressionsHaveTenant(conditions.Exprs)
}

func expressionHasTenant(expression clause.Expression) bool {
	switch typed := expression.(type) {
	case clause.Eq:
		return isTenantColumn(typed.Column)
	case clause.AndConditions:
		return expressionsHaveTenant(typed.Exprs)
	case clause.Expr:
		return sqlHasTenantEquality(typed.SQL)
	case clause.NamedExpr:
		return sqlHasTenantEquality(typed.SQL)
	default:
		// Negated, range, LIKE, OR, and NOT expressions never count as a
		// positive tenant scope predicate and must still receive tenant_id = ?.
		return false
	}
}

func expressionsHaveTenant(expressions []clause.Expression) bool {
	// If any sibling is an OrConditions, the WHERE clause has a top-level OR
	// branch that could widen the scope across tenants; fail closed so an
	// outer tenant_id = ? predicate is injected.
	for _, expression := range expressions {
		if _, isOr := expression.(clause.OrConditions); isOr {
			return false
		}
	}
	for _, expression := range expressions {
		if expressionHasTenant(expression) {
			return true
		}
	}
	return false
}

var (
	tenantColumnIdentPattern = regexp.MustCompile(`(?i)^(?:"?[a-z_][a-z0-9_]*"?\.)?"?tenant_id"?$`)
	tenantEqualityPattern    = regexp.MustCompile(`(?i)^(?:"?[a-z_][a-z0-9_]*"?\.)?"?tenant_id"?\s*=\s*(.+)$`)
	tenantValueRHS           = regexp.MustCompile(`^(?:\?|\$\d+|@[a-zA-Z_][a-zA-Z0-9_]*|'[^']*')(?:\s*::\s*[a-zA-Z_][a-zA-Z0-9_\s]*)?$`)
)

func isTenantColumn(column any) bool {
	switch typed := column.(type) {
	case clause.Column:
		return strings.EqualFold(typed.Name, "tenant_id")
	case *clause.Column:
		return typed != nil && strings.EqualFold(typed.Name, "tenant_id")
	case string:
		return tenantColumnIdentPattern.MatchString(strings.TrimSpace(typed))
	case clause.Expr:
		return tenantColumnIdentPattern.MatchString(strings.TrimSpace(typed.SQL))
	default:
		return false
	}
}

// sqlHasTenantEquality checks whether a raw SQL WHERE expression contains a
// top-level positive equality conjunct on tenant_id (for example
// "tenant_id = ?" or "c.tenant_id = ? AND status = ?"). Top-level OR, NOT,
// inequalities (!=, <>), tautologies (tenant_id = tenant_id), and substring
// lookalikes (parent_tenant_id = ?) all return false so tenant injection runs.
func sqlHasTenantEquality(sql string) bool {
	trimmed := stripOuterParens(sql)
	if trimmed == "" {
		return false
	}
	if len(splitTopLevelKeyword(trimmed, "OR")) > 1 {
		return false
	}
	for _, part := range splitTopLevelKeyword(trimmed, "AND") {
		conjunct := stripOuterParens(part)
		match := tenantEqualityPattern.FindStringSubmatch(conjunct)
		if match == nil {
			continue
		}
		rhs := strings.TrimSpace(match[1])
		if tenantValueRHS.MatchString(rhs) {
			return true
		}
	}
	return false
}

func stripOuterParens(s string) string {
	s = strings.TrimSpace(s)
	for len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		depth := 0
		inSingle := false
		inDouble := false
		wrapsAll := true
		for i := 0; i < len(s); i++ {
			ch := s[i]
			switch {
			case inSingle:
				if ch == '\'' {
					if i+1 < len(s) && s[i+1] == '\'' {
						i++
					} else {
						inSingle = false
					}
				}
			case inDouble:
				if ch == '"' {
					if i+1 < len(s) && s[i+1] == '"' {
						i++
					} else {
						inDouble = false
					}
				}
			default:
				switch ch {
				case '\'':
					inSingle = true
				case '"':
					inDouble = true
				case '(':
					depth++
				case ')':
					depth--
					if depth == 0 && i < len(s)-1 {
						wrapsAll = false
					}
				}
			}
			if !wrapsAll {
				break
			}
		}
		if !wrapsAll || depth != 0 {
			break
		}
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func splitTopLevelKeyword(sql, keyword string) []string {
	kwLen := len(keyword)
	var parts []string
	start := 0
	depth := 0
	inSingle := false
	inDouble := false
	for i := 0; i < len(sql); i++ {
		ch := sql[i]
		switch {
		case inSingle:
			if ch == '\'' {
				if i+1 < len(sql) && sql[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
		case inDouble:
			if ch == '"' {
				if i+1 < len(sql) && sql[i+1] == '"' {
					i++
				} else {
					inDouble = false
				}
			}
		default:
			switch ch {
			case '\'':
				inSingle = true
			case '"':
				inDouble = true
			case '(':
				depth++
			case ')':
				if depth > 0 {
					depth--
				}
			default:
				if depth == 0 && i+kwLen <= len(sql) && strings.EqualFold(sql[i:i+kwLen], keyword) {
					leftOK := i == 0 || !isSQLIdentByte(sql[i-1])
					rightOK := i+kwLen == len(sql) || !isSQLIdentByte(sql[i+kwLen])
					if leftOK && rightOK {
						parts = append(parts, strings.TrimSpace(sql[start:i]))
						start = i + kwLen
						i += kwLen - 1
					}
				}
			}
		}
	}
	parts = append(parts, strings.TrimSpace(sql[start:]))
	return parts
}

func isSQLIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}
