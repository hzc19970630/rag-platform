package ingestion

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func TestIndexEstimateAndModeSwitch(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	service.SetIndexingBudget(600, 2)
	ctx := context.Background()
	principal := ownerPrincipal()
	now := time.Now().UTC()
	if err := db.Create(&models.TableAsset{
		ID: "tbl-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-a", DocumentVersionID: "ver-1",
		Sheet: "Sheet1", RowCount: 100, ColumnCount: 2,
		MaterializeStatus: MaterializeStatusReady, MaterializedRows: 100, ByteSize: 2048, MaterializedAt: &now,
	}).Error; err != nil {
		t.Fatalf("seed table asset: %v", err)
	}
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Updates(map[string]any{
		"index_mode": IndexModeLexical, "total_rows": 100, "total_sheets": 1,
	}).Error; err != nil {
		t.Fatalf("seed version coverage: %v", err)
	}
	for index := 0; index < 4; index++ {
		if err := db.Create(&models.Chunk{
			ID: "chunk-est-" + string(rune('a'+index)), TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentVersionID: "ver-1", ParentID: "parent-1", Ordinal: index, Content: "row data row data",
			ContentHash: "hash", Status: StatusEmbedded, IndexRole: IndexRoleKeyword,
		}).Error; err != nil {
			t.Fatalf("seed chunk: %v", err)
		}
	}
	estimate, err := service.IndexEstimate(ctx, principal, "doc-a")
	if err != nil {
		t.Fatalf("estimate: %v", err)
	}
	if estimate.IndexMode != IndexModeLexical || estimate.TotalRows != 100 || estimate.TableCount != 1 {
		t.Fatalf("estimate = %+v", estimate)
	}
	if estimate.DeepEstimatedTokens <= 0 || estimate.DeepEstimatedMinutes < 1 {
		t.Fatalf("estimate tokens/minutes = %+v", estimate)
	}
	if estimate.MaterializeReadySheets != 1 || estimate.MaterializeMissingSheets != 0 ||
		estimate.MaterializeRows != 100 || estimate.MaterializeBytes != 2048 {
		t.Fatalf("materialize summary = %+v", estimate)
	}
	if sheet := estimate.Sheets[0]; sheet.MaterializeStatus != MaterializeStatusReady || sheet.MaterializedRows != 100 || sheet.ByteSize != 2048 {
		t.Fatalf("sheet materialize coverage = %+v", sheet)
	}
	if _, err := service.SetIndexMode(ctx, principal, "doc-a", "bogus"); err == nil {
		t.Fatalf("unsupported mode must fail")
	}
	switched, err := service.SetIndexMode(ctx, principal, "doc-a", IndexModeStandard)
	if err != nil {
		t.Fatalf("switch mode: %v", err)
	}
	if switched.Version.IndexMode != IndexModeStandard {
		t.Fatalf("candidate version index mode = %s, want %s", switched.Version.IndexMode, IndexModeStandard)
	}
	var document models.Document
	if err := db.First(&document, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("reload document: %v", err)
	}
	// While doc-a is live (EVIDENCE_READY), SetIndexMode must not eagerly
	// overwrite documents.index_mode before StageIndex cuts over.
	if document.IndexMode == IndexModeStandard {
		t.Fatalf("document index mode was overwritten prematurely before cutover: %s", document.IndexMode)
	}
}

func TestSetIndexModeRejectsDeepWithoutFullStorage(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	ctx := context.Background()
	principal := ownerPrincipal()
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").
		Update("storage_mode", StorageModeSampled).Error; err != nil {
		t.Fatalf("mark sampled: %v", err)
	}
	if _, err := service.SetIndexMode(ctx, principal, "doc-a", IndexModeDeep); err == nil || !strings.Contains(err.Error(), "deep_index_requires_full_storage") {
		t.Fatalf("deep switch on sampled version = %v", err)
	}
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").
		Update("storage_mode", StorageModeFull).Error; err != nil {
		t.Fatalf("restore full: %v", err)
	}
	if _, err := service.SetIndexMode(ctx, principal, "doc-a", IndexModeDeep); err != nil {
		t.Fatalf("deep switch on full version: %v", err)
	}
}
