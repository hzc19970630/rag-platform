package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupD4TestEnv(t *testing.T) (*gorm.DB, *Service, *authz.Service) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{},
		&models.Department{}, &models.DepartmentMember{},
		&models.SCIMGroup{}, &models.SCIMGroupMember{},
		&models.AuthorizationRevision{}, &models.AuditLog{},
		&models.Document{}, &models.DocumentVersion{}, &models.DocumentSourceACL{},
		&models.PipelineRun{}, &models.StageRun{}, &models.OutboxEvent{},
		&models.KnowledgeProjectionState{}, &models.ProjectionChange{},
		&models.Tag{}, &models.DocumentTag{},
		&models.Connector{}, &models.ConnectorItem{}, &models.SyncRun{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	if err := db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS connector_items_connector_external ON connector_items (connector_id, external_id)").Error; err != nil {
		t.Fatalf("create unique index: %v", err)
	}
	now := time.Now().UTC()
	must := func(v any) {
		t.Helper()
		if err := db.Create(v).Error; err != nil {
			t.Fatalf("seed %T: %v", v, err)
		}
	}
	must(&models.Tenant{ID: "t1", Name: "Bank Org", Quota: "{}", RetrievalConfig: "{}", ChunkingConfig: "{}", CreatedAt: now, UpdatedAt: now})
	must(&models.User{ID: "u-owner", Email: "owner@bank.test", DisplayName: "Owner", CreatedAt: now, UpdatedAt: now})
	must(&models.User{ID: "u-risk", Email: "risk@bank.test", DisplayName: "Risk Analyst", CreatedAt: now, UpdatedAt: now})
	must(&models.User{ID: "u-audit", Email: "audit@bank.test", DisplayName: "Auditor", CreatedAt: now, UpdatedAt: now})
	must(&models.Membership{TenantID: "t1", UserID: "u-owner", Role: "owner", CreatedAt: now, UpdatedAt: now})
	must(&models.Membership{TenantID: "t1", UserID: "u-risk", Role: "member", CreatedAt: now, UpdatedAt: now})
	must(&models.Membership{TenantID: "t1", UserID: "u-audit", Role: "member", CreatedAt: now, UpdatedAt: now})
	must(&models.KnowledgeBase{ID: "kb1", TenantID: "t1", Name: "Enterprise KB", OwnerID: "u-owner", EmbeddingModel: "local", EmbeddingDimension: 3, ACLVersion: 1, CreatedAt: now, UpdatedAt: now})
	must(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb1", UserID: "u-owner", Role: "owner", CreatedAt: now, UpdatedAt: now})
	must(&models.Folder{ID: "fld-oa", TenantID: "t1", KnowledgeBaseID: "kb1", Name: "OA Sync", Path: "/fld-oa/", Depth: 1, CreatedAt: now, UpdatedAt: now})
	must(&models.Department{ID: "dept-risk", TenantID: "t1", Name: "Risk Dept", Path: "/dept-risk/", Depth: 1, ExternalGroupKey: "oa:risk-dept", Source: "manual", CreatedAt: now, UpdatedAt: now})
	must(&models.DepartmentMember{TenantID: "t1", DepartmentID: "dept-risk", UserID: "u-risk", Source: "manual", CreatedAt: now})
	must(&models.SCIMGroup{ID: "scg-audit", TenantID: "t1", ExternalID: "ext-audit-grp", DisplayName: "Audit Committee", CreatedAt: now, UpdatedAt: now})
	must(&models.SCIMGroupMember{TenantID: "t1", GroupID: "scg-audit", UserID: "u-audit", CreatedAt: now})

	authorizer, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz.NewService: %v", err)
	}
	cipher, err := secrets.NewCipher("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}
	ingestSvc := ingestion.NewService(db, authorizer, &dsObjects{data: map[string][]byte{}}, nil, 10<<20, 30, ingestion.Quota{})
	svc := NewService(db, authorizer, cipher, ingestSvc, FetchOptions{
		AllowPrivateNetworks:     true,
		Timeout:                  5 * time.Second,
		MaxManifestBytes:         1024 * 1024,
		MaxFileBytes:             1024 * 1024,
		DefaultRequestsPerSecond: 50,
	}, 100)
	return db, svc, authorizer
}

