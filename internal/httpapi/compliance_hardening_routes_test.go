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
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	contract "github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/compliance"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/dlp"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/legalhold"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestB8ComplianceHardeningRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.AuthorizationRevision{}, &models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{},
		&models.APIKey{}, &models.AuthSession{},
		&models.Connector{}, &models.ModelProvider{},
		&models.AuditLog{}, &models.AuditChainHead{}, &models.AuditChainCheckpoint{},
		&models.DLPPolicy{}, &models.TenantEgressPolicy{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	persistence.InstallAuditChainCallbacks(db)
	persistence.ConfigureAuditChainSigner("", "")

	now := time.Now().UTC()
	db.Create(&models.Tenant{ID: "t-fin", Name: "Fin", CreatedAt: now})
	db.Create(&models.User{ID: "u-owner", Email: "owner@fin.test", DisplayName: "Owner", CreatedAt: now})
	db.Create(&models.User{ID: "u-viewer", Email: "viewer@fin.test", DisplayName: "Viewer", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-fin", UserID: "u-owner", Role: "owner", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-fin", UserID: "u-viewer", Role: "viewer", CreatedAt: now})

	idSvc, err := identity.NewService(db, identity.AuthOptions{
		DevAuthEnabled:    true,
		SigningKeys:       []string{"k1:test-signing-key-32-bytes-minimum"},
		ActiveKeyID:       "k1",
		SessionTTLSeconds: 3600,
		APIKeyPepper:      "pepper",
	})
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	authSvc, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz: %v", err)
	}
	cipher, err := secrets.NewCipher("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	baseEgress, _ := egress.NewPolicy(egress.Config{Mode: egress.ModeEnforce, Allowlist: []string{"*.aliyuncs.com"}})
	dlpSvc := dlp.NewService(db, nil)
	compSvc := compliance.NewService(compliance.Options{
		DB: db, Cipher: cipher, Authorization: authSvc, DLP: dlpSvc, BaseEgress: baseEgress, S3SSEMode: "s3",
	})

	metricsReg := observability.New()
	cfg := config.Config{AppEnv: "test", Auth: config.AuthConfig{DevAuthEnabled: true}}
	router := NewRouter(cfg)
	RegisterRoutes(router, cfg, RouteDeps{
		Identity: idSvc, Authorization: authSvc, Compliance: compSvc, DLP: dlpSvc,
		Limiter: ratelimit.New(0), Metrics: metricsReg,
	}, slog.Default())

	doReq := func(method, path string, userID string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Dev-Tenant-ID", "t-fin")
		req.Header.Set("X-Dev-User-ID", userID)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Viewer is forbidden on compliance endpoints.
	if rec := doReq(http.MethodGet, "/api/v1/compliance/status", "u-viewer", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer compliance status = %d, want 403", rec.Code)
	}

	// Owner gets compliance status.
	rec := doReq(http.MethodGet, "/api/v1/compliance/status", "u-owner", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner compliance status = %d: %s", rec.Code, rec.Body.String())
	}

	// Upsert DLP policy and dry-run test.
	rec = doReq(http.MethodPut, "/api/v1/compliance/dlp-policies", "u-owner", contract.DLPPolicyUpsertRequest{
		Enabled: true, Mode: "mask", ApplyOnIngest: true, ApplyOnQuery: true, ApplyOnOutput: true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert dlp = %d: %s", rec.Code, rec.Body.String())
	}
	rec = doReq(http.MethodPost, "/api/v1/compliance/dlp/test", "u-owner", contract.DLPTestRequest{
		Text: "手机号13912345678",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("dlp test = %d: %s", rec.Code, rec.Body.String())
	}
	var dlpResp contract.DLPTestResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &dlpResp)
	if !dlpResp.Modified || dlpResp.Text != "手机号139****5678" {
		t.Fatalf("unexpected dlp dry run: %+v", dlpResp)
	}

	// Egress check blocks non-allowlisted host.
	rec = doReq(http.MethodPost, "/api/v1/compliance/egress/check", "u-owner", contract.EgressCheckRequest{
		URL: "https://untrusted.example.com/v1",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("egress check = %d: %s", rec.Code, rec.Body.String())
	}
	var egResp contract.EgressCheckResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &egResp)
	if egResp.Allowed {
		t.Fatalf("expected untrusted URL to be denied: %+v", egResp)
	}

	// Audit verify & signed export succeed with cryptographic headers.
	rec = doReq(http.MethodPost, "/api/v1/audit/verify", "u-owner", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("audit verify = %d: %s", rec.Code, rec.Body.String())
	}
	var verResp contract.AuditChainVerifyResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &verResp)
	if !verResp.Valid || verResp.CheckedCount == 0 {
		t.Fatalf("expected valid audit chain, got %+v", verResp)
	}

	rec = doReq(http.MethodGet, "/api/v1/audit/export?format=jsonl", "u-owner", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("audit export = %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Audit-Export-SHA256") == "" || rec.Header().Get("X-Audit-Export-Signature") == "" {
		t.Fatalf("missing audit export integrity headers")
	}
	if got := rec.Header().Get("X-Audit-Export-Signature-Version"); got != persistence.ExportSignatureVersion {
		t.Fatalf("X-Audit-Export-Signature-Version = %q, want %q", got, persistence.ExportSignatureVersion)
	}
	if !persistence.DefaultAuditChainSigner().VerifyExportBytes(
		rec.Body.Bytes(),
		rec.Header().Get("X-Audit-Export-Signature"),
		rec.Header().Get("X-Audit-Export-Algorithm"),
		rec.Header().Get("X-Audit-Export-Key-ID"),
	) {
		t.Fatalf("audit export HTTP signature did not verify over raw response body")
	}
	// CSV export & date filters
	rec = doReq(http.MethodGet, "/api/v1/audit/export?format=csv&from=2020-01-01&to=2030-01-01", "u-owner", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("audit csv export = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodGet, "/api/v1/audit/export?from=not-a-date", "u-owner", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid from date, got %d", rec.Code)
	}

	// DLP list & delete
	rec = doReq(http.MethodGet, "/api/v1/compliance/dlp-policies", "u-owner", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list dlp = %d", rec.Code)
	}
	var dlpList contract.DLPPolicyList
	_ = json.Unmarshal(rec.Body.Bytes(), &dlpList)
	if len(dlpList.Items) != 1 {
		t.Fatalf("expected 1 dlp policy, got %d", len(dlpList.Items))
	}
	if rec := doReq(http.MethodDelete, "/api/v1/compliance/dlp-policies/"+dlpList.Items[0].ID, "u-owner", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete dlp = %d", rec.Code)
	}

	// Egress get & put
	if rec := doReq(http.MethodGet, "/api/v1/compliance/egress-policy", "u-owner", nil); rec.Code != http.StatusOK {
		t.Fatalf("get egress = %d", rec.Code)
	}
	if rec := doReq(http.MethodPut, "/api/v1/compliance/egress-policy", "u-owner", contract.EgressPolicyUpsertRequest{
		Enabled: true, AllowedHosts: []string{"dashscope.aliyuncs.com"}, DenyPrivateIPs: true, RequireHTTPS: true,
	}); rec.Code != http.StatusOK {
		t.Fatalf("put egress = %d: %s", rec.Code, rec.Body.String())
	}

	// KMS rotate credentials
	if rec := doReq(http.MethodPost, "/api/v1/compliance/kms/rotate-credentials", "u-owner", nil); rec.Code != http.StatusOK {
		t.Fatalf("kms rotate = %d: %s", rec.Code, rec.Body.String())
	}

	// Candidate policy dry-run with builtin + custom rules + bad payloads
	customCandidate := []contract.DLPCustomRule{{Name: "acct", Pattern: `ABC-\d{6}`, Replacement: "[ACCT]", Enabled: true}}
	rec = doReq(http.MethodPost, "/api/v1/compliance/dlp/test", "u-owner", contract.DLPTestRequest{
		Text: "token=ABC-123456",
		Policy: &contract.DLPPolicyUpsertRequest{
			Enabled:       true,
			Mode:          "mask",
			ApplyOnIngest: true,
			ApplyOnQuery:  true,
			ApplyOnOutput: true,
			BuiltinRules:  []contract.DLPBuiltinRule{{ID: "cn_mobile", Enabled: true}},
			CustomRules:   &customCandidate,
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("dlp candidate test = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodGet, "/api/v1/audit/export?to=invalid-date", "u-owner", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid to date, got %d", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/api/v1/audit/export?allowed=true&limit=5", "u-owner", nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for allowed+limit export, got %d", rec.Code)
	}

	// Broken audit chain triggers verify failure metric cleanly.
	db.Exec("UPDATE audit_logs SET reason = 'tampered' WHERE tenant_id = 't-fin' AND chain_seq = 1")
	rec = doReq(http.MethodPost, "/api/v1/audit/verify", "u-owner", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tampered audit verify = %d: %s", rec.Code, rec.Body.String())
	}
	var brokenResp contract.AuditChainVerifyResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &brokenResp)
	if brokenResp.Valid || brokenResp.BrokenAtSeq != 1 {
		t.Fatalf("expected broken chain at seq 1, got %+v", brokenResp)
	}
	counters, _ := metricsReg.Snapshot()["counters"].(map[string]int64)
	if counters["audit_chain_verify_failures_total"] != 1 {
		t.Fatalf("expected unlabeled audit_chain_verify_failures_total=1, got counters=%v", counters)
	}
	for metricKey := range counters {
		if strings.Contains(metricKey, "audit_chain_verify_failures_total") && strings.Contains(metricKey, "t-fin") {
			t.Fatalf("audit_chain_verify_failures_total must not carry raw tenant label: %q", metricKey)
		}
	}

	// P1-3: PUT /compliance/dlp-policies preserves customRules when omitted/null and clears when explicit [].
	seedCustom := []contract.DLPCustomRule{
		{Name: "secret_proj", Pattern: `PROJ-\d{4}`, Action: "redact", Replacement: "[PROJ]", Enabled: true},
	}
	rec = doReq(http.MethodPut, "/api/v1/compliance/dlp-policies", "u-owner", contract.DLPPolicyUpsertRequest{
		Enabled: true, Mode: "mask", ApplyOnIngest: true, ApplyOnQuery: true, ApplyOnOutput: true,
		CustomRules: &seedCustom,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("seed dlp policy with custom rule = %d: %s", rec.Code, rec.Body.String())
	}

	doRawPut := func(rawJSON string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/compliance/dlp-policies", strings.NewReader(rawJSON))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Dev-Tenant-ID", "t-fin")
		req.Header.Set("X-Dev-User-ID", "u-owner")
		r := httptest.NewRecorder()
		router.ServeHTTP(r, req)
		return r
	}

	// Omitting customRules preserves the existing rule.
	rec = doRawPut(`{"enabled":true,"mode":"block","applyOnIngest":true,"applyOnQuery":true,"applyOnOutput":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("put dlp omitting customRules = %d: %s", rec.Code, rec.Body.String())
	}
	var savedPol contract.DLPPolicy
	if err := json.Unmarshal(rec.Body.Bytes(), &savedPol); err != nil {
		t.Fatalf("decode saved policy: %v", err)
	}
	if len(savedPol.CustomRules) != 1 || savedPol.CustomRules[0].Name != "secret_proj" {
		t.Fatalf("omitting customRules wiped custom rules: %+v", savedPol.CustomRules)
	}

	// Explicit empty slice pointer in typed request clears custom rules without emitting null for nil.
	emptyCustom := []contract.DLPCustomRule{}
	rec = doReq(http.MethodPut, "/api/v1/compliance/dlp-policies", "u-owner", contract.DLPPolicyUpsertRequest{
		Enabled: true, Mode: "block", ApplyOnIngest: true, ApplyOnQuery: true, ApplyOnOutput: true,
		CustomRules: &emptyCustom,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("put dlp clearing customRules = %d: %s", rec.Code, rec.Body.String())
	}
	savedPol = contract.DLPPolicy{}
	if err := json.Unmarshal(rec.Body.Bytes(), &savedPol); err != nil {
		t.Fatalf("decode cleared policy: %v", err)
	}
	if len(savedPol.CustomRules) != 0 {
		t.Fatalf("explicit empty customRules must clear custom rules, got %+v", savedPol.CustomRules)
	}
}

type memBundleObjects map[string][]byte

func (m memBundleObjects) Put(_ context.Context, key string, content []byte, _ string) error {
	m[key] = append([]byte(nil), content...)
	return nil
}
func (m memBundleObjects) Get(_ context.Context, key string) ([]byte, error) {
	return append([]byte(nil), m[key]...), nil
}
func (m memBundleObjects) Open(_ context.Context, key string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(m[key])), nil
}
func (m memBundleObjects) Delete(_ context.Context, key string) error {
	delete(m, key)
	return nil
}

func TestEDiscoveryDownloadHeadersStandardAndSM(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() {
		cryptoagile.SetDefaultProfile(cryptoagile.ProfileStandard)
		persistence.ConfigureAuditChainSigner("", "")
	})
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.AuthorizationRevision{}, &models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{}, &models.Document{}, &models.DocumentVersion{},
		&models.Chunk{}, &models.MessageCitation{}, &models.APIKey{}, &models.AuthSession{},
		&models.AuditLog{}, &models.LegalHold{}, &models.RetentionPolicy{}, &models.EDiscoveryExport{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	db.Create(&models.Tenant{ID: "t-ed", Name: "ED", CreatedAt: now})
	db.Create(&models.User{ID: "u-owner", Email: "o@ed.test", DisplayName: "O", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-ed", UserID: "u-owner", Role: "owner", CreatedAt: now})
	db.Create(&models.KnowledgeBase{ID: "kb-ed", TenantID: "t-ed", OwnerID: "u-owner", Name: "KB", ACLVersion: 1, CreatedAt: now})
	db.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-ed", UserID: "u-owner", Role: "admin", CreatedAt: now})

	idSvc, err := identity.NewService(db, identity.AuthOptions{
		DevAuthEnabled: true, SigningKeys: []string{"k1:test-signing-key-32-bytes-minimum"},
		ActiveKeyID: "k1", SessionTTLSeconds: 3600, APIKeyPepper: "pepper",
	})
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	authSvc, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz: %v", err)
	}
	lhSvc := legalhold.NewService(db, authSvc, memBundleObjects{}, nil, legalhold.Options{
		DownloadSigningKey: "ed-http-test-signing-key-32bytes",
	})
	cfg := config.Config{AppEnv: "test", Auth: config.AuthConfig{DevAuthEnabled: true}}
	router := NewRouter(cfg)
	RegisterRoutes(router, cfg, RouteDeps{
		Identity: idSvc, Authorization: authSvc, LegalHold: lhSvc, Limiter: ratelimit.New(0),
	}, slog.Default())

	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Dev-Tenant-ID", "t-ed")
		req.Header.Set("X-Dev-User-ID", "u-owner")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	for _, tc := range []struct {
		name    string
		profile cryptoagile.Profile
		wantAlg string
		wantSHA bool
	}{
		{"standard", cryptoagile.ProfileStandard, cryptoagile.DigestAlgSHA256, true},
		{"sm", cryptoagile.ProfileSM, cryptoagile.DigestAlgSM3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cryptoagile.SetDefaultProfile(tc.profile)
			expRec := doReq(http.MethodPost, "/api/v1/ediscovery/exports", contract.EDiscoveryExportCreateRequest{
				KnowledgeBaseID: "kb-ed",
			})
			if expRec.Code != http.StatusAccepted {
				t.Fatalf("create export = %d: %s", expRec.Code, expRec.Body.String())
			}
			var exp contract.EDiscoveryExport
			_ = json.Unmarshal(expRec.Body.Bytes(), &exp)
			if err := lhSvc.ProcessExport(context.Background(), "t-ed", exp.ID); err != nil {
				t.Fatalf("ProcessExport: %v", err)
			}
			linkRec := doReq(http.MethodPost, "/api/v1/ediscovery/exports/"+exp.ID+"/download-link", nil)
			if linkRec.Code != http.StatusOK {
				t.Fatalf("download-link = %d: %s", linkRec.Code, linkRec.Body.String())
			}
			var link contract.EDiscoveryDownloadLink
			_ = json.Unmarshal(linkRec.Body.Bytes(), &link)
			dlRec := doReq(http.MethodGet, link.DownloadURL, nil)
			if dlRec.Code != http.StatusOK {
				t.Fatalf("download = %d", dlRec.Code)
			}
			if got := dlRec.Header().Get("X-Bundle-Digest-Alg"); got != tc.wantAlg {
				t.Fatalf("X-Bundle-Digest-Alg = %q, want %q", got, tc.wantAlg)
			}
			if got := dlRec.Header().Get("X-Bundle-Digest"); got != link.BundleSHA256 || got == "" {
				t.Fatalf("X-Bundle-Digest = %q, want %q", got, link.BundleSHA256)
			}
			gotSHA := dlRec.Header().Get("X-Bundle-SHA256")
			if tc.wantSHA && gotSHA != link.BundleSHA256 {
				t.Fatalf("X-Bundle-SHA256 = %q, want %q", gotSHA, link.BundleSHA256)
			}
			if !tc.wantSHA && gotSHA != "" {
				t.Fatalf("SM profile must omit X-Bundle-SHA256, got %q", gotSHA)
			}
		})
	}
}
