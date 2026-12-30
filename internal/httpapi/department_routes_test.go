package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	contract "github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/knowledgebase"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"gorm.io/gorm"
)

func TestDepartmentAndOrgPrincipalFolderACLRoutes(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:b6d_routes_test?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.AuthSession{}, &models.APIKey{}, &models.AuthorizationRevision{},
		&models.AuditLog{}, &models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{},
		&models.Department{}, &models.DepartmentMember{},
		&models.SCIMGroup{}, &models.SCIMGroupMember{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	now := time.Now().UTC()
	_ = db.Create(&models.Tenant{ID: "t-a", Name: "Tenant A", CreatedAt: now}).Error
	_ = db.Create(&models.User{ID: "u-owner", Email: "owner@a.test", DisplayName: "Owner A", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.User{ID: "u-mem", Email: "mem@a.test", DisplayName: "Member A", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Membership{TenantID: "t-a", UserID: "u-owner", Role: "owner", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Membership{TenantID: "t-a", UserID: "u-mem", Role: "viewer", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.KnowledgeBase{ID: "kb-1", TenantID: "t-a", Name: "KB 1", OwnerID: "u-owner", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Folder{ID: "fld-1", TenantID: "t-a", KnowledgeBaseID: "kb-1", Name: "Docs", Path: "/fld-1/", Depth: 1, CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.SCIMGroup{ID: "scg-1", TenantID: "t-a", DisplayName: "RiskGroup", CreatedAt: now, UpdatedAt: now}).Error

	authzSvc, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz.NewService: %v", err)
	}
	idSvc, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret"}, ActiveKeyID: "test", SessionTTLSeconds: 3600,
		APIKeyPepper: "pepper", DevAuthEnabled: true,
	})
	if err != nil {
		t.Fatalf("identity.NewService: %v", err)
	}
	idSvc.SetAuthorizationChangedHook(authzSvc.BumpRevision)
	kbSvc := knowledgebase.NewService(db, authzSvc, knowledgebase.EmbeddingBinding{Model: "local", Dimension: 8})

	cfg := config.Config{AppEnv: "development", Auth: config.AuthConfig{DevAuthEnabled: true}}
	router := NewRouter(cfg)
	RegisterRoutes(router, cfg, RouteDeps{
		Identity:      idSvc,
		Authorization: authzSvc,
		KnowledgeBase: kbSvc,
		Limiter:       ratelimit.New(1000),
	}, nil)

	// 1. Create department, add member, update name, list groups.
	rec := devHTTPRequest(t, router, http.MethodPost, "/api/v1/departments", "u-owner", "t-a", `{"name":"Risk","externalGroupKey":"RiskGroup"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /departments = %d body=%s", rec.Code, rec.Body.String())
	}
	var dept contract.Department
	_ = json.Unmarshal(rec.Body.Bytes(), &dept)
	if dept.ID == "" {
		t.Fatalf("missing dept id: %s", rec.Body.String())
	}

	if rec := devHTTPRequest(t, router, http.MethodPatch, "/api/v1/departments/"+dept.ID, "u-owner", "t-a", `{"name":"Risk Ops"}`); rec.Code != http.StatusOK {
		t.Fatalf("PATCH /departments = %d body=%s", rec.Code, rec.Body.String())
	}
	// Oversized PATCH body (>1 MiB global JSON cap) must preserve 413 payload_too_large instead of 400.
	oversized := `{"name":"` + strings.Repeat("x", maxJSONRequestBodyBytes+128) + `"}`
	if rec := devHTTPRequest(t, router, http.MethodPatch, "/api/v1/departments/"+dept.ID, "u-owner", "t-a", oversized); rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "payload_too_large") {
		t.Fatalf("oversized PATCH /departments = %d body=%s, want 413 payload_too_large", rec.Code, rec.Body.String())
	}
	// JSON type mismatch on PATCH must return 400 without leaking Go struct names.
	if rec := devHTTPRequest(t, router, http.MethodPatch, "/api/v1/departments/"+dept.ID, "u-owner", "t-a", `{"name":123}`); rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "DepartmentUpdateRequest") {
		t.Fatalf("bad type PATCH /departments = %d body=%s, want sanitized 400", rec.Code, rec.Body.String())
	}
	if rec := devHTTPRequest(t, router, http.MethodPost, "/api/v1/departments/"+dept.ID+"/members", "u-owner", "t-a", `{"userIds":["u-mem"]}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /departments/:id/members = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := devHTTPRequest(t, router, http.MethodGet, "/api/v1/departments/"+dept.ID+"/members", "u-owner", "t-a", ""); rec.Code != http.StatusOK {
		t.Fatalf("GET /departments/:id/members = %d", rec.Code)
	}
	if rec := devHTTPRequest(t, router, http.MethodGet, "/api/v1/identity/groups", "u-mem", "t-a", ""); rec.Code != http.StatusOK {
		t.Fatalf("GET /identity/groups = %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Grant folder ACL to department & group + legacy user_id, list with principalName, delete department grant.
	if rec := devHTTPRequest(t, router, http.MethodPost, "/api/v1/folders/fld-1/acl", "u-owner", "t-a", `{"principal_type":"department","principal_id":"`+dept.ID+`","role":"editor"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST folder acl dept = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := devHTTPRequest(t, router, http.MethodPost, "/api/v1/folders/fld-1/acl", "u-owner", "t-a", `{"principal_type":"group","principal_id":"scg-1","role":"viewer"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST folder acl group = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := devHTTPRequest(t, router, http.MethodPost, "/api/v1/folders/fld-1/acl", "u-owner", "t-a", `{"user_id":"u-mem","role":"viewer"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST folder acl legacy user = %d body=%s", rec.Code, rec.Body.String())
	}
	listRec := devHTTPRequest(t, router, http.MethodGet, "/api/v1/folders/fld-1/acl", "u-owner", "t-a", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET folder acl = %d body=%s", listRec.Code, listRec.Body.String())
	}
	var aclList contract.FolderACLEntryList
	_ = json.Unmarshal(listRec.Body.Bytes(), &aclList)
	if len(aclList.Items) != 3 {
		t.Fatalf("expected 3 folder acl entries, got %d (%s)", len(aclList.Items), listRec.Body.String())
	}

	if rec := devHTTPRequest(t, router, http.MethodDelete, "/api/v1/folders/fld-1/acl/"+dept.ID+"?principalType=department", "u-owner", "t-a", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE folder acl dept = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := devHTTPRequest(t, router, http.MethodDelete, "/api/v1/departments/"+dept.ID+"/members/u-mem", "u-owner", "t-a", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE dept member = %d", rec.Code)
	}
	if rec := devHTTPRequest(t, router, http.MethodDelete, "/api/v1/departments/"+dept.ID, "u-owner", "t-a", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE dept = %d body=%s", rec.Code, rec.Body.String())
	}
}