func TestExternalHTTPPluginLoadTestSyncAndACLReconciliation(t *testing.T) {
	ctx := context.Background()
	db, svc, _ := setupD4TestEnv(t)

	// Mutable remote plugin fixture supporting v1/test, v1/manifest, v1/fetch.
	aclPhase := 1
	fetchCalls := 0
	pluginServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plugin-Auth") != "secret-plugin-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/test":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "message": "plugin healthy", "sampleCount": 2})
		case "/v1/manifest":
			w.Header().Set("Content-Type", "application/json")
			doc1ACL := &SourceACL{Departments: []string{"oa:risk-dept"}}
			if aclPhase == 2 {
				// Phase 2: file version unchanged, ACL revoked from dept-risk and moved to Audit Committee.
				doc1ACL = &SourceACL{Groups: []string{"Audit Committee"}}
			}
			_ = json.NewEncoder(w).Encode(Manifest{
				Items: []ManifestItem{
					{ExternalID: "oa-1", Path: "/policies/risk.md", Version: "v1", ACL: doc1ACL},
					{ExternalID: "oa-2", Path: "/policies/secret.md", Version: "v1", ACL: &SourceACL{Groups: []string{"unmapped-group"}}},
				},
			})
		case "/v1/fetch":
			fetchCalls++
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write([]byte("# Risk Policy\nConfidential internal control guidance."))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pluginServer.Close()

	// Write plugin manifest into temp dir and load via LoadExternalPlugins.
	pluginType := "mock_oa_plugin"
	defer UnregisterConnectorType(pluginType)
	dir := t.TempDir()
	manifestJSON, _ := json.Marshal(PluginManifest{
		SchemaVersion:            pluginSchemaVersionV1,
		Type:                     pluginType,
		DisplayName:              "Mock OA Plugin",
		Description:              "Test external HTTP connector plugin",
		Endpoint:                 pluginServer.URL,
		AuthHeader:               "X-Plugin-Auth",
		AuthSecretEnv:            "CONNECTOR_PLUGIN_SECRET_MOCK",
		SupportedCredentialTypes: []string{CredNone, CredBearer},
		SupportsSourceACL:        true,
		TimeoutSeconds:           10,
	})
	if err := os.WriteFile(filepath.Join(dir, "mock-oa.json"), manifestJSON, 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	loaded, err := LoadExternalPlugins(PluginLoadOptions{
		PluginDir: dir,
		LookupEnv: func(k string) (string, bool) {
			if k == "CONNECTOR_PLUGIN_SECRET_MOCK" {
				return "secret-plugin-tok", true
			}
			return "", false
		},
	})
	if err != nil || len(loaded) != 1 || loaded[0].Type != pluginType {
		t.Fatalf("LoadExternalPlugins = (%+v, %v)", loaded, err)
	}

	// Verify discovery list includes built-ins + external plugin.
	types := svc.Connectors().ListTypes()
	foundPlugin := false
	for _, desc := range types {
		if desc.Type == pluginType && !desc.Builtin && desc.SupportsSourceACL {
			foundPlugin = true
		}
	}
	if !foundPlugin {
		t.Fatalf("expected external plugin in ListTypes(): %+v", types)
	}

	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	autoMatch := true
	conn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name: "OA Plugin Feed",
		Type: pluginType,
		Config: ConnectorConfig{
			ACLMode:        ACLModeSourceItemACL,
			TargetFolderID: "fld-oa",
			ACLMapping: &ACLMappingConfig{
				AutoMatchExternalKeys: &autoMatch,
			},
			PluginConfig: map[string]any{"channel": "risk"},
		},
	})
	if err != nil {
		t.Fatalf("Create external plugin connector: %v", err)
	}
	testRes, err := svc.Connectors().Test(ctx, owner, conn.ID)
	if err != nil || !testRes.OK || testRes.SampleCount != 2 {
		t.Fatalf("Test external plugin = (%+v, %v)", testRes, err)
	}

	// Sync 1: downloads 2 files, creates source ACL for oa-1 (dept-risk) and fail-closed empty ACL for oa-2.
	run1, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 1: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run1.ID}); err != nil {
		t.Fatalf("ProcessSync 1: %v", err)
	}
	if fetchCalls != 2 {
		t.Fatalf("expected 2 fetch calls on initial sync, got %d", fetchCalls)
	}
	doc1ID := stableDocumentID(conn.ID, "oa-1")
	doc2ID := stableDocumentID(conn.ID, "oa-2")

	var doc1, doc2 models.Document
	_ = db.First(&doc1, "id = ?", doc1ID).Error
	_ = db.First(&doc2, "id = ?", doc2ID).Error
	if !doc1.SourceACLEnforced || !doc2.SourceACLEnforced {
		t.Fatalf("expected source_acl_enforced=true on both docs, got doc1=%t doc2=%t", doc1.SourceACLEnforced, doc2.SourceACLEnforced)
	}
	var doc1ACLs, doc2ACLs []models.DocumentSourceACL
	_ = db.Where("document_id = ?", doc1ID).Find(&doc1ACLs).Error
	_ = db.Where("document_id = ?", doc2ID).Find(&doc2ACLs).Error
	if len(doc1ACLs) != 1 || doc1ACLs[0].PrincipalType != "department" || doc1ACLs[0].PrincipalID != "dept-risk" {
		t.Fatalf("unexpected doc1 ACLs: %+v", doc1ACLs)
	}
	if len(doc2ACLs) != 0 {
		t.Fatalf("expected fail-closed 0 ACLs for unmapped doc2, got %+v", doc2ACLs)
	}

	// Permissions view reports enforced count, unmapped count, and unmapped key.
	permView, err := svc.Connectors().Permissions(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("Permissions: %v", err)
	}
	if permView.ACLMode != ACLModeSourceItemACL || permView.ItemACLSummary == nil ||
		permView.ItemACLSummary.EnforcedDocuments != 2 || permView.ItemACLSummary.UnmappedDocuments != 1 {
		t.Fatalf("unexpected PermissionMappingView: %+v", permView)
	}
	if len(permView.UnmappedKeys) != 1 || permView.UnmappedKeys[0] != "unmapped-group" {
		t.Fatalf("expected unmapped-group in UnmappedKeys, got %+v", permView.UnmappedKeys)
	}

	// Sync 2: file version unchanged, only doc1 ACL changed -> ZERO file fetches!
	aclPhase = 2
	run2, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 2: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run2.ID}); err != nil {
		t.Fatalf("ProcessSync 2: %v", err)
	}
	if fetchCalls != 2 {
		t.Fatalf("ACL-only change must NOT re-download files: fetchCalls=%d", fetchCalls)
	}
	doc1ACLs = nil
	_ = db.Where("document_id = ?", doc1ID).Find(&doc1ACLs).Error
	if len(doc1ACLs) != 1 || doc1ACLs[0].PrincipalType != "group" || doc1ACLs[0].PrincipalID != "scg-audit" {
		t.Fatalf("expected doc1 ACL rotated to scg-audit, got %+v", doc1ACLs)
	}
}

