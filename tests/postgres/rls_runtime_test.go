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

	// Verify 0067/0068 audit immutability triggers & least-privilege rag_app revocations.
	_ = tx.Rollback()
	cpTx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin checkpoint immutability tx: %v", err)
	}
	defer func() { _ = cpTx.Rollback() }()

	var hasNoUpdateTrigger, hasHeadTamperTrigger bool
	if err := cpTx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_trigger t
			JOIN pg_class c ON c.oid = t.tgrelid
			WHERE c.relname = 'audit_chain_checkpoints'
			  AND t.tgname = 'audit_chain_checkpoints_no_update'
			  AND NOT t.tgisinternal
		),
		EXISTS (
			SELECT 1 FROM pg_trigger t
			JOIN pg_class c ON c.oid = t.tgrelid
			WHERE c.relname = 'audit_chain_heads'
			  AND t.tgname = 'audit_chain_heads_no_tamper'
			  AND NOT t.tgisinternal
		)`).Scan(&hasNoUpdateTrigger, &hasHeadTamperTrigger); err != nil {
		t.Fatalf("probe audit chain hardening triggers: %v", err)
	}
	if !hasNoUpdateTrigger || !hasHeadTamperTrigger {
		skipOrFailInCI(t, "audit chain hardening triggers missing; apply migrations 0067 and 0068")
	}

	suffix := time.Now().UnixNano()
	cpTenant := fmt.Sprintf("cp-immut-%d", suffix)
	cpID := fmt.Sprintf("acp-immut-%d", suffix)
	if _, err := cpTx.ExecContext(ctx, "INSERT INTO tenants (id, name) VALUES ($1, $2)", cpTenant, "CP Immut"); err != nil {
		t.Fatalf("seed checkpoint tenant: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx,
		`INSERT INTO audit_chain_heads (tenant_id, last_seq, last_hash, anchor_seq, anchor_hash)
		 VALUES ($1, 10, 'headhash10', 0, '')`, cpTenant); err != nil {
		t.Fatalf("seed chain head: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx,
		`INSERT INTO audit_chain_checkpoints (id, tenant_id, purged_up_to_seq, anchor_hash, purged_count)
		 VALUES ($1, $2, 10, 'abc123', 10)`, cpID, cpTenant); err != nil {
		t.Fatalf("seed checkpoint: %v", err)
	}

	// 1. Even superuser / maintenance role cannot UPDATE, TRUNCATE, or DELETE
	// audit_chain_checkpoints while the tenant still exists.
	if _, err := cpTx.ExecContext(ctx, "SAVEPOINT sp_cp_upd"); err != nil {
		t.Fatalf("savepoint sp_cp_upd: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx,
		"UPDATE audit_chain_checkpoints SET anchor_hash = 'tampered' WHERE id = $1", cpID); err == nil {
		t.Fatal("audit_chain_checkpoints UPDATE succeeded as privileged role; expected immutable trigger rejection")
	} else if !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("expected immutable trigger error on audit_chain_checkpoints UPDATE, got: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT sp_cp_upd"); err != nil {
		t.Fatalf("rollback sp_cp_upd: %v", err)
	}

	if _, err := cpTx.ExecContext(ctx, "SAVEPOINT sp_cp_del"); err != nil {
		t.Fatalf("savepoint sp_cp_del: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx,
		"DELETE FROM audit_chain_checkpoints WHERE id = $1", cpID); err == nil {
		t.Fatal("audit_chain_checkpoints DELETE succeeded while tenant exists; expected trigger rejection")
	}
	if _, err := cpTx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT sp_cp_del"); err != nil {
		t.Fatalf("rollback sp_cp_del: %v", err)
	}

	// 2. As rag_app: DELETE on tenants is revoked (cannot cascade-wipe audit
	// trails), INSERT/UPDATE/DELETE on audit_chain_checkpoints is denied, and
	// mutating audit_chain_heads.anchor_seq / rolling back last_seq is rejected,
	// while normal monotonic chain appends and verification updates succeed.
	if _, err := cpTx.ExecContext(ctx, "SET LOCAL ROLE rag_app"); err != nil {
		t.Fatalf("SET LOCAL ROLE rag_app: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx, "SELECT set_config('app.tenant_id', $1, true)", cpTenant); err != nil {
		t.Fatalf("set cp app.tenant_id: %v", err)
	}
	for _, tc := range []struct {
		name string
		sql  string
		args []any
	}{
		{"delete_tenants", "DELETE FROM tenants WHERE id = $1", []any{cpTenant}},
		{"update_checkpoint", "UPDATE audit_chain_checkpoints SET anchor_hash = 'tampered' WHERE id = $1", []any{cpID}},
		{"insert_checkpoint", "INSERT INTO audit_chain_checkpoints (id, tenant_id, purged_up_to_seq, anchor_hash, purged_count) VALUES ('acp-forged', $1, 10, 'forged', 10)", []any{cpTenant}},
		{"advance_head_anchor", "UPDATE audit_chain_heads SET anchor_seq = 10, anchor_hash = 'headhash10' WHERE tenant_id = $1", []any{cpTenant}},
		{"rollback_head_seq", "UPDATE audit_chain_heads SET last_seq = 5 WHERE tenant_id = $1", []any{cpTenant}},
		{"corrupt_head_hash_in_place", "UPDATE audit_chain_heads SET last_hash = 'corrupted' WHERE tenant_id = $1", []any{cpTenant}},
	} {
		sp := "sp_" + tc.name
		if _, err := cpTx.ExecContext(ctx, "SAVEPOINT "+sp); err != nil {
			t.Fatalf("savepoint %s: %v", sp, err)
		}
		if _, err := cpTx.ExecContext(ctx, tc.sql, tc.args...); err == nil {
			t.Fatalf("rag_app %s unexpectedly succeeded", tc.name)
		}
		if _, err := cpTx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT "+sp); err != nil {
			t.Fatalf("rollback %s: %v", sp, err)
		}
	}
	// Normal monotonic append & verification metadata updates remain allowed for rag_app.
	if _, err := cpTx.ExecContext(ctx,
		"UPDATE audit_chain_heads SET last_seq = 11, last_hash = 'headhash11', last_verified_seq = 11, last_verified_valid = true WHERE tenant_id = $1",
		cpTenant); err != nil {
		t.Fatalf("rag_app monotonic audit_chain_heads update failed: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx,
		"UPDATE audit_chain_heads SET last_verified_seq = 11, last_verified_valid = true WHERE tenant_id = $1",
		cpTenant); err != nil {
		t.Fatalf("rag_app verification-only audit_chain_heads update failed: %v", err)
	}

	// Verify brand-new tenant genesis initialization under rag_app:
	// auditchain.go initializes anchor_seq=0, anchor_hash=GenesisAuditHash (64 zeros),
	// which MUST succeed, whereas forged non-zero anchor_seq or non-genesis anchor_hash
	// MUST be rejected by BEFORE INSERT.
	if _, err := cpTx.ExecContext(ctx, "RESET ROLE"); err != nil {
		t.Fatalf("RESET ROLE for genesis tenant: %v", err)
	}
	genTenant := fmt.Sprintf("t-gen-%d", suffix)
	if _, err := cpTx.ExecContext(ctx,
		"INSERT INTO tenants (id, name) VALUES ($1, $2)", genTenant, "Genesis Head Tenant"); err != nil {
		t.Fatalf("seed genesis tenant: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx, "SET LOCAL ROLE rag_app"); err != nil {
		t.Fatalf("SET LOCAL ROLE rag_app for genesis check: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx, "SELECT set_config('app.tenant_id', $1, true)", genTenant); err != nil {
		t.Fatalf("set genTenant app.tenant_id: %v", err)
	}
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"forged_insert_anchor_seq", "INSERT INTO audit_chain_heads (tenant_id, last_seq, last_hash, anchor_seq, anchor_hash) VALUES ($1, 5, 'h5', 5, 'h5')"},
		{"forged_insert_anchor_hash", "INSERT INTO audit_chain_heads (tenant_id, last_seq, last_hash, anchor_seq, anchor_hash) VALUES ($1, 1, 'h1', 0, repeat('f', 64))"},
	} {
		sp := "sp_" + tc.name
		if _, err := cpTx.ExecContext(ctx, "SAVEPOINT "+sp); err != nil {
			t.Fatalf("savepoint %s: %v", sp, err)
		}
		if _, err := cpTx.ExecContext(ctx, tc.sql, genTenant); err == nil {
			t.Fatalf("rag_app %s unexpectedly succeeded", tc.name)
		}
		if _, err := cpTx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT "+sp); err != nil {
			t.Fatalf("rollback %s: %v", sp, err)
		}
	}
	if _, err := cpTx.ExecContext(ctx,
		"INSERT INTO audit_chain_heads (tenant_id, last_seq, last_hash, anchor_seq, anchor_hash, last_verified_seq) VALUES ($1, 1, 'h1', 0, repeat('0', 64), 0)",
		genTenant); err != nil {
		t.Fatalf("rag_app genesis audit_chain_heads INSERT (64-zero anchor_hash) failed: %v", err)
	}

	// 3. As rag_maintenance with app.audit_retention_purge='on' (the NEW-P0-4
	// enforce-mode Purge path): deleting expired audit_logs, inserting a
	// checkpoint, and advancing anchor_seq/anchor_hash succeed cleanly.
	if _, err := cpTx.ExecContext(ctx, "RESET ROLE"); err != nil {
		t.Fatalf("RESET ROLE: %v", err)
	}
	var maintRoleExists bool
	if err := cpTx.QueryRowContext(ctx, "SELECT to_regrole('rag_maintenance') IS NOT NULL").Scan(&maintRoleExists); err != nil {
		t.Fatalf("check rag_maintenance role: %v", err)
	}
	if !maintRoleExists {
		skipOrFailInCI(t, "rag_maintenance role is not created; run make m13-rls-setup")
	}
	cpUser := fmt.Sprintf("u-cp-%d", suffix)
	if _, err := cpTx.ExecContext(ctx,
		"INSERT INTO users (id, email, display_name) VALUES ($1, $2, $3)",
		cpUser, cpUser+"@test.local", "CP Test User"); err != nil {
		t.Fatalf("seed user for maintenance purge test: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx,
		`INSERT INTO audit_logs (tenant_id, actor_id, action, resource_type, resource_id, allowed, chain_seq, prev_hash, entry_hash, hash_alg)
		 VALUES ($1, $2, 'write', 'doc', 'd1', true, 11, 'headhash10', 'headhash11', 'sha256')`, cpTenant, cpUser); err != nil {
		t.Fatalf("seed audit_log for maintenance purge test: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx, "SET LOCAL ROLE rag_maintenance"); err != nil {
		t.Fatalf("SET LOCAL ROLE rag_maintenance: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx, "SELECT set_config('app.tenant_id', $1, true)", cpTenant); err != nil {
		t.Fatalf("set maint app.tenant_id: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx, "SELECT set_config('app.audit_retention_purge', 'on', true)"); err != nil {
		t.Fatalf("set app.audit_retention_purge: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx, "DELETE FROM audit_logs WHERE tenant_id = $1 AND chain_seq = 11", cpTenant); err != nil {
		t.Fatalf("rag_maintenance guarded audit_logs DELETE failed: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx,
		`INSERT INTO audit_chain_checkpoints (id, tenant_id, purged_up_to_seq, anchor_hash, purged_count)
		 VALUES ($1, $2, 11, 'headhash11', 1)`, cpID+"-maint", cpTenant); err != nil {
		t.Fatalf("rag_maintenance checkpoint INSERT failed: %v", err)
	}
	if _, err := cpTx.ExecContext(ctx,
		"UPDATE audit_chain_heads SET anchor_seq = 11, anchor_hash = 'headhash11' WHERE tenant_id = $1", cpTenant); err != nil {
		t.Fatalf("rag_maintenance guarded anchor advance failed: %v", err)
	}
}
