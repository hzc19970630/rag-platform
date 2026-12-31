package authz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
)

const (
	scopeCacheTTL  = 30 * time.Second
	scopeRedisTTL  = 30 * time.Second
	scopeCacheSize = 4096
)

type scopeCacheEntry struct {
	scope   AuthorizationScope
	expires time.Time
}

func (s *Service) BuildScope(ctx context.Context, principal Principal, target QueryTarget) (AuthorizationScope, error) {
	if strings.TrimSpace(principal.SubjectID) == "" || strings.TrimSpace(principal.TenantID) == "" {
		return AuthorizationScope{}, apperror.ErrUnauthenticated
	}
	revision, err := s.currentRevision(ctx, principal.TenantID)
	if err != nil {
		return AuthorizationScope{}, err
	}
	if cached, ok := s.cachedScope(ctx, principal, target, revision); ok {
		return cached, nil
	}
	subject, ok, err := s.scopeStore.Subject(ctx, principal.TenantID, principal.SubjectID)
	if err != nil {
		return AuthorizationScope{}, err
	}
	if !ok {
		return AuthorizationScope{}, apperror.ErrForbidden
	}
	ids := append([]string(nil), subject.KnowledgeBaseIDs...)
	// An API key cannot widen its owner's access. Intersect the key's own scope
	// with the role-derived scope, so revoking a membership or KB grant removes
	// access even when the key itself is still active.
	if len(principal.APIKeyKnowledgeBaseIDs) > 0 {
		ids = intersect(ids, principal.APIKeyKnowledgeBaseIDs)
	}
	if target.KnowledgeBaseID != "" && !contains(ids, target.KnowledgeBaseID) {
		return AuthorizationScope{}, apperror.ErrForbidden
	}
	if len(target.KnowledgeBaseIDs) > 0 {
		allowedSet := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			allowedSet[id] = struct{}{}
		}
		for _, requestedKB := range target.KnowledgeBaseIDs {
			trimmed := strings.TrimSpace(requestedKB)
			if trimmed == "" {
				continue
			}
			if _, ok := allowedSet[trimmed]; !ok {
				return AuthorizationScope{}, apperror.ErrForbidden
			}
		}
	}
	capabilities := capabilitiesForRole(subject.Role)
	if principal.CredentialType == "api_key" {
		capabilities = intersect(capabilities, principal.Capabilities)
		for _, capability := range principal.Capabilities {
			if capability == "chat" && !contains(capabilities, capability) {
				capabilities = append(capabilities, capability)
			}
			if capability == "mcp:write" && (contains(capabilities, "knowledge_base:write") || contains(capabilities, "knowledge_base:manage_members")) && !contains(capabilities, capability) {
				capabilities = append(capabilities, capability)
			}
		}
	}
	var folderScopes map[string]FolderAccess
	if len(subject.FolderScopes) > 0 {
		for _, kbID := range ids {
			if access, ok := subject.FolderScopes[kbID]; ok {
				if folderScopes == nil {
					folderScopes = make(map[string]FolderAccess)
				}
				folderScopes[kbID] = cloneFolderAccess(access)
			}
		}
	}
	var writableFolders map[string][]string
	allowFolderWrite := principal.CredentialType != "api_key" || contains(principal.Capabilities, "knowledge_base:write")
	if allowFolderWrite && len(subject.WritableFolderIDs) > 0 {
		for _, kbID := range ids {
			if folderIDs := subject.WritableFolderIDs[kbID]; len(folderIDs) > 0 {
				if writableFolders == nil {
					writableFolders = make(map[string][]string)
				}
				writableFolders[kbID] = append([]string(nil), folderIDs...)
			}
		}
	}
	var sourceACLRestricted map[string]bool
	if !subject.BypassSourceACL && len(subject.SourceACLRestrictedKBs) > 0 {
		for _, kbID := range ids {
			if subject.SourceACLRestrictedKBs[kbID] {
				if sourceACLRestricted == nil {
					sourceACLRestricted = make(map[string]bool)
				}
				sourceACLRestricted[kbID] = true
			}
		}
	}
	var sourceACLOnly map[string]bool
	if !subject.BypassSourceACL && len(subject.SourceACLOnlyKBs) > 0 {
		for _, kbID := range ids {
			if subject.SourceACLOnlyKBs[kbID] {
				if sourceACLOnly == nil {
					sourceACLOnly = make(map[string]bool)
				}
				sourceACLOnly[kbID] = true
			}
		}
	}
	scope := AuthorizationScope{
		SubjectID:              principal.SubjectID,
		TenantID:               principal.TenantID,
		CredentialType:         principal.CredentialType,
		KnowledgeBaseIDs:       ids,
		ResourceIDs:            ids,
		Capabilities:           capabilities,
		ACLVersion:             fmt.Sprintf("tenant:%s:%d", principal.TenantID, revision),
		FolderScopes:           folderScopes,
		WritableFolderIDs:      writableFolders,
		BypassSourceACL:        subject.BypassSourceACL,
		EffectiveDepartmentIDs: append([]string(nil), subject.EffectiveDepartmentIDs...),
		EffectiveGroupIDs:      append([]string(nil), subject.EffectiveGroupIDs...),
		SourceACLRestrictedKBs: sourceACLRestricted,
		SourceACLOnlyKBs:       sourceACLOnly,
	}
	s.storeScope(ctx, principal, target, revision, scope)
	return scope, nil
}