func TestExternalGroupMappingPreservesManualFolderACLsAndCleansOnDelete(t *testing.T) {
	ctx := context.Background()
	db, svc, _ := setupD4TestEnv(t)

	// Seed a manual admin grant on fld-oa that connector sync must NEVER delete.
	now := time.Now().UTC()
	if err := db.Create(&models.FolderACLEntry{
		TenantID: "t1", KnowledgeBaseID: "kb1", FolderID: "fld-oa",
		PrincipalType: models.FolderACLPrincipalUser, PrincipalID: "u-audit", UserID: "u-audit",
		Role: "viewer", SourceConnectorID: "", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed manual folder acl: %v", err)
	}

	manifestServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(Manifest{
				DefaultACL: &SourceACL{Departments: []string{"oa:risk-dept"}},
				Items:      []ManifestItem{{ExternalID: "m1", URL: "/doc.txt", Path: "doc.txt", Version: "1"}},
			})
		case "/doc.txt":
			_, _ = w.Write([]byte("hello synced folder"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer manifestServer.Close()

	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	// Missing targetFolderId must be rejected for external_group_mapping.
	if _, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name:   "Bad Folder Mapping",
		Type:   TypeHTTPManifest,
		Config: ConnectorConfig{ManifestURL: manifestServer.URL + "/manifest.json", ACLMode: ACLModeExternalGroupMapping},
	}); err == nil {
		t.Fatal("expected error when targetFolderId is empty in external_group_mapping mode")
	}

	conn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name: "Folder Mapped Feed",
		Type: TypeHTTPManifest,
		Config: ConnectorConfig{
			ManifestURL:    manifestServer.URL + "/manifest.json",
			ACLMode:        ACLModeExternalGroupMapping,
			TargetFolderID: "fld-oa",
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	run, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run.ID}); err != nil {
		t.Fatalf("ProcessSync: %v", err)
	}

	// Both manual grant (u-audit) and connector-managed grant (dept-risk) exist.
	var entries []models.FolderACLEntry
	_ = db.Where("folder_id = ?", "fld-oa").Order("principal_type, principal_id").Find(&entries).Error
	if len(entries) != 2 {
		t.Fatalf("expected 2 folder acl entries, got %+v", entries)
	}

	permView, err := svc.Connectors().Permissions(ctx, owner, conn.ID)
	if err != nil || len(permView.ManagedFolderGrants) != 1 || permView.ManagedFolderGrants[0].PrincipalID != "dept-risk" {
		t.Fatalf("unexpected managed folder grants: %+v, err=%v", permView, err)
	}

	// Deleting connector revokes ONLY its managed grant, keeping manual u-audit grant intact.
	if err := svc.Connectors().Delete(ctx, owner, conn.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	entries = nil
	_ = db.Where("folder_id = ?", "fld-oa").Find(&entries).Error
	if len(entries) != 1 || entries[0].PrincipalID != "u-audit" || entries[0].SourceConnectorID != "" {
		t.Fatalf("manual grant must survive connector delete; got %+v", entries)
	}
}

func TestPluginLoaderRejectsBuiltinShadowAndMissingSecretEnv(t *testing.T) {
	if _, err := LoadExternalPlugins(PluginLoadOptions{
		PluginsJSON: `[{"schemaVersion":"connector-plugin/v1","type":"s3","endpoint":"https://plugin.local"}]`,
	}); err == nil || !strings.Contains(err.Error(), "shadow") {
		t.Fatalf("expected builtin shadow error, got %v", err)
	}
	if _, err := LoadExternalPlugins(PluginLoadOptions{
		PluginsJSON: `[{"schemaVersion":"connector-plugin/v1","type":"custom_ext","endpoint":"https://plugin.local","authSecretEnv":"CONNECTOR_PLUGIN_SECRET_MISSING"}]`,
		LookupEnv:   func(string) (string, bool) { return "", false },
	}); err == nil || !strings.Contains(err.Error(), "CONNECTOR_PLUGIN_SECRET_MISSING") {
		t.Fatalf("expected missing secret env error, got %v", err)
	}
}

func TestPathACLRuleMatchingForS3AndDMSFieldExtraction(t *testing.T) {
	db, _, _ := setupD4TestEnv(t)
	res, err := loadTenantPrincipalResolver(context.Background(), db, "t1")
	if err != nil {
		t.Fatalf("loadTenantPrincipalResolver: %v", err)
	}
	auto := true
	cfg, err := normalizeACLMapping(ACLModeSourceItemACL, "", &ACLMappingConfig{
		AutoMatchExternalKeys: &auto,
		PathRules: []PathACLRule{
			{PathPrefix: "risk/", ExternalKeys: []string{"oa:risk-dept"}},
		},
	})
	if err != nil {
		t.Fatalf("normalizeACLMapping: %v", err)
	}
	byKey, wildcard := indexRulesByKey(cfg)
	grants, _, unmapped := res.resolveItemGrants(cfg, ManifestItem{ExternalID: "risk/report.pdf", Path: "risk/report.pdf"}, nil, byKey, wildcard)
	if len(unmapped) != 0 || len(grants) != 1 || grants[0].PrincipalID != "dept-risk" {
		t.Fatalf("expected path rule grant dept-risk, got grants=%+v unmapped=%v", grants, unmapped)
	}
	// Non-matching path resolves to fail-closed empty grants.
	emptyGrants, _, _ := res.resolveItemGrants(cfg, ManifestItem{ExternalID: "other/secret.pdf", Path: "other/secret.pdf"}, nil, byKey, wildcard)
	if len(emptyGrants) != 0 {
		t.Fatalf("expected empty fail-closed grants, got %+v", emptyGrants)
	}

	// DMS JSON ACL extraction supports arrays and CSV strings.
	extracted := extractSourceACLFromMap(map[string]any{
		"acl": map[string]any{
			"groups":      "Audit Committee, sec-team",
			"departments": []any{"oa:risk-dept"},
		},
	}, "acl.groups", "acl.departments", "acl.users", "acl.principals")
	if extracted == nil || len(extracted.Groups) != 2 || len(extracted.Departments) != 1 {
		t.Fatalf("unexpected DMS extracted ACL: %+v", extracted)
	}
}

func TestHTTPPluginConnectorDedicatedClientIsolationAndTimeout(t *testing.T) {
	ctx := context.Background()
	slowPlugin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		switch r.URL.Path {
		case "/v1/test":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "message": "ok", "sampleCount": 1})
		case "/v1/manifest":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(Manifest{
				Items: []ManifestItem{{ExternalID: "p-1", Path: "a.md", Version: "1"}},
			})
		case "/v1/fetch":
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write([]byte("# plugin doc"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer slowPlugin.Close()

	// Untrusted tenant Fetcher blocks private IPs AND has a shorter 50ms timeout.
	strictShortFetcher := NewFetcher(FetchOptions{
		AllowPrivateNetworks:     false,
		Timeout:                  50 * time.Millisecond,
		MaxManifestBytes:         1 << 20,
		MaxFileBytes:             1 << 20,
		DefaultRequestsPerSecond: 50,
	})

	// Tenant HTTP manifest pointing at loopback is STILL blocked (non-retryable).
	manifestURL, err := ParseManifestURL(slowPlugin.URL + "/v1/manifest")
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	if _, _, err := strictShortFetcher.FetchManifest(ctx, "tenant-conn", manifestURL, nil, 50); err == nil {
		t.Fatal("expected strict Fetcher to block loopback tenant connector")
	} else if IsRetryable(err) {
		t.Fatalf("SSRF private-network rejection must not be retryable: %v", err)
	}

	// Operator-configured plugin on loopback with TimeoutSeconds=5 succeeds on its dedicated client.
	const pluginType = "isolated_slow_plugin"
	defer UnregisterConnectorType(pluginType)
	manifestJSON, _ := json.Marshal(PluginManifest{
		SchemaVersion:  pluginSchemaVersionV1,
		Type:           pluginType,
		DisplayName:    "Isolated Slow Plugin",
		Endpoint:       slowPlugin.URL,
		TimeoutSeconds: 5,
	})
	if _, err := LoadExternalPlugins(PluginLoadOptions{PluginsJSON: string(manifestJSON)}); err != nil {
		t.Fatalf("load plugin: %v", err)
	}
	conn, ok := ConnectorFor(pluginType)
	if !ok {
		t.Fatal("plugin connector not registered")
	}
	cfg, err := conn.NormalizeConfig(ConnectorConfig{MaxItemsPerRun: 10}, 100)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	testRes, err := conn.TestConnection(ctx, strictShortFetcher, "plug-conn", cfg, nil)
	if err != nil || !testRes.OK {
		t.Fatalf("plugin TestConnection failed under strict/short tenant Fetcher: res=%+v err=%v", testRes, err)
	}
	manifest, _, err := conn.FetchManifest(ctx, strictShortFetcher, "plug-conn", cfg, nil)
	if err != nil || len(manifest.Items) != 1 {
		t.Fatalf("plugin FetchManifest failed: manifest=%+v err=%v", manifest, err)
	}
	file, err := conn.FetchFile(ctx, strictShortFetcher, "plug-conn", cfg, manifest.Items[0], nil)
	if err != nil || string(file.Content) != "# plugin doc" {
		t.Fatalf("plugin FetchFile failed: file=%+v err=%v", file, err)
	}
}

func TestSCIMGroupNameLookupDeterministicAndWorkerBumpsKBACLVersionAndFencesProgress(t *testing.T) {
	ctx := context.Background()
	db, svc, _ := setupD4TestEnv(t)
	now := time.Now().UTC()

	// Insert duplicate-named SCIM groups with higher ID first to verify Order("id ASC").
	for _, g := range []models.SCIMGroup{
		{ID: "scg-z-dup", TenantID: "t1", ExternalID: "ext-z", DisplayName: "Finance Team", CreatedAt: now, UpdatedAt: now},
		{ID: "scg-a-dup", TenantID: "t1", ExternalID: "ext-a", DisplayName: "Finance Team", CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&g).Error; err != nil {
			t.Fatalf("seed scim group %s: %v", g.ID, err)
		}
	}
	resolver, err := loadTenantPrincipalResolver(ctx, db, "t1")
	if err != nil {
		t.Fatalf("loadTenantPrincipalResolver: %v", err)
	}
	if got := resolver.groupByName["finance team"]; got != "scg-a-dup" {
		t.Fatalf("groupByName[finance team] = %q, want deterministic lowest id scg-a-dup", got)
	}

	// Worker ACL change must bump knowledge_bases.acl_version.
	manifestServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(Manifest{
				Items: []ManifestItem{
					{ExternalID: "acl-doc-1", URL: "/a.md", Path: "a.md", Version: "v1", ACL: &SourceACL{Departments: []string{"oa:risk-dept"}}},
				},
			})
		default:
			_, _ = w.Write([]byte("# ACL doc"))
		}
	}))
	defer manifestServer.Close()

	var kbBefore models.KnowledgeBase
	if err := db.First(&kbBefore, "id = ?", "kb1").Error; err != nil {
		t.Fatalf("load kb before: %v", err)
	}
	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	conn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name: "ACL Version Bump Conn",
		Type: TypeHTTPManifest,
		Config: ConnectorConfig{
			ManifestURL: manifestServer.URL + "/manifest.json",
			ACLMode:     ACLModeSourceItemACL,
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	run, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run.ID}); err != nil {
		t.Fatalf("ProcessSync: %v", err)
	}
	var kbAfter models.KnowledgeBase
	if err := db.First(&kbAfter, "id = ?", "kb1").Error; err != nil {
		t.Fatalf("load kb after: %v", err)
	}
	if kbAfter.ACLVersion <= kbBefore.ACLVersion {
		t.Fatalf("expected knowledge_bases.acl_version bump after ACL sync: before=%d after=%d", kbBefore.ACLVersion, kbAfter.ACLVersion)
	}

	// saveProgressTx must fence by status=RUNNING and attempts so a stale worker cannot overwrite a reclaimed run.
	staleRun := models.SyncRun{
		ID: "run-fence-prog", TenantID: "t1", ConnectorID: conn.ID, KnowledgeBaseID: "kb1",
		Mode: ModeManual, Status: StatusRunning, Attempts: 2, Cursor: `{"position":5}`, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&staleRun).Error; err != nil {
		t.Fatalf("seed fenced run: %v", err)
	}
	err = svc.worker.saveProgressTx(db, "t1", staleRun.ID, 1, cursorState{Position: 1}, syncCounters{created: 1}, "stale")
	if !errors.Is(err, errSyncLeaseLost) {
		t.Fatalf("stale saveProgressTx err = %v, want errSyncLeaseLost", err)
	}
	var reloaded models.SyncRun
	if err := db.First(&reloaded, "id = ?", staleRun.ID).Error; err != nil {
		t.Fatalf("reload fenced run: %v", err)
	}
	if reloaded.Cursor != `{"position":5}` || reloaded.ItemsCreated != 0 {
		t.Fatalf("stale saveProgressTx overwrote newer attempt state: %+v", reloaded)
	}
}

