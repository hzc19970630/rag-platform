package postgres_test

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestMCPToolInvocationsStrictRLSIsolation(t *testing.T) {
	conn := openRLSConn(t)
	ctx := context.Background()

	var strictPolicy bool
	if err := conn.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'mcp_tool_invocations' AND policyname = 'tenant_isolation')",
	).Scan(&strictPolicy); err != nil {
		t.Fatalf("probe mcp_tool_invocations policy: %v", err)
	}
	if !strictPolicy {
		t.Skip("mcp_tool_invocations has no tenant_isolation policy; apply migration 0051")
	}

	var hasRole bool
	if err := conn.QueryRowContext(ctx, "SELECT to_regrole('rag_app') IS NOT NULL").Scan(&hasRole); err != nil || !hasRole {
		t.Skip("rag_app does not exist; run make m13-rls-setup")
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	suffix := time.Now().UnixNano()
	u := fmt.Sprintf("rls-mcp-u-%d", suffix)
	tenA := fmt.Sprintf("rls-mcp-a-%d", suffix)
	tenB := fmt.Sprintf("rls-mcp-b-%d", suffix)
	keyA := fmt.Sprintf("rls-ka-%d", suffix)
	keyB := fmt.Sprintf("rls-kb-%d", suffix)

	exec("INSERT INTO users (id, email, display_name) VALUES ($1, $2, 'RLS MCP')", u, u+"@example.test")
	exec("INSERT INTO tenants (id, name) VALUES ($1, 'A'), ($2, 'B')", tenA, tenB)
	exec("INSERT INTO api_keys (id, tenant_id, created_by, name, key_prefix, key_hash) VALUES ($1, $2, $3, 'KA', $4, $5), ($6, $7, $3, 'KB', $8, $9)",
		keyA, tenA, u, keyA, "hash-"+keyA, keyB, tenB, keyB, "hash-"+keyB)
	exec("INSERT INTO mcp_tool_invocations (tenant_id, api_key_id, actor_id, tool_name, method, path, status_code, outcome) VALUES ($1, $2, $3, 'search', 'POST', '/api/v1/search', 200, 'ok'), ($4, $5, $3, 'search', 'POST', '/api/v1/search', 200, 'ok')",
		tenA, keyA, u, tenB, keyB)

	exec("SET LOCAL ROLE rag_app")
	exec("SELECT set_config('app.tenant_id', $1, true)", tenA)

	var crossCount, ownCount int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM mcp_tool_invocations WHERE tenant_id = $1", tenB).Scan(&crossCount); err != nil {
		t.Fatalf("cross-tenant select: %v", err)
	}
	if crossCount != 0 {
		t.Fatalf("rag_app saw %d cross-tenant mcp_tool_invocations rows", crossCount)
	}
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM mcp_tool_invocations WHERE tenant_id = $1", tenA).Scan(&ownCount); err != nil {
		t.Fatalf("own-tenant select: %v", err)
	}
	if ownCount != 1 {
		t.Fatalf("rag_app saw %d own mcp_tool_invocations rows, want 1", ownCount)
	}

	exec("SAVEPOINT before_cross_mcp_insert")
	_, err = tx.ExecContext(ctx, "INSERT INTO mcp_tool_invocations (tenant_id, api_key_id, actor_id, tool_name, method, path, status_code, outcome) VALUES ($1, $2, $3, 'search', 'POST', '/api/v1/search', 200, 'ok')", tenB, keyB, u)
	if err == nil {
		t.Fatalf("rag_app inserted cross-tenant mcp_tool_invocations row")
	}
	exec("ROLLBACK TO SAVEPOINT before_cross_mcp_insert")
}
