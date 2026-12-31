package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func TestPluginLoaderSecretAllowlistEndpointValidationAndAtomicRegistration(t *testing.T) {
	// 1. AuthSecretEnv must carry CONNECTOR_PLUGIN_SECRET_ prefix.
	for _, badEnv := range []string{"DATABASE_URL", "JWT_SECRET", "CONNECTOR_PLUGIN_SECRET_", "CONNECTOR_PLUGIN_SECRET_ BAD"} {
		_, err := LoadExternalPlugins(PluginLoadOptions{
			PluginsJSON: `[{"schemaVersion":"connector-plugin/v1","type":"bad_env_plugin","endpoint":"https://plugin.local","authSecretEnv":"` + badEnv + `"}]`,
			LookupEnv:   func(string) (string, bool) { return "super-secret", true },
		})
		if err == nil || !strings.Contains(err.Error(), "CONNECTOR_PLUGIN_SECRET_") {
			t.Fatalf("expected authSecretEnv prefix error for %q, got %v", badEnv, err)
		}
	}

	// 2. Endpoint must reject query strings and fragments.
	for _, badEndpoint := range []string{
		"https://plugin.local/base?token=leak",
		"https://plugin.local/base#fragment",
	} {
		_, err := LoadExternalPlugins(PluginLoadOptions{
			PluginsJSON: `[{"schemaVersion":"connector-plugin/v1","type":"bad_url_plugin","endpoint":"` + badEndpoint + `"}]`,
		})
		if err == nil || !strings.Contains(err.Error(), "query parameters or fragments") {
			t.Fatalf("expected endpoint query/fragment error for %q, got %v", badEndpoint, err)
		}
	}

	// 3. Atomic registration: if manifest #2 fails validation, manifest #1 must NOT be registered.
	const firstPlugin = "atomic_batch_first"
	defer UnregisterConnectorType(firstPlugin)
	_, err := LoadExternalPlugins(PluginLoadOptions{
		PluginsJSON: `[
			{"schemaVersion":"connector-plugin/v1","type":"` + firstPlugin + `","endpoint":"https://plugin1.local"},
			{"schemaVersion":"connector-plugin/v1","type":"atomic_batch_second","endpoint":"https://plugin2.local?bad=1"}
		]`,
	})
	if err == nil {
		t.Fatal("expected error for invalid second manifest in batch")
	}
	if _, ok := ConnectorFor(firstPlugin); ok {
		t.Fatalf("plugin %q must not be partially registered when batch fails", firstPlugin)
	}
}

func TestD43EmptyDefaultACLOnlyAppliesWildcardRules(t *testing.T) {
	db, _, _ := setupD4TestEnv(t)
	res, err := loadTenantPrincipalResolver(context.Background(), db, "t1")
	if err != nil {
		t.Fatalf("loadTenantPrincipalResolver: %v", err)
	}

	// Only non-wildcard rule configured: empty/nil defaultAcl must yield ZERO grants (revocation cannot escalate).
	cfgOnlyExplicit, err := normalizeACLMapping(ACLModeExternalGroupMapping, "fld-oa", &ACLMappingConfig{
		Rules: []ExternalACLRule{
			{ExternalKey: "oa:risk-dept", PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: "dept-risk", Role: "viewer"},
		},
	})
	if err != nil {
		t.Fatalf("normalizeACLMapping: %v", err)
	}
	grants, _ := res.resolveFolderMappingGrants(cfgOnlyExplicit, nil)
	if len(grants) != 0 {
		t.Fatalf("empty defaultAcl must not grant non-wildcard rules, got %+v", grants)
	}
	grantsEmpty, _ := res.resolveFolderMappingGrants(cfgOnlyExplicit, &SourceACL{})
	if len(grantsEmpty) != 0 {
		t.Fatalf("explicitly empty SourceACL must not grant non-wildcard rules, got %+v", grantsEmpty)
	}

	// Explicit wildcard "*" still applies when defaultAcl is empty, while non-wildcard rules do NOT.
	cfgWithWildcard, err := normalizeACLMapping(ACLModeExternalGroupMapping, "fld-oa", &ACLMappingConfig{
		Rules: []ExternalACLRule{
			{ExternalKey: "oa:risk-dept", PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: "dept-risk", Role: "viewer"},
			{ExternalKey: "*", PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: "scg-audit", Role: "viewer"},
		},
	})
	if err != nil {
		t.Fatalf("normalizeACLMapping wildcard: %v", err)
	}
	wildcardGrants, _ := res.resolveFolderMappingGrants(cfgWithWildcard, nil)
	if len(wildcardGrants) != 1 || wildcardGrants[0].PrincipalID != "scg-audit" {
		t.Fatalf("expected only wildcard grant scg-audit on empty defaultAcl, got %+v", wildcardGrants)
	}
}