func TestConnectorPluginV2PaginationDeletedIDsHMACAndSchema(t *testing.T) {
	ctx := context.Background()
	db, svc, _ := setupD4TestEnv(t)

	const signingSecret = "super-hmac-secret-2026"
	var phase atomic.Int32
	phase.Store(1)
	var verifiedCalls atomic.Int32
	var receivedSince string

	pluginServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		ts := r.Header.Get(pluginSignatureTimestampHeader)
		sig := r.Header.Get(pluginSignatureHeader)
		if !VerifyPluginSignature(signingSecret, ts, r.Method, r.URL.Path, body, sig) {
			http.Error(w, "invalid hmac signature", http.StatusUnauthorized)
			return
		}
		verifiedCalls.Add(1)

		switch r.URL.Path {
		case "/v2/schema":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type":     "object",
				"required": []string{"spaceId"},
				"properties": map[string]any{
					"spaceId": map[string]any{"type": "string"},
				},
			})
		case "/v2/test":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "message": "v2 plugin ok", "sampleCount": 3})
		case "/v2/manifest":
			var req pluginV2ManifestRequest
			_ = json.Unmarshal(body, &req)
			if req.Since != "" {
				receivedSince = req.Since
			}
			w.Header().Set("Content-Type", "application/json")
			if phase.Load() == 1 {
				switch req.Cursor {
				case "":
					_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
						Items: []ManifestItem{
							{ExternalID: "v2-doc-1", Path: "policies/a.md", Version: "1", ACL: &SourceACL{Departments: []string{"oa:risk-dept"}}},
							{ExternalID: "v2-doc-2", Path: "policies/b.md", Version: "1", ACL: &SourceACL{Departments: []string{"oa:risk-dept"}}},
						},
						HasMore:    true,
						NextCursor: "page-2",
					})
				case "page-2":
					_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
						Items: []ManifestItem{
							{ExternalID: "v2-doc-3", Path: "policies/c.md", Version: "1", ACL: &SourceACL{Groups: []string{"Audit Committee"}}},
						},
						HasMore:    false,
						NextCursor: "",
					})
				default:
					http.Error(w, "unknown cursor", http.StatusBadRequest)
				}
				return
			}
			// Phase 2: v2-doc-2 deleted via deletedExternalIds, v2-doc-1 and v2-doc-3 remain.
			_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
				Items: []ManifestItem{
					{ExternalID: "v2-doc-1", Path: "policies/a.md", Version: "1", ACL: &SourceACL{Departments: []string{"oa:risk-dept"}}},
					{ExternalID: "v2-doc-3", Path: "policies/c.md", Version: "1", ACL: &SourceACL{Groups: []string{"Audit Committee"}}},
				},
				DeletedExternalIDs: []string{"v2-doc-2"},
				HasMore:            false,
				NextCursor:         "delta-token-2",
			})
		case "/v2/fetch":
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write([]byte("# V2 Document\nSigned payload content."))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pluginServer.Close()

	const pluginType = "feishu_v2_mock"
	defer UnregisterConnectorType(pluginType)
	manifestJSON, _ := json.Marshal(PluginManifest{
		SchemaVersion:     pluginSchemaVersionV2,
		Type:              pluginType,
		DisplayName:       "Feishu V2 Mock",
		Endpoint:          pluginServer.URL,
		SigningSecretEnv:  "CONNECTOR_PLUGIN_SECRET_V2_HMAC",
		PageSize:          2,
		MaxPages:          10,
		SchemaEndpoint:    "/v2/schema",
		SupportsSourceACL: true,
		TimeoutSeconds:    10,
	})
	loaded, err := LoadExternalPlugins(PluginLoadOptions{
		PluginsJSON: string(manifestJSON),
		LookupEnv: func(k string) (string, bool) {
			if k == "CONNECTOR_PLUGIN_SECRET_V2_HMAC" {
				return signingSecret, true
			}
			return "", false
		},
	})
	if err != nil || len(loaded) != 1 {
		t.Fatalf("LoadExternalPlugins v2 = (%+v, %v)", loaded, err)
	}

	// Verify FetchSchema(ctx) with signed GET request.
	rawConn, ok := ConnectorFor(pluginType)
	if !ok {
		t.Fatal("v2 plugin not registered")
	}
	httpPlugin := rawConn.(*HTTPPluginConnector)
	schema, err := httpPlugin.FetchSchema(ctx)
	if err != nil || schema["type"] != "object" {
		t.Fatalf("FetchSchema = (%+v, %v)", schema, err)
	}

	// Verify direct FetchManifest with since & multi-page accumulation.
	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	conn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name: "Feishu V2 Feed",
		Type: pluginType,
		Config: ConnectorConfig{
			ACLMode: ACLModeSourceItemACL,
			PluginConfig: map[string]any{
				"spaceId": "spc-001",
				"since":   "2026-01-01T00:00:00Z",
			},
		},
	})
	if err != nil {
		t.Fatalf("Create v2 connector: %v", err)
	}
	testRes, err := svc.Connectors().Test(ctx, owner, conn.ID)
	if err != nil || !testRes.OK || testRes.SampleCount != 3 {
		t.Fatalf("Test v2 plugin = (%+v, %v)", testRes, err)
	}

	// Sync 1: fetches 2 pages (3 items total).
	run1, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 1: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run1.ID}); err != nil {
		t.Fatalf("ProcessSync 1: %v", err)
	}
	if receivedSince != "2026-01-01T00:00:00Z" {
		t.Fatalf("expected since forwarded to /v2/manifest, got %q", receivedSince)
	}
	var activeCount int64
	_ = db.Model(&models.ConnectorItem{}).Where("connector_id = ? AND status = ?", conn.ID, ItemActive).Count(&activeCount).Error
	if activeCount != 3 {
		t.Fatalf("expected 3 active items after paginated v2 sync, got %d", activeCount)
	}

	// Phase 2: direct FetchManifest reports deletedExternalIds + nextCursor, and ProcessSync tombstones v2-doc-2.
	phase.Store(2)
	manifest2, _, err := httpPlugin.FetchManifest(ctx, svc.fetcher, conn.ID, conn.Config, nil)
	if err != nil {
		t.Fatalf("FetchManifest phase 2: %v", err)
	}
	if manifest2.Truncated || manifest2.NextCursor != "delta-token-2" || len(manifest2.DeletedExternalIDs) != 1 || manifest2.DeletedExternalIDs[0] != "v2-doc-2" {
		t.Fatalf("unexpected phase 2 manifest: %+v", manifest2)
	}

	run2, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 2: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run2.ID}); err != nil {
		t.Fatalf("ProcessSync 2: %v", err)
	}
	var item2 models.ConnectorItem
	if err := db.Where("connector_id = ? AND external_id = ?", conn.ID, "v2-doc-2").First(&item2).Error; err != nil {
		t.Fatalf("load item2: %v", err)
	}
	if item2.Status != ItemTombstoned {
		t.Fatalf("expected v2-doc-2 tombstoned, got status=%q", item2.Status)
	}
	if verifiedCalls.Load() < 7 {
		t.Fatalf("expected all plugin requests HMAC-verified, got %d", verifiedCalls.Load())
	}

	// Verify constant-time signature rejection on tampered body or secret, plus
	// exact canonical vector matching Python reference plugins (common.py).
	ts := "1735571846"
	sig := SignPluginRequest("secret-key", ts, http.MethodPost, "/v2/manifest", []byte(`{"connectorId":"c1"}`))
	const expectedCanonicalSig = "sha256=bc17cf7267ee2efca72197c805bf920ba9358e2b8769ea630bc58861c2919569"
	if sig != expectedCanonicalSig {
		t.Fatalf("canonical HMAC signature mismatch: got %q want %q", sig, expectedCanonicalSig)
	}
	if !VerifyPluginSignature("secret-key", ts, http.MethodPost, "/v2/manifest", []byte(`{"connectorId":"c1"}`), sig) {
		t.Fatal("valid signature failed verification")
	}
	if VerifyPluginSignature("secret-key", ts, http.MethodPost, "/v2/manifest", []byte(`{"connectorId":"c2"}`), sig) {
		t.Fatal("tampered body unexpectedly passed verification")
	}
	if VerifyPluginSignature("wrong-secret", ts, http.MethodPost, "/v2/manifest", []byte(`{"connectorId":"c1"}`), sig) {
		t.Fatal("wrong secret unexpectedly passed verification")
	}
}