func scopeCacheKey(principal Principal, target QueryTarget, revision int64) string {
	if len(target.KnowledgeBaseIDs) == 0 {
		return fmt.Sprintf("%s|%s|%s|%d", principal.TenantID, principal.SubjectID, target.KnowledgeBaseID, revision)
	}
	normalized := make([]string, 0, len(target.KnowledgeBaseIDs))
	for _, id := range target.KnowledgeBaseIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			normalized = append(normalized, trimmed)
		}
	}
	sort.Strings(normalized)
	return fmt.Sprintf("%s|%s|%s|%s|%d", principal.TenantID, principal.SubjectID, target.KnowledgeBaseID, strings.Join(normalized, ","), revision)
}

func redisScopeKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "authz:scope:" + hex.EncodeToString(sum[:])
}

// cachedScope checks the in-process L1 cache and then the optional Redis L2
// cache. API keys bypass both because their scope depends on credential
// capabilities and knowledge-base allowlists, which are cheaper to rebuild than
// to fingerprint safely.
func (s *Service) cachedScope(ctx context.Context, principal Principal, target QueryTarget, revision int64) (AuthorizationScope, bool) {
	if principal.CredentialType == "api_key" {
		return AuthorizationScope{}, false
	}
	key := scopeCacheKey(principal, target, revision)
	now := s.currentTime()
	s.mu.RLock()
	entry, ok := s.scopes[principal.TenantID][key]
	s.mu.RUnlock()
	if ok && now.Before(entry.expires) {
		return cloneScope(entry.scope), true
	}
	if ok {
		s.mu.Lock()
		delete(s.scopes[principal.TenantID], key)
		s.mu.Unlock()
	}
	s.mu.RLock()
	client := s.redis
	s.mu.RUnlock()
	if client == nil {
		return AuthorizationScope{}, false
	}
	opCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	raw, err := client.Get(opCtx, redisScopeKey(key)).Bytes()
	if err != nil {
		return AuthorizationScope{}, false
	}
	var scope AuthorizationScope
	if err := json.Unmarshal(raw, &scope); err != nil {
		return AuthorizationScope{}, false
	}
	s.mu.Lock()
	s.putScopeLocked(principal.TenantID, key, scope, now)
	s.mu.Unlock()
	return cloneScope(scope), true
}

