package authz

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
	"github.com/redis/go-redis/v9"
)

const (
	defaultMaxCachedTenants = 256
	defaultRevisionCacheTTL = 2 * time.Second
)

type revisionCacheEntry struct {
	revision int64
	expires  time.Time
}

type Service struct {
	policyStore     PolicyStore
	scopeStore      ScopeStore
	auditStore      AuditStore
	membershipStore MembershipStore
	// mu guards the tenant-policy map, the revision map and the scope cache.
	// A built enforcer is immutable, so Enforce itself runs without a lock.
	mu sync.RWMutex
	// tenants holds the policy projection per tenant, keyed by tenant id.
	tenants map[string]*tenantPolicy
	// scopes is an in-process L1 cache; Redis is the optional L2 shared cache.
	scopes map[string]map[string]scopeCacheEntry
	// revisionByTenant caches each tenant's observed revision with a short TTL
	// so steady-state authorization checks avoid hitting PostgreSQL on every call
	// while still bounding staleness if a Redis invalidation message is lost.
	revisionByTenant   map[string]revisionCacheEntry
	revisionCacheTTL   time.Duration
	maxCachedTenants   int
	tenantAccessSeq    atomic.Int64
	invalidationGen    atomic.Int64
	tenantRefreshLocks sync.Map // map[string]*sync.Mutex
	redis              redis.UniversalClient
	now                func() time.Time
}

func (s *Service) effectiveRevisionCacheTTL() time.Duration {
	if s != nil && s.revisionCacheTTL > 0 {
		return s.revisionCacheTTL
	}
	return defaultRevisionCacheTTL
}

func (s *Service) tenantLock(tenantID string) *sync.Mutex {
	if v, ok := s.tenantRefreshLocks.Load(tenantID); ok {
		return v.(*sync.Mutex)
	}
	mu := &sync.Mutex{}
	actual, _ := s.tenantRefreshLocks.LoadOrStore(tenantID, mu)
	return actual.(*sync.Mutex)
}

func NewService(stores Stores) (*Service, error) {
	if _, err := newEnforcer(); err != nil {
		return nil, err
	}
	return &Service{
		policyStore:      stores.Policy,
		scopeStore:       stores.Scope,
		auditStore:       stores.Audit,
		membershipStore:  stores.Membership,
		tenants:          map[string]*tenantPolicy{},
		scopes:           map[string]map[string]scopeCacheEntry{},
		revisionByTenant: map[string]revisionCacheEntry{},
		revisionCacheTTL: defaultRevisionCacheTTL,
		maxCachedTenants: defaultMaxCachedTenants,
		now:              time.Now,
	}, nil
}

func (s *Service) Authorize(ctx context.Context, principal Principal, action, object string) (bool, error) {
	if strings.TrimSpace(principal.SubjectID) == "" || strings.TrimSpace(principal.TenantID) == "" {
		return false, apperror.ErrUnauthenticated
	}
	_, enforcer, err := s.authorizeState(ctx, principal.TenantID)
	if err != nil {
		return false, err
	}
	if !principalAllowsAction(principal, action) {
		if auditErr := s.recordAudit(ctx, principal, action, object, false, "api_key_capability_missing"); auditErr != nil {
			return false, auditErr
		}
		return false, nil
	}
	allowed, err := enforcer.Enforce(userPrincipal(principal.SubjectID), principal.TenantID, object, action)
	reason := "allowed"
	if err != nil {
		reason = err.Error()
	} else if !allowed {
		reason = "policy_denied"
	}
	if auditRequired(action, allowed) {
		if auditErr := s.recordAudit(ctx, principal, action, object, allowed, reason); auditErr != nil && err == nil {
			return false, auditErr
		}
	}
	return allowed, err
}

// AuthorizeResource is the single entry point for resource-level checks. It
// resolves the target to one policy object path, so the mapping lives here
// instead of being duplicated across services.
func (s *Service) AuthorizeResource(ctx context.Context, principal Principal, target ResourceTarget, action string) (bool, error) {
	if strings.TrimSpace(principal.SubjectID) == "" || strings.TrimSpace(principal.TenantID) == "" {
		return false, apperror.ErrUnauthenticated
	}
	if principal.CredentialType == "api_key" && len(principal.APIKeyKnowledgeBaseIDs) > 0 && target.KnowledgeBaseID != "" && !contains(principal.APIKeyKnowledgeBaseIDs, target.KnowledgeBaseID) {
		if auditRequired(action, false) {
			if auditErr := s.recordAudit(ctx, principal, action, resourcePath(target.KnowledgeBaseID), false, "api_key_kb_scope_denied"); auditErr != nil {
				return false, auditErr
			}
		}
		return false, nil
	}
	object := resourcePath(target.KnowledgeBaseID)
	if target.FolderID != "" {
		folderPath, ok, err := s.resolveFolderObjectPath(ctx, principal.TenantID, target.KnowledgeBaseID, target.FolderID)
		if err != nil {
			return false, err
		}
		if !ok {
			if auditRequired(action, false) {
				if auditErr := s.recordAudit(ctx, principal, action, folderIDPath(target.KnowledgeBaseID, target.FolderID), false, "folder_not_found"); auditErr != nil {
					return false, auditErr
				}
			}
			return false, nil
		}
		object = folderPath
	} else if target.FolderScoped {
		object = rootResourcePath(target.KnowledgeBaseID)
	}
	return s.Authorize(ctx, principal, action, object)
}