func TestConnectorPluginV2TruncationSkipsTombstones(t *testing.T) {
	ctx := context.Background()
	db, svc, _ := setupD4TestEnv(t)

	var truncateMode atomic.Bool
	pluginServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/manifest":
			var req pluginV2ManifestRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if !truncateMode.Load() {
				// Full snapshot with 2 items on 1 page.
				_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
					Items: []ManifestItem{
						{ExternalID: "keep-1", Path: "a.md", Version: "1"},
						{ExternalID: "keep-2", Path: "b.md", Version: "1"},
					},
					HasMore: false,
				})
				return
			}
			// Truncated scenario: page 1 returns only keep-1 with hasMore=true and nextCursor="p2".
			// Because manifest.MaxPages=1, plugin stops early and sets Truncated=true!
			_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
				Items:      []ManifestItem{{ExternalID: "keep-1", Path: "a.md", Version: "1"}},
				HasMore:    true,
				NextCursor: "p2",
			})
		case "/v2/fetch":
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write([]byte("# Doc Content"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pluginServer.Close()

	const pluginType = "v2_truncate_safe"
	defer UnregisterConnectorType(pluginType)
	manifestJSON, _ := json.Marshal(PluginManifest{
		SchemaVersion: pluginSchemaVersionV2,
		Type:          pluginType,
		DisplayName:   "V2 Truncate Safe",
		Endpoint:      pluginServer.URL,
		PageSize:      1,
		MaxPages:      1,
	})
	if _, err := LoadExternalPlugins(PluginLoadOptions{PluginsJSON: string(manifestJSON)}); err != nil {
		t.Fatalf("LoadExternalPlugins: %v", err)
	}

	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	conn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name:   "Truncate Safe Feed",
		Type:   pluginType,
		Config: ConnectorConfig{MaxItemsPerRun: 50},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Sync 1: ingests keep-1 and keep-2.
	run1, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 1: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run1.ID}); err != nil {
		t.Fatalf("ProcessSync 1: %v", err)
	}

	// Sync 2: maxPages=1 stops early with hasMore=true -> manifest.Truncated=true & NextCursor="p2".
	truncateMode.Store(true)
	rawConn, _ := ConnectorFor(pluginType)
	manifest, _, err := rawConn.FetchManifest(ctx, svc.fetcher, conn.ID, ConnectorConfig{MaxItemsPerRun: 50}, nil)
	if err != nil {
		t.Fatalf("FetchManifest truncated: %v", err)
	}
	if !manifest.Truncated || manifest.NextCursor != "p2" {
		t.Fatalf("expected Truncated=true NextCursor=p2, got %+v", manifest)
	}

	run2, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 2: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run2.ID}); err != nil {
		t.Fatalf("ProcessSync 2: %v", err)
	}

	// keep-2 MUST remain ACTIVE because tombstone reconciliation was skipped!
	var keep2 models.ConnectorItem
	if err := db.Where("connector_id = ? AND external_id = ?", conn.ID, "keep-2").First(&keep2).Error; err != nil {
		t.Fatalf("load keep-2: %v", err)
	}
	if keep2.Status != ItemActive {
		t.Fatalf("truncated v2 manifest accidentally tombstoned keep-2: status=%q", keep2.Status)
	}
}

