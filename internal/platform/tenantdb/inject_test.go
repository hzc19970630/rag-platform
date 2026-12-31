package tenantdb

import (
	"context"
	"errors"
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
