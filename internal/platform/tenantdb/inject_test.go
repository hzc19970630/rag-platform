package tenantdb

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

type injectTestRow struct {
	ID       string `gorm:"primaryKey;size:32"`
	TenantID string `gorm:"size:64;not null;index"`
	Name     string `gorm:"size:64"`
}

func (injectTestRow) TableName() string { return "chunks" }

func openInjectDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&injectTestRow{}); err != nil {
		t.Fatalf("migrate rows: %v", err)
	}
	if err := db.Create(&[]injectTestRow{
		{ID: "a-1", TenantID: "tenant-a", Name: "a"},
		{ID: "b-1", TenantID: "tenant-b", Name: "b"},
	}).Error; err != nil {
		t.Fatalf("seed rows: %v", err)
	}
	InstallTenantScopeCallbacks(db)
	return db
}

func tenantContext(tenantID string) context.Context {
	return WithTenant(context.Background(), tenantID)
}

func TestTenantCallbackScopesQueries(t *testing.T) {
	db := openInjectDB(t)
	ResetScopeInjectionCount()

	var rows []injectTestRow
	if err := db.WithContext(tenantContext("tenant-a")).Find(&rows).Error; err != nil {
		t.Fatalf("scoped find: %v", err)
	}
	if len(rows) != 1 || rows[0].TenantID != "tenant-a" {
		t.Fatalf("callback must restrict reads to the context tenant: %+v", rows)
	}
	if ScopeInjectionCount() == 0 {
		t.Fatal("injection counter must record the scoped read")
	}

	rows = nil
	if err := db.WithContext(context.Background()).Find(&rows).Error; err != nil {
		t.Fatalf("unscoped context find: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("no tenant context must keep the query unchanged: %+v", rows)
	}
}

func TestTenantCallbackHonoursUnscopedBypass(t *testing.T) {
	db := openInjectDB(t)
	var rows []injectTestRow
	scoped := Unscoped(db.WithContext(tenantContext("tenant-a")), "test cross-tenant read")
	if err := scoped.Find(&rows).Error; err != nil {
		t.Fatalf("bypass find: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("Unscoped must bypass tenant injection: %+v", rows)
	}
}

func TestTenantCallbackScopesUpdatesAndDeletes(t *testing.T) {
	db := openInjectDB(t)
	ctx := tenantContext("tenant-a")

	result := db.WithContext(ctx).Model(&injectTestRow{}).Where("id = ?", "b-1").Update("name", "changed")
	if result.Error != nil {
		t.Fatalf("cross-tenant update: %v", result.Error)
	}
	if result.RowsAffected != 0 {
		t.Fatalf("cross-tenant update affected %d rows", result.RowsAffected)
	}

	result = db.WithContext(ctx).Model(&injectTestRow{}).Where("id = ?", "a-1").Update("name", "changed")
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("tenant update = %d rows, err=%v", result.RowsAffected, result.Error)
	}

	result = db.WithContext(ctx).Where("id = ?", "b-1").Delete(&injectTestRow{})
	if result.Error != nil {
		t.Fatalf("cross-tenant delete: %v", result.Error)
	}
	if result.RowsAffected != 0 {
		t.Fatalf("cross-tenant delete affected %d rows", result.RowsAffected)
	}
}

func TestTenantCallbackFillsCreateAndRejectsMismatch(t *testing.T) {
	db := openInjectDB(t)
	ctx := tenantContext("tenant-a")

	row := injectTestRow{ID: "a-2", Name: "created"}
	if err := db.WithContext(ctx).Create(&row).Error; err != nil {
		t.Fatalf("create with tenant context: %v", err)
	}
	if row.TenantID != "tenant-a" {
		t.Fatalf("create must fill TenantID, got %q", row.TenantID)
	}

	mismatch := injectTestRow{ID: "b-2", TenantID: "tenant-b", Name: "wrong"}
	err := db.WithContext(ctx).Create(&mismatch).Error
	if !errors.Is(err, ErrTenantScopeMismatch) {
		t.Fatalf("mismatched create error = %v, want ErrTenantScopeMismatch", err)
	}
}

func TestTenantCallbackKeepsMatchingExplicitPredicateAndBlocksMismatch(t *testing.T) {
	db := openInjectDB(t)
	ResetScopeInjectionCount()

	var sameRows []injectTestRow
	if err := db.WithContext(tenantContext("tenant-a")).
		Where("tenant_id = ?", "tenant-a").Find(&sameRows).Error; err != nil {
		t.Fatalf("matching explicit predicate find: %v", err)
	}
	if len(sameRows) != 1 || sameRows[0].TenantID != "tenant-a" {
		t.Fatalf("matching explicit tenant predicate failed: %+v", sameRows)
	}
	if ScopeInjectionCount() != 0 {
		t.Fatalf("matching explicit tenant predicate should not double-inject, got %d", ScopeInjectionCount())
	}

	var mismatchRows []injectTestRow
	if err := db.WithContext(tenantContext("tenant-a")).
		Where("tenant_id = ?", "tenant-b").Find(&mismatchRows).Error; err != nil {
		t.Fatalf("mismatched explicit predicate find: %v", err)
	}
	if len(mismatchRows) != 0 {
		t.Fatalf("explicit predicate targeting another tenant must not bypass context tenant isolation: %+v", mismatchRows)
	}
}

type anonymousRow struct {
	ID   string
	Name string
}

func TestTenantCallbackScopesTableOnlyQueries(t *testing.T) {
	db := openInjectDB(t)
	var rows []anonymousRow
	if err := db.WithContext(tenantContext("tenant-a")).Table("chunks").Find(&rows).Error; err != nil {
		t.Fatalf("table-only find: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != "a-1" {
		t.Fatalf("table catalog must scope dest without TenantID: %+v", rows)
	}
}

func TestTenantCallbackScopesAliasedTableWithoutSchema(t *testing.T) {
	db := openInjectDB(t)
	// Map/slice-of-map destinations have statement.Schema == nil; aliased
	// "chunks c" must still match the tenant table catalog via catalogName.
	var results []map[string]any
	if err := db.WithContext(tenantContext("tenant-a")).Table("chunks c").Select("c.id, c.name").Find(&results).Error; err != nil {
		t.Fatalf("aliased table query: %v", err)
	}
	if len(results) != 1 || results[0]["id"] != "a-1" {
		t.Fatalf("aliased table without schema must be tenant-scoped, got %+v", results)
	}
}

func TestHasTenantPredicateRejectsBypassPatterns(t *testing.T) {
	db := openInjectDB(t)
	ctx := tenantContext("tenant-a")

	t.Run("clause.Neq does not bypass tenant injection", func(t *testing.T) {
		var rows []injectTestRow
		err := db.WithContext(ctx).Clauses(clause.Where{
			Exprs: []clause.Expression{clause.Neq{Column: clause.Column{Name: "tenant_id"}, Value: "tenant-x"}},
		}).Find(&rows).Error
		if err != nil {
			t.Fatalf("neq query: %v", err)
		}
		if len(rows) != 1 || rows[0].TenantID != "tenant-a" {
			t.Fatalf("clause.Neq bypassed tenant scoping: %+v", rows)
		}
	})

	t.Run("clause.OrConditions does not bypass tenant injection", func(t *testing.T) {
		var rows []injectTestRow
		err := db.WithContext(ctx).Where("tenant_id = ?", "tenant-a").Or("id = ?", "b-1").Find(&rows).Error
		if err != nil {
			t.Fatalf("or query: %v", err)
		}
		if len(rows) != 1 || rows[0].TenantID != "tenant-a" {
			t.Fatalf("Or() bypassed tenant scoping: %+v", rows)
		}
	})

	t.Run("clause.OrConditions with cross-tenant first branch is parenthesized before tenant AND", func(t *testing.T) {
		var rows []injectTestRow
		err := db.WithContext(ctx).Where("id = ?", "b-1").Or("name = ?", "a").Find(&rows).Error
		if err != nil {
			t.Fatalf("flipped or query: %v", err)
		}
		if len(rows) != 1 || rows[0].TenantID != "tenant-a" || rows[0].ID != "a-1" {
			t.Fatalf("Or() with cross-tenant first branch leaked rows: %+v", rows)
		}

		rows = nil
		err = db.WithContext(ctx).Where("id = ?", "b-1").Or("tenant_id = ?", "tenant-a").Find(&rows).Error
		if err != nil {
			t.Fatalf("or with second-branch tenant query: %v", err)
		}
		if len(rows) != 1 || rows[0].TenantID != "tenant-a" {
			t.Fatalf("Or() with second-branch tenant leaked rows: %+v", rows)
		}

		rows = nil
		err = db.WithContext(ctx).Where("id = ?\nOR name = ?", "b-1", "a").Find(&rows).Error
		if err != nil {
			t.Fatalf("newline OR query: %v", err)
		}
		if len(rows) != 1 || rows[0].TenantID != "tenant-a" {
			t.Fatalf("newline OR bypassed parenthesization and leaked rows: %+v", rows)
		}

		// Sibling newline OR chained after an explicit tenant_id = ? predicate
		// (as produced by MustScoped(db, tid).Where("...\nOR ...")) must STILL
		// be parenthesized instead of short-circuiting on the first expression.
		rows = nil
		err = db.WithContext(ctx).Where("tenant_id = ?", "tenant-a").Where("id = ?\nOR name = ?", "b-1", "b").Find(&rows).Error
		if err != nil {
			t.Fatalf("sibling newline OR after tenant_id query: %v", err)
		}
		if len(rows) != 0 {
			t.Fatalf("sibling newline OR after tenant_id leaked cross-tenant rows: %+v", rows)
		}

		// Nested AndConditions containing an ungrouped newline OR must also be
		// parenthesized before appending the outer tenant_id predicate.
		rows = nil
		err = db.WithContext(ctx).Clauses(clause.Where{
			Exprs: []clause.Expression{
				clause.Eq{Column: clause.Column{Name: "tenant_id"}, Value: "tenant-a"},
				clause.AndConditions{
					Exprs: []clause.Expression{
						clause.Expr{SQL: "id = ?\nOR name = ?", Vars: []any{"b-1", "b"}},
					},
				},
			},
		}).Find(&rows).Error
		if err != nil {
			t.Fatalf("nested AndConditions newline OR query: %v", err)
		}
		if len(rows) != 0 {
			t.Fatalf("nested AndConditions newline OR leaked cross-tenant rows: %+v", rows)
		}
	})

	t.Run("qualifier extracts table alias without grabbing trailing join tokens", func(t *testing.T) {
		if got := qualifier("chunks AS c"); got != "c" {
			t.Fatalf("qualifier(AS) = %q, want c", got)
		}
		if got := qualifier("chunks c JOIN documents d ON d.id = c.document_id"); got != "c" {
			t.Fatalf("qualifier(join) = %q, want c", got)
		}
		if got := qualifier("public.chunks"); got != "chunks" {
			t.Fatalf("qualifier(schema.table) = %q, want chunks", got)
		}
	})

	t.Run("clause.NotConditions does not bypass tenant injection", func(t *testing.T) {
		var rows []injectTestRow
		err := db.WithContext(ctx).Clauses(clause.Where{
			Exprs: []clause.Expression{clause.NotConditions{Exprs: []clause.Expression{clause.Eq{Column: clause.Column{Name: "tenant_id"}, Value: "tenant-x"}}}},
		}).Find(&rows).Error
		if err != nil {
			t.Fatalf("not query: %v", err)
		}
		if len(rows) != 1 || rows[0].TenantID != "tenant-a" {
			t.Fatalf("clause.NotConditions bypassed tenant scoping: %+v", rows)
		}
	})

	t.Run("raw SQL OR, NOT, inequality, tautology, and substring false-positive do not bypass", func(t *testing.T) {
		bypasses := []string{
			"parent_tenant_id = ?",
			"tenant_id != ?",
			"tenant_id <> ?",
			"tenant_id = ? OR 1 = 1",
			"NOT (tenant_id = ?)",
			"tenant_id = tenant_id",
			"comment = 'tenant_id = 1'",
		}
		for _, expr := range bypasses {
			if sqlHasTenantEquality(expr, []any{"tenant-a"}, "tenant-a") {
				t.Errorf("sqlHasTenantEquality(%q) = true, want false", expr)
			}
		}
		valid := []struct {
			expr string
			vars []any
		}{
			{"tenant_id = ?", []any{"tenant-a"}},
			{"c.tenant_id = ?", []any{"tenant-a"}},
			{`"chunks"."tenant_id" = $1`, []any{"tenant-a"}},
			{"(tenant_id = ?) AND (name = ? OR name = ?)", []any{"tenant-a", "a", "b"}},
			{"status = 'READY' AND chunks.tenant_id = ?", []any{"tenant-a"}},
		}
		for _, tc := range valid {
			if !sqlHasTenantEquality(tc.expr, tc.vars, "tenant-a") {
				t.Errorf("sqlHasTenantEquality(%q) = false, want true", tc.expr)
			}
			if sqlHasTenantEquality(tc.expr, tc.vars, "tenant-b") {
				t.Errorf("sqlHasTenantEquality(%q) matched wrong tenant tenant-b", tc.expr)
			}
		}
	})

	t.Run("parent_tenant_id column does not suppress tenant_id injection", func(t *testing.T) {
		if err := db.Exec("ALTER TABLE chunks ADD COLUMN parent_tenant_id TEXT").Error; err != nil {
			t.Fatalf("add parent_tenant_id column: %v", err)
		}
		if err := db.Exec("UPDATE chunks SET parent_tenant_id = 'tenant-a'").Error; err != nil {
			t.Fatalf("seed parent_tenant_id: %v", err)
		}
		var rows []injectTestRow
		if err := db.WithContext(ctx).Where("parent_tenant_id = ?", "tenant-a").Find(&rows).Error; err != nil {
			t.Fatalf("query parent_tenant_id: %v", err)
		}
		if len(rows) != 1 || rows[0].TenantID != "tenant-a" {
			t.Fatalf("parent_tenant_id bypassed tenant_id scoping: %+v", rows)
		}
	})

	t.Run("cast trailing keywords, SQL comments, and NotConditions fail closed while parenthesized OR avoids noise", func(t *testing.T) {
		for _, tc := range []struct {
			expr string
			vars []any
		}{
			{"tenant_id = ?::text IS FALSE", []any{"tenant-a"}},
			{"tenant_id = ?::text IS NOT TRUE", []any{"tenant-a"}},
			{"tenant_id = ? AND 1 = 1 /* ' */ OR 1 = 1", []any{"tenant-a"}},
			{"tenant_id = ? AND 1 = 1 -- don't\n OR 1 = 1", []any{"tenant-a"}},
			{"tenant_id = ? AND 1 = 1 /* ( */ OR 1 = 1", []any{"tenant-a"}},
		} {
			if sqlHasTenantEquality(tc.expr, tc.vars, "tenant-a") {
				t.Errorf("sqlHasTenantEquality(%q) must fail closed", tc.expr)
			}
		}

		var rows []injectTestRow
		if err := MustScoped(db.WithContext(ctx), "tenant-a").Not("id = ?\nOR name = ?", "c-a", "b").Find(&rows).Error; err != nil {
			t.Fatalf("NotConditions newline OR query: %v", err)
		}
		for _, row := range rows {
			if row.TenantID != "tenant-a" {
				t.Fatalf("NotConditions newline OR leaked tenant %s", row.TenantID)
			}
		}

		before := ScopeInjectionCount()
		rows = nil
		if err := MustScoped(db.WithContext(ctx), "tenant-a").Where("((id = ?) OR (name = ?))", "c-a", "a").Find(&rows).Error; err != nil {
			t.Fatalf("properly parenthesized OR query: %v", err)
		}
		if ScopeInjectionCount() != before {
			t.Fatalf("properly parenthesized ((a) OR (b)) triggered spurious scope injection")
		}
	})
}

type injectDocRow struct {
	ID       string `gorm:"primaryKey;size:32"`
	TenantID string `gorm:"size:64;not null;index"`
	Title    string `gorm:"size:64"`
}

func (injectDocRow) TableName() string { return "documents" }

type chunkWithoutTenantIDField struct {
	ID   string `gorm:"primaryKey;size:32"`
	Name string `gorm:"size:64"`
}

func (chunkWithoutTenantIDField) TableName() string { return "chunks" }

type rawCustomORExpr struct{}

func (rawCustomORExpr) Build(builder clause.Builder) {
	_, _ = builder.WriteString("id = 'b-1' OR name = 'a'")
}

func TestP1TenantInjectionBypassesClosed(t *testing.T) {
	t.Run("JOIN predicate on joined table never suppresses primary table scoping", func(t *testing.T) {
		db := openInjectDB(t)
		if err := db.AutoMigrate(&injectDocRow{}); err != nil {
			t.Fatalf("migrate documents: %v", err)
		}
		// Seed a document in tenant-a whose id matches chunk b-1 (owned by tenant-b)
		// to prove that filtering only on d.tenant_id = 'tenant-a' would leak tenant-b's chunk.
		if err := db.Create(&[]injectDocRow{
			{ID: "a-1", TenantID: "tenant-a", Title: "doc-a"},
			{ID: "b-1", TenantID: "tenant-a", Title: "cross-link-doc"},
		}).Error; err != nil {
			t.Fatalf("seed documents: %v", err)
		}

		ctx := tenantContext("tenant-a")
		var rows []map[string]any
		if err := db.WithContext(ctx).
			Table("chunks c").
			Select("c.id, c.tenant_id").
			Joins("JOIN documents d ON d.id = c.id").
			Where("d.tenant_id = ?", "tenant-a").
			Find(&rows).Error; err != nil {
			t.Fatalf("join query with joined-table tenant predicate: %v", err)
		}
		if len(rows) != 1 || rows[0]["id"] != "a-1" || rows[0]["tenant_id"] != "tenant-a" {
			t.Fatalf("joined d.tenant_id bypassed primary table scoping: %+v", rows)
		}

		// Raw comma-join with d.tenant_id must also inject c.tenant_id = 'tenant-a'.
		rows = nil
		if err := db.WithContext(ctx).
			Table("chunks c, documents d").
			Select("c.id, c.tenant_id").
			Where("d.id = c.id AND d.tenant_id = ?", "tenant-a").
			Find(&rows).Error; err != nil {
			t.Fatalf("comma-join query: %v", err)
		}
		if len(rows) != 1 || rows[0]["id"] != "a-1" {
			t.Fatalf("comma-join bypassed primary table scoping: %+v", rows)
		}

		// Matching primary qualifier in a JOIN must NOT double-inject.
		ResetScopeInjectionCount()
		rows = nil
		if err := db.WithContext(ctx).
			Table("chunks c").
			Select("c.id").
			Joins("JOIN documents d ON d.id = c.id").
			Where("c.tenant_id = ? AND d.tenant_id = ?", "tenant-a", "tenant-a").
			Find(&rows).Error; err != nil {
			t.Fatalf("properly scoped join query: %v", err)
		}
		if len(rows) != 1 || rows[0]["id"] != "a-1" {
			t.Fatalf("properly scoped join returned %+v", rows)
		}
		if ScopeInjectionCount() != 0 {
			t.Fatalf("properly scoped join triggered redundant injection: %d", ScopeInjectionCount())
		}

		// Direct unit checks on qualifier matching & backtick quoting.
		if !tenantQualifierMatches(clause.CurrentTable, "chunks", true) {
			t.Fatal("clause.CurrentTable must match")
		}
		if tenantQualifierMatches("", "c", true) {
			t.Fatal("unqualified tenant_id must not satisfy joined query")
		}
		if !tenantQualifierMatches("", "chunks", false) {
			t.Fatal("unqualified tenant_id must satisfy non-joined query")
		}
		if tenantQualifierMatches("d", "c", true) {
			t.Fatal("mismatched qualifier d must not satisfy primary c")
		}
		if !sqlHasTenantEqualityForTable("`c`.`tenant_id` = ?", []any{"tenant-a"}, "tenant-a", "c", true) {
			t.Fatal("backtick-quoted primary qualifier must match")
		}
		if sqlHasTenantEqualityForTable("`d`.`tenant_id` = ?", []any{"tenant-a"}, "tenant-a", "c", true) {
			t.Fatal("backtick-quoted foreign qualifier must not match")
		}
	})

	t.Run("Create with map and slice-of-maps validates and injects tenant_id", func(t *testing.T) {
		db := openInjectDB(t)
		ctx := tenantContext("tenant-a")

		// 1. Single map via Table(...) without tenant_id gets tenant_id injected.
		m := map[string]any{"id": "m-1", "name": "map-row"}
		if err := db.WithContext(ctx).Table("chunks").Create(m).Error; err != nil {
			t.Fatalf("create map: %v", err)
		}
		var inserted injectTestRow
		if err := Unscoped(db, "verify map insert").First(&inserted, "id = ?", "m-1").Error; err != nil {
			t.Fatalf("load map row: %v", err)
		}
		if inserted.TenantID != "tenant-a" {
			t.Fatalf("map insert tenant_id = %q, want tenant-a", inserted.TenantID)
		}

		// 2. Single map via Model(...) without tenant_id gets tenant_id injected.
		if err := db.WithContext(ctx).Model(&injectTestRow{}).Create(map[string]any{"id": "m-model", "name": "via-model"}).Error; err != nil {
			t.Fatalf("create map via Model: %v", err)
		}
		var modelInserted injectTestRow
		if err := Unscoped(db, "verify model map insert").First(&modelInserted, "id = ?", "m-model").Error; err != nil || modelInserted.TenantID != "tenant-a" {
			t.Fatalf("model map insert = %+v err=%v", modelInserted, err)
		}

		// 3. Mismatched tenant_id / TenantID / non-string map values fail closed.
		for name, bad := range map[string]map[string]any{
			"wrong_snake": {"id": "m-bad-1", "tenant_id": "tenant-b", "name": "bad"},
			"wrong_camel": {"id": "m-bad-2", "TenantID": "tenant-b", "name": "bad"},
			"wrong_upper": {"id": "m-bad-3", "TENANT_ID": "tenant-b", "name": "bad"},
			"non_string":  {"id": "m-bad-4", "tenant_id": 42, "name": "bad"},
		} {
			if err := db.WithContext(ctx).Table("chunks").Create(bad).Error; !errors.Is(err, ErrTenantScopeMismatch) {
				t.Fatalf("%s create error = %v, want ErrTenantScopeMismatch", name, err)
			}
		}

		// 4. Slice of maps injects missing tenant_id and rejects batch with any mismatch.
		batch := []map[string]any{
			{"id": "ms-1", "name": "first"},
			{"id": "ms-2", "tenant_id": "tenant-a", "name": "second"},
		}
		if err := db.WithContext(ctx).Table("chunks").Create(batch).Error; err != nil {
			t.Fatalf("create slice of maps: %v", err)
		}
		var batchRows []injectTestRow
		if err := Unscoped(db, "verify slice map insert").Where("id IN ?", []string{"ms-1", "ms-2"}).Order("id ASC").Find(&batchRows).Error; err != nil {
			t.Fatalf("load slice map rows: %v", err)
		}
		if len(batchRows) != 2 || batchRows[0].TenantID != "tenant-a" || batchRows[1].TenantID != "tenant-a" {
			t.Fatalf("slice map rows not scoped: %+v", batchRows)
		}

		badBatch := []map[string]any{
			{"id": "ms-bad-1", "name": "ok"},
			{"id": "ms-bad-2", "tenant_id": "tenant-b", "name": "bad"},
		}
		if err := db.WithContext(ctx).Table("chunks").Create(badBatch).Error; !errors.Is(err, ErrTenantScopeMismatch) {
			t.Fatalf("mismatched slice map create error = %v, want ErrTenantScopeMismatch", err)
		}
		var leaked int64
		Unscoped(db, "verify bad batch rollback").Model(&injectTestRow{}).Where("id LIKE 'ms-bad-%'").Count(&leaked)
		if leaked != 0 {
			t.Fatalf("mismatched batch leaked %d rows", leaked)
		}

		// 5. Struct without TenantID field targeting a tenant-owned table fails closed.
		if err := db.WithContext(ctx).Table("chunks").Create(&anonymousRow{ID: "anon-1", Name: "no-tenant"}).Error; !errors.Is(err, ErrTenantScopeMismatch) {
			t.Fatalf("struct without TenantID on tenant table = %v, want ErrTenantScopeMismatch", err)
		}
	})

	t.Run("PostgreSQL dollar-quote and escape-string lexer fails closed", func(t *testing.T) {
		bypasses := []struct {
			expr string
			vars []any
		}{
			{`name = $$ AND tenant_id = 'tenant-a' $$`, nil},
			{`name = $tag$ AND tenant_id = 'tenant-a' $tag$`, nil},
			{`name = E'foo\' AND tenant_id = \'tenant-a\''`, nil},
			{`name = e'foo\' AND tenant_id = \'tenant-a\''`, nil},
			{`tenant_id = ? AND name = $$'$$ OR 1 = 1`, []any{"tenant-a"}},
			{`tenant_id = ? AND name = $t$'$$t$ OR 1 = 1`, []any{"tenant-a"}},
			{`tenant_id = ? AND name = E'a\\' OR 1 = 1`, []any{"tenant-a"}},
			{`tenant_id = ? AND name = $$unterminated`, []any{"tenant-a"}},
			{`tenant_id = ? AND name = $tag$unterminated`, []any{"tenant-a"}},
			{`tenant_id = ? AND name = E'unterminated\'`, []any{"tenant-a"}},
		}
		for _, tc := range bypasses {
			if sqlHasTenantEquality(tc.expr, tc.vars, "tenant-a") {
				t.Errorf("sqlHasTenantEquality(%q) = true, want false", tc.expr)
			}
		}

		mustGroup := []string{
			`name = $$'$$ OR 1 = 1`,
			`name = $q$'$q$ OR 1 = 1`,
			`name = E'a\\' OR 1 = 1`,
			`name = $$unterminated`,
			`name = $tag$unterminated`,
			`name = E'unterminated\'`,
		}
		for _, expr := range mustGroup {
			if !whereNeedsGrouping([]clause.Expression{clause.Expr{SQL: expr}}) {
				t.Errorf("whereNeedsGrouping(%q) = false, want true", expr)
			}
		}

		// Valid expressions with PG escape strings, dollar quotes, and $1 positional params.
		valid := []struct {
			expr string
			vars []any
		}{
			{`name = E'don\'t?' AND tenant_id = ?`, []any{"tenant-a"}},
			{`name = E'ok''?' AND tenant_id = ?`, []any{"tenant-a"}},
			{`name = $$what? OR not$$ AND tenant_id = ?`, []any{"tenant-a"}},
			{`name = $tag$what? OR not$tag$ AND tenant_id = ?`, []any{"tenant-a"}},
			{`tenant_id = $1`, []any{"tenant-a"}},
		}
		for _, tc := range valid {
			if !sqlHasTenantEquality(tc.expr, tc.vars, "tenant-a") {
				t.Errorf("sqlHasTenantEquality(%q) = false, want true", tc.expr)
			}
			if whereNeedsGrouping([]clause.Expression{clause.Expr{SQL: tc.expr, Vars: tc.vars}}) {
				t.Errorf("whereNeedsGrouping(%q) = true, want false", tc.expr)
			}
		}
		if _, ok := matchDollarQuoteTag("$1", 0); ok {
			t.Fatal("matchDollarQuoteTag must never match positional parameter $1")
		}
	})

	t.Run("nested Where, pointer clauses, and unknown clause.Expression fail closed", func(t *testing.T) {
		db := openInjectDB(t)
		ctx := tenantContext("tenant-a")

		// 1. Nested clause.Where with OR after explicit tenant_id must be parenthesized.
		var rows []injectTestRow
		if err := db.WithContext(ctx).Clauses(clause.Where{
			Exprs: []clause.Expression{
				clause.Eq{Column: clause.Column{Name: "tenant_id"}, Value: "tenant-a"},
				clause.Where{Exprs: []clause.Expression{
					clause.OrConditions{Exprs: []clause.Expression{clause.Eq{Column: clause.Column{Name: "id"}, Value: "b-1"}}},
				}},
			},
		}).Find(&rows).Error; err != nil {
			t.Fatalf("nested clause.Where query: %v", err)
		}
		for _, r := range rows {
			if r.TenantID != "tenant-a" {
				t.Fatalf("nested clause.Where leaked row: %+v", r)
			}
		}

		// 2. Pointer *clause.Where with *clause.OrConditions must also be parenthesized.
		rows = nil
		nestedPtr := &clause.Where{Exprs: []clause.Expression{
			&clause.OrConditions{Exprs: []clause.Expression{clause.Eq{Column: clause.Column{Name: "id"}, Value: "b-1"}}},
		}}
		if err := db.WithContext(ctx).Clauses(clause.Where{
			Exprs: []clause.Expression{
				&clause.Eq{Column: clause.Column{Name: "tenant_id"}, Value: "tenant-a"},
				nestedPtr,
			},
		}).Find(&rows).Error; err != nil {
			t.Fatalf("pointer *clause.Where query: %v", err)
		}
		for _, r := range rows {
			if r.TenantID != "tenant-a" {
				t.Fatalf("pointer *clause.Where leaked row: %+v", r)
			}
		}

		// 3. Unknown clause.Expression emitting top-level OR inside clause.Where fails closed.
		rows = nil
		if err := db.WithContext(ctx).Clauses(clause.Where{
			Exprs: []clause.Expression{rawCustomORExpr{}},
		}).Find(&rows).Error; err != nil {
			t.Fatalf("custom expression query: %v", err)
		}
		if len(rows) != 1 || rows[0].TenantID != "tenant-a" || rows[0].ID != "a-1" {
			t.Fatalf("unknown clause.Expression bypassed tenant scoping: %+v", rows)
		}

		// 4. Unknown non-Where expression placed directly in Clauses["WHERE"] fails closed.
		tx := db.WithContext(ctx).Model(&injectTestRow{})
		tx.Statement.Clauses["WHERE"] = clause.Clause{Name: "WHERE", Expression: rawCustomORExpr{}}
		rows = nil
		if err := tx.Find(&rows).Error; err != nil {
			t.Fatalf("direct non-Where WHERE clause query: %v", err)
		}
		if len(rows) != 1 || rows[0].TenantID != "tenant-a" || rows[0].ID != "a-1" {
			t.Fatalf("direct non-Where WHERE expression leaked rows: %+v", rows)
		}
	})

	t.Run("catalogName case/comma normalization, qualifier comma-join, and schema-without-TenantID", func(t *testing.T) {
		for raw, want := range map[string]string{
			"CHUNKS":            "chunks",
			"public.CHUNKS":     "chunks",
			`"public"."CHUNKS"`: "chunks",
			"[public].[CHUNKS]": "chunks",
			"chunks,":           "chunks",
			"chunks, documents": "chunks",
			"CHUNKS c, docs d":  "chunks",
		} {
			if got := catalogName(raw); got != want {
				t.Errorf("catalogName(%q) = %q, want %q", raw, got, want)
			}
		}
		for raw, want := range map[string]string{
			"chunks, documents":     "chunks",
			"chunks c, documents d": "c",
			"chunks AS c, docs d":   "c",
		} {
			if got := qualifier(raw); got != want {
				t.Errorf("qualifier(%q) = %q, want %q", raw, got, want)
			}
		}

		db := openInjectDB(t)
		ctx := tenantContext("tenant-a")

		// Uppercase Table("CHUNKS") must still be scoped.
		var upperRows []map[string]any
		if err := db.WithContext(ctx).Table("CHUNKS").Find(&upperRows).Error; err != nil {
			t.Fatalf("uppercase table query: %v", err)
		}
		if len(upperRows) != 1 || upperRows[0]["id"] != "a-1" {
			t.Fatalf("uppercase Table(CHUNKS) bypassed tenant scoping: %+v", upperRows)
		}

		// Model struct lacking TenantID field whose TableName() is a tenant table must still be scoped.
		var noTenantFieldRows []chunkWithoutTenantIDField
		if err := db.WithContext(ctx).Find(&noTenantFieldRows).Error; err != nil {
			t.Fatalf("schema-only struct query: %v", err)
		}
		if len(noTenantFieldRows) != 1 || noTenantFieldRows[0].ID != "a-1" {
			t.Fatalf("struct without TenantID field bypassed tenant scoping: %+v", noTenantFieldRows)
		}
	})
}

func assertInjectRowsUnchanged(t *testing.T, db *gorm.DB) {
	t.Helper()
	var rows []injectTestRow
	if err := Unscoped(db, "verify rows unchanged").Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatalf("load rows: %v", err)
	}
	if len(rows) != 2 ||
		rows[0].ID != "a-1" || rows[0].TenantID != "tenant-a" || rows[0].Name != "a" ||
		rows[1].ID != "b-1" || rows[1].TenantID != "tenant-b" || rows[1].Name != "b" {
		t.Fatalf("unscoped write mutated rows: %+v", rows)
	}
}

func TestInjectTenantWritePreservesErrMissingWhereClause(t *testing.T) {
	ctx := tenantContext("tenant-a")

	t.Run("unscoped writes fail closed with ErrMissingWhereClause and modify zero rows", func(t *testing.T) {
		cases := []struct {
			name string
			run  func(db *gorm.DB) *gorm.DB
		}{
			{
				name: "Delete zero struct",
				run: func(db *gorm.DB) *gorm.DB {
					return db.WithContext(ctx).Delete(&injectTestRow{})
				},
			},
			{
				name: "Model zero struct Update",
				run: func(db *gorm.DB) *gorm.DB {
					return db.WithContext(ctx).Model(&injectTestRow{}).Update("name", "wiped")
				},
			},
			{
				name: "Model zero struct Updates map",
				run: func(db *gorm.DB) *gorm.DB {
					return db.WithContext(ctx).Model(&injectTestRow{}).Updates(map[string]any{"name": "wiped"})
				},
			},
			{
				name: "Model zero struct Updates struct with PK on Dest",
				run: func(db *gorm.DB) *gorm.DB {
					return db.WithContext(ctx).Model(&injectTestRow{}).Updates(&injectTestRow{ID: "a-1", Name: "wiped"})
				},
			},
			{
				name: "Model typed nil pointer Select Updates struct with PK on Dest",
				run: func(db *gorm.DB) *gorm.DB {
					return db.WithContext(ctx).Model((*injectTestRow)(nil)).Select("name").Updates(&injectTestRow{ID: "a-1", Name: "wiped"})
				},
			},
			{
				name: "Model with PK Delete non-addressable zero struct",
				run: func(db *gorm.DB) *gorm.DB {
					return db.WithContext(ctx).Model(&injectTestRow{ID: "a-1"}).Delete(injectTestRow{})
				},
			},
			{
				name: "Table Update without WHERE",
				run: func(db *gorm.DB) *gorm.DB {
					return db.WithContext(ctx).Table("chunks").Update("name", "wiped")
				},
			},
			{
				name: "Delete empty slice",
				run: func(db *gorm.DB) *gorm.DB {
					return db.WithContext(ctx).Delete(&[]injectTestRow{})
				},
			},
			{
				name: "Delete slice containing zero-PK element",
				run: func(db *gorm.DB) *gorm.DB {
					return db.WithContext(ctx).Delete(&[]injectTestRow{{ID: "a-1"}, {}})
				},
			},
			{
				name: "Delete with empty clause.Where{}",
				run: func(db *gorm.DB) *gorm.DB {
					return db.WithContext(ctx).Clauses(clause.Where{}).Delete(&injectTestRow{})
				},
			},
			{
				name: "Update with nested nil/empty clause.Where",
				run: func(db *gorm.DB) *gorm.DB {
					return db.WithContext(ctx).Clauses(&clause.Where{
						Exprs: []clause.Expression{nil, clause.Where{}, clause.AndConditions{}},
					}).Model(&injectTestRow{}).Update("name", "wiped")
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				db := openInjectDB(t)
				res := tc.run(db)
				if !errors.Is(res.Error, gorm.ErrMissingWhereClause) {
					t.Fatalf("%s error = %v, want gorm.ErrMissingWhereClause", tc.name, res.Error)
				}
				if res.RowsAffected != 0 {
					t.Fatalf("%s RowsAffected = %d, want 0", tc.name, res.RowsAffected)
				}
				assertInjectRowsUnchanged(t, db)
			})
		}
	})

	t.Run("valid primary-key writes succeed for tenant-a and affect zero rows for tenant-b", func(t *testing.T) {
		db := openInjectDB(t)

		// 1. Model(&existing).Updates(map)
		res := db.WithContext(ctx).Model(&injectTestRow{ID: "b-1"}).Updates(map[string]any{"name": "hacked"})
		if res.Error != nil || res.RowsAffected != 0 {
			t.Fatalf("cross-tenant Model(PK).Updates = (rows=%d, err=%v), want (0, nil)", res.RowsAffected, res.Error)
		}
		res = db.WithContext(ctx).Model(&injectTestRow{ID: "a-1"}).Updates(map[string]any{"name": "updated-map"})
		if res.Error != nil || res.RowsAffected != 1 {
			t.Fatalf("same-tenant Model(PK).Updates = (rows=%d, err=%v), want (1, nil)", res.RowsAffected, res.Error)
		}

		// 2. Updates(&existing) without separate Model
		res = db.WithContext(ctx).Updates(&injectTestRow{ID: "b-1", Name: "hacked"})
		if res.Error != nil || res.RowsAffected != 0 {
			t.Fatalf("cross-tenant Updates(PK) = (rows=%d, err=%v), want (0, nil)", res.RowsAffected, res.Error)
		}
		res = db.WithContext(ctx).Updates(&injectTestRow{ID: "a-1", Name: "updated-struct"})
		if res.Error != nil || res.RowsAffected != 1 {
			t.Fatalf("same-tenant Updates(PK) = (rows=%d, err=%v), want (1, nil)", res.RowsAffected, res.Error)
		}

		// 3. Save(&existing)
		res = db.WithContext(ctx).Save(&injectTestRow{ID: "a-1", TenantID: "tenant-a", Name: "saved-a"})
		if res.Error != nil || res.RowsAffected != 1 {
			t.Fatalf("same-tenant Save(PK) = (rows=%d, err=%v), want (1, nil)", res.RowsAffected, res.Error)
		}
		var savedA injectTestRow
		if err := Unscoped(db, "verify saved row").First(&savedA, "id = ?", "a-1").Error; err != nil || savedA.Name != "saved-a" {
			t.Fatalf("saved row = %+v, err=%v", savedA, err)
		}

		// 4. Delete(&existing) and addressable Model(&existing).Delete(&zero)
		res = db.WithContext(ctx).Delete(&injectTestRow{ID: "b-1"})
		if res.Error != nil || res.RowsAffected != 0 {
			t.Fatalf("cross-tenant Delete(PK) = (rows=%d, err=%v), want (0, nil)", res.RowsAffected, res.Error)
		}
		res = db.WithContext(ctx).Model(&injectTestRow{ID: "b-1"}).Delete(&injectTestRow{})
		if res.Error != nil || res.RowsAffected != 0 {
			t.Fatalf("cross-tenant Model(PK).Delete(&zero) = (rows=%d, err=%v), want (0, nil)", res.RowsAffected, res.Error)
		}
		res = db.WithContext(ctx).Model(&injectTestRow{ID: "a-1"}).Delete(&injectTestRow{})
		if res.Error != nil || res.RowsAffected != 1 {
			t.Fatalf("same-tenant Model(PK).Delete(&zero) = (rows=%d, err=%v), want (1, nil)", res.RowsAffected, res.Error)
		}
		if err := db.WithContext(ctx).Create(&injectTestRow{ID: "a-1", Name: "a1-restored"}).Error; err != nil {
			t.Fatalf("restore a-1: %v", err)
		}
		res = db.WithContext(ctx).Delete(&injectTestRow{ID: "a-1"})
		if res.Error != nil || res.RowsAffected != 1 {
			t.Fatalf("same-tenant Delete(PK) = (rows=%d, err=%v), want (1, nil)", res.RowsAffected, res.Error)
		}

		// 5. Delete(&Model{}, "id = ?", id) inline condition
		if err := db.WithContext(ctx).Create(&injectTestRow{ID: "a-2", Name: "a2"}).Error; err != nil {
			t.Fatalf("seed a-2: %v", err)
		}
		res = db.WithContext(ctx).Delete(&injectTestRow{}, "id = ?", "b-1")
		if res.Error != nil || res.RowsAffected != 0 {
			t.Fatalf("cross-tenant inline Delete = (rows=%d, err=%v), want (0, nil)", res.RowsAffected, res.Error)
		}
		res = db.WithContext(ctx).Delete(&injectTestRow{}, "id = ?", "a-2")
		if res.Error != nil || res.RowsAffected != 1 {
			t.Fatalf("same-tenant inline Delete = (rows=%d, err=%v), want (1, nil)", res.RowsAffected, res.Error)
		}

		// 6. Delete(&[]Row{{ID: ...}}) slice with all PKs populated scopes to tenant-a only
		if err := db.WithContext(ctx).Create(&injectTestRow{ID: "a-3", Name: "a3"}).Error; err != nil {
			t.Fatalf("seed a-3: %v", err)
		}
		res = db.WithContext(ctx).Delete(&[]injectTestRow{{ID: "a-3"}, {ID: "b-1"}})
		if res.Error != nil || res.RowsAffected != 1 {
			t.Fatalf("slice Delete = (rows=%d, err=%v), want (1, nil)", res.RowsAffected, res.Error)
		}

		// Verify tenant-b row survived every operation untouched.
		var rowB injectTestRow
		if err := Unscoped(db, "verify tenant-b untouched").First(&rowB, "id = ?", "b-1").Error; err != nil || rowB.Name != "b" {
			t.Fatalf("tenant-b row was altered or removed: %+v err=%v", rowB, err)
		}
	})

	t.Run("AllowGlobalUpdate scopes writes to context tenant only", func(t *testing.T) {
		db := openInjectDB(t)
		if err := db.WithContext(ctx).Create(&injectTestRow{ID: "a-2", Name: "a2"}).Error; err != nil {
			t.Fatalf("seed a-2: %v", err)
		}

		res := db.WithContext(ctx).Session(&gorm.Session{AllowGlobalUpdate: true}).Model(&injectTestRow{}).Update("name", "bulk-a")
		if res.Error != nil || res.RowsAffected != 2 {
			t.Fatalf("AllowGlobalUpdate Update = (rows=%d, err=%v), want (2, nil)", res.RowsAffected, res.Error)
		}
		var rowB injectTestRow
		if err := Unscoped(db, "verify tenant-b after global update").First(&rowB, "id = ?", "b-1").Error; err != nil || rowB.Name != "b" {
			t.Fatalf("AllowGlobalUpdate Update mutated tenant-b: %+v err=%v", rowB, err)
		}

		res = db.WithContext(ctx).Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&injectTestRow{})
		if res.Error != nil || res.RowsAffected != 2 {
			t.Fatalf("AllowGlobalUpdate Delete = (rows=%d, err=%v), want (2, nil)", res.RowsAffected, res.Error)
		}
		var remaining []injectTestRow
		if err := Unscoped(db, "verify tenant-b after global delete").Find(&remaining).Error; err != nil {
			t.Fatalf("load remaining: %v", err)
		}
		if len(remaining) != 1 || remaining[0].ID != "b-1" || remaining[0].TenantID != "tenant-b" {
			t.Fatalf("AllowGlobalUpdate Delete removed wrong rows: %+v", remaining)
		}
	})

	t.Run("MustScoped updates tenant-a only without ErrMissingWhereClause", func(t *testing.T) {
		db := openInjectDB(t)
		res := MustScoped(db.WithContext(ctx), "tenant-a").Model(&injectTestRow{}).Updates(map[string]any{"name": "scoped-a"})
		if res.Error != nil || res.RowsAffected != 1 {
			t.Fatalf("MustScoped Updates = (rows=%d, err=%v), want (1, nil)", res.RowsAffected, res.Error)
		}
		var rows []injectTestRow
		if err := Unscoped(db, "verify scoped update").Order("id ASC").Find(&rows).Error; err != nil {
			t.Fatalf("load rows: %v", err)
		}
		if len(rows) != 2 || rows[0].Name != "scoped-a" || rows[1].Name != "b" {
			t.Fatalf("MustScoped Updates produced unexpected rows: %+v", rows)
		}
	})

	t.Run("hasUpdatePrimaryKeyCondition, hasDeletePrimaryKeyCondition, and hasExistingWhereClause edge cases", func(t *testing.T) {
		db := openInjectDB(t)
		stmt := &gorm.Statement{DB: db, Context: ctx}
		if err := stmt.Parse(&injectTestRow{}); err != nil {
			t.Fatalf("parse schema: %v", err)
		}

		if hasUpdatePrimaryKeyCondition(nil) || hasDeletePrimaryKeyCondition(nil) {
			t.Fatal("nil statement must return false")
		}
		if hasUpdatePrimaryKeyCondition(&gorm.Statement{}) || hasDeletePrimaryKeyCondition(&gorm.Statement{}) {
			t.Fatal("nil schema must return false")
		}
		if hasExistingWhereClause(nil) {
			t.Fatal("nil statement WHERE must return false")
		}

		// Maps, primitives, nil pointers, zero structs, wrong struct types, and slices with nil elements return false.
		for name, val := range map[string]any{
			"map":             map[string]any{"id": "a-1"},
			"primitive":       "a-1",
			"nil_ptr":         (*injectTestRow)(nil),
			"zero_struct":     injectTestRow{},
			"wrong_struct":    injectDocRow{ID: "a-1"},
			"slice_with_nil":  []*injectTestRow{{ID: "a-1"}, nil},
			"empty_ptr_slice": []*injectTestRow{},
		} {
			s := &gorm.Statement{DB: db, Context: ctx, Schema: stmt.Schema, ReflectValue: reflect.ValueOf(val)}
			if hasUpdatePrimaryKeyCondition(s) {
				t.Errorf("hasUpdatePrimaryKeyCondition(%s) = true, want false", name)
			}
			if hasDeletePrimaryKeyCondition(s) {
				t.Errorf("hasDeletePrimaryKeyCondition(%s) = true, want false", name)
			}
		}

		// Update checks ONLY ReflectValue and NEVER falls back to Dest or Model separately.
		if hasUpdatePrimaryKeyCondition(&gorm.Statement{
			DB:      db,
			Context: ctx,
			Schema:  stmt.Schema,
			Model:   &injectTestRow{ID: "a-1"},
			Dest:    &injectTestRow{ID: "a-1"},
		}) {
			t.Fatal("hasUpdatePrimaryKeyCondition must not fall back to Model/Dest when ReflectValue is invalid")
		}

		// Delete falls back to Model ONLY when ReflectValue is valid, addressable, and Dest != Model.
		nonAddrZero := injectTestRow{}
		if hasDeletePrimaryKeyCondition(&gorm.Statement{
			DB:           db,
			Context:      ctx,
			Schema:       stmt.Schema,
			Model:        &injectTestRow{ID: "a-1"},
			Dest:         nonAddrZero,
			ReflectValue: reflect.ValueOf(nonAddrZero),
		}) {
			t.Fatal("hasDeletePrimaryKeyCondition must return false when ReflectValue is non-addressable")
		}
		addrZero := &injectTestRow{}
		if !hasDeletePrimaryKeyCondition(&gorm.Statement{
			DB:           db,
			Context:      ctx,
			Schema:       stmt.Schema,
			Model:        &injectTestRow{ID: "a-1"},
			Dest:         addrZero,
			ReflectValue: reflect.ValueOf(addrZero).Elem(),
		}) {
			t.Fatal("hasDeletePrimaryKeyCondition must use Model when ReflectValue is addressable and Dest != Model")
		}

		// Pointer-to-slice and array in ReflectValue return true when all PKs are non-zero.
		for name, rv := range map[string]reflect.Value{
			"ptr_slice": reflect.ValueOf(&[]*injectTestRow{{ID: "a-1"}}),
			"array":     reflect.ValueOf([1]injectTestRow{{ID: "a-1"}}),
		} {
			s := &gorm.Statement{DB: db, Context: ctx, Schema: stmt.Schema, ReflectValue: rv}
			if !hasUpdatePrimaryKeyCondition(s) {
				t.Errorf("hasUpdatePrimaryKeyCondition(%s) = false, want true", name)
			}
			if !hasDeletePrimaryKeyCondition(s) {
				t.Errorf("hasDeletePrimaryKeyCondition(%s) = false, want true", name)
			}
		}

		// Typed nil pointer in Clauses["WHERE"] returns false.
		nilWhereStmt := &gorm.Statement{Clauses: map[string]clause.Clause{
			"WHERE": {Name: "WHERE", Expression: (*clause.Where)(nil)},
		}}
		if hasExistingWhereClause(nilWhereStmt) {
			t.Fatal("typed nil *clause.Where must return false")
		}
	})
}

