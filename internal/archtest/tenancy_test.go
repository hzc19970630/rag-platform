package archtest

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func TestTenantTableCatalog(t *testing.T) {
	if len(TenantTables) != 72 {
		t.Fatalf("expected 72 tenant tables, got %d; update the RLS migration and this test together", len(TenantTables))
	}
	if len(tenantChildTables) != 4 {
		t.Fatalf("expected 4 child tables, got %d", len(tenantChildTables))
	}
}

func TestRLSMigrationsMatchTenantCatalog(t *testing.T) {
	files, err := filepath.Glob("../../migrations/postgres/*.sql")
	if err != nil {
		t.Fatalf("glob migrations: %v", err)
	}
	enablePattern := regexp.MustCompile(`ALTER\s+TABLE\s+([a-z0-9_]+)\s+ENABLE\s+ROW\s+LEVEL\s+SECURITY`)
	arrayPattern := regexp.MustCompile(`tenant_tables\s+TEXT\[\]\s*:=\s*ARRAY\[(.*?)\]`)
	quotedPattern := regexp.MustCompile(`'([a-z0-9_]+)'`)

	migrated := map[string]bool{}
	for _, file := range files {
		if strings.HasSuffix(file, ".down.sql") {
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		text := string(raw)
		for _, match := range enablePattern.FindAllStringSubmatch(text, -1) {
			migrated[match[1]] = true
		}
		if strings.HasSuffix(file, "0023_tenant_rls_shadow.sql") {
			if arr := arrayPattern.FindStringSubmatch(strings.ReplaceAll(text, "\n", " ")); len(arr) > 1 {
				for _, q := range quotedPattern.FindAllStringSubmatch(arr[1], -1) {
					migrated[q[1]] = true
				}
			}
			for _, child := range []string{"stage_runs", "projection_stage_runs", "knowledge_base_members"} {
				migrated[child] = true
			}
		}
	}

	catalog := map[string]bool{}
	for _, table := range TenantTables {
		catalog[table] = true
	}
	for child := range tenantChildTables {
		catalog[child] = true
	}

	var missing []string
	for table := range migrated {
		if !catalog[table] {
			missing = append(missing, table)
		}
	}
	var extra []string
	for table := range catalog {
		if !migrated[table] {
			extra = append(extra, table)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		t.Fatalf("RLS migration tables drifted from tenantdb/tenancy catalog: missing=%v extra=%v", missing, extra)
	}
}

func TestCheckTenancyDetectsUnscopedStatements(t *testing.T) {
	cases := []struct {
		name       string
		path       string
		source     string
		wantCount  int
		wantTables []string
	}{
		{
			name: "raw select on a tenant table",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB) { db.Raw("SELECT id FROM chunks").Rows() }`,
			wantCount:  1,
			wantTables: []string{"chunks"},
		},
		{
			name: "tenant predicate passes",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB, tenantID string) {
	db.Raw("SELECT id FROM chunks WHERE tenant_id = ?", tenantID).Rows()
}`,
		},
		{
			name: "local variable loses the predicate",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB) {
	query := "UPDATE chunks SET status = ? WHERE id = ?"
	db.Exec(query, "EMBEDDED", "chunk-1")
}`,
			wantCount:  1,
			wantTables: []string{"chunks"},
		},
		{
			name: "package constant",
			source: `package sample
import "gorm.io/gorm"
const documentsQuery = "SELECT id FROM documents"
func load(db *gorm.DB) { db.Raw(documentsQuery).Rows() }`,
			wantCount:  1,
			wantTables: []string{"documents"},
		},
		{
			name: "sql passed through a helper parameter",
			source: `package sample
import "gorm.io/gorm"
const neighbourQuery = "SELECT id FROM chunks"
func load(db *gorm.DB, query string) { db.Raw(query) }
func run(db *gorm.DB) { load(db, neighbourQuery) }`,
			wantCount:  1,
			wantTables: []string{"chunks"},
		},
		{
			name: "helper ddl call site does not mask unscoped dml call site",
			source: `package sample
import "gorm.io/gorm"
func execSQL(db *gorm.DB, query string) { db.Exec(query) }
func run(db *gorm.DB) {
	execSQL(db, "CREATE INDEX idx_chunks_id ON chunks (id)")
	execSQL(db, "DELETE FROM chunks WHERE id = $1")
}`,
			wantCount:  1,
			wantTables: []string{"chunks"},
		},
		{
			name: "helper tenant-scoped call site does not mask unscoped call site",
			source: `package sample
import "gorm.io/gorm"
func querySQL(db *gorm.DB, query string) {
	q := query
	db.Raw(q)
}
func run(db *gorm.DB) {
	querySQL(db, "SELECT id FROM chunks WHERE tenant_id = $1")
	querySQL(db, "SELECT id FROM chunks")
}`,
			wantCount:  1,
			wantTables: []string{"chunks"},
		},
		{
			name: "child table without its parent",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB) { db.Raw("SELECT 1 FROM stage_runs WHERE status = ?", "PENDING").Rows() }`,
			wantCount:  1,
			wantTables: []string{"stage_runs"},
		},
		{
			name: "child table joined to its parent without tenant_id still fails on parent",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB) {
	db.Raw("SELECT 1 FROM stage_runs sr JOIN pipeline_runs p ON p.id = sr.pipeline_run_id").Rows()
}`,
			wantCount:  1,
			wantTables: []string{"pipeline_runs"},
		},
		{
			name: "child table joined to its parent with tenant_id passes",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB, tenantID string) {
	db.Raw("SELECT 1 FROM stage_runs sr JOIN pipeline_runs p ON p.id = sr.pipeline_run_id WHERE p.tenant_id = ?", tenantID).Rows()
}`,
		},
		{
			name: "ExecContext inspects arg 1 not ctx",
			source: `package sample
import (
	"context"
	"database/sql"
)
func wipe(ctx context.Context, db *sql.DB, id string) {
	_, _ = db.ExecContext(ctx, "DELETE FROM chunks WHERE id = $1", id)
}`,
			wantCount:  1,
			wantTables: []string{"chunks"},
		},
		{
			name: "QueryContext inspects arg 1 not ctx",
			source: `package sample
import (
	"context"
	"database/sql"
)
func list(ctx context.Context, db *sql.DB) {
	_, _ = db.QueryContext(ctx, "SELECT id FROM documents")
}`,
			wantCount:  1,
			wantTables: []string{"documents"},
		},
		{
			name: "QueryRowContext inspects arg 1 and passes when tenant_id present",
			source: `package sample
import (
	"context"
	"database/sql"
)
func count(ctx context.Context, db *sql.DB, tenantID string) {
	_ = db.QueryRowContext(ctx, "SELECT count(*) FROM documents WHERE tenant_id = $1", tenantID)
	_ = db.QueryRowContext(ctx, "SELECT count(*) FROM documents")
}`,
			wantCount:  1,
			wantTables: []string{"documents"},
		},
		{
			name: "comment mentioning tenant_id does not count",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB) { db.Raw("SELECT id FROM chunks -- tenant_id is added elsewhere").Rows() }`,
			wantCount:  1,
			wantTables: []string{"chunks"},
		},
		{
			name: "selecting tenant_id column without filtering does not count",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB) { db.Raw("SELECT id, tenant_id FROM chunks").Rows() }`,
			wantCount:  1,
			wantTables: []string{"chunks"},
		},
		{
			name: "ordering or grouping by tenant_id without filtering does not count",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB) { db.Raw("SELECT id, tenant_id FROM chunks ORDER BY tenant_id").Rows() }`,
			wantCount:  1,
			wantTables: []string{"chunks"},
		},
		{
			name: "string literal tenant_id in where clause does not count",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB) { db.Raw("SELECT * FROM chunks WHERE note = 'tenant_id'").Rows() }`,
			wantCount:  1,
			wantTables: []string{"chunks"},
		},
		{
			name: "escaped single quote and dollar-quoted string literal do not spoof tenant_id",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB) {
	db.Raw("SELECT * FROM chunks WHERE note = 'it''s tenant_id' AND body = $$tenant_id$$").Rows()
}`,
			wantCount:  1,
			wantTables: []string{"chunks"},
		},
		{
			name: "distinct on tenant_id and returning tenant_id do not count as filters",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB) {
	db.Raw("SELECT DISTINCT ON (tenant_id) id FROM chunks").Rows()
	db.Exec("DELETE FROM chunks WHERE id = $1 RETURNING tenant_id", "c1")
}`,
			wantCount:  2,
			wantTables: []string{"chunks"},
		},
		{
			name: "subquery projecting tenant_id inside where does not satisfy outer filter",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB) {
	db.Raw("SELECT id FROM chunks WHERE id IN (SELECT tenant_id FROM users)").Rows()
}`,
			wantCount:  1,
			wantTables: []string{"chunks"},
		},
		{
			name: "outer where filter after subquery passes",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB, tenantID string) {
	db.Raw("SELECT id FROM chunks WHERE id IN (SELECT id FROM users) AND tenant_id = ?", tenantID).Rows()
}`,
		},
		{
			name: "insert into with tenant_id column and join on/using tenant_id pass",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB, tenantID string) {
	db.Exec("INSERT INTO chunks (id, tenant_id, content) VALUES ($1, $2, $3)", "c1", tenantID, "x")
	db.Raw("SELECT c.id FROM chunks c JOIN documents d ON d.tenant_id = c.tenant_id").Rows()
	db.Raw("SELECT c.id FROM chunks c JOIN documents d USING (tenant_id)").Rows()
}`,
		},
		{
			name: "update set referencing tenant_id without where fails",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB) {
	db.Exec("UPDATE chunks SET content = tenant_id")
}`,
			wantCount:  1,
			wantTables: []string{"chunks"},
		},
		{
			name: "union with unscoped second branch fails",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB, tenantID string) {
	db.Raw("SELECT id FROM chunks WHERE tenant_id = $1 UNION ALL SELECT id FROM documents", tenantID).Rows()
}`,
			wantCount:  1,
			wantTables: []string{"documents"},
		},
		{
			name: "multi-statement sql after ddl or scoped select checks second statement",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB, tenantID string) {
	db.Exec("CREATE INDEX idx_c ON chunks (id); SELECT id FROM documents")
	db.Exec("SELECT id FROM chunks WHERE tenant_id = $1; DELETE FROM chunks", tenantID)
}`,
			wantCount:  2,
			wantTables: []string{"documents"},
		},
		{
			name: "parenthesized union with outer tenant_id filter passes",
			source: `package sample
import "gorm.io/gorm"
func load(db *gorm.DB, tenantID string) {
	db.Raw("SELECT * FROM (SELECT id, tenant_id FROM chunks UNION ALL SELECT id, tenant_id FROM documents) u WHERE u.tenant_id = $1", tenantID).Rows()
}`,
		},
		{
			name: "allowlisted retention sweep",
			path: "internal/authz/audit_store.go",
			source: `package authz
import "gorm.io/gorm"
func purge(db *gorm.DB) { db.Exec("DELETE FROM audit_logs WHERE created_at < ?", "2026-01-01") }`,
		},
		{
			name: "new table in an allowlisted file still fails",
			path: "internal/authz/audit_store.go",
			source: `package authz
import "gorm.io/gorm"
func purge(db *gorm.DB) { db.Exec("DELETE FROM chunks WHERE id = ?", "chunk-1") }`,
			wantCount:  1,
			wantTables: []string{"chunks"},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			path := testCase.path
			if path == "" {
				path = "internal/sample/raw.go"
			}
			violations, err := CheckTenancy([]TenancyFile{{Path: path, Source: []byte(testCase.source)}})
			if err != nil {
				t.Fatalf("check tenancy: %v", err)
			}
			if len(violations) != testCase.wantCount {
				t.Fatalf("expected %d violations, got %#v", testCase.wantCount, violations)
			}
			if len(violations) == 0 {
				return
			}
			if !reflect.DeepEqual(violations[0].Tables, testCase.wantTables) {
				t.Fatalf("expected tables %v, got %v", testCase.wantTables, violations[0].Tables)
			}
		})
	}
}

