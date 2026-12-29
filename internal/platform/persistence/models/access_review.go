package models

import "time"

// AccessReviewCampaign is a periodic or ad-hoc compliance review of tenant or
// knowledge-base access grants (B33).
type AccessReviewCampaign struct {
	ID          string     `gorm:"primaryKey;size:64" json:"id"`
	TenantID    string     `gorm:"size:64;not null;index" json:"tenantId"`
	Name        string     `gorm:"size:255;not null" json:"name"`
	Description string     `gorm:"type:text;not null;default:''" json:"description"`
	ScopeType   string     `gorm:"column:scope_type;size:32;not null" json:"scopeType"`
	ScopeID     string     `gorm:"column:scope_id;size:64;not null;default:''" json:"scopeId"`
	Cycle       string     `gorm:"size:32;not null;default:'quarterly'" json:"cycle"`
	ReviewerID  string     `gorm:"column:reviewer_id;size:64;not null" json:"reviewerId"`
	DueAt       time.Time  `gorm:"column:due_at;not null" json:"dueAt"`
	StaleDays   int        `gorm:"column:stale_days;not null;default:90" json:"staleDays"`
	Status      string     `gorm:"size:32;not null;default:'OPEN'" json:"status"`
	CreatedBy   string     `gorm:"column:created_by;size:64;not null" json:"createdBy"`
	CompletedBy *string    `gorm:"column:completed_by;size:64" json:"completedBy,omitempty"`
	CompletedAt *time.Time `gorm:"column:completed_at" json:"completedAt,omitempty"`
	CreatedAt   time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt   time.Time  `gorm:"not null" json:"updatedAt"`
}

func (AccessReviewCampaign) TableName() string { return "access_review_campaigns" }

// AccessReviewItem is one point-in-time snapshotted grant inside a campaign.
// SnapshotJSON never contains secret hashes or plaintext credentials.
type AccessReviewItem struct {
	ID                 string     `gorm:"primaryKey;size:64" json:"id"`
	TenantID           string     `gorm:"size:64;not null;index" json:"tenantId"`
	CampaignID         string     `gorm:"column:campaign_id;size:64;not null;index" json:"campaignId"`
	SubjectType        string     `gorm:"column:subject_type;size:32;not null" json:"subjectType"`
	SubjectID          string     `gorm:"column:subject_id;size:128;not null" json:"subjectId"`
	SubjectLabel       string     `gorm:"column:subject_label;size:255;not null;default:''" json:"subjectLabel"`
	KnowledgeBaseID    string     `gorm:"column:knowledge_base_id;size:64;not null;default:''" json:"knowledgeBaseId"`
	FolderID           string     `gorm:"column:folder_id;size:64;not null;default:''" json:"folderId"`
	GrantedRole        string     `gorm:"column:granted_role;size:64;not null;default:''" json:"grantedRole"`
	SnapshotJSON       string     `gorm:"column:snapshot_json;type:jsonb;not null;default:'{}'" json:"snapshotJson"`
	RiskFlags          string     `gorm:"column:risk_flags;type:jsonb;not null;default:'[]'" json:"riskFlags"`
	Decision           string     `gorm:"size:32;not null;default:'PENDING'" json:"decision"`
	DecisionReason     string     `gorm:"column:decision_reason;type:text;not null;default:''" json:"decisionReason"`
	ExceptionExpiresAt *time.Time `gorm:"column:exception_expires_at" json:"exceptionExpiresAt,omitempty"`
	DecidedBy          *string    `gorm:"column:decided_by;size:64" json:"decidedBy,omitempty"`
	DecidedAt          *time.Time `gorm:"column:decided_at" json:"decidedAt,omitempty"`
	CreatedAt          time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt          time.Time  `gorm:"not null" json:"updatedAt"`
}

func (AccessReviewItem) TableName() string { return "access_review_items" }
