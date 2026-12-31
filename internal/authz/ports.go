package authz

import (
	"context"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

// SourceACLDiscoveryGrant summarizes one distinct principal with at least one
// per-document source ACL grant in a knowledge base so Casbin permits KB-level
// read discovery without materializing per-document rules in memory.
type SourceACLDiscoveryGrant struct {
	KnowledgeBaseID string
	PrincipalType   string
	PrincipalID     string
}

// TenantPolicyData is the tenant-scoped input of the Casbin projection. It is
// loaded in one place so the policy builder itself stays pure.
type TenantPolicyData struct {
	Memberships          []models.Membership
	KnowledgeBases       []models.KnowledgeBase
	KnowledgeBaseMembers []models.KnowledgeBaseMember
	Folders              []models.Folder
	FolderACLEntries     []models.FolderACLEntry
	Departments          []models.Department
	DepartmentMembers    []models.DepartmentMember
	SCIMGroupMembers     []models.SCIMGroupMember
	SourceACLGrants      []SourceACLDiscoveryGrant
}

// PolicyStore owns the membership projection and the authorization revision.
type PolicyStore interface {
	LoadTenantPolicy(ctx context.Context, tenantID string) (TenantPolicyData, error)
	CurrentRevision(ctx context.Context, tenantID string) (int64, error)
	BumpRevision(ctx context.Context, tenantID string) (int64, error)
}

// FolderPathLoader is an optional extension of PolicyStore that resolves one
// folder's materialized path on demand when a folder was just created outside
// a cached tenant policy snapshot.
type FolderPathLoader interface {
	LoadFolderPath(ctx context.Context, tenantID, knowledgeBaseID, folderID string) (string, bool, error)
}

// ScopeSubject is the persisted half of a scope: the role and the knowledge
// bases the subject can read (plus optional folder-level narrowing/write sets
// and D4 per-document source ACL metadata). API-key narrowing stays in the service.
type ScopeSubject struct {
	Role                   string
	KnowledgeBaseIDs       []string
	FolderScopes           map[string]FolderAccess
	WritableFolderIDs      map[string][]string
	BypassSourceACL        bool
	EffectiveDepartmentIDs []string
	EffectiveGroupIDs      []string
	SourceACLRestrictedKBs map[string]bool
	SourceACLOnlyKBs       map[string]bool
}

// ScopeStore resolves the role-derived scope for one subject.
type ScopeStore interface {
	Subject(ctx context.Context, tenantID, userID string) (ScopeSubject, bool, error)
}

// ResourceFolderResolver resolves chunk or document ids to their owning folder
// id for FilterReadable when a caller's scope is narrowed by folder ACLs.
type ResourceFolderResolver interface {
	ResolveResourceFolders(ctx context.Context, tenantID string, chunkIDs, documentIDs []string) (chunkFolders, documentFolders map[string]string, err error)
}

// ResourceAccessMeta carries both folder ownership and D4 source-ACL status
// for one chunk or document resolved in a batched query.
type ResourceAccessMeta struct {
	KnowledgeBaseID   string
	FolderID          string
	SourceACLEnforced bool
	SourceACLAllowed  bool
}

// ResourceAccessResolver extends ResourceFolderResolver with batched D4
// document_source_acls enforcement for FilterReadable / CanRead.
type ResourceAccessResolver interface {
	ResolveResourceAccess(ctx context.Context, scope AuthorizationScope, chunkIDs, documentIDs []string) (chunkMeta, docMeta map[string]ResourceAccessMeta, err error)
}

// AuditFilter carries the already-authorized filters of one audit query.
type AuditFilter struct {
	ActorID      string
	Action       string
	ResourceType string
	ResourceID   string
	Allowed      *bool
	From         *time.Time
	To           *time.Time
	Limit        int
	Offset       int
}

// AuditChainStore is an optional extension of AuditStore implemented by
// PostgresAuditStore for tamper-evident hash chain verification and streaming
// signed exports (B8).
type AuditChainStore interface {
	LoadChainHead(ctx context.Context, tenantID string) (models.AuditChainHead, bool, error)
	UpdateChainVerification(ctx context.Context, tenantID string, verifiedSeq int64, verifiedAt time.Time, valid bool) error
	CountLegacyAudit(ctx context.Context, tenantID string) (int64, error)
	ListChainedBatch(ctx context.Context, tenantID string, afterSeq int64, limit int) ([]models.AuditLog, error)
	ListExportBatch(ctx context.Context, tenantID string, filter AuditFilter, afterID uint64, limit int) ([]models.AuditLog, error)
}

// AuditStore owns the audit trail: membership role lookup for visibility,
// bounded queries, retention purge and append.
type AuditStore interface {
	MemberRole(ctx context.Context, tenantID, userID string) (string, bool, error)
	List(ctx context.Context, tenantID string, filter AuditFilter) ([]models.AuditLog, error)
	Count(ctx context.Context, tenantID string, filter AuditFilter) (int64, error)
	Purge(ctx context.Context, before time.Time, limit int) (int64, error)
	Create(ctx context.Context, entry models.AuditLog) error
}

// MembershipStore owns tenant membership reads and the two mutations that must
// revoke sessions in the same transaction.
type MembershipStore interface {
	List(ctx context.Context, tenantID string) ([]TenantMemberView, error)
	FindUser(ctx context.Context, userID string) (models.User, bool, error)
	Find(ctx context.Context, tenantID, userID string) (models.Membership, bool, error)
	Save(ctx context.Context, membership models.Membership) error
	CountOwners(ctx context.Context, tenantID string) (int64, error)
	UpdateRole(ctx context.Context, tenantID, userID, role string, revokeSessions bool) error
	Remove(ctx context.Context, tenantID, userID string) error
}

// Stores bundles the persistence ports the authorization service needs. The
// service never sees a *gorm.DB.
type Stores struct {
	Policy     PolicyStore
	Scope      ScopeStore
	Audit      AuditStore
	Membership MembershipStore
}
