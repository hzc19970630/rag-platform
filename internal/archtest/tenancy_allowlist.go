package archtest

// TenancyAllowlistEntry is one deliberate exception to the raw-SQL tenancy
// rule. Entries are matched by file and table so a new statement in the same
// file cannot inherit an old exemption; the violation reports the exact line.
type TenancyAllowlistEntry struct {
	File   string
	Tables []string
	Reason string
}

// TenancyAllowlist is locked by tenancy_test.go: adding an entry requires
// editing that test, which keeps every cross-tenant statement reviewable.
var TenancyAllowlist = []TenancyAllowlistEntry{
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

func tenancyAllowed(file, table string) bool {
	for _, entry := range TenancyAllowlist {
		if entry.File != file {
			continue
		}
		for _, allowed := range entry.Tables {
			if allowed == table {
				return true
			}
		}
	}
	return false
}
