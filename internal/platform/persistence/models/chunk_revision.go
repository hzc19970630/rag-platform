package models

import "time"

// ChunkRevision stores one immutable text snapshot of a child chunk so manual
// edits and rollbacks never overwrite historical cited evidence in place.
type ChunkRevision struct {
	ID              string    `gorm:"primaryKey;size:128" json:"id"`
	TenantID        string    `gorm:"column:tenant_id;size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID string    `gorm:"column:knowledge_base_id;size:64;not null;index" json:"knowledgeBaseId"`
	ChunkID         string    `gorm:"column:chunk_id;size:96;not null;index" json:"chunkId"`
	Revision        int       `gorm:"not null" json:"revision"`
	Content         string    `gorm:"type:text;not null" json:"content"`
	ContentHash     string    `gorm:"column:content_hash;size:64;not null" json:"contentHash"`
	Editor          string    `gorm:"size:64;not null;default:''" json:"editor"`
	Reason          string    `gorm:"type:text;not null;default:''" json:"reason"`
	CreatedAt       time.Time `gorm:"not null" json:"createdAt"`
}

func (ChunkRevision) TableName() string { return "chunk_revisions" }