func TestD49RuneSafeTruncateAndIdempotentReconcileLongExternalKey(t *testing.T) {
	// Rune-safe truncation must never split multi-byte UTF-8 CJK characters.
	cjk := "中文字段测试路径权限同步"
	got := truncate(cjk, 5)
	if !utf8.ValidString(got) || utf8.RuneCountInString(got) != 5 || got != "中文字段测" {
		t.Fatalf("truncate CJK = %q (valid=%t runes=%d), want %q", got, utf8.ValidString(got), utf8.RuneCountInString(got), "中文字段测")
	}

	// Reconciling a >255-rune CJK externalKey must store valid UTF-8 and be idempotent on subsequent syncs.
	db, _, _ := setupD4TestEnv(t)
	ctx := context.Background()
	longKey := strings.Repeat("权", 300)
	desired := []resolvedGrant{{
		PrincipalType: models.FolderACLPrincipalDepartment,
		PrincipalID:   "dept-risk",
		Role:          "viewer",
		ExternalKey:   longKey,
	}}
	changed1, err := reconcileConnectorFolderACLs(ctx, db, "t1", "kb1", "conn-cjk", "fld-oa", desired)
	if err != nil || !changed1 {
		t.Fatalf("first reconcile = (changed=%t, err=%v), want (true, nil)", changed1, err)
	}
	var row models.FolderACLEntry
	if err := db.First(&row, "source_connector_id = ?", "conn-cjk").Error; err != nil {
		t.Fatalf("load folder acl row: %v", err)
	}
	if !utf8.ValidString(row.ExternalKey) || utf8.RuneCountInString(row.ExternalKey) != 255 {
		t.Fatalf("stored ExternalKey invalid: valid=%t runes=%d", utf8.ValidString(row.ExternalKey), utf8.RuneCountInString(row.ExternalKey))
	}
	changed2, err := reconcileConnectorFolderACLs(ctx, db, "t1", "kb1", "conn-cjk", "fld-oa", desired)
	if err != nil || changed2 {
		t.Fatalf("second reconcile with same >255-rune key must be no-op: (changed=%t, err=%v)", changed2, err)
	}
}