func TestTenancyAllowlistIsExplicit(t *testing.T) {
	want := []TenancyAllowlistEntry{
		{
			File:   "internal/authz/audit_store.go",
			Tables: []string{"audit_logs"},
			Reason: "retention sweep: deletes one bounded batch of expired audit rows across all tenants",
		},
		{
			File:   "internal/ops/postgres.go",
			Tables: []string{"mcp_tool_invocations"},
			Reason: "retention sweep: deletes one bounded batch of expired MCP telemetry rows across all tenants",
		},
		{
			File:   "internal/modelregistry/budgets.go",
			Tables: []string{"model_usage_events"},
			Reason: "retention sweep: deletes one bounded batch of expired model usage ledger rows across all tenants",
		},
		{
			File:   "internal/conversation/event_store.go",
			Tables: []string{"stream_events"},
			Reason: "retention sweep: deletes one bounded batch of expired replay buffers across all tenants",
		},
		{
			File:   "internal/conversation/job_store.go",
			Tables: []string{"answer_jobs"},
			Reason: "stale-lease sweep: fails RUNNING jobs whose worker disappeared across all tenants; it reads tenant_id only to address the job's own terminal events",
		},
		{
			File:   "internal/platform/evidenceindex/postgres.go",
			Tables: []string{"chunks"},
			Reason: "embedding writer addresses one chunk by primary key (plus version id) from a pipeline task or the managed re-embed sweep; no list or scan is involved",
		},
		{
			File:   "internal/platform/projectioncache/postgres.go",
			Tables: []string{"evidence_packages", "projection_generation_cache"},
			Reason: "maintenance sweep: removes cache rows whose package is gone across all tenants; deleting a cache row only forces regeneration",
		},
		{
			File:   "internal/ingestion/reconcile.go",
			Tables: []string{"task_dead_letters", "task_inbox"},
			Reason: "reconcile resolves recovered dead letters; the tenant predicate is injected for tenant-triggered runs and omitted for the platform maintenance loop",
		},
		{
			File:   "internal/platform/vector/index.go",
			Tables: []string{"chunks"},
			Reason: "pgvector index maintenance: inspects pg_index catalog and deployment-wide active embedding dimensions for embedctl",
		},
		{
			File:   "internal/platform/vector/inspect.go",
			Tables: []string{"chunks"},
			Reason: "pgvector index diagnostics: reads relation size and deployment-wide embedding dimension histogram for embedctl check",
		},
		{
			File:   "internal/platform/vector/variants.go",
			Tables: []string{"chunk_embeddings"},
			Reason: "pgvector variant index maintenance: inspects pg_index catalog, runs index DDL, and reads deployment-wide dimension histogram",
		},
	}
	if !reflect.DeepEqual(TenancyAllowlist, want) {
		t.Fatalf("tenancy allowlist changed; update this test with the new file/table/reason:\nwant %#v\ngot  %#v", want, TenancyAllowlist)
	}
}

func TestRepositoryRawSQLIsScoped(t *testing.T) {
	files, err := LoadTenancyFiles("../..", "internal", "cmd")
	if err != nil {
		t.Fatalf("load repository files: %v", err)
	}
	violations, err := CheckTenancy(files)
	if err != nil {
		t.Fatalf("check tenancy: %v", err)
	}
	for _, violation := range violations {
		t.Error(violation)
	}
}