func TestConnectorPluginV2RequireTLSAndCircuitBreaker(t *testing.T) {
	ctx := context.Background()

	// 1. RequireTLS rejects http:// at load time.
	if _, err := LoadExternalPlugins(PluginLoadOptions{
		PluginsJSON: `[{"schemaVersion":"connector-plugin/v2","type":"tls_only_bad","endpoint":"http://plugin.internal:9101","requireTls":true}]`,
	}); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("expected RequireTLS load-time rejection of http://, got %v", err)
	}

	// 2. RequireTLS also rejects http:// at call time (defense-in-depth).
	directConn := &HTTPPluginConnector{
		schemaVersion: pluginSchemaVersionV2,
		descriptor:    ConnectorDescriptor{Type: "tls_direct"},
		endpointStr:   "http://127.0.0.1:1",
		requireTLS:    true,
		timeout:       2 * time.Second,
	}
	if _, _, err := directConn.FetchManifest(ctx, nil, "c1", ConnectorConfig{MaxItemsPerRun: 10}, nil); err == nil || !errors.Is(err, errSecurityRejected) {
		t.Fatalf("expected errSecurityRejected at call time for http:// with requireTls, got %v", err)
	}

	// 3. RequireTLS succeeds over real HTTPS (httptest.NewTLSServer).
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
			Items: []ManifestItem{{ExternalID: "tls-1", Path: "secure.md", Version: "1"}},
		})
	}))
	defer tlsServer.Close()

	const tlsType = "tls_verified_v2"
	defer UnregisterConnectorType(tlsType)
	tlsManifestJSON, _ := json.Marshal(PluginManifest{
		SchemaVersion: pluginSchemaVersionV2,
		Type:          tlsType,
		DisplayName:   "TLS Verified V2",
		Endpoint:      tlsServer.URL,
		RequireTLS:    true,
	})
	if _, err := LoadExternalPlugins(PluginLoadOptions{PluginsJSON: string(tlsManifestJSON)}); err != nil {
		t.Fatalf("LoadExternalPlugins TLS: %v", err)
	}
	tlsConnRaw, _ := ConnectorFor(tlsType)
	tlsConn := tlsConnRaw.(*HTTPPluginConnector)
	tlsConn.client = tlsServer.Client()
	tlsManifest, _, err := tlsConn.FetchManifest(ctx, nil, "c-tls", ConnectorConfig{MaxItemsPerRun: 10}, nil)
	if err != nil || len(tlsManifest.Items) != 1 || tlsManifest.Items[0].ExternalID != "tls-1" {
		t.Fatalf("TLS FetchManifest failed: manifest=%+v err=%v", tlsManifest, err)
	}

	// 4. Per-plugin resilience.Guard circuit breaker trips on plugin 5xx.
	var hits atomic.Int32
	failingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "plugin crashed", http.StatusInternalServerError)
	}))
	defer failingServer.Close()

	const cbType = "cb_plugin_v2"
	defer UnregisterConnectorType(cbType)
	cbManifestJSON, _ := json.Marshal(PluginManifest{
		SchemaVersion:  pluginSchemaVersionV2,
		Type:           cbType,
		DisplayName:    "Circuit Breaker Plugin",
		Endpoint:       failingServer.URL,
		TimeoutSeconds: 5,
	})
	if _, err := LoadExternalPlugins(PluginLoadOptions{PluginsJSON: string(cbManifestJSON)}); err != nil {
		t.Fatalf("LoadExternalPlugins CB: %v", err)
	}
	cbRaw, _ := ConnectorFor(cbType)
	cbConn := cbRaw.(*HTTPPluginConnector)
	cbConn.SetGuard(resilience.New(resilience.Config{
		FailureThreshold: 2,
		Cooldown:         time.Minute,
		MaxAttempts:      1,
		BaseBackoff:      time.Millisecond,
	}))

	// Two failing FetchManifest calls reach FailureThreshold=2 and open the circuit breaker.
	for i := 0; i < 2; i++ {
		_, _, err = cbConn.FetchManifest(ctx, nil, "c-cb", ConnectorConfig{MaxItemsPerRun: 10}, nil)
		if err == nil || !IsRetryable(err) {
			t.Fatalf("call %d expected retryable 500 error, got %v", i+1, err)
		}
	}
	hitsAfterTrip := hits.Load()
	if hitsAfterTrip != 2 {
		t.Fatalf("expected exactly 2 server hits before circuit opened, got %d", hitsAfterTrip)
	}

	// Subsequent call must short-circuit immediately with ErrCircuitOpen and 0 additional HTTP hits!
	_, _, err2 := cbConn.FetchManifest(ctx, nil, "c-cb", ConnectorConfig{MaxItemsPerRun: 10}, nil)
	if !errors.Is(err2, resilience.ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen on subsequent call, got %v", err2)
	}
	if !IsRetryable(err2) {
		t.Fatalf("circuit open error should be retryable for worker scheduling, got %v", err2)
	}
	if hits.Load() != hitsAfterTrip {
		t.Fatalf("open circuit breaker must not send requests: before=%d after=%d", hitsAfterTrip, hits.Load())
	}
}