func TestM3PathTraversalPathRuleValidationExplicitRuleNonFallthroughAndCanonicalHash(t *testing.T) {
	ctx := context.Background()
	db, svc, _ := setupD4TestEnv(t)
	res, err := loadTenantPrincipalResolver(ctx, db, "t1")
	if err != nil {
		t.Fatalf("loadTenantPrincipalResolver: %v", err)
	}

	// 1. Path traversal normalization blocks public/../secret from matching public/ rule.
	auto := true
	cfg, err := normalizeACLMapping(ACLModeSourceItemACL, "", &ACLMappingConfig{
		AutoMatchExternalKeys: &auto,
		PathRules: []PathACLRule{
			{PathPrefix: "public/", ExternalKeys: []string{"oa:risk-dept"}},
		},
	})
	if err != nil {
		t.Fatalf("normalizeACLMapping: %v", err)
	}
	byKey, wildcard := indexRulesByKey(cfg)
	okGrants, _, _ := res.resolveItemGrants(cfg, ManifestItem{ExternalID: "1", Path: "public/guide.md"}, nil, byKey, wildcard)
	if len(okGrants) != 1 || okGrants[0].PrincipalID != "dept-risk" {
		t.Fatalf("expected public/guide.md to match public/, got %+v", okGrants)
	}
	for _, bypassPath := range []string{"public/../secret/payroll.md", "/public/../../secret/payroll.md", "public-other/guide.md"} {
		bypassGrants, _, _ := res.resolveItemGrants(cfg, ManifestItem{ExternalID: "2", Path: bypassPath}, nil, byKey, wildcard)
		if len(bypassGrants) != 0 {
			t.Fatalf("path %q must NOT match public/ rule, got %+v", bypassPath, bypassGrants)
		}
	}

	// 2. PathRules[].Principals must be validated even when cfg.Rules is empty.
	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	if _, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name: "Invalid PathRule Principal",
		Type: TypeHTTPManifest,
		Config: ConnectorConfig{
			ManifestURL: "https://example.com/manifest.json",
			ACLMode:     ACLModeSourceItemACL,
			ACLMapping: &ACLMappingConfig{
				PathRules: []PathACLRule{
					{
						PathPrefix: "risk/",
						Principals: []SourceACLPrincipal{{Type: models.FolderACLPrincipalDepartment, ID: "dept-does-not-exist"}},
					},
				},
			},
		},
	}); err == nil {
		t.Fatal("expected validation error for nonexistent pathRule principal, got nil")
	} else if _, ok := apperror.AsValidation(err); !ok {
		t.Fatalf("expected ValidationError for nonexistent pathRule principal, got %v", err)
	}

	// 3. Explicit rule whose target principal was deleted must NOT fall through to auto-match.
	cfgDeletedTarget := &ACLMappingConfig{
		AutoMatchExternalKeys: &auto,
		Rules: []ExternalACLRule{
			{ExternalKey: "Audit Committee", PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: "scg-deleted-group", Role: "viewer"},
		},
	}
	byKeyDel, wildDel := indexRulesByKey(cfgDeletedTarget)
	grantsDel, _, unmappedDel := res.resolveItemGrants(cfgDeletedTarget, ManifestItem{
		ExternalID: "doc-del",
		Path:       "audit.md",
		ACL:        &SourceACL{Groups: []string{"Audit Committee"}},
	}, nil, byKeyDel, wildDel)
	if len(grantsDel) != 0 {
		t.Fatalf("deleted explicit rule target must not fall through to auto-match scg-audit, got %+v", grantsDel)
	}
	if len(unmappedDel) != 1 || unmappedDel[0] != "Audit Committee" {
		t.Fatalf("expected Audit Committee reported as unmapped, got %+v", unmappedDel)
	}

	// 4. manifestHash must be order-invariant across SourceACL slices.
	m1 := Manifest{
		DefaultACL: &SourceACL{
			Groups:      []string{"GroupB", "GroupA"},
			Departments: []string{"Dept2", "Dept1"},
			Users:       []string{"u2", "u1"},
			Principals: []SourceACLPrincipal{
				{Type: "user", ID: "u2", Role: "viewer"},
				{Type: "department", ID: "d1", Role: "viewer"},
			},
		},
		Items: []ManifestItem{{
			ExternalID: "i1",
			URL:        "https://example.com/1.md",
			ACL: &SourceACL{
				Groups:      []string{"g2", "g1"},
				Departments: []string{"d2", "d1"},
				Users:       []string{"u2", "u1"},
				Principals: []SourceACLPrincipal{
					{Type: "group", ID: "g2", Role: "viewer"},
					{Type: "department", ID: "d1", Role: "editor"},
				},
			},
		}},
	}
	m2 := Manifest{
		DefaultACL: &SourceACL{
			Groups:      []string{"GroupA", "GroupB"},
			Departments: []string{"Dept1", "Dept2"},
			Users:       []string{"u1", "u2"},
			Principals: []SourceACLPrincipal{
				{Type: "department", ID: "d1", Role: "viewer"},
				{Type: "user", ID: "u2", Role: "viewer"},
			},
		},
		Items: []ManifestItem{{
			ExternalID: "i1",
			URL:        "https://example.com/1.md",
			ACL: &SourceACL{
				Groups:      []string{"g1", "g2"},
				Departments: []string{"d1", "d2"},
				Users:       []string{"u1", "u2"},
				Principals: []SourceACLPrincipal{
					{Type: "department", ID: "d1", Role: "editor"},
					{Type: "group", ID: "g2", Role: "viewer"},
				},
			},
		}},
	}
	if h1, h2 := manifestHash(m1), manifestHash(m2); h1 != h2 {
		t.Fatalf("manifestHash drifted on reordered SourceACL slices: %s != %s", h1, h2)
	}
}

