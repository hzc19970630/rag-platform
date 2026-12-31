package confighealth

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
)

type fakeEmbedder struct {
	dimension int
	err       error
}

func (f fakeEmbedder) Embed(context.Context, []string) ([][]float32, error) {
	if f.err != nil {
		return nil, f.err
	}
	return [][]float32{make([]float32, f.dimension)}, nil
}
func (f fakeEmbedder) Dimension() int { return f.dimension }
func (f fakeEmbedder) Name() string   { return "fake-embedding" }

func TestHealthReportsStaleBackupAndExpiredLicense(t *testing.T) {
	dir := t.TempDir()
	backup := filepath.Join(dir, "rag-20260101.dump")
	if err := os.WriteFile(backup, []byte("dump"), 0o644); err != nil {
		t.Fatalf("write backup: %v", err)
	}
	old := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC).Add(-72 * time.Hour)
	if err := os.Chtimes(backup, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	service := NewService(Options{
		AppEnv:            "production",
		BackupDir:         dir,
		BackupMaxAgeHours: 24,
		LicenseExpiresAt:  "2026-11-01",
		Now:               func() time.Time { return now },
	})
	report, err := service.Health(context.Background(), "tenant-1")
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	statuses := map[string]Check{}
	for _, check := range report.Checks {
		statuses[check.ID] = check
	}
	if statuses["backup.age"].Status != StatusWarning || statuses["backup.age"].Severity != SeverityHigh {
		t.Fatalf("backup check = %+v", statuses["backup.age"])
	}
	if statuses["license.expiry"].Status != StatusError || statuses["license.expiry"].Severity != SeverityHigh {
		t.Fatalf("license check = %+v", statuses["license.expiry"])
	}
	if report.Status != StatusError || report.HighRisk < 2 {
		t.Fatalf("report = %+v", report)
	}
}

func TestHealthReportsLocalAdminBreakGlassWarning(t *testing.T) {
	now := time.Now().UTC()
	offReport, err := NewService(Options{AppEnv: "production", Now: func() time.Time { return now }}).Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health off: %v", err)
	}
	for _, check := range offReport.Checks {
		if check.ID == "auth.local_admin" {
			t.Fatalf("local admin check should be omitted when disabled, got %+v", check)
		}
	}

	onReport, err := NewService(Options{
		AppEnv:                 "production",
		LocalAdminLoginEnabled: true,
		IDPEnabled:             false,
		Now:                    func() time.Time { return now },
	}).Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health on: %v", err)
	}
	var found *Check
	for i := range onReport.Checks {
		if onReport.Checks[i].ID == "auth.local_admin" {
			found = &onReport.Checks[i]
			break
		}
	}
	if found == nil || found.Status != StatusWarning || found.Severity != SeverityHigh {
		t.Fatalf("expected high-severity warning for break-glass local admin in production without IdP, got %+v", found)
	}
}

func TestHealthReportsFreshBackupAndValidLicense(t *testing.T) {
	dir := t.TempDir()
	backup := filepath.Join(dir, "rag-20261113.dump")
	if err := os.WriteFile(backup, []byte("dump"), 0o644); err != nil {
		t.Fatalf("write backup: %v", err)
	}
	now := time.Now().UTC()
	service := NewService(Options{
		BackupDir:         dir,
		BackupMaxAgeHours: 24,
		LicenseExpiresAt:  now.Add(90 * 24 * time.Hour).Format(time.RFC3339),
		Now:               func() time.Time { return now },
	})
	report, err := service.Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	statuses := map[string]Check{}
	for _, check := range report.Checks {
		statuses[check.ID] = check
	}
	if statuses["backup.age"].Status != StatusOK {
		t.Fatalf("backup check = %+v", statuses["backup.age"])
	}
	if statuses["license.expiry"].Status != StatusOK {
		t.Fatalf("license check = %+v", statuses["license.expiry"])
	}
}

func TestHealthDetectsRetrievalFileDrift(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("retrieval:\n  top_k: 8\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	service := NewService(Options{
		RetrievalConfigFile: path, RetrievalFileHash: "stale-hash",
	})
	report, err := service.Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	for _, check := range report.Checks {
		if check.ID == "drift.retrieval_file" {
			if check.Status != StatusWarning || check.Severity != SeverityHigh {
				t.Fatalf("drift check = %+v", check)
			}
			return
		}
	}
	t.Fatal("drift check missing")
}

