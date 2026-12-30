package confighealth

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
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