func TestD48OperatorOnlyReadsPermissionsAccuracySupportsSourceACLAndModeTransition(t *testing.T) {
	ctx := context.Background()
	db, svc, _ := setupD4TestEnv(t)
	now := time.Now().UTC()

	// Add u-risk as a KB viewer (not a tenant operator) so we prove read-only KB members are blocked.
	if err := db.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb1", UserID: "u-risk", Role: "viewer", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed kb viewer: %v", err)
	}

	// Register a plugin with SupportsSourceACL: false and verify Create/Update enforce it.
	const noACLPlugin = "no_source_acl_plugin"
	defer UnregisterConnectorType(noACLPlugin)
	if _, err := LoadExternalPlugins(PluginLoadOptions{
		PluginsJSON: `[{"schemaVersion":"connector-plugin/v1","type":"` + noACLPlugin + `","endpoint":"https://plugin.local","supportsSourceAcl":false}]`,
	}); err != nil {
		t.Fatalf("load no_source_acl_plugin: %v", err)
	}

	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	viewer := authz.Principal{SubjectID: "u-risk", TenantID: "t1", CredentialType: "session"}
	sourceACLOnlyUser := authz.Principal{SubjectID: "u-audit", TenantID: "t1", CredentialType: "session"}
	apiKeyOwner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "api_key", Capabilities: []string{"knowledge_base:read", "knowledge_base:write"}}

	if _, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name:   "Disallowed Source ACL",
		Type:   noACLPlugin,
		Config: ConnectorConfig{ACLMode: ACLModeSourceItemACL},
	}); err == nil {
		t.Fatal("expected validation error for source_item_acl on SupportsSourceACL=false")
	} else if _, ok := apperror.AsValidation(err); !ok {
		t.Fatalf("Create source_item_acl on SupportsSourceACL=false = %v, want ValidationError", err)
	}
	noACLConn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name:   "Allowed KB Mode",
		Type:   noACLPlugin,
		Config: ConnectorConfig{ACLMode: ACLModeKnowledgeBase},
	})
	if err != nil {
		t.Fatalf("Create knowledge_base on SupportsSourceACL=false: %v", err)
	}
	if _, err := svc.Connectors().Update(ctx, owner, noACLConn.ID, UpdateConnectorInput{
		Config: &ConnectorConfig{ACLMode: ACLModeSourceItemACL},
	}); err == nil {
		t.Fatal("expected validation error updating to source_item_acl on SupportsSourceACL=false")
	} else if _, ok := apperror.AsValidation(err); !ok {
		t.Fatalf("Update to source_item_acl on SupportsSourceACL=false = %v, want ValidationError", err)
	}

	// Spin up manifest server with 2 docs for a source_item_acl HTTP manifest connector.
	manifestServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(Manifest{
				Items: []ManifestItem{
					{ExternalID: "doc-1", URL: "/1.md", Path: "1.md", Version: "v1", ACL: &SourceACL{Departments: []string{"oa:risk-dept"}}},
					{ExternalID: "doc-2", URL: "/2.md", Path: "2.md", Version: "v1", ACL: &SourceACL{Groups: []string{"Audit Committee"}}},
				},
			})
		default:
			_, _ = w.Write([]byte("# Doc body"))
		}
	}))
	defer manifestServer.Close()

	conn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name: "Source ACL Feed",
		Type: TypeHTTPManifest,
		Config: ConnectorConfig{
			ManifestURL: manifestServer.URL + "/manifest.json",
			ACLMode:     ACLModeSourceItemACL,
		},
	})
	if err != nil {
		t.Fatalf("Create source_item_acl connector: %v", err)
	}
	run, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run.ID}); err != nil {
		t.Fatalf("ProcessSync: %v", err)
	}

	// D4-8: KB viewer, SourceACLOnly user (u-audit has doc-2 via scg-audit), and API key are all forbidden from List/Get/Permissions/ListRuns/GetRun.
	for _, blocked := range []authz.Principal{viewer, sourceACLOnlyUser, apiKeyOwner} {
		if _, err := svc.Connectors().List(ctx, blocked, "kb1"); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("List(%+v) = %v, want ErrForbidden", blocked, err)
		}
		if _, err := svc.Connectors().Get(ctx, blocked, conn.ID); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("Get(%+v) = %v, want ErrForbidden", blocked, err)
		}
		if _, err := svc.Connectors().Permissions(ctx, blocked, conn.ID); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("Permissions(%+v) = %v, want ErrForbidden", blocked, err)
		}
		if _, err := svc.Runs().ListRuns(ctx, blocked, conn.ID, 10); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("ListRuns(%+v) = %v, want ErrForbidden", blocked, err)
		}
		if _, err := svc.Runs().GetRun(ctx, blocked, conn.ID, run.ID); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("GetRun(%+v) = %v, want ErrForbidden", blocked, err)
		}
	}
	if runs, err := svc.Runs().ListRuns(ctx, owner, conn.ID, 10); err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns(owner) = (%+v, %v)", runs, err)
	}
	if gotRun, err := svc.Runs().GetRun(ctx, owner, conn.ID, run.ID); err != nil || gotRun.ID != run.ID {
		t.Fatalf("GetRun(owner) = (%+v, %v)", gotRun, err)
	}

	// Seed a managed folder ACL for user u-risk and verify PrincipalName is populated in Permissions().
	if err := db.Create(&models.FolderACLEntry{
		TenantID: "t1", KnowledgeBaseID: "kb1", FolderID: "fld-oa",
		PrincipalType: models.FolderACLPrincipalUser, PrincipalID: "u-risk", UserID: "u-risk",
		Role: "viewer", SourceConnectorID: conn.ID, ExternalKey: "risk@bank.test", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed user managed folder acl: %v", err)
	}

	// Soft-delete doc-2 and verify EnforcedDocuments only counts active, non-deleted, source_acl_enforced docs.
	doc1ID := stableDocumentID(conn.ID, "doc-1")
	doc2ID := stableDocumentID(conn.ID, "doc-2")
	if err := db.Model(&models.Document{}).Where("id = ?", doc2ID).Update("deleted_at", &now).Error; err != nil {
		t.Fatalf("soft-delete doc-2: %v", err)
	}
	permView, err := svc.Connectors().Permissions(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("Permissions(owner): %v", err)
	}
	if permView.ItemACLSummary == nil || permView.ItemACLSummary.EnforcedDocuments != 1 || permView.ItemACLSummary.TotalGrants != 1 {
		t.Fatalf("expected 1 enforced active doc and 1 active grant after soft-delete, got %+v", permView.ItemACLSummary)
	}
	if len(permView.ManagedFolderGrants) != 1 || permView.ManagedFolderGrants[0].PrincipalName != "Risk Analyst" {
		t.Fatalf("expected user PrincipalName='Risk Analyst', got %+v", permView.ManagedFolderGrants)
	}

	// Restore doc-2 deleted_at, verify active sync run blocks ACL mode transition with ErrConflict,
	// then cancel the active run and transition connector from source_item_acl -> knowledge_base.
	if err := db.Model(&models.Document{}).Where("id = ?", doc2ID).Update("deleted_at", nil).Error; err != nil {
		t.Fatalf("restore doc-2: %v", err)
	}
	blockingRun, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync blocking run: %v", err)
	}
	if _, err := svc.Connectors().Update(ctx, owner, conn.ID, UpdateConnectorInput{
		Config: &ConnectorConfig{
			ManifestURL: manifestServer.URL + "/manifest.json",
			ACLMode:     ACLModeKnowledgeBase,
		},
	}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("Update aclMode while sync active = %v, want ErrConflict", err)
	}
	if _, err := svc.Runs().CancelRun(ctx, owner, conn.ID, blockingRun.ID); err != nil {
		t.Fatalf("CancelRun blocking run: %v", err)
	}
	var revBefore models.AuthorizationRevision
	_ = db.First(&revBefore, "tenant_id = ?", "t1").Error

	if _, err := svc.Connectors().Update(ctx, owner, conn.ID, UpdateConnectorInput{
		Config: &ConnectorConfig{
			ManifestURL: manifestServer.URL + "/manifest.json",
			ACLMode:     ACLModeKnowledgeBase,
		},
	}); err != nil {
		t.Fatalf("Update transition to knowledge_base: %v", err)
	}

	var remainingACLs int64
	db.Model(&models.DocumentSourceACL{}).Where("connector_id = ?", conn.ID).Count(&remainingACLs)
	if remainingACLs != 0 {
		t.Fatalf("expected 0 document_source_acls after leaving source_item_acl, got %d", remainingACLs)
	}
	for _, docID := range []string{doc1ID, doc2ID} {
		var doc models.Document
		if err := db.First(&doc, "id = ?", docID).Error; err != nil {
			t.Fatalf("load doc %s: %v", docID, err)
		}
		if doc.SourceACLEnforced {
			t.Fatalf("expected doc %s source_acl_enforced=false after mode transition", docID)
		}
	}
	var nonEmptyHashes int64
	db.Model(&models.ConnectorItem{}).Where("connector_id = ? AND acl_hash <> ''", conn.ID).Count(&nonEmptyHashes)
	if nonEmptyHashes != 0 {
		t.Fatalf("expected connector_items.acl_hash cleared, got %d non-empty", nonEmptyHashes)
	}
	var revAfter models.AuthorizationRevision
	if err := db.First(&revAfter, "tenant_id = ?", "t1").Error; err != nil || revAfter.Revision <= revBefore.Revision {
		t.Fatalf("expected authz revision bump on source_item_acl exit: before=%d after=%d err=%v", revBefore.Revision, revAfter.Revision, err)
	}
}