func TestTestConnectionEmbeddingDimension(t *testing.T) {
	service := NewService(Options{
		EmbeddingDimension: 4,
		Embedder:           fakeEmbedder{dimension: 4},
		ProbeDeployment: func(context.Context, model.Capability) (modelregistry.ProviderTestResult, error) {
			return modelregistry.ProviderTestResult{Healthy: true}, nil
		},
	})
	result, err := service.TestConnection(context.Background(), "tenant-1", modelregistry.Actor{}, "embedding", "")
	if err != nil {
		t.Fatalf("test connection: %v", err)
	}
	if !result.Healthy || result.Dimension != 4 {
		t.Fatalf("result = %+v", result)
	}
}

func TestTestConnectionRejectsUnknownCapability(t *testing.T) {
	service := NewService(Options{
		ProbeDeployment: func(context.Context, model.Capability) (modelregistry.ProviderTestResult, error) {
			return modelregistry.ProviderTestResult{Healthy: true}, nil
		},
	})
	if _, err := service.TestConnection(context.Background(), "tenant-1", modelregistry.Actor{}, "vision", ""); err == nil {
		t.Fatal("expected capability error")
	}
}

func TestHealthReportsExternalConnectorPlugins(t *testing.T) {
	now := time.Now().UTC()
	emptyReport, err := NewService(Options{Now: func() time.Time { return now }}).Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health empty: %v", err)
	}
	for _, check := range emptyReport.Checks {
		if check.ID == "connectors.plugins" {
			t.Fatalf("connectors.plugins check should be omitted when no plugins loaded, got %+v", check)
		}
	}

	loadedReport, err := NewService(Options{
		ExternalConnectorPlugins: []string{"his_emr", "seeyon_oa"},
		Now:                      func() time.Time { return now },
	}).Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health loaded: %v", err)
	}
	var found *Check
	for i := range loadedReport.Checks {
		if loadedReport.Checks[i].ID == "connectors.plugins" {
			found = &loadedReport.Checks[i]
			break
		}
	}
	if found == nil || found.Status != StatusOK || found.Severity != SeverityInfo {
		t.Fatalf("expected connectors.plugins OK/Info check, got %+v", found)
	}
}

func TestHealthReportsSearchBackendAndExternalParser(t *testing.T) {
	now := time.Now().UTC()
	emptyReport, err := NewService(Options{Now: func() time.Time { return now }}).Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health empty: %v", err)
	}
	for _, check := range emptyReport.Checks {
		if check.ID == "search.backend" || check.ID == "parser.external" {
			t.Fatalf("optional runtime checks should be omitted when unset, got %+v", check)
		}
	}

	report, err := NewService(Options{
		SearchBackend:          "postgres_fts",
		ExternalParserProvider: "mineru",
		Now:                    func() time.Time { return now },
	}).Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health configured: %v", err)
	}
	byID := map[string]Check{}
	for _, check := range report.Checks {
		byID[check.ID] = check
	}
	if c, ok := byID["search.backend"]; !ok || c.Status != StatusOK || c.Severity != SeverityInfo {
		t.Fatalf("unexpected search.backend check: %+v (present=%v)", c, ok)
	}
	if c, ok := byID["parser.external"]; !ok || c.Status != StatusOK || c.Severity != SeverityInfo {
		t.Fatalf("unexpected parser.external check: %+v (present=%v)", c, ok)
	}

	unknownReport, err := NewService(Options{
		SearchBackend:          "unknown_search",
		ExternalParserProvider: "unknown_parser",
		Now:                    func() time.Time { return now },
	}).Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health unknown: %v", err)
	}
	byID = map[string]Check{}
	for _, check := range unknownReport.Checks {
		byID[check.ID] = check
	}
	if c := byID["search.backend"]; c.Status != StatusWarning || c.Severity != SeverityWarning {
		t.Fatalf("expected warning for unknown search.backend, got %+v", c)
	}
	if c := byID["parser.external"]; c.Status != StatusWarning || c.Severity != SeverityWarning {
		t.Fatalf("expected warning for unknown parser.external, got %+v", c)
	}
}