func TestConnectorPluginV2ExplicitDeletesOnTruncatedManifestAndItemCapCursor(t *testing.T) {
	ctx := context.Background()
	db, svc, _ := setupD4TestEnv(t)

	var phase atomic.Int32
	phase.Store(1)
	pluginServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/manifest":
			var req pluginV2ManifestRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch phase.Load() {
			case 1:
				_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
					Items: []ManifestItem{
						{ExternalID: "keep-unreached", Path: "k.md", Version: "1"},
						{ExternalID: "del-by-list", Path: "d1.md", Version: "1"},
						{ExternalID: "del-by-flag", Path: "d2.md", Version: "1"},
					},
					HasMore: false,
				})
			case 2:
				// Truncated delta sync: keep-unreached is NOT returned, while
				// del-by-list (deletedExternalIds) and del-by-flag (deleted=true)
				// are explicit tombstones that MUST still be honored!
				_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
					Items: []ManifestItem{
						{ExternalID: "del-by-flag", Path: "d2.md", Version: "2", Deleted: true},
					},
					DeletedExternalIDs: []string{"del-by-list"},
					Truncated:          true,
					HasMore:            false,
					NextCursor:         "resume-cursor",
				})
			case 3:
				// Mid-page itemCap test: page 1 has 1 item -> page 2 (cursor="c2") has 2 items + nextCursor="c3".
				// With MaxItemsPerRun=2, item 2 of page 2 triggers hitItemCap, so NextCursor MUST stay "c2" (NOT "c3")!
				if req.Cursor == "" {
					_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
						Items:      []ManifestItem{{ExternalID: "cap-1", Path: "1.md", Version: "1"}},
						HasMore:    true,
						NextCursor: "c2",
					})
				} else {
					_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
						Items: []ManifestItem{
							{ExternalID: "cap-2", Path: "2.md", Version: "1"},
							{ExternalID: "cap-3", Path: "3.md", Version: "1"},
						},
						HasMore:    true,
						NextCursor: "c3",
					})
				}
			}
		case "/v2/fetch":
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write([]byte("# Doc Content"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pluginServer.Close()

	const pluginType = "v2_explicit_del_cap"
	defer UnregisterConnectorType(pluginType)
	manifestJSON, _ := json.Marshal(PluginManifest{
		SchemaVersion: pluginSchemaVersionV2,
		Type:          pluginType,
		DisplayName:   "V2 Explicit Delete And Cap",
		Endpoint:      pluginServer.URL,
		PageSize:      10,
		MaxPages:      5,
	})
	if _, err := LoadExternalPlugins(PluginLoadOptions{PluginsJSON: string(manifestJSON)}); err != nil {
		t.Fatalf("LoadExternalPlugins: %v", err)
	}

	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	conn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name:   "Explicit Del Cap",
		Type:   pluginType,
		Config: ConnectorConfig{MaxItemsPerRun: 50},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Sync 1: all 3 items become ACTIVE.
	run1, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 1: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run1.ID}); err != nil {
		t.Fatalf("ProcessSync 1: %v", err)
	}

	// Sync 2: truncated manifest with explicit tombstones.
	phase.Store(2)
	run2, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 2: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run2.ID}); err != nil {
		t.Fatalf("ProcessSync 2: %v", err)
	}
	checkStatus := func(extID, want string) {
		t.Helper()
		var item models.ConnectorItem
		if err := db.Where("connector_id = ? AND external_id = ?", conn.ID, extID).First(&item).Error; err != nil {
			t.Fatalf("load %s: %v", extID, err)
		}
		if item.Status != want {
			t.Fatalf("item %s status = %q, want %q", extID, item.Status, want)
		}
	}
	checkStatus("keep-unreached", ItemActive)
	checkStatus("del-by-list", ItemTombstoned)
	checkStatus("del-by-flag", ItemTombstoned)

	// Phase 3: mid-page itemCap keeps cursor="c2" so dropped "cap-3" is not skipped on resume.
	phase.Store(3)
	rawConn, _ := ConnectorFor(pluginType)
	manifest, _, err := rawConn.FetchManifest(ctx, svc.fetcher, conn.ID, ConnectorConfig{MaxItemsPerRun: 2}, nil)
	if err != nil {
		t.Fatalf("FetchManifest phase 3: %v", err)
	}
	if !manifest.Truncated || len(manifest.Items) != 2 || manifest.NextCursor != "c2" {
		t.Fatalf("mid-page itemCap must keep truncated page cursor c2: got truncated=%v len=%d nextCursor=%q", manifest.Truncated, len(manifest.Items), manifest.NextCursor)
	}
}

