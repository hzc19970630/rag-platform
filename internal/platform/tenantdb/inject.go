package tenantdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"strconv"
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
	db.Callback().Update().After("gorm:setup_reflect_value").Before("gorm:update").Register("tenant:scope", injectTenantUpdate)
	db.Callback().Delete().Before("gorm:delete").Register("tenant:scope", injectTenantDelete)
	db.Callback().Create().Before("gorm:create").Register("tenant:scope", injectTenantCreate)
}

func injectTenantQuery(tx *gorm.DB) {
	tenant, table, ok := scopeTarget(tx)
	if !ok || hasTenantPredicate(tx.Statement, table, tenant) {
		return
	}
	addTenantPredicate(tx, table, tenant)
}

func injectTenantUpdate(tx *gorm.DB) {
	injectTenantWrite(tx, hasUpdatePrimaryKeyCondition)
}

func injectTenantDelete(tx *gorm.DB) {
	injectTenantWrite(tx, hasDeletePrimaryKeyCondition)
}

func injectTenantWrite(tx *gorm.DB, hasPK func(*gorm.Statement) bool) {
	if tx == nil || tx.Error != nil {
		return
	}
	tenant, table, ok := scopeTarget(tx)
	if !ok || hasTenantPredicate(tx.Statement, table, tenant) {
		return
	}
	// Preserve GORM's ErrMissingWhereClause safeguard: injecting tenant_id = ?
	// before gorm:update / gorm:delete would otherwise make an unscoped write
	// look like it has a WHERE clause and mutate every row of the tenant.
	if !tx.AllowGlobalUpdate && !hasExistingWhereClause(tx.Statement) && !hasPK(tx.Statement) {
		_ = tx.AddError(gorm.ErrMissingWhereClause)
		return
	}
	addTenantPredicate(tx, table, tenant)
}

func hasExistingWhereClause(stmt *gorm.Statement) bool {
	if stmt == nil {
		return false
	}
	where, ok := stmt.Clauses["WHERE"]
	if !ok || where.Expression == nil {
		return false
	}
	if exprs, isWhere := unwrapWhereExprs(where.Expression); isWhere {
		return whereExprsNonEmpty(exprs)
	}
	rv := reflect.ValueOf(where.Expression)
	if rv.Kind() == reflect.Ptr && rv.IsNil() {
		return false
	}
	return true
}

func whereExprsNonEmpty(exprs []clause.Expression) bool {
	for _, expr := range exprs {
		if expr == nil {
			continue
		}
		switch typed := expr.(type) {
		case clause.Where:
			if whereExprsNonEmpty(typed.Exprs) {
				return true
			}
		case *clause.Where:
			if typed != nil && whereExprsNonEmpty(typed.Exprs) {
				return true
			}
		case clause.AndConditions:
			if whereExprsNonEmpty(typed.Exprs) {
				return true
			}
		case *clause.AndConditions:
			if typed != nil && whereExprsNonEmpty(typed.Exprs) {
				return true
			}
		case clause.OrConditions:
			if whereExprsNonEmpty(typed.Exprs) {
				return true
			}
		case *clause.OrConditions:
			if typed != nil && whereExprsNonEmpty(typed.Exprs) {
				return true
			}
		default:
			rv := reflect.ValueOf(expr)
			if rv.Kind() == reflect.Ptr && rv.IsNil() {
				continue
			}
			return true
		}
	}
	return false
}

// hasUpdatePrimaryKeyCondition mirrors GORM v1.31.2 callbacks/update.go after
// gorm:setup_reflect_value has populated Statement.ReflectValue. It inspects
// ONLY Statement.ReflectValue and never falls back to Statement.Dest or
// Statement.Model separately (for example, Model((*T)(nil)).Select(...).Updates(&T{ID:...})
// leaves ReflectValue invalid and emits an UPDATE without a PK WHERE clause).
func hasUpdatePrimaryKeyCondition(stmt *gorm.Statement) bool {
	if stmt == nil || stmt.Schema == nil || len(stmt.Schema.PrimaryFields) == 0 {
		return false
	}
	ctx := stmt.Context
	if ctx == nil {
		ctx = context.Background()
	}
	return stmt.ReflectValue.IsValid() && valueHasPrimaryKey(ctx, stmt.Schema, stmt.ReflectValue)
}

// hasDeletePrimaryKeyCondition mirrors GORM v1.31.2 callbacks/delete.go:
// Delete extracts primary keys from Statement.ReflectValue, and only falls back
// to Statement.Model when Statement.ReflectValue.CanAddr() && Dest != Model.
func hasDeletePrimaryKeyCondition(stmt *gorm.Statement) bool {
	if stmt == nil || stmt.Schema == nil || len(stmt.Schema.PrimaryFields) == 0 {
		return false
	}
	ctx := stmt.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if stmt.ReflectValue.IsValid() && valueHasPrimaryKey(ctx, stmt.Schema, stmt.ReflectValue) {
		return true
	}
	if stmt.ReflectValue.IsValid() && stmt.ReflectValue.CanAddr() && stmt.Dest != stmt.Model && stmt.Model != nil {
		return valueHasPrimaryKey(ctx, stmt.Schema, reflect.ValueOf(stmt.Model))
	}
	return false
}