func TestHealthCallsModelsHealthAndCheckIndexesOnceAndChecksKBChunkingDrift(t *testing.T) {
	db := newCheckDB(t)
	now := time.Now().UTC()
	if err := db.Create(&models.Tenant{
		ID: "tenant-1", Name: "T1", RetrievalConfig: "{}", ChunkingConfig: "{}", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if err := db.Create(&models.KnowledgeBase{
		ID: "kb-chunk-drift", TenantID: "tenant-1", OwnerID: "u1", Name: "KB",
		EmbeddingDimension: 8, RetrievalConfig: "{}", ChunkingConfig: `{"overlap":1000}`,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed kb: %v", err)
	}

	var chatProbeCalls, embedProbeCalls, rerankProbeCalls, indexCheckCalls int
	reg, err := modelregistry.New(db, modelregistry.Options{
		Models: []modelregistry.Model{
			{Name: "chat-m", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}, Probe: func(context.Context) error { chatProbeCalls++; return nil }},
			{Name: "embed-m", Provider: "local", Capabilities: []model.Capability{model.CapabilityEmbedding}, Dimension: 8, Probe: func(context.Context) error { embedProbeCalls++; return nil }},
			{Name: "rerank-m", Provider: "local", Capabilities: []model.Capability{model.CapabilityRerank}, Probe: func(context.Context) error { rerankProbeCalls++; return nil }},
		},
		HealthTTL: time.Nanosecond,
		Now:       func() time.Time { return time.Now() },
	})
	if err != nil {
		t.Fatalf("new modelregistry: %v", err)
	}

	svc := NewService(Options{
		DB:                 db,
		EmbeddingDimension: 8,
		Models:             reg,
		CheckIndexes: func(context.Context) (IndexReport, error) {
			indexCheckCalls++
			return IndexReport{Indexes: []IndexStatus{{Name: "idx_8", Dimension: 8, Valid: true}}}, nil
		},
		Now: func() time.Time { return now },
	})

	report, err := svc.Health(context.Background(), "tenant-1")
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if chatProbeCalls != 1 || embedProbeCalls != 1 || rerankProbeCalls != 1 {
		t.Fatalf("expected s.models.Health called ONCE (1 probe each), got chat=%d embed=%d rerank=%d",
			chatProbeCalls, embedProbeCalls, rerankProbeCalls)
	}
	if indexCheckCalls != 1 {
		t.Fatalf("expected s.checkIndexes called ONCE per Health(), got %d", indexCheckCalls)
	}

	var drift *Check
	for i := range report.Checks {
		if report.Checks[i].ID == "drift.stored_config" {
			drift = &report.Checks[i]
			break
		}
	}
	if drift == nil || drift.Status != StatusError || !strings.Contains(drift.Detail, "knowledge_base.kb-chunk-drift.chunking") {
		t.Fatalf("expected storedDriftCheck to flag invalid kb.ChunkingConfig, got %+v", drift)
	}
}

func TestHealthReportsShadowModeDisabledTriggersWarning(t *testing.T) {
	prevMode := tenantdb.CurrentRLSMode()
	t.Cleanup(func() {
		_ = tenantdb.ConfigureRLSMode(string(prevMode))
	})

	if err := tenantdb.ConfigureRLSMode("shadow"); err != nil {
		t.Fatalf("configure shadow mode: %v", err)
	}
	now := time.Now().UTC()

	disabledReport, err := NewService(Options{
		AppEnv: "development",
		Now:    func() time.Time { return now },
		CheckDisabledShadowRLSTriggers: func(context.Context) (int64, error) {
			return 76, nil
		},
	}).Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health(disabled shadow triggers): %v", err)
	}
	var disabledCheck *Check
	for i := range disabledReport.Checks {
		if disabledReport.Checks[i].ID == "rls.mode" {
			disabledCheck = &disabledReport.Checks[i]
			break
		}
	}
	const wantMsg = "migration 0065 已默认禁用 rls_shadow_write 影子触发器，当前 shadow 模式不会记录越权写；请切换 TENANT_RLS_MODE=enforce 或显式运行 ./scripts/m13_rls_mode.sh shadow"
	if disabledCheck == nil || disabledCheck.Status != StatusWarning || disabledCheck.Severity != SeverityHigh || !strings.Contains(disabledCheck.Detail, wantMsg) {
		t.Fatalf("unexpected disabled shadow trigger check: %+v", disabledCheck)
	}

	activeReport, err := NewService(Options{
		AppEnv: "development",
		Now:    func() time.Time { return now },
		CheckDisabledShadowRLSTriggers: func(context.Context) (int64, error) {
			return 0, nil
		},
	}).Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health(active shadow triggers): %v", err)
	}
	var activeCheck *Check
	for i := range activeReport.Checks {
		if activeReport.Checks[i].ID == "rls.mode" {
			activeCheck = &activeReport.Checks[i]
			break
		}
	}
	if activeCheck == nil || activeCheck.Status != StatusWarning || strings.Contains(activeCheck.Detail, "migration 0065") {
		t.Fatalf("unexpected active shadow trigger check: %+v", activeCheck)
	}

	if err := tenantdb.ConfigureRLSMode("enforce"); err != nil {
		t.Fatalf("configure enforce mode: %v", err)
	}
	enforceReport, err := NewService(Options{
		AppEnv: "production",
		Now:    func() time.Time { return now },
	}).Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health(enforce): %v", err)
	}
	for _, c := range enforceReport.Checks {
		if c.ID == "rls.mode" && c.Status != StatusOK {
			t.Fatalf("expected rls.mode OK in enforce mode, got %+v", c)
		}
	}
}

