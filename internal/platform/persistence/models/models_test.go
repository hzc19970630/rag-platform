package models

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// GORM's default naming strategy splits consecutive initials, so OIDCIssuer
// would map to o_id_c_issuer. The columns are part of migration 0007; keep the
// mapping pinned so OIDC account linking cannot regress at runtime.
func TestUserOIDCColumnNames(t *testing.T) {
	parsed, err := schema.Parse(&User{}, &sync.Map{}, schema.NamingStrategy{})
	if err != nil {
		t.Fatalf("parse User schema: %v", err)
	}
	for field, column := range map[string]string{
		"OIDCIssuer":  "oidc_issuer",
		"OIDCSubject": "oidc_subject",
	} {
		parsedField := parsed.LookUpField(field)
		if parsedField == nil {
			t.Fatalf("field %s not found", field)
		}
		if parsedField.DBName != column {
			t.Fatalf("field %s maps to %s, want %s", field, parsedField.DBName, column)
		}
	}
}

func TestAllIncludesEveryTableNameModel(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read models dir: %v", err)
	}
	var declared []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), filepath.Join(".", entry.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", entry.Name(), err)
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "TableName" || fn.Recv == nil || len(fn.Recv.List) == 0 {
				continue
			}
			recv := fn.Recv.List[0].Type
			if star, ok := recv.(*ast.StarExpr); ok {
				recv = star.X
			}
			if id, ok := recv.(*ast.Ident); ok {
				declared = append(declared, id.Name)
			}
		}
	}
	sort.Strings(declared)

	var listed []string
	for _, item := range All() {
		rt := reflect.TypeOf(item)
		if rt.Kind() == reflect.Ptr {
			rt = rt.Elem()
		}
		listed = append(listed, rt.Name())
	}
	sort.Strings(listed)
	if !reflect.DeepEqual(listed, declared) {
		t.Fatalf("models.All() drifted from TableName() structs:\nlisted (%d):   %v\ndeclared (%d): %v",
			len(listed), listed, len(declared), declared)
	}
}

func openSQLiteForTest(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	return db
}

func countSQLiteObjects(t *testing.T, db *gorm.DB) (tables, indexes int) {
	t.Helper()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql.DB: %v", err)
	}
	rows, err := sqlDB.Query(`SELECT type, COUNT(*) FROM sqlite_master WHERE type IN ('table', 'index') AND sql IS NOT NULL AND tbl_name NOT LIKE 'sqlite_%' GROUP BY type`)
	if err != nil {
		t.Fatalf("query sqlite_master: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var objType string
		var cnt int
		if err := rows.Scan(&objType, &cnt); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if objType == "table" {
			tables = cnt
		} else if objType == "index" {
			indexes = cnt
		}
	}
	return tables, indexes
}

func TestMigrateAllSQLiteColdWarmGuardsAndConcurrency(t *testing.T) {
	if err := MigrateAllSQLite(nil); err == nil {
		t.Fatal("expected error for nil db")
	}
	dryDB := openSQLiteForTest(t).Session(&gorm.Session{DryRun: true})
	if err := MigrateAllSQLite(dryDB); err == nil || !strings.Contains(err.Error(), "dry-run") {
		t.Fatalf("expected dry-run error, got %v", err)
	}
	txDB := openSQLiteForTest(t)
	if sqlDB, err := txDB.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	tx := txDB.Begin()
	defer tx.Rollback()
	if err := MigrateAllSQLite(tx); err == nil || !strings.Contains(err.Error(), "active transaction") {
		t.Fatalf("expected active-transaction error, got %v", err)
	}
	tx.Rollback()

	// Reset cache: dirty DB with pre-existing custom table must NOT poison cachedSQLiteDDL.
	sqliteDDLMu.Lock()
	cachedSQLiteDDL = nil
	sqliteDDLMu.Unlock()

	dirtyDB := openSQLiteForTest(t)
	if err := dirtyDB.Exec(`CREATE TABLE users (id TEXT PRIMARY KEY, custom_test_col TEXT)`).Error; err != nil {
		t.Fatalf("create dirty table: %v", err)
	}
	if err := MigrateAllSQLite(dirtyDB); err != nil {
		t.Fatalf("MigrateAllSQLite(dirty): %v", err)
	}
	sqliteDDLMu.RLock()
	cachedLen := len(cachedSQLiteDDL)
	sqliteDDLMu.RUnlock()
	if cachedLen != 0 {
		t.Fatalf("dirty DB poisoned cachedSQLiteDDL with %d statements", cachedLen)
	}

	// Clean cold + warm + concurrent warm-start verification (equal table & index counts).
	var coldTables, coldIndexes int
	for _, phase := range []string{"cold", "warm", "warm-repeat"} {
		db := openSQLiteForTest(t)
		if err := MigrateAllSQLite(db); err != nil {
			t.Fatalf("%s MigrateAllSQLite: %v", phase, err)
		}
		if err := MigrateAllSQLite(db); err != nil {
			t.Fatalf("%s repeat MigrateAllSQLite: %v", phase, err)
		}
		tables, indexes := countSQLiteObjects(t, db)
		if phase == "cold" {
			coldTables, coldIndexes = tables, indexes
			if coldTables != len(All()) {
				t.Fatalf("cold tables = %d, want %d", coldTables, len(All()))
			}
			if coldIndexes == 0 {
				t.Fatal("expected non-zero indexes on cold migrate")
			}
		} else if tables != coldTables || indexes != coldIndexes {
			t.Fatalf("%s schema mismatch: got (%d tables, %d indexes), want (%d, %d)",
				phase, tables, indexes, coldTables, coldIndexes)
		}
	}

	// Concurrent cold-start race check.
	sqliteDDLMu.Lock()
	cachedSQLiteDDL = nil
	sqliteDDLMu.Unlock()
	var wg sync.WaitGroup
	errCh := make(chan error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			if err != nil {
				errCh <- err
				return
			}
			if sqlDB, err := db.DB(); err == nil {
				defer sqlDB.Close()
			}
			errCh <- MigrateAllSQLite(db)
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent MigrateAllSQLite failed: %v", err)
		}
	}
}