func (s *Service) storeScope(ctx context.Context, principal Principal, target QueryTarget, revision int64, scope AuthorizationScope) {
	if principal.CredentialType == "api_key" {
		return
	}
	key := scopeCacheKey(principal, target, revision)
	now := s.currentTime()
	s.mu.Lock()
	s.putScopeLocked(principal.TenantID, key, scope, now)
	client := s.redis
	s.mu.Unlock()
	if client == nil {
		return
	}
	raw, err := json.Marshal(scope)
	if err != nil {
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	_ = client.Set(opCtx, redisScopeKey(key), raw, scopeRedisTTL).Err()
}

// putScopeLocked is called with s.mu held. Both the per-tenant entry cap and
// the outer tenant-key cap keep revision/tenant churn from growing the map
// without bound; the TTL does the normal cleanup.
func (s *Service) putScopeLocked(tenantID, key string, scope AuthorizationScope, now time.Time) {
	if s.scopes == nil {
		s.scopes = map[string]map[string]scopeCacheEntry{}
	}
	tenantScopes, exists := s.scopes[tenantID]
	if !exists {
		limit := s.tenantCacheLimit()
		for len(s.scopes) >= limit {
			evicted := ""
			for tid := range s.scopes {
				if _, cached := s.tenants[tid]; !cached {
					evicted = tid
					break
				}
				if evicted == "" {
					evicted = tid
				}
			}
			if evicted == "" {
				break
			}
			delete(s.scopes, evicted)
		}
	}
	if tenantScopes == nil || len(tenantScopes) >= scopeCacheSize {
		tenantScopes = map[string]scopeCacheEntry{}
		s.scopes[tenantID] = tenantScopes
	}
	tenantScopes[key] = scopeCacheEntry{scope: cloneScope(scope), expires: now.Add(scopeCacheTTL)}
}

func (s *Service) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func cloneFolderAccess(access FolderAccess) FolderAccess {
	return FolderAccess{
		FolderIDs:   append([]string(nil), access.FolderIDs...),
		FolderPaths: append([]string(nil), access.FolderPaths...),
	}
}

func cloneScope(scope AuthorizationScope) AuthorizationScope {
	cloned := scope
	cloned.KnowledgeBaseIDs = append([]string(nil), scope.KnowledgeBaseIDs...)
	cloned.ResourceIDs = append([]string(nil), scope.ResourceIDs...)
	cloned.Capabilities = append([]string(nil), scope.Capabilities...)
	if scope.FolderScopes != nil {
		cloned.FolderScopes = make(map[string]FolderAccess, len(scope.FolderScopes))
		for kbID, access := range scope.FolderScopes {
			cloned.FolderScopes[kbID] = cloneFolderAccess(access)
		}
	}
	if scope.WritableFolderIDs != nil {
		cloned.WritableFolderIDs = make(map[string][]string, len(scope.WritableFolderIDs))
		for kbID, ids := range scope.WritableFolderIDs {
			cloned.WritableFolderIDs[kbID] = append([]string(nil), ids...)
		}
	}
	cloned.EffectiveDepartmentIDs = append([]string(nil), scope.EffectiveDepartmentIDs...)
	cloned.EffectiveGroupIDs = append([]string(nil), scope.EffectiveGroupIDs...)
	if scope.SourceACLRestrictedKBs != nil {
		cloned.SourceACLRestrictedKBs = make(map[string]bool, len(scope.SourceACLRestrictedKBs))
		for kbID, v := range scope.SourceACLRestrictedKBs {
			cloned.SourceACLRestrictedKBs[kbID] = v
		}
	}
	if scope.SourceACLOnlyKBs != nil {
		cloned.SourceACLOnlyKBs = make(map[string]bool, len(scope.SourceACLOnlyKBs))
		for kbID, v := range scope.SourceACLOnlyKBs {
			cloned.SourceACLOnlyKBs[kbID] = v
		}
	}
	return cloned
}

func (s *Service) CanRead(ctx context.Context, scope AuthorizationScope, resource ResourceRef) (bool, error) {
	readable, err := s.FilterReadable(ctx, scope, []ResourceRef{resource})
	if err != nil {
		return false, err
	}
	return len(readable) == 1, nil
}

func (s *Service) FilterReadable(ctx context.Context, scope AuthorizationScope, refs []ResourceRef) ([]ResourceRef, error) {
	if len(refs) == 0 {
		return []ResourceRef{}, nil
	}
	if (scope.CredentialType == "api_key" || len(scope.Capabilities) > 0) && !contains(scope.Capabilities, "knowledge_base:read") {
		return []ResourceRef{}, nil
	}
	// Precompute O(1) membership sets so filtering R refs across K KBs and F
	// folders stays strict O(R + K + F).
	kbSet := make(map[string]struct{}, len(scope.KnowledgeBaseIDs))
	for _, kbID := range scope.KnowledgeBaseIDs {
		kbSet[kbID] = struct{}{}
	}
	var folderSets map[string]map[string]struct{}
	folderAllowed := func(kbID, folderID string) bool {
		if folderID == "" {
			return false
		}
		if folderSets == nil {
			folderSets = make(map[string]map[string]struct{}, len(scope.FolderScopes))
		}
		set, built := folderSets[kbID]
		if !built {
			ids := scope.FolderScopes[kbID].FolderIDs
			set = make(map[string]struct{}, len(ids))
			for _, id := range ids {
				set[id] = struct{}{}
			}
			folderSets[kbID] = set
		}
		_, ok := set[folderID]
		return ok
	}

	var chunkIDs, documentIDs []string
	chunkSeen := make(map[string]struct{})
	docSeen := make(map[string]struct{})
	accessResolver, hasAccessResolver := s.scopeStore.(ResourceAccessResolver)
	if s.scopeStore == nil {
		hasAccessResolver = false
	}
	folderResolver, hasFolderResolver := s.scopeStore.(ResourceFolderResolver)
	if s.scopeStore == nil || hasAccessResolver {
		hasFolderResolver = false
	}
	for _, ref := range refs {
		if ref.TenantID != scope.TenantID {
			continue
		}
		if _, ok := kbSet[ref.KnowledgeBaseID]; !ok {
			continue
		}
		kbSourceRestricted := !scope.BypassSourceACL && (scope.SourceACLRestrictedKBs[ref.KnowledgeBaseID] || scope.SourceACLOnlyKBs[ref.KnowledgeBaseID])
		_, folderRestricted := scope.FolderScopes[ref.KnowledgeBaseID]
		// Always collect chunk/document IDs when ResourceAccessResolver is
		// available so cross-KB ownership (documents.knowledge_base_id ==
		// ref.KnowledgeBaseID), active document existence, and authoritative
		// folder_id are verified even on unrestricted KBs. Also collect when
		// folderRestricted with ResourceFolderResolver so authoritative DB
		// folder_id overrides any stale caller-supplied ref.FolderID.
		if !hasAccessResolver && !kbSourceRestricted && (!folderRestricted || !hasFolderResolver) {
			continue
		}
		switch ref.ResourceType {
		case "chunk":
			if ref.ResourceID != "" {
				if _, ok := chunkSeen[ref.ResourceID]; !ok {
					chunkSeen[ref.ResourceID] = struct{}{}
					chunkIDs = append(chunkIDs, ref.ResourceID)
				}
			}
		case "document":
			if ref.ResourceID != "" {
				if _, ok := docSeen[ref.ResourceID]; !ok {
					docSeen[ref.ResourceID] = struct{}{}
					documentIDs = append(documentIDs, ref.ResourceID)
				}
			}
		}
	}
	var (
		chunkFolders    map[string]string
		documentFolders map[string]string
		chunkAccess     map[string]ResourceAccessMeta
		documentAccess  map[string]ResourceAccessMeta
	)
	if len(chunkIDs) > 0 || len(documentIDs) > 0 {
		if hasAccessResolver {
			var err error
			chunkAccess, documentAccess, err = accessResolver.ResolveResourceAccess(ctx, scope, chunkIDs, documentIDs)
			if err != nil {
				return nil, err
			}
		} else if hasFolderResolver {
			var err error
			chunkFolders, documentFolders, err = folderResolver.ResolveResourceFolders(ctx, scope.TenantID, chunkIDs, documentIDs)
			if err != nil {
				return nil, err
			}
		}
	}
	lookupMeta := func(ref ResourceRef) (ResourceAccessMeta, bool) {
		switch ref.ResourceType {
		case "chunk":
			meta, ok := chunkAccess[ref.ResourceID]
			return meta, ok
		case "document":
			meta, ok := documentAccess[ref.ResourceID]
			return meta, ok
		default:
			return ResourceAccessMeta{}, false
		}
	}
	lookupFolder := func(ref ResourceRef) (string, bool) {
		switch ref.ResourceType {
		case "chunk":
			folderID, ok := chunkFolders[ref.ResourceID]
			return folderID, ok
		case "document":
			folderID, ok := documentFolders[ref.ResourceID]
			return folderID, ok
		default:
			return "", false
		}
	}
	result := make([]ResourceRef, 0, len(refs))
	for _, ref := range refs {
		if ref.TenantID != scope.TenantID {
			continue
		}
		if _, ok := kbSet[ref.KnowledgeBaseID]; !ok {
			continue
		}
		meta, found := lookupMeta(ref)
		// Reject cross-KB forgery whenever the backing document belongs to a
		// different knowledge base than the caller-supplied ref.KnowledgeBaseID.
		if found && meta.KnowledgeBaseID != "" && meta.KnowledgeBaseID != ref.KnowledgeBaseID {
			continue
		}
		// Fail closed whenever a backing ResourceAccessResolver is configured
		// and a chunk/document ref cannot be resolved (soft-deleted, superseded,
		// nonexistent, or forged cross-tenant/cross-KB ID), even on plain KBs.
		if hasAccessResolver && (ref.ResourceType == "chunk" || ref.ResourceType == "document") && !found {
			continue
		}
		kbSourceRestricted := !scope.BypassSourceACL && (scope.SourceACLRestrictedKBs[ref.KnowledgeBaseID] || scope.SourceACLOnlyKBs[ref.KnowledgeBaseID])
		if kbSourceRestricted {
			if ref.ResourceType != "chunk" && ref.ResourceType != "document" {
				// Fail closed for any unknown or unsupported resource type on a
				// source-ACL-restricted knowledge base.
				continue
			}
			// Fail closed whenever a chunk/document cannot be resolved on a
			// source-ACL-restricted KB (deleted, superseded, or missing resolver).
			if !found {
				continue
			}
			if meta.SourceACLEnforced {
				if !meta.SourceACLAllowed {
					continue
				}
				result = append(result, ref)
				continue
			}
			if scope.SourceACLOnlyKBs[ref.KnowledgeBaseID] {
				continue
			}
			if _, restricted := scope.FolderScopes[ref.KnowledgeBaseID]; restricted {
				// Always prefer authoritative DB meta.FolderID over caller-supplied ref.FolderID.
				if !folderAllowed(ref.KnowledgeBaseID, meta.FolderID) {
					continue
				}
			}
			result = append(result, ref)
			continue
		}
		if _, restricted := scope.FolderScopes[ref.KnowledgeBaseID]; restricted {
			var folderID string
			if found {
				// Always prefer authoritative DB meta.FolderID over caller-supplied ref.FolderID
				// (including empty string when a document moved to KB root).
				folderID = meta.FolderID
			} else if hasFolderResolver && (ref.ResourceType == "chunk" || ref.ResourceType == "document") {
				dbFolderID, ok := lookupFolder(ref)
				if !ok {
					continue
				}
				folderID = dbFolderID
			} else {
				folderID = ref.FolderID
			}
			if !folderAllowed(ref.KnowledgeBaseID, folderID) {
				continue
			}
		}
		result = append(result, ref)
	}
	return result, nil
}