func TestWorkerClaimLeaseGuardCancelStopsTombstonesDeferredBumpAndTombstoneCleansSourceACL(t *testing.T) {
	ctx := context.Background()
	db, svc, _ := setupD4TestEnv(t)
	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}

	// 1. claimSyncRun must refuse to steal an unexpired RUNNING lease, and allow expired/nil leases.
	now := time.Now().UTC()
	futureLease := now.Add(5 * time.Minute)
	pastLease := now.Add(-1 * time.Minute)
	if err := db.Create(&models.Connector{
		ID: "conn-lease", TenantID: "t1", KnowledgeBaseID: "kb1", Name: "Lease Conn", Type: TypeHTTPManifest,
		Config: `{"manifestUrl":"https://example.com/m.json","aclMode":"knowledge_base"}`, Enabled: true, CreatedBy: "u-owner",
	}).Error; err != nil {
		t.Fatalf("seed conn-lease: %v", err)
	}
	activeRun := models.SyncRun{
		ID: "run-active-lease", TenantID: "t1", ConnectorID: "conn-lease", KnowledgeBaseID: "kb1",
		Mode: ModeManual, Status: StatusRunning, Cursor: "{}", LeaseUntil: &futureLease, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&activeRun).Error; err != nil {
		t.Fatalf("seed activeRun: %v", err)
	}
	if claimed, err := svc.worker.claimSyncRun(ctx, &activeRun); err != nil || claimed {
		t.Fatalf("claimSyncRun on unexpired RUNNING lease = (%t, %v), want (false, nil)", claimed, err)
	}
	expiredRun := models.SyncRun{
		ID: "run-expired-lease", TenantID: "t1", ConnectorID: "conn-lease", KnowledgeBaseID: "kb1",
		Mode: ModeManual, Status: StatusRunning, Cursor: "{}", LeaseUntil: &pastLease, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&expiredRun).Error; err != nil {
		t.Fatalf("seed expiredRun: %v", err)
	}
	if claimed, err := svc.worker.claimSyncRun(ctx, &expiredRun); err != nil || !claimed {
		t.Fatalf("claimSyncRun on expired RUNNING lease = (%t, %v), want (true, nil)", claimed, err)
	}

	// 2. Mid-run cancellation must NOT run reconcileTombstones or overwrite CANCELLED status,
	//    AND deferred BumpRevision must still fire when an earlier item mutated ACLs!
	phase := 1
	var cancelRunID string
	manifestServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			w.Header().Set("Content-Type", "application/json")
			switch phase {
			case 1:
				_ = json.NewEncoder(w).Encode(Manifest{
					Items: []ManifestItem{
						{ExternalID: "doc-1", URL: "/1.md", Path: "1.md", Version: "v1", ACL: &SourceACL{Departments: []string{"oa:risk-dept"}}},
						{ExternalID: "doc-2", URL: "/2.md", Path: "2.md", Version: "v1", ACL: &SourceACL{Departments: []string{"oa:risk-dept"}}},
					},
				})
			case 2:
				// doc-1 has ACL change (same version -> acl-only update sets exec.aclChanged=true),
				// doc-3 triggers cancel_requested before being synced, and doc-2 is omitted!
				_ = json.NewEncoder(w).Encode(Manifest{
					Items: []ManifestItem{
						{ExternalID: "doc-1", URL: "/1.md", Path: "1.md", Version: "v1", ACL: &SourceACL{Groups: []string{"Audit Committee"}}},
						{ExternalID: "doc-3", URL: "/3.md", Path: "3.md", Version: "v1", ACL: &SourceACL{Departments: []string{"oa:risk-dept"}}},
						{ExternalID: "doc-4", URL: "/4.md", Path: "4.md", Version: "v1", ACL: &SourceACL{Departments: []string{"oa:risk-dept"}}},
					},
				})
			case 3:
				// Empty manifest -> tombstones everything cleanly.
				_ = json.NewEncoder(w).Encode(Manifest{Items: []ManifestItem{}})
			}
		case "/3.md":
			// Simulate operator clicking cancel while doc-3 is being fetched (after doc-1 already mutated ACLs).
			if cancelRunID != "" {
				_ = db.Model(&models.SyncRun{}).Where("id = ?", cancelRunID).Update("cancel_requested", true).Error
			}
			_, _ = w.Write([]byte("# doc 3"))
		default:
			_, _ = w.Write([]byte("# doc content"))
		}
	}))
	defer manifestServer.Close()

	conn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name: "Cancel & Tombstone Conn",
		Type: TypeHTTPManifest,
		Config: ConnectorConfig{
			ManifestURL: manifestServer.URL + "/manifest.json",
			ACLMode:     ACLModeSourceItemACL,
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	run1, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 1: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run1.ID}); err != nil {
		t.Fatalf("ProcessSync 1: %v", err)
	}

	var revBeforeCancel models.AuthorizationRevision
	if err := db.First(&revBeforeCancel, "tenant_id = ?", "t1").Error; err != nil {
		t.Fatalf("load rev before cancel: %v", err)
	}

	// Phase 2: doc-1 ACL mutates -> doc-3 sets cancel_requested -> loop cancels before doc-4 -> MUST NOT tombstone doc-2!
	phase = 2
	run2, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 2: %v", err)
	}
	cancelRunID = run2.ID
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run2.ID}); err != nil {
		t.Fatalf("ProcessSync 2: %v", err)
	}
	var run2Row models.SyncRun
	if err := db.First(&run2Row, "id = ?", run2.ID).Error; err != nil {
		t.Fatalf("load run2: %v", err)
	}
	if run2Row.Status != StatusCancelled {
		t.Fatalf("expected run2 status=%s, got %s", StatusCancelled, run2Row.Status)
	}
	var doc2Item models.ConnectorItem
	if err := db.First(&doc2Item, "connector_id = ? AND external_id = ?", conn.ID, "doc-2").Error; err != nil {
		t.Fatalf("load doc-2 item: %v", err)
	}
	if doc2Item.Status != ItemActive {
		t.Fatalf("cancelled sync must NOT tombstone doc-2, got status=%s", doc2Item.Status)
	}
	var revAfterCancel models.AuthorizationRevision
	if err := db.First(&revAfterCancel, "tenant_id = ?", "t1").Error; err != nil || revAfterCancel.Revision <= revBeforeCancel.Revision {
		t.Fatalf("expected deferred BumpRevision on cancelled run with ACL change: before=%d after=%d err=%v", revBeforeCancel.Revision, revAfterCancel.Revision, err)
	}

	// Phase 3: Full sync with empty manifest tombstones all docs AND cleans document_source_acls!
	phase = 3
	cancelRunID = ""
	run3, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 3: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run3.ID}); err != nil {
		t.Fatalf("ProcessSync 3: %v", err)
	}
	var remainingSourceACLs int64
	db.Model(&models.DocumentSourceACL{}).Where("connector_id = ?", conn.ID).Count(&remainingSourceACLs)
	if remainingSourceACLs != 0 {
		t.Fatalf("expected tombstones to clean all document_source_acls rows, got %d remaining", remainingSourceACLs)
	}

	// 3. Stale worker returning a retryable error MUST NOT clobber a newer worker's lease (fenced by attempts).
	var fencedRunID string
	reclaimedLease := time.Now().UTC().Add(10 * time.Minute)
	fencedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate Worker B reclaiming the run (attempts incremented + future lease) while Worker A is mid-request.
		if fencedRunID != "" {
			_ = db.Model(&models.SyncRun{}).Where("id = ?", fencedRunID).
				Updates(map[string]any{"attempts": 99, "lease_until": &reclaimedLease}).Error
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer fencedServer.Close()
	fencedConn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name:   "Fenced Lease Conn",
		Type:   TypeHTTPManifest,
		Config: ConnectorConfig{ManifestURL: fencedServer.URL + "/manifest.json", ACLMode: ACLModeKnowledgeBase},
	})
	if err != nil {
		t.Fatalf("Create fencedConn: %v", err)
	}
	fencedRun, err := svc.Runs().TriggerSync(ctx, owner, fencedConn.ID)
	if err != nil {
		t.Fatalf("TriggerSync fencedRun: %v", err)
	}
	fencedRunID = fencedRun.ID
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: fencedConn.ID, SyncRunID: fencedRun.ID}); err == nil {
		t.Fatal("expected retryable 500 error from fencedServer")
	}
	var afterFenced models.SyncRun
	if err := db.First(&afterFenced, "id = ?", fencedRun.ID).Error; err != nil {
		t.Fatalf("reload fencedRun: %v", err)
	}
	if afterFenced.Attempts != 99 || afterFenced.LeaseUntil == nil || afterFenced.LeaseUntil.Before(time.Now().UTC().Add(5*time.Minute)) {
		t.Fatalf("stale worker clobbered newer worker lease: attempts=%d lease=%v", afterFenced.Attempts, afterFenced.LeaseUntil)
	}
}