func TestHealthReportsLocalAdminMFAWarning(t *testing.T) {
	now := time.Now().UTC()

	findCheck := func(report Report, id string) *Check {
		for i := range report.Checks {
			if report.Checks[i].ID == id {
				return &report.Checks[i]
			}
		}
		return nil
	}

	offReport, err := NewService(Options{
		AppEnv:                 "production",
		LocalAdminLoginEnabled: false,
		LocalAdminMFARequired:  false,
		Now:                    func() time.Time { return now },
	}).Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health off: %v", err)
	}
	if got := findCheck(offReport, "auth.local_admin_mfa"); got != nil {
		t.Fatalf("auth.local_admin_mfa should be omitted when local admin login is disabled, got %+v", got)
	}

	devNoMFA, err := NewService(Options{
		AppEnv:                 "development",
		LocalAdminLoginEnabled: true,
		LocalAdminMFARequired:  false,
		Now:                    func() time.Time { return now },
	}).Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health dev no mfa: %v", err)
	}
	devCheck := findCheck(devNoMFA, "auth.local_admin_mfa")
	if devCheck == nil || devCheck.Status != StatusWarning || devCheck.Severity != SeverityWarning || !strings.Contains(devCheck.Remediation, "LOCAL_ADMIN_MFA_REQUIRED=true") {
		t.Fatalf("unexpected dev local admin MFA check: %+v", devCheck)
	}

	prodNoMFA, err := NewService(Options{
		AppEnv:                 "production",
		LocalAdminLoginEnabled: true,
		LocalAdminMFARequired:  false,
		Now:                    func() time.Time { return now },
	}).Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health prod no mfa: %v", err)
	}
	prodCheck := findCheck(prodNoMFA, "auth.local_admin_mfa")
	if prodCheck == nil || prodCheck.Status != StatusWarning || prodCheck.Severity != SeverityHigh || !strings.Contains(prodCheck.Remediation, "LOCAL_ADMIN_MFA_REQUIRED=true") {
		t.Fatalf("unexpected prod local admin MFA check: %+v", prodCheck)
	}

	withMFA, err := NewService(Options{
		AppEnv:                 "production",
		LocalAdminLoginEnabled: true,
		LocalAdminMFARequired:  true,
		Now:                    func() time.Time { return now },
	}).Health(context.Background(), "")
	if err != nil {
		t.Fatalf("health with mfa: %v", err)
	}
	okCheck := findCheck(withMFA, "auth.local_admin_mfa")
	if okCheck == nil || okCheck.Status != StatusOK || okCheck.Severity != SeverityInfo {
		t.Fatalf("expected OK local admin MFA check when required, got %+v", okCheck)
	}
}