func valueHasPrimaryKey(ctx context.Context, sch *schema.Schema, rv reflect.Value) bool {
	if !rv.IsValid() || sch == nil || sch.ModelType == nil || len(sch.PrimaryFields) == 0 {
		return false
	}
	for rv.Kind() == reflect.Ptr || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return false
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.Struct:
		return structHasPrimaryKey(ctx, sch, rv)
	case reflect.Slice, reflect.Array:
		n := rv.Len()
		if n == 0 {
			return false
		}
		for i := 0; i < n; i++ {
			elem := rv.Index(i)
			for elem.Kind() == reflect.Ptr || elem.Kind() == reflect.Interface {
				if elem.IsNil() {
					return false
				}
				elem = elem.Elem()
			}
			if elem.Kind() != reflect.Struct || !structHasPrimaryKey(ctx, sch, elem) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func structHasPrimaryKey(ctx context.Context, sch *schema.Schema, rv reflect.Value) bool {
	if rv.Type() != sch.ModelType {
		return false
	}
	for _, field := range sch.PrimaryFields {
		if _, isZero := field.ValueOf(ctx, rv); !isZero {
			return true
		}
	}
	return false
}

func injectTenantCreate(tx *gorm.DB) {
	tenant, table, ok := scopeTarget(tx)
	if !ok {
		return
	}
	if _, hasValues := tx.Statement.Clauses["VALUES"]; hasValues {
		_ = tx.AddError(fmt.Errorf("%w: pre-built VALUES clause is not allowed for tenant table %q", ErrTenantScopeMismatch, table))
		return
	}
	ensureTenantColumnIncluded(tx.Statement)
	value := tx.Statement.ReflectValue
	if !value.IsValid() {
		if tx.Statement.Schema != nil && tx.Statement.Schema.LookUpField("TenantID") != nil {
			tx.Statement.SetColumn("TenantID", tenant)
			scopeInjections.Add(1)
			slog.Debug("tenant_scope_create", "table", table, "tenant", tenant)
			return
		}
		_ = tx.AddError(fmt.Errorf("%w: unsupported create payload for tenant table %q", ErrTenantScopeMismatch, table))
		return
	}
	for value.Kind() == reflect.Ptr || value.Kind() == reflect.Interface {
		if value.IsNil() {
			_ = tx.AddError(fmt.Errorf("%w: nil create payload for tenant table %q", ErrTenantScopeMismatch, table))
			return
		}
		value = value.Elem()
	}
	canonicalCol := canonicalTenantDBColumn(tx.Statement)
	var err error
	switch value.Kind() {
	case reflect.Map:
		err = setMapTenantValue(value, tenant, canonicalCol)
	case reflect.Slice, reflect.Array:
		for index := 0; index < value.Len(); index++ {
			if err = setCreateElementTenant(tx, value.Index(index), tenant, table, canonicalCol); err != nil {
				break
			}
		}
	case reflect.Struct:
		err = setCreateElementTenant(tx, value, tenant, table, canonicalCol)
	default:
		err = fmt.Errorf("%w: unsupported create payload kind %s for tenant table %q", ErrTenantScopeMismatch, value.Kind(), table)
	}
	if err != nil {
		_ = tx.AddError(err)
		return
	}
	scopeInjections.Add(1)
	slog.Debug("tenant_scope_create", "table", table, "tenant", tenant)
}

func canonicalTenantDBColumn(stmt *gorm.Statement) string {
	if stmt != nil && stmt.Schema != nil {
		if field := stmt.Schema.LookUpField("TenantID"); field != nil && field.DBName != "" {
			return field.DBName
		}
	}
	return "tenant_id"
}

func ensureTenantColumnIncluded(stmt *gorm.Statement) {
	if stmt == nil {
		return
	}
	if len(stmt.Omits) > 0 {
		kept := stmt.Omits[:0]
		for _, col := range stmt.Omits {
			cleaned := strings.Trim(strings.TrimSpace(col), "\"`[]")
			if strings.EqualFold(cleaned, "tenant_id") || strings.EqualFold(cleaned, "tenantid") {
				continue
			}
			kept = append(kept, col)
		}
		stmt.Omits = kept
	}
	if len(stmt.Selects) > 0 {
		hasTenantOrStar := false
		for _, col := range stmt.Selects {
			cleaned := strings.Trim(strings.TrimSpace(col), "\"`[]")
			if cleaned == "*" || strings.HasSuffix(cleaned, ".*") ||
				strings.EqualFold(cleaned, "tenant_id") || strings.EqualFold(cleaned, "tenantid") {
				hasTenantOrStar = true
				break
			}
		}
		if !hasTenantOrStar {
			stmt.Selects = append(stmt.Selects, canonicalTenantDBColumn(stmt))
		}
	}
}

func setCreateElementTenant(tx *gorm.DB, value reflect.Value, tenant, table, canonicalCol string) error {
	if !value.IsValid() {
		return fmt.Errorf("%w: invalid create element for tenant table %q", ErrTenantScopeMismatch, table)
	}
	for value.Kind() == reflect.Ptr || value.Kind() == reflect.Interface {
		if value.IsNil() {
			return fmt.Errorf("%w: nil create element for tenant table %q", ErrTenantScopeMismatch, table)
		}
		value = value.Elem()
	}
	switch value.Kind() {
	case reflect.Map:
		return setMapTenantValue(value, tenant, canonicalCol)
	case reflect.Struct:
		if tx.Statement.Schema == nil {
			return fmt.Errorf("%w: missing schema for struct create on tenant table %q", ErrTenantScopeMismatch, table)
		}
		if tx.Statement.Schema.ModelType != nil && tx.Statement.Schema.ModelType != value.Type() {
			return fmt.Errorf("%w: struct type %s does not match model schema %s for tenant table %q", ErrTenantScopeMismatch, value.Type(), tx.Statement.Schema.ModelType, table)
		}
		field := tx.Statement.Schema.LookUpField("TenantID")
		if field == nil {
			return fmt.Errorf("%w: struct model for tenant table %q lacks TenantID field", ErrTenantScopeMismatch, table)
		}
		return setTenantValue(tx, field, value, tenant)
	default:
		return fmt.Errorf("%w: unsupported create element kind %s for tenant table %q", ErrTenantScopeMismatch, value.Kind(), table)
	}
}

func setMapTenantValue(m reflect.Value, tenant, canonicalCol string) error {
	if !m.IsValid() || m.Kind() != reflect.Map || m.IsNil() {
		return fmt.Errorf("%w: map create payload must be a non-nil map", ErrTenantScopeMismatch)
	}
	keyType := m.Type().Key()
	if keyType.Kind() != reflect.String {
		return fmt.Errorf("%w: map create payload must have string keys, got %s", ErrTenantScopeMismatch, keyType)
	}
	tenantVal := reflect.ValueOf(tenant)
	if !tenantVal.Type().AssignableTo(m.Type().Elem()) {
		return fmt.Errorf("%w: map create payload values of type %s cannot hold tenant_id", ErrTenantScopeMismatch, m.Type().Elem())
	}
	var matchedKeys []reflect.Value
	iter := m.MapRange()
	for iter.Next() {
		k := iter.Key().String()
		if !strings.EqualFold(k, "tenant_id") && !strings.EqualFold(k, "tenantid") {
			continue
		}
		matchedKeys = append(matchedKeys, iter.Key())
		v := iter.Value()
		if !v.IsValid() {
			continue
		}
		for v.Kind() == reflect.Interface || v.Kind() == reflect.Ptr {
			if v.IsNil() {
				v = reflect.Value{}
				break
			}
			v = v.Elem()
		}
		if !v.IsValid() {
			continue
		}
		if v.Kind() != reflect.String {
			return fmt.Errorf("%w: %s must be a string, got %s", ErrTenantScopeMismatch, k, v.Type())
		}
		if existing := v.String(); existing != "" && existing != tenant {
			return fmt.Errorf("%w: %s has %q", ErrTenantScopeMismatch, k, existing)
		}
	}
	for _, k := range matchedKeys {
		m.SetMapIndex(k, reflect.Value{})
	}
	if canonicalCol == "" {
		canonicalCol = "tenant_id"
	}
	m.SetMapIndex(reflect.ValueOf(canonicalCol).Convert(keyType), tenantVal)
	return nil
}

func setTenantValue(tx *gorm.DB, field *schema.Field, value reflect.Value, tenant string) error {
	for value.Kind() == reflect.Ptr {
		if value.IsNil() {
			return nil
		}
		value = value.Elem()
	}
	current, isZero := field.ValueOf(tx.Statement.Context, value)
	alreadyMatches := false
	if !isZero && current != nil {
		if ns, ok := current.(sql.NullString); ok {
			if ns.Valid {
				if ns.String != "" && ns.String != tenant {
					return fmt.Errorf("%w: %s has %q", ErrTenantScopeMismatch, field.DBName, ns.String)
				}
				alreadyMatches = ns.String == tenant
			}
		} else if nsPtr, ok := current.(*sql.NullString); ok {
			if nsPtr != nil && nsPtr.Valid {
				if nsPtr.String != "" && nsPtr.String != tenant {
					return fmt.Errorf("%w: %s has %q", ErrTenantScopeMismatch, field.DBName, nsPtr.String)
				}
				alreadyMatches = nsPtr.String == tenant
			}
		} else {
			rv := reflect.ValueOf(current)
			for rv.IsValid() && (rv.Kind() == reflect.Ptr || rv.Kind() == reflect.Interface) {
				if rv.IsNil() {
					rv = reflect.Value{}
					break
				}
				rv = rv.Elem()
			}
			if rv.IsValid() {
				if rv.Kind() != reflect.String {
					return fmt.Errorf("%w: %s has unsupported type %s", ErrTenantScopeMismatch, field.DBName, rv.Type())
				}
				if existing := rv.String(); existing != "" {
					if existing != tenant {
						return fmt.Errorf("%w: %s has %q", ErrTenantScopeMismatch, field.DBName, existing)
					}
					alreadyMatches = true
				}
			}
		}
	}
	if alreadyMatches {
		return nil
	}
	if !value.CanAddr() {
		return fmt.Errorf("%w: cannot inject %s into non-addressable struct value %s", ErrTenantScopeMismatch, field.DBName, value.Type())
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
				exprCatalog := catalogName(exprSQL)
				if _, ok := tenantTableSet[exprCatalog]; ok {
					return exprSQL, true
				}
				if exprCatalog != "" && exprCatalog == catalogName(statement.Schema.Table) {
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
		} else if statement.Schema.Table != "" {
			if _, ok := tenantTableSet[catalogName(statement.Schema.Table)]; ok {
				return statement.Schema.Table, true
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

// parseTableHead normalizes the primary table clause before any comma-join:
// strips SQL comments (-- and nested /* ... */) before splitting on an unquoted
// comma, strips optional wrapping parens and PostgreSQL's leading ONLY keyword,
// and collapses whitespace around dot separators so
// "/* a, b */ ONLY (public . CHUNKS) AS c, documents d" yields ("public.CHUNKS", "c").
func parseTableHead(table string) (baseName string, alias string) {
	trimmed := strings.TrimSpace(table)
	// Strip SQL comments first and stop at the first comma outside comments
	// and double-quoted identifiers so comments like "/* a, b */ chunks c" or
	// "-- a, b\nchunks c" can never truncate the table name.
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := 0; i < len(trimmed); {
		ch := trimmed[i]
		if (ch == '-' && i+1 < len(trimmed) && trimmed[i+1] == '-') ||
			(ch == '/' && i+1 < len(trimmed) && trimmed[i+1] == '*') {
			next, _, ok := consumeSQLNonCode(trimmed, i)
			if !ok {
				break
			}
			b.WriteByte(' ')
			i = next
			continue
		}
		if ch == '"' {
			next, _, ok := consumeSQLNonCode(trimmed, i)
			if !ok {
				b.WriteString(trimmed[i:])
				break
			}
			b.WriteString(trimmed[i:next])
			i = next
			continue
		}
		if ch == ',' {
			break
		}
		b.WriteByte(ch)
		i++
	}
	cleaned := strings.TrimSpace(b.String())
	for len(cleaned) >= 2 && cleaned[0] == '(' && cleaned[len(cleaned)-1] == ')' {
		inner, ok := stripOuterParens(cleaned)
		if !ok || inner == cleaned {
			break
		}
		cleaned = inner
	}
	// Collapse spaces around '.' so "public . chunks" parses as one token.
	for strings.Contains(cleaned, " .") || strings.Contains(cleaned, ". ") {
		cleaned = strings.ReplaceAll(cleaned, " .", ".")
		cleaned = strings.ReplaceAll(cleaned, ". ", ".")
	}
	fields := strings.Fields(cleaned)
	for len(fields) > 0 && strings.EqualFold(strings.Trim(fields[0], "\"`[]()"), "ONLY") {
		fields = fields[1:]
	}
	if len(fields) == 0 {
		return "", ""
	}
	baseName = strings.Trim(fields[0], "\"`[],()")
	if len(fields) >= 3 && strings.EqualFold(fields[1], "AS") {
		alias = strings.Trim(fields[2], "\"`[],()")
	} else if len(fields) >= 2 {
		candidate := strings.Trim(fields[1], "\"`[],()")
		if candidate != "" && !isSQLClauseKeyword(candidate) {
			alias = candidate
		}
	}
	return baseName, alias
}

// catalogName strips an optional comma-join tail, leading comments, PG ONLY,
// wrapping parens, alias, quoting, and schema qualifier and normalizes to
// lowercase so explicit Table clauses match tenantTableSet.
func catalogName(table string) string {
	baseName, _ := parseTableHead(table)
	if baseName == "" {
		return ""
	}
	name := strings.Trim(baseName, "\"`[],()")
	if idx := strings.LastIndex(name, "."); idx >= 0 {
		name = strings.Trim(name[idx+1:], "\"`[],()")
	}
	return strings.ToLower(name)
}

// qualifier returns the identifier to prefix tenant_id with.
func qualifier(table string) string {
	baseName, alias := parseTableHead(table)
	if alias != "" {
		return alias
	}
	return catalogName(baseName)
}

func hasRawJoinOrComma(table string) bool {
	if strings.Contains(table, ",") {
		return true
	}
	fields := strings.Fields(table)
	for _, token := range fields[min(1, len(fields)):] {
		cleaned := strings.Trim(token, "\"`[],()")
		if strings.EqualFold(cleaned, "JOIN") {
			return true
		}
	}
	return false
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
	builder.WriteString("\n)")
}

func unwrapWhereExprs(expr clause.Expression) ([]clause.Expression, bool) {
	switch typed := expr.(type) {
	case clause.Where:
		return typed.Exprs, true
	case *clause.Where:
		if typed == nil {
			return nil, true
		}
		return typed.Exprs, true
	default:
		return nil, false
	}
}

func whereNeedsGrouping(exprs []clause.Expression) bool {
	for _, expression := range exprs {
		if expression == nil {
			continue
		}
		switch typed := expression.(type) {
		case clause.OrConditions:
			return true
		case *clause.OrConditions:
			if typed != nil {
				return true
			}
		case clause.AndConditions:
			if whereNeedsGrouping(typed.Exprs) {
				return true
			}
		case *clause.AndConditions:
			if typed != nil && whereNeedsGrouping(typed.Exprs) {
				return true
			}
		case clause.NotConditions:
			if whereNeedsGrouping(typed.Exprs) {
				return true
			}
		case *clause.NotConditions:
			if typed != nil && whereNeedsGrouping(typed.Exprs) {
				return true
			}
		case clause.Where:
			if whereNeedsGrouping(typed.Exprs) {
				return true
			}
		case *clause.Where:
			if typed != nil && whereNeedsGrouping(typed.Exprs) {
				return true
			}
		case clause.Expr:
			if sqlExprNeedsGrouping(typed.SQL) {
				return true
			}
		case *clause.Expr:
			if typed == nil {
				continue
			}
			if sqlExprNeedsGrouping(typed.SQL) {
				return true
			}
		case clause.NamedExpr:
			if sqlExprNeedsGrouping(typed.SQL) {
				return true
			}
		case *clause.NamedExpr:
			if typed == nil {
				continue
			}
			if sqlExprNeedsGrouping(typed.SQL) {
				return true
			}
		case clause.Eq, *clause.Eq,
			clause.Neq, *clause.Neq,
			clause.Gt, *clause.Gt,
			clause.Gte, *clause.Gte,
			clause.Lt, *clause.Lt,
			clause.Lte, *clause.Lte,
			clause.IN, *clause.IN,
			clause.Like, *clause.Like,
			groupedWhere, *groupedWhere:
			// Known non-OR leaf clauses (or already parenthesized).
		default:
			// Fail closed for unknown clause.Expression implementations that may emit top-level OR.
			return true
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
	if whereClause, ok := tx.Statement.Clauses["WHERE"]; ok && whereClause.Expression != nil {
		if existingExprs, isWhere := unwrapWhereExprs(whereClause.Expression); isWhere {
			if len(existingExprs) > 0 && whereNeedsGrouping(existingExprs) {
				// Parenthesize any existing WHERE containing top-level OR / OrConditions /
				// unknown expressions before AND-ing tenant_id so SQL AND-over-OR precedence
				// can never let an earlier OR branch bypass tenant isolation.
				whereClause.Expression = clause.Where{
					Exprs: []clause.Expression{
						groupedWhere{exprs: existingExprs},
						tenantEq,
					},
				}
				tx.Statement.Clauses["WHERE"] = whereClause
				scopeInjections.Add(1)
				slog.Warn("tenant_scope_injected", "table", table, "tenant", tenant, "mode", string(CurrentRLSMode()))
				return
			}
			if _, isPtr := whereClause.Expression.(*clause.Where); isPtr && len(existingExprs) > 0 {
				// Normalize *clause.Where so GORM's Where.MergeClause (which expects value
				// clause.Where) cannot overwrite existing predicates.
				merged := make([]clause.Expression, 0, len(existingExprs)+1)
				merged = append(merged, existingExprs...)
				merged = append(merged, tenantEq)
				whereClause.Expression = clause.Where{Exprs: merged}
				tx.Statement.Clauses["WHERE"] = whereClause
				scopeInjections.Add(1)
				slog.Warn("tenant_scope_injected", "table", table, "tenant", tenant, "mode", string(CurrentRLSMode()))
				return
			}
		} else {
			// Unknown non-Where expression stored directly in WHERE clause: wrap it inside
			// groupedWhere before AND-ing tenant_id so any embedded OR cannot bypass isolation.
			whereClause.Expression = clause.Where{
				Exprs: []clause.Expression{
					groupedWhere{exprs: []clause.Expression{whereClause.Expression}},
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

func hasTenantPredicate(statement *gorm.Statement, table, tenant string) bool {
	if statement == nil {
		return false
	}
	where, ok := statement.Clauses["WHERE"]
	if !ok || where.Expression == nil {
		return false
	}
	exprs, isWhere := unwrapWhereExprs(where.Expression)
	if !isWhere {
		return false
	}
	primaryQual := qualifier(table)
	hasJoins := len(statement.Joins) > 0 || hasRawJoinOrComma(table)
	return expressionsHaveTenantMatch(exprs, tenant, true, primaryQual, hasJoins)
}

func expressionHasTenant(expression clause.Expression, tenant string) bool {
	return expressionHasTenantMatch(expression, tenant, false, "", false)
}

func expressionHasTenantMatch(expression clause.Expression, tenant string, checkQual bool, expectedQual string, hasJoins bool) bool {
	if expression == nil {
		return false
	}
	switch typed := expression.(type) {
	case clause.Eq:
		return isTenantColumnMatch(typed.Column, checkQual, expectedQual, hasJoins) && valueMatchesTenant(typed.Value, tenant)
	case *clause.Eq:
		return typed != nil && isTenantColumnMatch(typed.Column, checkQual, expectedQual, hasJoins) && valueMatchesTenant(typed.Value, tenant)
	case clause.AndConditions:
		return expressionsHaveTenantMatch(typed.Exprs, tenant, checkQual, expectedQual, hasJoins)
	case *clause.AndConditions:
		return typed != nil && expressionsHaveTenantMatch(typed.Exprs, tenant, checkQual, expectedQual, hasJoins)
	case clause.Where:
		return expressionsHaveTenantMatch(typed.Exprs, tenant, checkQual, expectedQual, hasJoins)
	case *clause.Where:
		return typed != nil && expressionsHaveTenantMatch(typed.Exprs, tenant, checkQual, expectedQual, hasJoins)
	case groupedWhere:
		return expressionsHaveTenantMatch(typed.exprs, tenant, checkQual, expectedQual, hasJoins)
	case *groupedWhere:
		return typed != nil && expressionsHaveTenantMatch(typed.exprs, tenant, checkQual, expectedQual, hasJoins)
	case clause.Expr:
		return sqlHasTenantEqualityMatch(typed.SQL, typed.Vars, tenant, checkQual, expectedQual, hasJoins)
	case *clause.Expr:
		return typed != nil && sqlHasTenantEqualityMatch(typed.SQL, typed.Vars, tenant, checkQual, expectedQual, hasJoins)
	case clause.NamedExpr:
		return sqlHasTenantEqualityMatch(typed.SQL, typed.Vars, tenant, checkQual, expectedQual, hasJoins)
	case *clause.NamedExpr:
		return typed != nil && sqlHasTenantEqualityMatch(typed.SQL, typed.Vars, tenant, checkQual, expectedQual, hasJoins)
	default:
		// Negated, range, LIKE, OR, NOT, and unknown expressions never count as a
		// positive tenant scope predicate and must still receive tenant_id = ?.
		return false
	}
}

func expressionsHaveTenant(expressions []clause.Expression, tenant string) bool {
	return expressionsHaveTenantMatch(expressions, tenant, false, "", false)
}

func expressionsHaveTenantMatch(expressions []clause.Expression, tenant string, checkQual bool, expectedQual string, hasJoins bool) bool {
	// If any sibling (or nested AndConditions / Where / unknown expression) contains
	// an OrConditions or an ungrouped top-level OR expression (including newline/tab
	// OR that GORM does not auto-parenthesize), fail closed so addTenantPredicate
	// wraps the entire WHERE clause and ANDs tenant_id = contextTenant.
	if whereNeedsGrouping(expressions) {
		return false
	}
	for _, expression := range expressions {
		if expressionHasTenantMatch(expression, tenant, checkQual, expectedQual, hasJoins) {
			return true
		}
	}
	return false
}

func valueMatchesTenant(val any, tenant string) bool {
	switch typed := val.(type) {
	case string:
		return typed == tenant
	case *string:
		return typed != nil && *typed == tenant
	default:
		return false
	}
}

const (
	sqlIdentToken    = `(?:"[a-z_][a-z0-9_]*"|` + "`[a-z_][a-z0-9_]*`" + `|[a-z_][a-z0-9_]*)`
	sqlTenantIDToken = `(?:"tenant_id"|` + "`tenant_id`" + `|tenant_id)`
)

var (
	tenantColumnIdentPattern = regexp.MustCompile(`(?i)^(?:(?:` + sqlIdentToken + `\.)?(` + sqlIdentToken + `)\.)?` + sqlTenantIDToken + `$`)
	tenantEqualityPattern    = regexp.MustCompile(`(?i)^(?:(?:` + sqlIdentToken + `\.)?(` + sqlIdentToken + `)\.)?` + sqlTenantIDToken + `\s*=\s*(.+)$`)
	tenantValueRHS           = regexp.MustCompile(`(?i)^(?:\?|\$\d+|@[a-zA-Z_][a-zA-Z0-9_]*|'[^']*')(?:\s*::\s*(?:text|uuid|varchar|character\s+varying|bpchar|char))?$`)
)

func tenantQualifierMatches(colTable, expectedQual string, hasJoins bool) bool {
	colTable = strings.Trim(strings.TrimSpace(colTable), "\"`")
	if colTable == clause.CurrentTable {
		return true
	}
	if colTable != "" {
		return expectedQual != "" && strings.EqualFold(colTable, expectedQual)
	}
	return !hasJoins
}

func extractTenantColumnQualifier(column any) (string, bool) {
	switch typed := column.(type) {
	case clause.Column:
		if !strings.EqualFold(typed.Name, "tenant_id") {
			return "", false
		}
		return typed.Table, true
	case *clause.Column:
		if typed == nil || !strings.EqualFold(typed.Name, "tenant_id") {
			return "", false
		}
		return typed.Table, true
	case string:
		match := tenantColumnIdentPattern.FindStringSubmatch(strings.TrimSpace(typed))
		if match == nil {
			return "", false
		}
		return match[1], true
	case clause.Expr:
		match := tenantColumnIdentPattern.FindStringSubmatch(strings.TrimSpace(typed.SQL))
		if match == nil {
			return "", false
		}
		return match[1], true
	case *clause.Expr:
		if typed == nil {
			return "", false
		}
		match := tenantColumnIdentPattern.FindStringSubmatch(strings.TrimSpace(typed.SQL))
		if match == nil {
			return "", false
		}
		return match[1], true
	default:
		return "", false
	}
}

func isTenantColumn(column any) bool {
	_, ok := extractTenantColumnQualifier(column)
	return ok
}

func isTenantColumnMatch(column any, checkQual bool, expectedQual string, hasJoins bool) bool {
	colTable, ok := extractTenantColumnQualifier(column)
	if !ok {
		return false
	}
	if !checkQual {
		return true
	}
	return tenantQualifierMatches(colTable, expectedQual, hasJoins)
}

// sqlHasTenantEquality checks whether a raw SQL WHERE expression contains a
// top-level positive equality conjunct on tenant_id whose bound value matches
// the context tenant (for example "tenant_id = ?" with vars=["tenant-a"]).
// Top-level OR, NOT, inequalities (!=, <>), tautologies, substring lookalikes
// (parent_tenant_id = ?), and explicit predicates targeting another tenant all
// return false so context tenant injection still enforces fail-closed scoping.
func sqlHasTenantEquality(sqlText string, vars []any, tenant string) bool {
	return sqlHasTenantEqualityMatch(sqlText, vars, tenant, false, "", false)
}

func sqlHasTenantEqualityForTable(sqlText string, vars []any, tenant, expectedQual string, hasJoins bool) bool {
	return sqlHasTenantEqualityMatch(sqlText, vars, tenant, true, expectedQual, hasJoins)
}

func sqlExprNeedsGrouping(sqlText string) bool {
	if hasTopLevelSetOpOrSemicolon(sqlText) {
		return true
	}
	parts, ok := splitTopLevelKeyword(sqlText, "OR")
	return !ok || len(parts) > 1
}

func sqlHasTenantEqualityMatch(sqlText string, vars []any, tenant string, checkQual bool, expectedQual string, hasJoins bool) bool {
	if hasTopLevelSetOpOrSemicolon(sqlText) {
		return false
	}
	trimmed, ok := stripOuterParens(sqlText)
	if !ok || trimmed == "" || hasTopLevelSetOpOrSemicolon(trimmed) {
		return false
	}
	orParts, ok := splitTopLevelKeyword(trimmed, "OR")
	if !ok || len(orParts) > 1 {
		return false
	}
	andParts, ok := splitTopLevelKeyword(trimmed, "AND")
	if !ok {
		return false
	}
	qmarkIdx := 0
	for _, part := range andParts {
		conjunct, ok := stripOuterParens(part)
		if !ok {
			return false
		}
		partQMarks, ok := countQuestionPlaceholders(part)
		if !ok {
			return false
		}
		match := tenantEqualityPattern.FindStringSubmatch(conjunct)
		if match == nil {
			qmarkIdx += partQMarks
			continue
		}
		if checkQual && !tenantQualifierMatches(match[1], expectedQual, hasJoins) {
			qmarkIdx += partQMarks
			continue
		}
		rhs := strings.TrimSpace(match[2])
		if !tenantValueRHS.MatchString(rhs) {
			qmarkIdx += partQMarks
			continue
		}
		if rhsMatchesTenant(rhs, qmarkIdx, vars, tenant) {
			return true
		}
		qmarkIdx += partQMarks
	}
	return false
}

func rhsMatchesTenant(rhs string, qmarkIdx int, vars []any, tenant string) bool {
	// Strip optional PostgreSQL type cast suffix (e.g. ?::text, $1::varchar).
	if castIdx := strings.Index(rhs, "::"); castIdx >= 0 {
		rhs = strings.TrimSpace(rhs[:castIdx])
	}
	switch {
	case rhs == "?":
		return qmarkIdx >= 0 && qmarkIdx < len(vars) && valueMatchesTenant(vars[qmarkIdx], tenant)
	case strings.HasPrefix(rhs, "$"):
		n, err := strconv.Atoi(rhs[1:])
		if err != nil || n < 1 || n > len(vars) {
			return false
		}
		return valueMatchesTenant(vars[n-1], tenant)
	case strings.HasPrefix(rhs, "@"):
		name := rhs[1:]
		for _, v := range vars {
			switch typed := v.(type) {
			case sql.NamedArg:
				if typed.Name == name && valueMatchesTenant(typed.Value, tenant) {
					return true
				}
			case map[string]any:
				if val, ok := typed[name]; ok && valueMatchesTenant(val, tenant) {
					return true
				}
			}
		}
		return false
	case len(rhs) >= 2 && rhs[0] == '\'' && rhs[len(rhs)-1] == '\'':
		return rhs[1:len(rhs)-1] == tenant
	default:
		return false
	}
}

func isDollarTagStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b >= 0x80
}

func isDollarTagCont(b byte) bool {
	return isDollarTagStart(b) || (b >= '0' && b <= '9')
}

// matchDollarQuoteTag matches PostgreSQL dollar-quote opening delimiters:
// $$ or $[A-Za-z_\x80-\xff][A-Za-z0-9_\x80-\xff]*$. Positional parameters such
// as $1 never match because tag start bytes exclude ASCII digits.
func matchDollarQuoteTag(s string, i int) (string, bool) {
	if i < 0 || i >= len(s) || s[i] != '$' {
		return "", false
	}
	if i+1 < len(s) && s[i+1] == '$' {
		return "$$", true
	}
	if i+1 >= len(s) || !isDollarTagStart(s[i+1]) {
		return "", false
	}
	j := i + 2
	for j < len(s) && isDollarTagCont(s[j]) {
		j++
	}
	if j < len(s) && s[j] == '$' {
		return s[i : j+1], true
	}
	return "", false
}

// consumeSQLNonCode advances past SQL comments (--, nested /* ... */),
// PostgreSQL escape strings (E'...' / e'...'), standard single-quoted strings,
// double-quoted identifiers, and PostgreSQL dollar-quoted strings ($$...$$,
// $tag$...$tag$). Unterminated literals or comments return ok=false so callers
// fail closed.
func consumeSQLNonCode(s string, i int) (next int, consumed bool, ok bool) {
	ch := s[i]
	if ch == '-' && i+1 < len(s) && s[i+1] == '-' {
		j := i + 2
		for j < len(s) && s[j] != '\n' && s[j] != '\r' {
			j++
		}
		if j >= len(s) {
			// Unterminated trailing '--' comment without newline could comment out
			// an appended AND tenant_id = ? predicate; fail closed.
			return 0, true, false
		}
		if s[j] == '\r' && j+1 < len(s) && s[j+1] == '\n' {
			j += 2
		} else {
			j++
		}
		return j, true, true
	}
	if ch == '/' && i+1 < len(s) && s[i+1] == '*' {
		depth := 1
		j := i + 2
		for j < len(s) && depth > 0 {
			if s[j] == '/' && j+1 < len(s) && s[j+1] == '*' {
				depth++
				j += 2
				continue
			}
			if s[j] == '*' && j+1 < len(s) && s[j+1] == '/' {
				depth--
				j += 2
				continue
			}
			j++
		}
		if depth != 0 {
			return 0, true, false
		}
		return j, true, true
	}
	if (ch == 'E' || ch == 'e') && i+1 < len(s) && s[i+1] == '\'' && (i == 0 || !isSQLIdentByte(s[i-1])) {
		j := i + 2
		for j < len(s) {
			if s[j] == '\\' {
				if j+1 >= len(s) {
					return 0, true, false
				}
				j += 2
				continue
			}
			if s[j] == '\'' {
				if j+1 < len(s) && s[j+1] == '\'' {
					j += 2
					continue
				}
				return j + 1, true, true
			}
			j++
		}
		return 0, true, false
	}
	if ch == '\'' {
		j := i + 1
		for j < len(s) {
			if s[j] == '\'' {
				if j+1 < len(s) && s[j+1] == '\'' {
					j += 2
					continue
				}
				return j + 1, true, true
			}
			j++
		}
		return 0, true, false
	}
	if ch == '"' {
		j := i + 1
		for j < len(s) {
			if s[j] == '"' {
				if j+1 < len(s) && s[j+1] == '"' {
					j += 2
					continue
				}
				return j + 1, true, true
			}
			j++
		}
		return 0, true, false
	}
	if ch == '$' {
		if tag, matched := matchDollarQuoteTag(s, i); matched {
			bodyStart := i + len(tag)
			rel := strings.Index(s[bodyStart:], tag)
			if rel < 0 {
				return 0, true, false
			}
			return bodyStart + rel + len(tag), true, true
		}
	}
	return i, false, true
}

func countQuestionPlaceholders(s string) (int, bool) {
	count := 0
	for i := 0; i < len(s); {
		if next, consumed, ok := consumeSQLNonCode(s, i); consumed {
			if !ok {
				return 0, false
			}
			i = next
			continue
		}
		if s[i] == '?' {
			count++
		}
		i++
	}
	return count, true
}

func stripOuterParens(s string) (string, bool) {
	s = strings.TrimSpace(s)
	for len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		depth := 0
		wrapsAll := true
		for i := 0; i < len(s); {
			if next, consumed, ok := consumeSQLNonCode(s, i); consumed {
				if !ok {
					return "", false
				}
				i = next
				continue
			}
			switch s[i] {
			case '(':
				depth++
			case ')':
				depth--
				if depth < 0 {
					return "", false
				}
				if depth == 0 && i < len(s)-1 {
					wrapsAll = false
				}
			}
			if !wrapsAll {
				break
			}
			i++
		}
		if !wrapsAll || depth != 0 {
			break
		}
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s, true
}

func matchSQLKeywordAt(s string, i int, keyword string) bool {
	kwLen := len(keyword)
	if i < 0 || i+kwLen > len(s) || !strings.EqualFold(s[i:i+kwLen], keyword) {
		return false
	}
	leftOK := i == 0 || !isSQLIdentByte(s[i-1])
	rightOK := i+kwLen == len(s) || !isSQLIdentByte(s[i+kwLen])
	return leftOK && rightOK
}

func hasTopLevelSetOpOrSemicolon(sql string) bool {
	depth := 0
	caseDepth := 0
	for i := 0; i < len(sql); {
		if next, consumed, ok := consumeSQLNonCode(sql, i); consumed {
			if !ok {
				return true
			}
			i = next
			continue
		}
		switch sql[i] {
		case '(':
			depth++
			i++
		case ')':
			depth--
			if depth < 0 {
				return true
			}
			i++
		case ';':
			if depth == 0 {
				return true
			}
			i++
		default:
			if matchSQLKeywordAt(sql, i, "CASE") {
				caseDepth++
				i += 4
				continue
			}
			if matchSQLKeywordAt(sql, i, "END") {
				caseDepth--
				if caseDepth < 0 {
					return true
				}
				i += 3
				continue
			}
			if depth == 0 && caseDepth == 0 {
				for _, op := range []string{"UNION", "INTERSECT", "EXCEPT"} {
					if matchSQLKeywordAt(sql, i, op) {
						return true
					}
				}
			}
			i++
		}
	}
	return depth != 0 || caseDepth != 0
}

func splitTopLevelKeyword(sql, keyword string) ([]string, bool) {
	kwLen := len(keyword)
	var parts []string
	start := 0
	depth := 0
	caseDepth := 0
	for i := 0; i < len(sql); {
		if next, consumed, ok := consumeSQLNonCode(sql, i); consumed {
			if !ok {
				return nil, false
			}
			i = next
			continue
		}
		switch sql[i] {
		case '(':
			depth++
			i++
		case ')':
			depth--
			if depth < 0 {
				return nil, false
			}
			i++
		default:
			if matchSQLKeywordAt(sql, i, "CASE") {
				caseDepth++
				i += 4
				continue
			}
			if matchSQLKeywordAt(sql, i, "END") {
				caseDepth--
				if caseDepth < 0 {
					return nil, false
				}
				i += 3
				continue
			}
			if depth == 0 && caseDepth == 0 && matchSQLKeywordAt(sql, i, keyword) {
				parts = append(parts, strings.TrimSpace(sql[start:i]))
				start = i + kwLen
				i += kwLen
				continue
			}
			i++
		}
	}
	if depth != 0 || caseDepth != 0 {
		return nil, false
	}
	parts = append(parts, strings.TrimSpace(sql[start:]))
	return parts, true
}

func isSQLIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b >= 0x80
}
