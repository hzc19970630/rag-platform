package models

import "time"

// OcrCache stores one vision transcription per (tenant, content hash, page,
// model, prompt version). Rebuilds and re-uploads reuse it instead of paying
// the model twice; the tenant column keeps cached page text scoped to its
// owner.
type OcrCache struct {
	ID               uint64    `gorm:"primaryKey;autoIncrement" json:"id"`
	TenantID         string    `gorm:"column:tenant_id;size:64;not null;index;uniqueIndex:ocr_cache_key_unique" json:"tenantId"`
	ContentHash      string    `gorm:"column:content_hash;size:128;not null;uniqueIndex:ocr_cache_key_unique" json:"contentHash"`
	Page             int       `gorm:"not null;uniqueIndex:ocr_cache_key_unique" json:"page"`
	Model            string    `gorm:"size:128;not null;uniqueIndex:ocr_cache_key_unique" json:"model"`
	PromptVersion    string    `gorm:"column:prompt_version;size:64;not null;uniqueIndex:ocr_cache_key_unique" json:"promptVersion"`
	Text             string    `gorm:"type:text;not null" json:"text"`
	PromptTokens     int       `gorm:"column:prompt_tokens;not null;default:0" json:"promptTokens"`
	CompletionTokens int       `gorm:"column:completion_tokens;not null;default:0" json:"completionTokens"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

func (OcrCache) TableName() string { return "ocr_cache" }
