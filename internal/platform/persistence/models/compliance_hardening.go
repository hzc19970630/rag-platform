package models

import "time"

// AuditChainHead tracks the latest tamper-evident hash chain position and
// retention anchor for one tenant.
type AuditChainHead struct {
	TenantID          string     `gorm:"column:tenant_id;primaryKey;size:64" json:"tenantId"`
	LastSeq           int64      `gorm:"column:last_seq;not null;default:0" json:"lastSeq"`
	LastHash          string     `gorm:"column:last_hash;size:64;not null;default:''" json:"lastHash"`
	AnchorSeq         int64      `gorm:"column:anchor_seq;not null;default:0" json:"anchorSeq"`
	AnchorHash        string     `gorm:"column:anchor_hash;size:64;not null;default:''" json:"anchorHash"`
	LastVerifiedSeq   int64      `gorm:"column:last_verified_seq;not null;default:0" json:"lastVerifiedSeq"`
	LastVerifiedAt    *time.Time `gorm:"column:last_verified_at" json:"lastVerifiedAt,omitempty"`
	LastVerifiedValid *bool      `gorm:"column:last_verified_valid" json:"lastVerifiedValid,omitempty"`
	UpdatedAt         time.Time  `gorm:"column:updated_at;not null" json:"updatedAt"`
}

func (AuditChainHead) TableName() string { return "audit_chain_heads" }

// AuditChainCheckpoint records a hash-chain truncation anchor whenever expired
// audit rows are legally purged by the retention sweep.
type AuditChainCheckpoint struct {
	ID          string    `gorm:"column:id;primaryKey;size:64" json:"id"`
	TenantID    string    `gorm:"column:tenant_id;size:64;not null;index" json:"tenantId"`
	PurgedUpTo  int64     `gorm:"column:purged_up_to_seq;not null" json:"purgedUpToSeq"`
	AnchorHash  string    `gorm:"column:anchor_hash;size:64;not null" json:"anchorHash"`
	PurgedCount int64     `gorm:"column:purged_count;not null;default:0" json:"purgedCount"`
	CreatedAt   time.Time `gorm:"column:created_at;not null" json:"createdAt"`
}

func (AuditChainCheckpoint) TableName() string { return "audit_chain_checkpoints" }

// DLPPolicy stores tenant-default (knowledge_base_id="") or knowledge-base
// override PII/DLP masking and blocking rules.
type DLPPolicy struct {
	ID              string    `gorm:"column:id;primaryKey;size:64" json:"id"`
	TenantID        string    `gorm:"column:tenant_id;size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID string    `gorm:"column:knowledge_base_id;size:64;not null;default:''" json:"knowledgeBaseId"`
	Enabled         bool      `gorm:"column:enabled;not null;default:false" json:"enabled"`
	Mode            string    `gorm:"column:mode;size:24;not null;default:'mask'" json:"mode"`
	ApplyOnIngest   bool      `gorm:"column:apply_on_ingest;not null" json:"applyOnIngest"`
	ApplyOnQuery    bool      `gorm:"column:apply_on_query;not null" json:"applyOnQuery"`
	ApplyOnOutput   bool      `gorm:"column:apply_on_output;not null" json:"applyOnOutput"`
	BuiltinRules    string    `gorm:"column:builtin_rules;type:jsonb;not null;default:'[]'" json:"builtinRules"`
	CustomRules     string    `gorm:"column:custom_rules;type:jsonb;not null;default:'[]'" json:"customRules"`
	UpdatedBy       string    `gorm:"column:updated_by;size:64;not null" json:"updatedBy"`
	CreatedAt       time.Time `gorm:"column:created_at;not null" json:"createdAt"`
	UpdatedAt       time.Time `gorm:"column:updated_at;not null" json:"updatedAt"`
}

func (DLPPolicy) TableName() string { return "dlp_policies" }

// TenantEgressPolicy stores an optional tenant-level narrowing allowlist that
// is intersected with the deployment MODEL_EGRESS_ALLOWLIST.
type TenantEgressPolicy struct {
	TenantID       string    `gorm:"column:tenant_id;primaryKey;size:64" json:"tenantId"`
	Enabled        bool      `gorm:"column:enabled;not null;default:false" json:"enabled"`
	AllowedHosts   string    `gorm:"column:allowed_hosts;type:jsonb;not null;default:'[]'" json:"allowedHosts"`
	DenyPrivateIPs bool      `gorm:"column:deny_private_ips;not null;default:false" json:"denyPrivateIps"`
	RequireHTTPS   bool      `gorm:"column:require_https;not null;default:false" json:"requireHttps"`
	UpdatedBy      string    `gorm:"column:updated_by;size:64;not null" json:"updatedBy"`
	CreatedAt      time.Time `gorm:"column:created_at;not null" json:"createdAt"`
	UpdatedAt      time.Time `gorm:"column:updated_at;not null" json:"updatedAt"`
}

func (TenantEgressPolicy) TableName() string { return "tenant_egress_policies" }