func TestFetchSecurityNoEnvProxyMetadataAndReservedIPBlocks(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:8888")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:8888")
	fetcher := NewFetcher(FetchOptions{})
	if fetcher.Transport().Proxy != nil {
		t.Fatal("Fetcher transport must set Proxy: nil and never honor HTTP_PROXY/HTTPS_PROXY")
	}

	// Metadata / link-local ranges must ALWAYS be caught by egress.IsCloudMetadataIP.
	for _, raw := range []string{
		"169.254.169.254",
		"169.254.170.2",
		"169.254.0.1",
		"100.100.100.200",
		"fd00:ec2::254",
		"fe80::1",
		"::ffff:169.254.170.2",
	} {
		if !egress.IsCloudMetadataIP(netip.MustParseAddr(raw)) {
			t.Fatalf("expected %s to be blocked by egress.IsCloudMetadataIP", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "127.0.0.1", "10.0.0.1"} {
		if egress.IsCloudMetadataIP(netip.MustParseAddr(raw)) {
			t.Fatalf("did not expect %s to match egress.IsCloudMetadataIP", raw)
		}
	}

	// egress.IsPrivateOrLocalIP must cover loopback, CGNAT, 0.0.0.0/8, 240.0.0.0/4, full 169.254.0.0/16, fe80::/10, and IPv4-mapped IPv6.
	for _, raw := range []string{
		"127.0.0.1", "::1", "::ffff:127.0.0.1",
		"169.254.170.2", "fe80::1",
		"100.64.0.1", "100.127.255.254", "::ffff:100.64.0.1",
		"0.0.0.0", "0.1.2.3",
		"240.0.0.1", "255.255.255.255",
	} {
		if !egress.IsPrivateOrLocalIP(netip.MustParseAddr(raw)) {
			t.Fatalf("expected %s to be blocked by egress.IsPrivateOrLocalIP", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		if egress.IsPrivateOrLocalIP(netip.MustParseAddr(raw)) {
			t.Fatalf("expected public IP %s to be allowed by egress.IsPrivateOrLocalIP", raw)
		}
	}
}