// AuthorizeKnowledgeBases checks the collection-level action used when
// creating a knowledge base, before a resource id exists.
func (s *Service) AuthorizeKnowledgeBases(ctx context.Context, principal Principal, action string) (bool, error) {
	return s.Authorize(ctx, principal, action, "/knowledge-bases")
}

func resourcePath(id string) string { return "/knowledge-bases/" + id }

func rootResourcePath(kbID string) string { return "/knowledge-bases/" + kbID + "/root" }

func folderIDPath(kbID, folderID string) string {
	return "/knowledge-bases/" + kbID + "/folders/" + folderID
}

func folderPathObject(kbID, materializedPath string) string {
	return "/knowledge-bases/" + kbID + "/folders" + materializedPath
}

func folderSubtreePattern(kbID, materializedPath string) string {
	return "/knowledge-bases/" + kbID + "/folders" + materializedPath + "*"
}

func (s *Service) resolveFolderObjectPath(ctx context.Context, tenantID, knowledgeBaseID, folderID string) (string, bool, error) {
	policy, _, err := s.authorizeStatePolicy(ctx, tenantID)
	if err != nil {
		return "", false, err
	}
	if meta, ok := policy.folderPaths[folderID]; ok && meta.KnowledgeBaseID == knowledgeBaseID {
		return folderPathObject(knowledgeBaseID, meta.Path), true, nil
	}
	if loader, ok := s.policyStore.(FolderPathLoader); ok {
		path, found, err := loader.LoadFolderPath(ctx, tenantID, knowledgeBaseID, folderID)
		if err != nil {
			return "", false, err
		}
		if found {
			return folderPathObject(knowledgeBaseID, path), true, nil
		}
	}
	return "", false, nil
}

func capabilitiesForRole(role string) []string {
	switch role {
	case "owner", "admin":
		// tenant:admin marks the tenant-wide operator surface. It is derived from
		// the session role only; API keys cannot carry it (see KnownCapability).
		return []string{"knowledge_base:read", "knowledge_base:write", "knowledge_base:delete", "knowledge_base:manage_members", "tenant:admin"}
	case "member", "editor":
		return []string{"knowledge_base:read", "knowledge_base:write"}
	default:
		return []string{"knowledge_base:read"}
	}
}

// KnownCapability is the closed set an API key may carry. "chat" and
// "mcp:write" are separate opt-in capabilities because generation and MCP
// workspace mutation carry distinct risk surfaces.
func KnownCapability(capability string) bool {
	switch capability {
	case "knowledge_base:read", "knowledge_base:write", "knowledge_base:delete", "knowledge_base:manage_members", "chat", mcptools.CapabilityWrite:
		return true
	default:
		return false
	}
}

// KnownMCPTool reports whether tool is part of the closed set of first-party
// MCP tools assignable to API-key allowlists.
func KnownMCPTool(tool string) bool {
	return mcptools.IsKnownTool(tool)
}

// KnownMCPTools returns all supported first-party MCP tool names.
func KnownMCPTools() []string {
	return mcptools.AllTools()
}

func principalAllowsAction(principal Principal, action string) bool {
	if principal.CredentialType != "api_key" {
		return true
	}
	if len(principal.Capabilities) == 0 {
		return false
	}
	required := ""
	switch action {
	case "read":
		required = "knowledge_base:read"
	case "write":
		required = "knowledge_base:write"
	case "delete":
		required = "knowledge_base:delete"
	case "manage_members":
		required = "knowledge_base:manage_members"
	default:
		return false
	}
	return contains(principal.Capabilities, required)
}

func contains(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}

func intersect(left, right []string) []string {
	result := make([]string, 0, len(left))
	for _, value := range left {
		if contains(right, value) {
			result = append(result, value)
		}
	}
	return result
}

func nowUTC() time.Time { return time.Now().UTC() }
