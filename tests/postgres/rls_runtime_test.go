// Postgres-gated direct-SQL RLS tests. They exercise the strict policies on the
// real tenant-owned and child tables as the rag_app runtime role, not scratch
// tables, and require the migration owner plus `make m13-rls-setup`.
package postgres_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
)

var childRLSTables = []string{
	"knowledge_base_members",
	"projection_stage_runs",
	"projection_units",
	"stage_runs",
}

func skipOrFailInCI(t *testing.T, msg string) {
	t.Helper()
	if strings.TrimSpace(os.Getenv("CI")) != "" {
		t.Fatal(msg)
	}
	t.Skip(msg)
}

func TestRuntimeRoleCannotBypassStrictRLS(t *testing.T) {
	conn := openRLSConn(t)
	ctx := context.Background()

	var strictPolicy bool
	if err := conn.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'audit_logs' AND policyname = 'tenant_isolation')",
	).Scan(&strictPolicy); err != nil {
		t.Fatalf("probe strict policy: %v", err)
	}
	if !strictPolicy {
		skipOrFailInCI(t, "audit_logs has no tenant_isolation policy; run migrations to apply 0024")
	}

	var canSeed bool
	if err := conn.QueryRowContext(ctx,
		"SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user",
	).Scan(&canSeed); err != nil {
		t.Fatalf("probe owner role: %v", err)
	}
	if !canSeed {
		skipOrFailInCI(t, "TEST_POSTGRES_URL must use the migration owner (superuser or BYPASSRLS) to seed two tenants")
	}

	var hasRole, canSelect, canInsert bool
	if err := conn.QueryRowContext(ctx, "SELECT to_regrole('rag_app') IS NOT NULL").Scan(&hasRole); err != nil {
		t.Fatalf("probe rag_app role: %v", err)
	}
	if !hasRole {
		skipOrFailInCI(t, "rag_app does not exist; run make m13-rls-setup")
	}
	if err := conn.QueryRowContext(ctx,
		"SELECT has_table_privilege('rag_app', 'audit_logs', 'SELECT'), has_table_privilege('rag_app', 'audit_logs', 'INSERT')",
	).Scan(&canSelect, &canInsert); err != nil {
		t.Fatalf("probe rag_app grants: %v", err)
	}
	if !canSelect || !canInsert {
		skipOrFailInCI(t, "rag_app lacks audit_logs privileges; run make m13-rls-setup")
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin transaction: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("exec %q: %v", query, err)
		}
	}
	suffix := time.Now().UnixNano()
	userID := fmt.Sprintf("rls-probe-user-%d", suffix)
	tenantA := fmt.Sprintf("rls-probe-a-%d", suffix)
	tenantB := fmt.Sprintf("rls-probe-b-%d", suffix)

	exec("INSERT INTO users (id, email, display_name) VALUES ($1, $2, $3)", userID, userID+"@example.test", "RLS Probe")
	exec("INSERT INTO tenants (id, name) VALUES ($1, $2), ($3, $4)", tenantA, "RLS Probe A", tenantB, "RLS Probe B")
	exec(`INSERT INTO audit_logs (tenant_id, actor_id, action, resource_type, resource_id, allowed)
		VALUES ($1, $2, 'rls_probe', 'chunk', 'probe-a', true),
		       ($3, $2, 'rls_probe', 'chunk', 'probe-b', true)`, tenantA, userID, tenantB)

	exec("SET LOCAL ROLE rag_app")
	exec("SELECT set_config('app.tenant_id', $1, true)", tenantA)

	var visible, own int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM audit_logs WHERE tenant_id = $1", tenantB).Scan(&visible); err != nil {
		t.Fatalf("cross-tenant select: %v", err)
	}
	if visible != 0 {
		t.Fatalf("rag_app saw %d rows from another tenant under a strict policy", visible)
	}
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM audit_logs WHERE tenant_id = $1", tenantA).Scan(&own); err != nil {
		t.Fatalf("own-tenant select: %v", err)
	}
	if own != 1 {
		t.Fatalf("rag_app saw %d own-tenant rows, want 1", own)
	}

	exec("SAVEPOINT before_cross_insert")
	_, err = tx.ExecContext(ctx,
		`INSERT INTO audit_logs (tenant_id, actor_id, action, resource_type, resource_id, allowed)
		 VALUES ($1, $2, 'rls_probe', 'chunk', 'probe-cross', true)`, tenantB, userID)
	if err == nil {
		t.Fatalf("rag_app inserted a row for another tenant under a strict policy")
	}
	if !strings.Contains(err.Error(), "row-level security") {
		t.Fatalf("expected a row-level security rejection, got %v", err)
	}
	exec("ROLLBACK TO SAVEPOINT before_cross_insert")

	exec("RESET app.tenant_id")
	var withoutContext int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM audit_logs WHERE tenant_id = $1", tenantA).Scan(&withoutContext); err != nil {
		t.Fatalf("select without tenant context: %v", err)
	}
	if withoutContext != 0 {
		t.Fatalf("rag_app saw %d rows without app.tenant_id", withoutContext)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO audit_logs (tenant_id, actor_id, action, resource_type, resource_id, allowed)
		 VALUES ($1, $2, 'rls_probe', 'chunk', 'probe-nocontext', true)`, tenantA, userID); err == nil {
		t.Fatalf("rag_app inserted a row without app.tenant_id")
	} else if !strings.Contains(err.Error(), "row-level security") {
		t.Fatalf("expected a fail-closed row-level security rejection, got %v", err)
	}
}

// TestAllTenantAndChildTablesEnforceRLSAndRuntimeIsolation verifies that every
// one of the 76 RLS tables (72 tenant-owned + 4 parent-scoped child tables) has
// ENABLE + FORCE ROW LEVEL SECURITY, an active tenant_isolation policy, and
// fails closed at runtime under the rag_app role with no tenant context or an
// unrelated tenant context. It also verifies migration 0067's append-only
// BEFORE UPDATE trigger on audit_chain_checkpoints.
func TestAllTenantAndChildTablesEnforceRLSAndRuntimeIsolation(t *testing.T) {
	conn := openRLSConn(t)
	ctx := context.Background()

	var hasRole bool
	if err := conn.QueryRowContext(ctx, "SELECT to_regrole('rag_app') IS NOT NULL").Scan(&hasRole); err != nil {
		t.Fatalf("probe rag_app role: %v", err)
	}
	if !hasRole {
		skipOrFailInCI(t, "rag_app does not exist; run make m13-rls-setup")
	}

	var hasStrict bool
	if err := conn.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'audit_logs' AND policyname = 'tenant_isolation')",
	).Scan(&hasStrict); err != nil {
		t.Fatalf("probe strict policy: %v", err)
	}
	if !hasStrict {
		skipOrFailInCI(t, "strict tenant_isolation policies are not installed; run migrations")
	}

	allTables := append(tenantdb.TenantTables(), childRLSTables...)
	if len(allTables) != 76 {
		t.Fatalf("expected 76 RLS tables (72 tenant + 4 child), got %d — update childRLSTables if schema changed", len(allTables))
	}

	for _, table := range allTables {
		var rlsEnabled, rlsForced, hasPolicy, canSelect bool
		if err := conn.QueryRowContext(ctx, `
			SELECT c.relrowsecurity,
			       c.relforcerowsecurity,
			       EXISTS (
			           SELECT 1 FROM pg_policies p
			           WHERE p.schemaname = 'public' AND p.tablename = c.relname AND p.policyname = 'tenant_isolation'
			       ),
			       has_table_privilege('rag_app', format('public.%I', c.relname), 'SELECT')
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = $1 AND c.relkind = 'r'`,
			table,
		).Scan(&rlsEnabled, &rlsForced, &hasPolicy, &canSelect); err != nil {
			t.Fatalf("inspect RLS metadata for table %s: %v", table, err)
		}
		if !rlsEnabled || !rlsForced {
			t.Errorf("table %s missing ENABLE/FORCE RLS (enabled=%v forced=%v)", table, rlsEnabled, rlsForced)
		}
		if !hasPolicy {
			t.Errorf("table %s missing tenant_isolation policy", table)
		}
		if !canSelect {
			t.Errorf("rag_app lacks SELECT privilege on table %s", table)
		}
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin runtime isolation tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, "SET LOCAL ROLE rag_app"); err != nil {
		t.Fatalf("SET LOCAL ROLE rag_app: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "RESET app.tenant_id"); err != nil {
		t.Fatalf("RESET app.tenant_id: %v", err)
	}
	for _, table := range allTables {
		var count int64
		if err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT count(*) FROM "public"."%s"`, table)).Scan(&count); err != nil {
			t.Fatalf("rag_app SELECT without app.tenant_id on %s: %v", table, err)
		}
		if count != 0 {
			t.Errorf("table %s leaked %d rows to rag_app without app.tenant_id", table, count)
		}
	}

	phantomTenant := fmt.Sprintf("rls-empty-tenant-%d", time.Now().UnixNano())
	if _, err := tx.ExecContext(ctx, "SELECT set_config('app.tenant_id', $1, true)", phantomTenant); err != nil {
		t.Fatalf("set phantom app.tenant_id: %v", err)
	}
	for _, table := range allTables {
		var count int64
		if err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT count(*) FROM "public"."%s"`, table)).Scan(&count); err != nil {
			t.Fatalf("rag_app SELECT with phantom tenant on %s: %v", table, err)
		}
		if count != 0 {
			t.Errorf("table %s leaked %d rows to rag_app for unrelated tenant %s", table, count, phantomTenant)
		}
	}

	// Verify 0067 BEFORE UPDATE immutability trigger on audit_chain_checkpoints.
	_ = tx.Rollback()
	cpTx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin checkpoint immutability tx: %v", err)
	}
	defer func() { _ = cpTx.Rollback() }()

	var hasNoUpdateTrigger bool
	if err := cpTx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_trigger t
			JOIN pg_class c ON c.oid = t.tgrelid
			WHERE c.relname = 'audit_chain_checkpoints'
			  AND t.tgname = 'audit_chain_checkpoints_no_update'
			  AND NOT t.tgisinternal
		)`).Scan(&hasNoUpdateTrigger); err != nil {
		t.Fatalf("probe audit_chain_checkpoints_no_update trigger: %v", err)
	}
	if !hasNoUpdateTrigger {
		skipOrFailInCI(t, "audit_chain_checkpoints_no_update trigger missing; apply migration 0067")
	}
	suffix := time.Now().UnixNano()
	cpTenant := fmt.Sprintf("cp-immut-%d", suffix)
	cpID := fmt.Sprintf("acp-immut-%d", suffix)
	if _, err := cpTx.ExecContext(ctx, "INSERT INTO tenants (id, name) VALUES ($1, $2)", cpTenant, "CP Immut"); err != nil {
		t.Fatalf("seed checkpoint tenant: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx,
		`INSERT INTO audit_chain_checkpoints (id, tenant_id, purged_up_to_seq, anchor_hash, purged_count)
		 VALUES ($1, $2, 10, 'abc123', 10)`, cpID, cpTenant); err != nil {
		t.Fatalf("seed checkpoint: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx, "SET LOCAL ROLE rag_app"); err != nil {
		t.Fatalf("SET LOCAL ROLE rag_app: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx, "SELECT set_config('app.tenant_id', $1, true)", cpTenant); err != nil {
		t.Fatalf("set cp app.tenant_id: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx,
		"UPDATE audit_chain_checkpoints SET anchor_hash = 'tampered' WHERE id = $1", cpID); err == nil {
		t.Fatal("audit_chain_checkpoints UPDATE succeeded as rag_app; expected immutable trigger rejection")
	} else if !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("expected immutable trigger error on audit_chain_checkpoints UPDATE, got: %v", err)
	}
}
