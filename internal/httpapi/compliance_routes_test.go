package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	contract "github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/accessreview"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/legalhold"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type routeMemObjects struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (m *routeMemObjects) Put(_ context.Context, key string, content []byte, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = append([]byte(nil), content...)
	return nil
}

func (m *routeMemObjects) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.data[key]
	if !ok {
		return nil, apperror.ErrContentUnavailable
	}
	return append([]byte(nil), b...), nil
}

func (m *routeMemObjects) Stat(_ context.Context, key string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.data[key]
	if !ok {
		return 0, apperror.ErrContentUnavailable
	}
	return int64(len(b)), nil
}

func (m *routeMemObjects) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	b, err := m.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *routeMemObjects) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, key)
	return nil
}

func (m *routeMemObjects) DeletePrefix(_ context.Context, prefix string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.data {
		if strings.HasPrefix(k, prefix) {
			delete(m.data, k)
		}
	}
	return nil
}

type routeHoldGuardAdapter struct {
	holds *legalhold.Service
}

func (a routeHoldGuardAdapter) CheckDocumentHold(ctx context.Context, tid, kbid, docID string, vers []string) (*ingestion.LegalHoldMatch, error) {
	m, err := a.holds.CheckDocumentHold(ctx, tid, kbid, docID, vers)
	if err != nil || m == nil {
		return nil, err
	}
	return &ingestion.LegalHoldMatch{HoldID: m.HoldID, CaseNumber: m.CaseNumber, ScopeType: m.ScopeType, CreatedBy: m.CreatedBy}, nil
}

func (a routeHoldGuardAdapter) BatchHeldDocumentIDs(ctx context.Context, tid string, docs []models.Document) (map[string]ingestion.LegalHoldMatch, error) {
	m, err := a.holds.BatchHeldDocumentIDs(ctx, tid, docs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]ingestion.LegalHoldMatch, len(m))
	for k, v := range m {
		out[k] = ingestion.LegalHoldMatch{HoldID: v.HoldID, CaseNumber: v.CaseNumber, ScopeType: v.ScopeType, CreatedBy: v.CreatedBy}
	}
	return out, nil
}

func (a routeHoldGuardAdapter) RecordBlockedDeletion(ctx context.Context, tid, actorID, action, rt, rid, reqID, ip, ua string, match ingestion.LegalHoldMatch, src string) {
	a.holds.RecordBlockedDeletion(ctx, tid, actorID, action, rt, rid, reqID, ip, ua, legalhold.HoldMatch{
		HoldID: match.HoldID, CaseNumber: match.CaseNumber, ScopeType: match.ScopeType, CreatedBy: match.CreatedBy,
	}, src)
}

func (a routeHoldGuardAdapter) RecordBlockedDeletions(ctx context.Context, tid string, entries []ingestion.BlockedDeletionRecord) {
	converted := make([]legalhold.BlockedDeletionAudit, 0, len(entries))
	for _, e := range entries {
		converted = append(converted, legalhold.BlockedDeletionAudit{
			ActorID: e.ActorID, Action: e.Action, ResourceType: e.ResourceType, ResourceID: e.ResourceID,
			RequestID: e.RequestID, IPAddress: e.IPAddress, UserAgent: e.UserAgent,
			Match:  legalhold.HoldMatch{HoldID: e.Match.HoldID, CaseNumber: e.Match.CaseNumber, ScopeType: e.Match.ScopeType, CreatedBy: e.Match.CreatedBy},
			Source: e.Source,
		})
	}
	a.holds.RecordBlockedDeletions(ctx, tid, converted)
}

func (a routeHoldGuardAdapter) ResolveRetention(ctx context.Context, tid, kbid string) (int, string, error) {
	return a.holds.ResolveRetention(ctx, tid, kbid)
}

func (a routeHoldGuardAdapter) ListAutoExpirePolicies(ctx context.Context) ([]ingestion.AutoExpireRule, error) {
	return nil, nil
}

type complianceRouteHarness struct {
	router    *gin.Engine
	db        *gorm.DB
	identity  *identity.Service
	legalHold *legalhold.Service
	objects   *routeMemObjects
}