func TestParseTableHeadCommentCommaBypassClosed(t *testing.T) {
	cases := []struct {
		raw       string
		wantBase  string
		wantAlias string
		wantCat   string
		wantQual  string
	}{
		{
			raw:       `/* a, b */ chunks c`,
			wantBase:  "chunks",
			wantAlias: "c",
			wantCat:   "chunks",
			wantQual:  "c",
		},
		{
			raw:       "-- a, b\nchunks c",
			wantBase:  "chunks",
			wantAlias: "c",
			wantCat:   "chunks",
			wantQual:  "c",
		},
		{
			raw:       `/* outer /* inner, */ a, b */ ONLY (public . CHUNKS) AS c, documents d`,
			wantBase:  "public.CHUNKS",
			wantAlias: "c",
			wantCat:   "chunks",
			wantQual:  "c",
		},
		{
			raw:       `chunks /* comment, with, commas */ c, documents d`,
			wantBase:  "chunks",
			wantAlias: "c",
			wantCat:   "chunks",
			wantQual:  "c",
		},
	}
	for _, tc := range cases {
		base, alias := parseTableHead(tc.raw)
		if base != tc.wantBase || alias != tc.wantAlias {
			t.Errorf("parseTableHead(%q) = (%q, %q), want (%q, %q)", tc.raw, base, alias, tc.wantBase, tc.wantAlias)
		}
		if got := catalogName(tc.raw); got != tc.wantCat {
			t.Errorf("catalogName(%q) = %q, want %q", tc.raw, got, tc.wantCat)
		}
		if got := qualifier(tc.raw); got != tc.wantQual {
			t.Errorf("qualifier(%q) = %q, want %q", tc.raw, got, tc.wantQual)
		}
	}

	// End-to-end GORM query verification: leading comment containing comma must
	// still match tenantTableSet and inject tenant_id scoping.
	db := openInjectDB(t)
	ctx := tenantContext("tenant-a")
	for _, tableExpr := range []string{
		"/* a, b */ chunks c",
		"-- a, b\nchunks c",
	} {
		var rows []map[string]any
		if err := db.WithContext(ctx).Table(tableExpr).Select("c.id, c.tenant_id").Find(&rows).Error; err != nil {
			t.Fatalf("query %q: %v", tableExpr, err)
		}
		if len(rows) != 1 || rows[0]["id"] != "a-1" || rows[0]["tenant_id"] != "tenant-a" {
			t.Fatalf("Table(%q) bypassed tenant_id injection: got %+v", tableExpr, rows)
		}
	}
}
