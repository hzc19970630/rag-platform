package ingestion

import (
	"context"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func visionCacheKey(contentHash string, page OCRPage) (string, int) {
	if page.SourcePath != "" && page.Reason != "mixed_pdf_layout" {
		if len(page.Content) > 0 {
			return "img:" + hashBytes(page.Content), 0
		}
		return "img:" + hashString(contentHash+"\x00"+page.SourcePath), 0
	}
	return contentHash, page.PageNumber
}

// cachedAny looks up cached OCR transcriptions across all candidate models
// (both VLM and offline CPU OCR) in a single SQL query and returns the
// highest-priority candidate's cached text.
func (t *visionOCRTranscriber) cachedAny(ctx context.Context, tenantID, contentHash string, page int, candidates []string, promptVersion string) (string, string, bool) {
	if t.db == nil || strings.TrimSpace(contentHash) == "" || len(candidates) == 0 {
		return "", "", false
	}
	queryModels := make([]string, 0, len(candidates)+2)
	seenModels := make(map[string]struct{}, len(candidates)+2)
	addModel := func(name string) {
		if _, dup := seenModels[name]; !dup {
			seenModels[name] = struct{}{}
			queryModels = append(queryModels, name)
		}
	}
	hasOffline, hasVLM := false, false
	for _, c := range candidates {
		if modelregistry.IsOfflineOCRModel(c) {
			hasOffline = true
			addModel(c)
			if strings.EqualFold(c, modelregistry.OfflineOCRModelName("auto")) {
				addModel(modelregistry.OfflineOCRModelName("rapidocr"))
				addModel(modelregistry.OfflineOCRModelName("tesseract"))
			}
		} else {
			hasVLM = true
			addModel(c)
		}
	}
	versions := make([]string, 0, 2)
	if hasVLM {
		versions = append(versions, promptVersion)
	}
	if hasOffline {
		versions = append(versions, offlineOCRPromptVersion)
	}
	var entries []models.OcrCache
	err := tenantdb.MustScoped(t.db.WithContext(ctx), tenantID).
		Select("model", "prompt_version", "text").
		Where("content_hash = ? AND page = ? AND prompt_version IN ? AND model IN ?",
			contentHash, page, versions, queryModels).
		Find(&entries).Error
	if err != nil || len(entries) == 0 {
		return "", "", false
	}
	type cacheKey struct {
		model         string
		promptVersion string
	}
	byKey := make(map[cacheKey]string, len(entries))
	for _, entry := range entries {
		byKey[cacheKey{model: entry.Model, promptVersion: entry.PromptVersion}] = entry.Text
	}
	for _, candidate := range candidates {
		if modelregistry.IsOfflineOCRModel(candidate) {
			checkList := []string{candidate}
			if strings.EqualFold(candidate, modelregistry.OfflineOCRModelName("auto")) {
				checkList = []string{
					modelregistry.OfflineOCRModelName("rapidocr"),
					modelregistry.OfflineOCRModelName("tesseract"),
					candidate,
				}
			}
			for _, m := range checkList {
				if text, ok := byKey[cacheKey{model: m, promptVersion: offlineOCRPromptVersion}]; ok {
					return text, m, true
				}
			}
			continue
		}
		if text, ok := byKey[cacheKey{model: candidate, promptVersion: promptVersion}]; ok {
			return text, candidate, true
		}
	}
	return "", "", false
}

func (t *visionOCRTranscriber) store(ctx context.Context, tenantID, contentHash string, page int, modelName, promptVersion, text string, promptTokens, completionTokens int, overwrite bool) error {
	if t.db == nil || strings.TrimSpace(contentHash) == "" {
		return nil
	}
	now := time.Now()
	entry := models.OcrCache{
		TenantID: tenantID, ContentHash: contentHash, Page: page,
		Model: modelName, PromptVersion: promptVersion, Text: text,
		PromptTokens: promptTokens, CompletionTokens: completionTokens,
		CreatedAt: now, UpdatedAt: now,
	}
	onConflict := clause.OnConflict{DoNothing: true}
	if overwrite {
		onConflict = clause.OnConflict{
			Columns: []clause.Column{
				{Name: "tenant_id"}, {Name: "content_hash"}, {Name: "page"},
				{Name: "model"}, {Name: "prompt_version"},
			},
			DoUpdates: clause.Assignments(map[string]any{
				"text":              text,
				"prompt_tokens":     promptTokens,
				"completion_tokens": completionTokens,
				"updated_at":        now,
			}),
		}
	}
	return tenantdb.InTx(ctx, t.db, tenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, tenantID).Clauses(onConflict).Create(&entry).Error
	})
}