func newComplianceRouteHarness(t *testing.T) *complianceRouteHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&models.User{}, &models.Tenant{}, &models.Membership{},
		&models.AuthSession{}, &models.AuditLog{}, &models.APIKey{}, &models.SCIMToken{},
		&models.AuthorizationRevision{}, &models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{},
		&models.Document{}, &models.DocumentVersion{}, &models.Chunk{}, &models.EvidencePackage{},
		&models.PipelineRun{}, &models.StageRun{}, &models.OutboxEvent{}, &models.TaskInbox{}, &models.TaskDeadLetter{},
		&models.Conversation{}, &models.Message{}, &models.MessageCitation{},
		&models.ProjectionChange{}, &models.KnowledgeProjectionState{},
		&models.AccessReviewCampaign{}, &models.AccessReviewItem{},
		&models.LegalHold{}, &models.RetentionPolicy{}, &models.EDiscoveryExport{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	must := func(v any) {
		if err := db.Create(v).Error; err != nil {
			t.Fatalf("seed %T: %v", v, err)
		}
	}
	must(&models.Tenant{ID: "tenant-a", Name: "Tenant A"})
	must(&models.Tenant{ID: "tenant-b", Name: "Tenant B"})
	must(&models.User{ID: "owner-a", Email: "owner-a@test.local", DisplayName: "Owner A"})
	must(&models.User{ID: "admin-a", Email: "admin-a@test.local", DisplayName: "Admin A"})
	must(&models.User{ID: "viewer-a", Email: "viewer-a@test.local", DisplayName: "Viewer A"})
	must(&models.User{ID: "owner-b", Email: "owner-b@test.local", DisplayName: "Owner B"})
	must(&models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "owner"})
	must(&models.Membership{TenantID: "tenant-a", UserID: "admin-a", Role: "admin"})
	must(&models.Membership{TenantID: "tenant-a", UserID: "viewer-a", Role: "viewer"})
	must(&models.Membership{TenantID: "tenant-b", UserID: "owner-b", Role: "owner"})
	must(&models.KnowledgeBase{ID: "kb-a", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB A", ACLVersion: 1})
	must(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-a", UserID: "owner-a", Role: "admin"})
	must(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-a", UserID: "admin-a", Role: "admin"})
	must(&models.Document{ID: "doc-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a", Filename: "policy.txt", MimeType: "text/plain", Status: "EVIDENCE_READY", LatestVersionID: "ver-a"})
	must(&models.DocumentVersion{ID: "ver-a", DocumentID: "doc-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Version: 1, ContentHash: "h1", SizeBytes: 11, SourceObjectKey: "tenant-a/kb-a/doc-a/v1.txt", Status: "EVIDENCE_READY", ACLVersion: 1})
	must(&models.Chunk{ID: "chk-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-a", Ordinal: 0, Content: "Policy body", ContentHash: "ch1", Status: "EMBEDDED"})

	objects := &routeMemObjects{data: map[string][]byte{"tenant-a/kb-a/doc-a/v1.txt": []byte("Policy body")}}
	authzSvc, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz: %v", err)
	}
	t.Cleanup(func() { _ = authzSvc.Close() })

	identitySvc, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys:       []string{"test:0123456789abcdef0123456789abcdef"},
		ActiveKeyID:       "test",
		SessionTTLSeconds: 3600,
		APIKeyPepper:      "pepper",
		DevAuthEnabled:    true,
	})
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	arSvc := accessreview.NewService(db, authzSvc)
	lhSvc := legalhold.NewService(db, authzSvc, objects, nil, legalhold.Options{
		DownloadSigningKey: "route-test-signing-key",
		DownloadTTL:        5 * time.Minute,
		ExportTTL:          24 * time.Hour,
		DefaultRetDays:     30,
	})
	guarded := legalhold.NewGuardedObjectStore(objects, lhSvc)
	ingSvc := ingestion.NewService(db, authzSvc, guarded, nil, 10<<20, 30, ingestion.Quota{})
	ingSvc.SetLegalHoldGuard(routeHoldGuardAdapter{holds: lhSvc})

	cfg := config.Config{AppEnv: "test", Auth: config.AuthConfig{CookieName: "rag_session", DevAuthEnabled: true, SessionTTLSeconds: 3600}}
	router := gin.New()
	RegisterRoutes(router, cfg, RouteDeps{
		Identity:      identitySvc,
		Authorization: authzSvc,
		AccessReview:  arSvc,
		LegalHold:     lhSvc,
		Ingestion:     ingSvc,
		Limiter:       ratelimit.New(0),
	}, slog.Default())
	return &complianceRouteHarness{router: router, db: db, identity: identitySvc, legalHold: lhSvc, objects: objects}
}

func (h *complianceRouteHarness) login(t *testing.T, userID, tenantID string) string {
	t.Helper()
	res, err := h.identity.LoginDevelopment(context.Background(), userID, tenantID, "test-agent", "127.0.0.1")
	if err != nil {
		t.Fatalf("login %s/%s: %v", userID, tenantID, err)
	}
	return res.Token
}

func (h *complianceRouteHarness) req(method, path, token string, body any) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	return rec
}

func TestAccessReviewRoutesLifecycleAndNegativeAuth(t *testing.T) {
	h := newComplianceRouteHarness(t)
	ownerTok := h.login(t, "owner-a", "tenant-a")
	adminTok := h.login(t, "admin-a", "tenant-a")
	viewerTok := h.login(t, "viewer-a", "tenant-a")
	ownerBTok := h.login(t, "owner-b", "tenant-b")

	// Issue an API key -> must be rejected with 403 on compliance routes.
	_, rawKey, err := h.identity.CreateAPIKey(context.Background(), authz.Principal{
		SubjectID: "owner-a", TenantID: "tenant-a", CredentialType: "session",
	}, identity.CreateAPIKeyInput{Name: "Key 1"})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if rec := h.req(http.MethodGet, "/api/v1/access-reviews/findings", rawKey, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("api key findings status = %d, want 403", rec.Code)
	}
	if rec := h.req(http.MethodGet, "/api/v1/access-reviews/findings", viewerTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer findings status = %d, want 403", rec.Code)
	}

	// Findings + Export (JSON & CSV).
	if rec := h.req(http.MethodGet, "/api/v1/access-reviews/findings?inactiveDays=30", ownerTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("findings status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if rec := h.req(http.MethodGet, "/api/v1/access-reviews/export?format=csv", ownerTok, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/csv") {
		t.Fatalf("csv export status = %d, ct=%s", rec.Code, rec.Header().Get("Content-Type"))
	}

	// Create campaign -> list -> get -> decide -> complete.
	createRec := h.req(http.MethodPost, "/api/v1/access-reviews", ownerTok, contract.AccessReviewCampaignCreateRequest{
		Name: "Q4 Review", ScopeType: "tenant", Cycle: "quarterly", DueAt: time.Now().Add(48 * time.Hour),
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create campaign = %d, body=%s", createRec.Code, createRec.Body.String())
	}
	var campaign contract.AccessReviewCampaign
	_ = json.Unmarshal(createRec.Body.Bytes(), &campaign)

	// Cross-tenant GET must fail with 404.
	if rec := h.req(http.MethodGet, "/api/v1/access-reviews/"+campaign.ID, ownerBTok, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant campaign get = %d, want 404", rec.Code)
	}
	listRec := h.req(http.MethodGet, "/api/v1/access-reviews", ownerTok, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list campaigns = %d", listRec.Code)
	}
	detailRec := h.req(http.MethodGet, "/api/v1/access-reviews/"+campaign.ID, ownerTok, nil)
	if detailRec.Code != http.StatusOK {
		t.Fatalf("get campaign = %d", detailRec.Code)
	}
	var detail contract.AccessReviewCampaignDetail
	_ = json.Unmarshal(detailRec.Body.Bytes(), &detail)

	// Revoke the API key via review item -> next request using rawKey fails immediately with 401!
	// Self-confirming owner-a's own access items must be rejected with 403; admin-a confirms them instead.
	sawSelfItem := false
	for _, item := range detail.Items {
		decision := "confirm"
		if item.SubjectType == "api_key" {
			decision = "revoke"
		}
		tok := ownerTok
		if (item.SubjectType == "tenant_member" || item.SubjectType == "kb_member") && item.SubjectID == "owner-a" {
			sawSelfItem = true
			selfRec := h.req(http.MethodPost, "/api/v1/access-reviews/"+campaign.ID+"/items/"+item.ID+"/decision", ownerTok, contract.AccessReviewDecisionRequest{
				Decision: decision, Reason: "self-confirm",
			})
			if selfRec.Code != http.StatusForbidden {
				t.Fatalf("self-confirm %s = %d, want 403: %s", item.ID, selfRec.Code, selfRec.Body.String())
			}
			tok = adminTok
		}
		rec := h.req(http.MethodPost, "/api/v1/access-reviews/"+campaign.ID+"/items/"+item.ID+"/decision", tok, contract.AccessReviewDecisionRequest{
			Decision: decision, Reason: "reviewed",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("decide %s = %d, body=%s", item.ID, rec.Code, rec.Body.String())
		}
	}
	if !sawSelfItem {
		t.Fatal("expected at least one owner-a access review item to verify self-confirm rejection")
	}
	// Revoked API key fails immediately on next request!
	if rec := h.req(http.MethodGet, "/api/v1/me", rawKey, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked api key /me = %d, want 401", rec.Code)
	}
	if rec := h.req(http.MethodPost, "/api/v1/access-reviews/"+campaign.ID+"/complete", ownerTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("complete campaign = %d, body=%s", rec.Code, rec.Body.String())
	}

	// Cancel another campaign.
	c2Rec := h.req(http.MethodPost, "/api/v1/access-reviews", ownerTok, contract.AccessReviewCampaignCreateRequest{
		Name: "Cancel Me", DueAt: time.Now().Add(48 * time.Hour),
	})
	var c2 contract.AccessReviewCampaign
	_ = json.Unmarshal(c2Rec.Body.Bytes(), &c2)
	if rec := h.req(http.MethodPost, "/api/v1/access-reviews/"+c2.ID+"/cancel", ownerTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("cancel campaign = %d", rec.Code)
	}
}

func TestLegalHoldAndEDiscoveryRoutesEndToEnd(t *testing.T) {
	h := newComplianceRouteHarness(t)
	ownerTok := h.login(t, "owner-a", "tenant-a")
	adminTok := h.login(t, "admin-a", "tenant-a")
	viewerTok := h.login(t, "viewer-a", "tenant-a")

	// Non-admin rejected.
	if rec := h.req(http.MethodGet, "/api/v1/legal-holds", viewerTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer list holds = %d, want 403", rec.Code)
	}

	// Update retention policy.
	if rec := h.req(http.MethodPut, "/api/v1/retention-policies", ownerTok, contract.RetentionPolicyUpsertRequest{
		RetentionDays: 14, ExpiryAction: "keep_metadata_only", DualControlRelease: true,
	}); rec.Code != http.StatusOK {
		t.Fatalf("put retention policy = %d, body=%s", rec.Code, rec.Body.String())
	}
	if rec := h.req(http.MethodGet, "/api/v1/retention-policies", ownerTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("get retention policies = %d", rec.Code)
	}

	// Place legal hold on doc-a.
	createRec := h.req(http.MethodPost, "/api/v1/legal-holds", ownerTok, contract.LegalHoldCreateRequest{
		ScopeType: "document", ScopeID: "doc-a", CaseNumber: "CASE-HTTP-1", Reason: "Litigation", Custodian: "owner-a",
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create hold = %d, body=%s", createRec.Code, createRec.Body.String())
	}
	var hold contract.LegalHold
	_ = json.Unmarshal(createRec.Body.Bytes(), &hold)

	if rec := h.req(http.MethodGet, "/api/v1/legal-holds", ownerTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("list holds = %d", rec.Code)
	}
	if rec := h.req(http.MethodGet, "/api/v1/legal-holds/"+hold.ID, ownerTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("get hold = %d", rec.Code)
	}

	// Attempting DELETE /api/v1/documents/doc-a returns 409 legal_hold_active!
	delRec := h.req(http.MethodDelete, "/api/v1/documents/doc-a", ownerTok, nil)
	if delRec.Code != http.StatusConflict || !strings.Contains(delRec.Body.String(), `"legal_hold_active"`) {
		t.Fatalf("DELETE held document = %d, body=%s, want 409 legal_hold_active", delRec.Code, delRec.Body.String())
	}

	// Dual-control release: step 1 owner-a, step 2 admin-a.
	r1 := h.req(http.MethodPost, "/api/v1/legal-holds/"+hold.ID+"/release", ownerTok, contract.LegalHoldReleaseRequest{Reason: "step 1"})
	if r1.Code != http.StatusOK || !strings.Contains(r1.Body.String(), `"RELEASE_PENDING"`) {
		t.Fatalf("release step 1 = %d, body=%s", r1.Code, r1.Body.String())
	}
	rSelf := h.req(http.MethodPost, "/api/v1/legal-holds/"+hold.ID+"/release", ownerTok, contract.LegalHoldReleaseRequest{Reason: "self"})
	if rSelf.Code != http.StatusForbidden {
		t.Fatalf("self approve dual control = %d, want 403", rSelf.Code)
	}
	r2 := h.req(http.MethodPost, "/api/v1/legal-holds/"+hold.ID+"/release", adminTok, contract.LegalHoldReleaseRequest{Reason: "approved"})
	if r2.Code != http.StatusOK || !strings.Contains(r2.Body.String(), `"RELEASED"`) {
		t.Fatalf("release step 2 = %d, body=%s", r2.Code, r2.Body.String())
	}

	// Queue eDiscovery export -> process -> issue download link -> download ZIP.
	expRec := h.req(http.MethodPost, "/api/v1/ediscovery/exports", ownerTok, contract.EDiscoveryExportCreateRequest{LegalHoldID: hold.ID})
	if expRec.Code != http.StatusAccepted {
		t.Fatalf("create ediscovery export = %d, body=%s", expRec.Code, expRec.Body.String())
	}
	var exp contract.EDiscoveryExport
	_ = json.Unmarshal(expRec.Body.Bytes(), &exp)

	if err := h.legalHold.ProcessExport(context.Background(), "tenant-a", exp.ID); err != nil {
		t.Fatalf("ProcessExport: %v", err)
	}
	if rec := h.req(http.MethodGet, "/api/v1/ediscovery/exports", ownerTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("list exports = %d", rec.Code)
	}
	if rec := h.req(http.MethodGet, "/api/v1/ediscovery/exports/"+exp.ID, ownerTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("get export = %d", rec.Code)
	}
	linkRec := h.req(http.MethodPost, "/api/v1/ediscovery/exports/"+exp.ID+"/download-link", ownerTok, nil)
	if linkRec.Code != http.StatusOK {
		t.Fatalf("issue download link = %d, body=%s", linkRec.Code, linkRec.Body.String())
	}
	var link contract.EDiscoveryDownloadLink
	_ = json.Unmarshal(linkRec.Body.Bytes(), &link)

	// Download with short-lived signed URL succeeds (ZIP bytes + X-Bundle-SHA256 header).
	dlRec := h.req(http.MethodGet, link.DownloadURL, ownerTok, nil)
	if dlRec.Code != http.StatusOK || dlRec.Header().Get("X-Bundle-SHA256") != link.BundleSHA256 || len(dlRec.Body.Bytes()) == 0 {
		t.Fatalf("download bundle = %d, sha=%s, len=%d", dlRec.Code, dlRec.Header().Get("X-Bundle-SHA256"), len(dlRec.Body.Bytes()))
	}
	// Download without token fails with 403.
	if rec := h.req(http.MethodGet, "/api/v1/ediscovery/exports/"+exp.ID+"/download", ownerTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("download without token = %d, want 403", rec.Code)
	}
}
