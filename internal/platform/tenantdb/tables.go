package tenantdb

import "sort"

// tenantTables own a tenant_id column. The list is the runtime counterpart of
// the RLS migration arrays and the static tenancy gate; it must stay in sync
// with both. task_inbox gained a real tenant_id in 0023, so it is a parent
// table here, not a child scoped through pipeline/projection runs.
var tenantTables = []string{
	"access_review_campaigns",
	"access_review_items",
	"answer_jobs",
	"api_keys",
	"audit_chain_checkpoints",
	"audit_chain_heads",
	"audit_logs",
	"auth_sessions",
	"authorization_revisions",
	"chunk_embeddings",
	"chunk_revisions",
	"chunks",
	"connector_items",
	"connectors",
	"conversations",
	"department_members",
	"departments",
	"dlp_policies",
	"document_source_acls",
	"document_tags",
	"document_versions",
	"documents",
	"ediscovery_exports",
	"embedding_migrations",
	"evidence_packages",
	"folder_acl_entries",
	"folders",
	"graph_entities",
	"graph_entity_aliases",
	"graph_relation_sources",
	"graph_relations",
	"graph_snapshots",
	"knowledge_bases",
	"knowledge_index_records",
	"knowledge_projection_states",
	"legal_holds",
	"mcp_tool_invocations",
	"memberships",
	"message_citations",
	"messages",
	"model_budget_policies",
	"model_catalog_entries",
	"model_providers",
	"model_usage_events",
	"ocr_cache",
	"outbox_events",
	"pipeline_runs",
	"projection_changes",
	"projection_generation_cache",
	"projection_runs",
	"retention_policies",
	"retrieval_eval_runs",
	"retrieval_feedback",
	"scim_group_members",
	"scim_groups",
	"scim_tokens",
	"scim_users",
	"stream_events",
	"sync_runs",
	"table_assets",
	"table_rows",
	"tags",
	"task_dead_letters",
	"task_inbox",
	"tenant_egress_policies",
	"tenant_presets",
	"upload_sessions",
	"wiki_generation_pages",
	"wiki_generations",
	"wiki_page_sources",
	"wiki_page_versions",
	"wiki_pages",
}

var tenantTableSet = func() map[string]struct{} {
	set := make(map[string]struct{}, len(tenantTables))
	for _, table := range tenantTables {
		set[table] = struct{}{}
	}
	return set
}()

// TenantTables returns the canonical tenant-owned table catalog. Callers get a
// copy so the static gate cannot mutate the runtime list.
func TenantTables() []string {
	tables := append([]string(nil), tenantTables...)
	sort.Strings(tables)
	return tables
}
