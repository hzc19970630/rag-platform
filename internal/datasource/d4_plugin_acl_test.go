package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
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