type recordingD4IndexWriter struct {
	indexedVersions []string
	deletedVersions []string
}

func (r *recordingD4IndexWriter) IndexChunks(context.Context, string, []ingestion.ChunkDocument) error {
	return nil
}

func (r *recordingD4IndexWriter) WriteEmbeddings(context.Context, string, string, []ingestion.EmbeddingRecord) error {
	return nil
}

func (r *recordingD4IndexWriter) IndexVersion(_ context.Context, versionID string) error {
	r.indexedVersions = append(r.indexedVersions, versionID)
	return nil
}

func (r *recordingD4IndexWriter) DeleteVersion(_ context.Context, versionID string) error {
	r.deletedVersions = append(r.deletedVersions, versionID)
	return nil
}

// Regression test for NEW-P0-6: transitioning a connector/document between
// source_acl_enforced=false and source_acl_enforced=true (and modifying
// document_source_acls grants) MUST refresh the external search index writer
// (OpenSearch) so restricted documents never fail open or lock out permanently.
func TestSourceACLTransitionsRefreshExternalSearchIndex(t *testing.T) {
	ctx := context.Background()
	db, svc, _ := setupD4TestEnv(t)
	idxWriter := &recordingD4IndexWriter{}
	svc.ingestion.SetIndexWriter(idxWriter)

	var aclPhase atomic.Int32
	aclPhase.Store(1)
	pluginServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/manifest":
			w.Header().Set("Content-Type", "application/json")
			acl := &SourceACL{Departments: []string{"oa:risk-dept"}}
			if aclPhase.Load() == 2 {
				acl = &SourceACL{Groups: []string{"ext-audit-grp"}}
			}
			_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
				Items: []ManifestItem{
					{
						ExternalID: "doc-acl-sync-1",
						Path:       "policy.md",
						Version:    "v1",
						ACL:        acl,
					},
				},
			})
		case "/v2/fetch":
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write([]byte("confidential policy text"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pluginServer.Close()

	const pluginType = "v2_acl_index_sync"
	defer UnregisterConnectorType(pluginType)
	manifestJSON, _ := json.Marshal(PluginManifest{
		SchemaVersion:     pluginSchemaVersionV2,
		Type:              pluginType,
		DisplayName:       "V2 ACL Index Sync",
		Endpoint:          pluginServer.URL,
		SupportsSourceACL: true,
	})
	if _, err := LoadExternalPlugins(PluginLoadOptions{PluginsJSON: string(manifestJSON)}); err != nil {
		t.Fatalf("LoadExternalPlugins: %v", err)
	}

	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	// 1. Start in knowledge_base mode (source_acl_enforced = false).
	conn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name:   "ACL Index Sync",
		Type:   pluginType,
		Config: ConnectorConfig{ACLMode: ACLModeKnowledgeBase, MaxItemsPerRun: 50},
	})
	if err != nil {
		t.Fatalf("Create connector: %v", err)
	}
	run1, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 1: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run1.ID}); err != nil {
		t.Fatalf("ProcessSync 1: %v", err)
	}
	// Mark synced document & version as live EVIDENCE_READY (simulating completed pipeline).
	var item models.ConnectorItem
	if err := db.Where("connector_id = ? AND external_id = ?", conn.ID, "doc-acl-sync-1").First(&item).Error; err != nil {
		t.Fatalf("load connector item: %v", err)
	}
	docID := *item.DocumentID
	verID := *item.DocumentVersionID
	if err := db.Model(&models.Document{}).Where("id = ?", docID).Updates(map[string]any{
		"status": ingestion.StatusEvidenceReady, "latest_version_id": verID,
	}).Error; err != nil {
		t.Fatalf("mark doc ready: %v", err)
	}
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", verID).Update("status", ingestion.StatusEvidenceReady).Error; err != nil {
		t.Fatalf("mark ver ready: %v", err)
	}
	idxWriter.indexedVersions = nil

	// 2. Switch connector to source_item_acl and re-sync: source_acl_enforced flips
	// false -> true on an existing EVIDENCE_READY doc -> MUST re-index OpenSearch!
	cfgSource := conn.Config
	cfgSource.ACLMode = ACLModeSourceItemACL
	if _, err := svc.Connectors().Update(ctx, owner, conn.ID, UpdateConnectorInput{Config: &cfgSource}); err != nil {
		t.Fatalf("Update connector to source_item_acl: %v", err)
	}
	run2, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 2: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run2.ID}); err != nil {
		t.Fatalf("ProcessSync 2: %v", err)
	}
	if len(idxWriter.indexedVersions) == 0 || idxWriter.indexedVersions[len(idxWriter.indexedVersions)-1] != verID {
		t.Fatalf("false->true source_acl_enforced did not trigger external index sync for %s: got %v", verID, idxWriter.indexedVersions)
	}

	// 3. ACL-only grant change (risk-dept -> audit-grp) -> MUST re-index OpenSearch!
	idxWriter.indexedVersions = nil
	aclPhase.Store(2)
	run3, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 3: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run3.ID}); err != nil {
		t.Fatalf("ProcessSync 3: %v", err)
	}
	if len(idxWriter.indexedVersions) == 0 || idxWriter.indexedVersions[len(idxWriter.indexedVersions)-1] != verID {
		t.Fatalf("ACL-only update did not trigger external index sync for %s: got %v", verID, idxWriter.indexedVersions)
	}

	// 4. Switch connector back to knowledge_base (source_acl_enforced true -> false)
	// -> ConnectorManager.Update MUST re-index OpenSearch so doc is not permanently hidden!
	idxWriter.indexedVersions = nil
	cfgKB := cfgSource
	cfgKB.ACLMode = ACLModeKnowledgeBase
	if _, err := svc.Connectors().Update(ctx, owner, conn.ID, UpdateConnectorInput{Config: &cfgKB}); err != nil {
		t.Fatalf("Update connector back to knowledge_base: %v", err)
	}
	if len(idxWriter.indexedVersions) == 0 || idxWriter.indexedVersions[len(idxWriter.indexedVersions)-1] != verID {
		t.Fatalf("true->false source_acl_enforced did not trigger external index sync for %s: got %v", verID, idxWriter.indexedVersions)
	}
}
