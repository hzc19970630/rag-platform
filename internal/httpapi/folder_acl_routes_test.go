package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/confighealth"
	"github.com/hzc19970630/rag-platform/internal/configpreview"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/datasource"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgebase"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/ops"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"github.com/hzc19970630/rag-platform/internal/presets"
	"github.com/hzc19970630/rag-platform/internal/tenantconfig"
)

func TestFolderACLHTTPRoutesAndMeScope(t *testing.T) {
	_, _, db := newTenantHTTPTest(t)
	if err := db.AutoMigrate(
		&models.AuthSession{}, &models.KnowledgeBaseMember{}, &models.Folder{}, &models.FolderACLEntry{},
		&models.Chunk{}, &models.ChunkRevision{}, &models.TableAsset{}, &models.TableRow{},
		&models.Tag{}, &models.DocumentTag{}, &models.WikiPage{}, &models.WikiPageVersion{},
		&models.WikiPageSource{}, &models.KnowledgeIndexRecord{}, &models.ProjectionRun{},
		&models.ProjectionStageRun{}, &models.KnowledgeProjectionState{}, &models.ProjectionChange{},
		&models.EvidencePackage{}, &models.TaskInbox{}, &models.TaskDeadLetter{},
		&models.PipelineRun{}, &models.StageRun{}, &models.EmbeddingMigration{},
		&models.OutboxEvent{}, &models.SyncRun{}, &models.AnswerJob{},
		&models.MessageCitation{}, &models.StreamEvent{}, &models.Connector{},
		&models.ConnectorItem{}, &models.Conversation{}, &models.ModelProvider{},
		&models.ModelCatalogEntry{}, &models.TenantPreset{}, &models.OcrCache{},
	); err != nil {
		t.Fatalf("migrate folder acl http tables: %v", err)
	}

	now := time.Now().UTC()
	parentID := "fld-http-root"
	childID := "fld-http-sub"
	for _, seed := range []any{
		&models.User{ID: "member-http", Email: "member@a.test", DisplayName: "Member", CreatedAt: now, UpdatedAt: now},
		&models.User{ID: "viewer-http", Email: "viewer@a.test", DisplayName: "Viewer", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: "tenant-a", UserID: "member-http", Role: "member", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: "tenant-a", UserID: "viewer-http", Role: "member", CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBase{ID: "kb-http", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB HTTP", ACLVersion: 1, EmbeddingModel: "local", EmbeddingDimension: 8, CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-http", UserID: "viewer-http", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		&models.Folder{ID: parentID, TenantID: "tenant-a", KnowledgeBaseID: "kb-http", Name: "Public", Path: "/Public/", Depth: 0, CreatedAt: now, UpdatedAt: now},
		&models.Folder{ID: childID, TenantID: "tenant-a", KnowledgeBaseID: "kb-http", ParentID: &parentID, Name: "Specs", Path: "/Public/Specs/", Depth: 1, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(seed).Error; err != nil {
			t.Fatalf("seed %T: %v", seed, err)
		}
	}

	identities, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret"}, ActiveKeyID: "test", SessionTTLSeconds: 3600,
		APIKeyPepper: "pepper", DevAuthEnabled: true,
	})
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	authzService, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz: %v", err)
	}
	projection := knowledgeprojection.NewService(knowledgeprojection.Options{DB: db, Authz: httpProjectionAuthorizer{}, Embedder: ingestion.NewLocalEmbedder(8)})
	knowledgeBases := knowledgebase.NewService(db, authzService, knowledgebase.EmbeddingBinding{Model: "local", Dimension: 8})
	objects := &httpDocObjects{data: map[string][]byte{}}
	ingestionService := ingestion.NewService(db, authzService, objects, nil, 1<<20, 30, ingestion.Quota{})
	ingestionService.SetEmbedder(ingestion.NewLocalEmbedder(8))
	cipher, _ := secrets.NewCipher("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	dataSources := datasource.NewService(db, authzService, cipher, ingestionService, datasource.FetchOptions{AllowPrivateNetworks: true}, 500)
	deployment := tenantconfig.Deployment{Chunk: tenantconfig.ChunkPolicy{Size: 800, Overlap: 80, MinSize: 100, Markers: []string{"\n## "}}}
	modelRegistry, _ := modelregistry.New(db, modelregistry.Options{Now: time.Now, ProbeProvider: func(context.Context, modelregistry.ProviderRoute) error { return nil }})
	builtinPresets, _ := presets.LoadBuiltin()
	cfg := config.Config{AppEnv: "test", MaxFileBytes: 1 << 20, Auth: config.AuthConfig{DevAuthEnabled: true, CookieName: "rag_session"}}

	router := gin.New()
	RegisterRoutes(router, cfg, RouteDeps{
		Identity: identities, Authorization: authzService, Limiter: ratelimit.New(0),
		Projection: projection, KnowledgeBase: knowledgeBases, Ingestion: ingestionService,
		DataSources: dataSources, TenantConfig: tenantconfig.NewService(db, authzService, deployment),
		ConfigPreview: configpreview.NewService(configpreview.Options{DB: db, Authz: authzService, Deployment: deployment, EmbeddingModel: "local", EmbeddingDimension: 8}),
		ConfigHealth:  confighealth.NewService(confighealth.Options{DB: db, AppEnv: "test", EmbeddingDimension: 8, Now: time.Now}),
		Conversation:  conversation.NewService(conversation.Options{Stores: conversation.NewPostgresStores(db), Authz: authzService, Timeout: 5 * time.Second}),
		Models:        modelRegistry, Presets: presets.NewResolver(builtinPresets, presets.NewStore(db)),
		Tasks: ingestion.NewTaskInspector(db, nil), Ops: ops.NewService(httpOpsStore{}), Metrics: observability.New(),
	}, slog.Default())

	// Non-manager gets 403 on folder ACL management routes.
	if rec := devHTTPRequest(t, router, http.MethodGet, "/api/v1/knowledge-bases/kb-http/folder-acls", "viewer-http", "tenant-a", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer GET kb folder-acls = %d, want 403", rec.Code)
	}
	if rec := devHTTPRequest(t, router, http.MethodPost, "/api/v1/folders/"+parentID+"/acl", "viewer-http", "tenant-a", `{"user_id":"member-http","role":"viewer"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer POST folder acl = %d, want 403", rec.Code)
	}

	// Owner grants folder viewer on parentID to member-http and editor on childID to viewer-http.
	setRec := devHTTPRequest(t, router, http.MethodPost, "/api/v1/folders/"+parentID+"/acl", "owner-a", "tenant-a", `{"user_id":"member-http","role":"editor"}`)
	if setRec.Code != http.StatusOK {
		t.Fatalf("POST folder acl = %d body=%s", setRec.Code, setRec.Body.String())
	}
	var entry httpapi.FolderACLEntry
	if err := json.Unmarshal(setRec.Body.Bytes(), &entry); err != nil {
		t.Fatalf("decode folder acl entry: %v", err)
	}
	if entry.UserID != "member-http" || entry.Role != "editor" || entry.FolderID != parentID {
		t.Fatalf("unexpected entry: %+v", entry)
	}

	// Child folder inherits grant from parentID.
	getChild := devHTTPRequest(t, router, http.MethodGet, "/api/v1/folders/"+childID+"/acl", "owner-a", "tenant-a", "")
	if getChild.Code != http.StatusOK {
		t.Fatalf("GET child folder acl = %d body=%s", getChild.Code, getChild.Body.String())
	}
	var aclView httpapi.FolderACLEntryList
	if err := json.Unmarshal(getChild.Body.Bytes(), &aclView); err != nil {
		t.Fatalf("decode folder acl list: %v", err)
	}
	if len(aclView.Inherited) != 1 || aclView.Inherited[0].SourceFolderID != parentID || aclView.Inherited[0].UserID != "member-http" {
		t.Fatalf("unexpected inherited view: %+v", aclView)
	}

	// KB folder-acls summary returns all entries in the KB.
	listKB := devHTTPRequest(t, router, http.MethodGet, "/api/v1/knowledge-bases/kb-http/folder-acls", "owner-a", "tenant-a", "")
	if listKB.Code != http.StatusOK {
		t.Fatalf("GET kb folder-acls = %d body=%s", listKB.Code, listKB.Body.String())
	}
	var kbList httpapi.KnowledgeBaseFolderACLList
	if err := json.Unmarshal(listKB.Body.Bytes(), &kbList); err != nil || len(kbList.Items) != 1 || kbList.Items[0].FolderPath != "/Public/" {
		t.Fatalf("unexpected kb folder-acls = %+v, err=%v", kbList, err)
	}

	// /api/v1/me exposes folderScopes and writableFolderIds for folder-only member-http.
	meRec := devHTTPRequest(t, router, http.MethodGet, "/api/v1/me", "member-http", "tenant-a", "")
	if meRec.Code != http.StatusOK {
		t.Fatalf("GET /me = %d body=%s", meRec.Code, meRec.Body.String())
	}
	var me httpapi.MeResponse
	if err := json.Unmarshal(meRec.Body.Bytes(), &me); err != nil {
		t.Fatalf("decode /me: %v", err)
	}
	access, ok := me.Scope.FolderScopes["kb-http"]
	if !ok || len(access.FolderIDs) != 2 {
		t.Fatalf("expected /me scope.folderScopes[kb-http] with 2 folders, got %+v", me.Scope)
	}
	if len(me.Scope.WritableFolderIDs["kb-http"]) != 2 {
		t.Fatalf("expected /me scope.writableFolderIds[kb-http] with 2 folders, got %+v", me.Scope.WritableFolderIDs)
	}

	// Delete folder ACL revokes grant.
	delRec := devHTTPRequest(t, router, http.MethodDelete, "/api/v1/folders/"+parentID+"/acl/member-http", "owner-a", "tenant-a", "")
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE folder acl = %d body=%s", delRec.Code, delRec.Body.String())
	}
	afterDel := devHTTPRequest(t, router, http.MethodGet, "/api/v1/knowledge-bases/kb-http/folder-acls", "owner-a", "tenant-a", "")
	if afterDel.Code != http.StatusOK {
		t.Fatalf("GET kb folder-acls after delete = %d", afterDel.Code)
	}
	if err := json.Unmarshal(afterDel.Body.Bytes(), &kbList); err != nil || len(kbList.Items) != 0 {
		t.Fatalf("expected 0 folder acls after delete, got %+v, err=%v", kbList, err)
	}
}
