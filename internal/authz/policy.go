package authz

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/casbin/casbin/v3"
	"github.com/casbin/casbin/v3/model"
	defaultrolemanager "github.com/casbin/casbin/v3/rbac/default-role-manager"
	"github.com/redis/go-redis/v9"
)

const casbinModel = `[request_definition]
r = sub, dom, obj, act

[policy_definition]
p = sub, dom, obj, act, eft

[role_definition]
g = _, _, _

[policy_effect]
e = some(where (p.eft == allow)) && !some(where (p.eft == deny))

[matchers]
m = g(r.sub, p.sub, r.dom) && r.dom == p.dom && keyMatch2(r.obj, p.obj) && regexMatch(r.act, "^(" + p.act + ")$")`

const authorizationChangedChannel = "authorization.policy_changed"

// SnapshotPolicyStore is an optional extension of PolicyStore that loads a
// tenant's authorization revision and all 9 policy tables within a single
// repeatable-read snapshot transaction so the cached Casbin projection never
// mixes rows from different revisions.
type SnapshotPolicyStore interface {
	LoadTenantPolicySnapshot(ctx context.Context, tenantID string) (int64, TenantPolicyData, error)
}

type folderPathMeta struct {
	KnowledgeBaseID string
	Path            string
}

// tenantPolicy is an immutable Casbin projection for one tenant. Building it
// only reads that tenant's memberships, knowledge bases and folder ACLs, so a
// change in one tenant never rebuilds another tenant's policy.
type tenantPolicy struct {
	enforcer    *casbin.Enforcer
	revision    int64
	folderPaths map[string]folderPathMeta
	lastAccess  atomic.Int64
}

func newEnforcer() (*casbin.Enforcer, error) {
	accessModel, err := model.NewModelFromString(casbinModel)
	if err != nil {
		return nil, fmt.Errorf("create casbin model: %w", err)
	}
	enforcer, err := casbin.NewEnforcer(accessModel)
	if err != nil {
		return nil, fmt.Errorf("create casbin enforcer: %w", err)
	}
	enforcer.EnableAutoSave(false)
	// MaxDepartmentDepth is 12; add headroom for user -> dept_12 -> ... -> dept_1 -> role hops.
	enforcer.SetRoleManager(defaultrolemanager.NewRoleManager(20))
	return enforcer, nil
}

// RedisInvalidationOptions configures direct or Sentinel-managed Redis connections
// for cross-instance authorization policy invalidation and scope caching.
type RedisInvalidationOptions struct {
	Addr             string
	Password         string
	SentinelAddrs    []string
	SentinelMaster   string
	SentinelPassword string
}

// StartInvalidation subscribes to the policy-change channel so every API/worker
// instance drops its cached projection promptly. Correctness does not depend on
// delivery: every request reads the tenant revision from the database.
func (s *Service) StartInvalidation(ctx context.Context, redisAddr, redisPassword string) error {
	return s.StartInvalidationWithOptions(ctx, RedisInvalidationOptions{
		Addr:     redisAddr,
		Password: redisPassword,
	})
}

// StartInvalidationWithOptions subscribes to authorization invalidations using
// Redis Sentinel failover when configured, otherwise falling back to RedisAddr.
func (s *Service) StartInvalidationWithOptions(ctx context.Context, opts RedisInvalidationOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	sentinels := make([]string, 0, len(opts.SentinelAddrs))
	for _, raw := range opts.SentinelAddrs {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			sentinels = append(sentinels, trimmed)
		}
	}
	var client redis.UniversalClient
	if len(sentinels) > 0 && strings.TrimSpace(opts.SentinelMaster) != "" {
		client = redis.NewFailoverClient(&redis.FailoverOptions{
			MasterName:            strings.TrimSpace(opts.SentinelMaster),
			SentinelAddrs:         sentinels,
			SentinelPassword:      opts.SentinelPassword,
			Password:              opts.Password,
			DialTimeout:           500 * time.Millisecond,
			PoolTimeout:           500 * time.Millisecond,
			MaxRetries:            1,
			ContextTimeoutEnabled: true,
		})
	} else if addr := strings.TrimSpace(opts.Addr); addr != "" {
		client = redis.NewClient(&redis.Options{
			Addr:                  addr,
			Password:              opts.Password,
			DialTimeout:           500 * time.Millisecond,
			PoolTimeout:           500 * time.Millisecond,
			MaxRetries:            1,
			ContextTimeoutEnabled: true,
		})
	} else {
		return nil
	}
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	err := client.Ping(pingCtx).Err()
	cancel()
	if err != nil {
		_ = client.Close()
		return fmt.Errorf("connect authorization invalidation redis: %w", err)
	}
	s.mu.Lock()
	s.redis = client
	s.mu.Unlock()
	go func() {
		pubsub := client.Subscribe(context.Background(), authorizationChangedChannel)
		defer pubsub.Close()
		subscribed := false
		for event := range pubsub.ChannelWithSubscriptions() {
			s.handleInvalidationEvent(event, &subscribed)
		}
	}()
	return nil
}

func (s *Service) handleInvalidationEvent(event any, subscribed *bool) {
	switch msg := event.(type) {
	case *redis.Message:
		if msg != nil {
			s.handleInvalidationPayload(msg.Payload)
		}
	case *redis.Subscription:
		if msg == nil {
			return
		}
		if subscribed != nil && *subscribed {
			// Re-subscription after a Redis reconnect: clear only the short-TTL
			// revision cache so any missed invalidations are picked up on the
			// next check without dropping all tenants' Casbin projections.
			s.clearRevisionCache()
		} else if subscribed != nil && msg.Kind == "subscribe" {
			*subscribed = true
		}
	}
}

func (s *Service) handleInvalidationPayload(raw string) {
	var payload struct {
		TenantID string `json:"tenantId"`
		Revision int64  `json:"revision"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		slog.Warn("authz_invalidation_ignored_malformed_message", "error", err)
		return
	}
	tenantID := strings.TrimSpace(payload.TenantID)
	if tenantID == "" {
		slog.Warn("authz_invalidation_ignored_malformed_message", "reason", "empty_tenant_id")
		return
	}
	s.InvalidateTenant(tenantID)
}

func (s *Service) clearRevisionCache() {
	s.mu.Lock()
	s.invalidationGen.Add(1)
	s.revisionByTenant = map[string]revisionCacheEntry{}
	s.mu.Unlock()
}

func (s *Service) Close() error {
	s.mu.Lock()
	client := s.redis
	s.redis = nil
	s.mu.Unlock()
	if client != nil {
		return client.Close()
	}
	return nil
}

// RefreshPolicies drops every cached tenant projection. Policies are rebuilt
// lazily per tenant on the next authorization check; a manual refresh must not
// block on loading the whole policy space.
func (s *Service) RefreshPolicies(ctx context.Context) error {
	s.mu.Lock()
	s.invalidationGen.Add(1)
	s.tenants = map[string]*tenantPolicy{}
	s.scopes = map[string]map[string]scopeCacheEntry{}
	s.revisionByTenant = map[string]revisionCacheEntry{}
	s.mu.Unlock()
	return nil
}

// InvalidateTenant drops one tenant's policy and scope caches. Other tenants
// keep their projection, so one tenant's ACL change cannot cause an N-tenant
// rebuild storm.
func (s *Service) InvalidateTenant(tenantID string) {
	if strings.TrimSpace(tenantID) == "" {
		_ = s.RefreshPolicies(context.Background())
		return
	}
	s.mu.Lock()
	s.invalidationGen.Add(1)
	delete(s.tenants, tenantID)
	delete(s.scopes, tenantID)
	delete(s.revisionByTenant, tenantID)
	s.mu.Unlock()
}

// buildTenantPolicy projects one tenant's memberships, knowledge bases and
// folder ACL entries into Casbin policies. The policy is a projection of
// database tables, never a second source of truth, so it is built in memory
// instead of being persisted to casbin_rule.
func buildTenantPolicy(tenantID string, data TenantPolicyData) (*casbin.Enforcer, map[string]folderPathMeta, error) {
	next, err := newEnforcer()
	if err != nil {
		return nil, nil, err
	}
	next.EnableAutoBuildRoleLinks(false)

	pSeen := make(map[[5]string]struct{})
	pRules := make([][]string, 0)
	addP := func(sub, dom, obj, act, eft string) {
		key := [5]string{sub, dom, obj, act, eft}
		if _, dup := pSeen[key]; dup {
			return
		}
		pSeen[key] = struct{}{}
		pRules = append(pRules, []string{sub, dom, obj, act, eft})
	}
	gSeen := make(map[[3]string]struct{})
	gRules := make([][]string, 0)
	addG := func(sub, role, dom string) {
		key := [3]string{sub, role, dom}
		if _, dup := gSeen[key]; dup {
			return
		}
		gSeen[key] = struct{}{}
		gRules = append(gRules, []string{sub, role, dom})
	}

	knowledgeBases := data.KnowledgeBases
	kbByID := make(map[string]struct{}, len(knowledgeBases))
	for _, knowledgeBase := range knowledgeBases {
		kbByID[knowledgeBase.ID] = struct{}{}
	}
	folderPaths := make(map[string]folderPathMeta, len(data.Folders))
	for _, folder := range data.Folders {
		if _, ok := kbByID[folder.KnowledgeBaseID]; !ok {
			continue
		}
		folderPaths[folder.ID] = folderPathMeta{
			KnowledgeBaseID: folder.KnowledgeBaseID,
			Path:            folder.Path,
		}
	}

	activeMembers := make(map[string]struct{}, len(data.Memberships))
	for _, membership := range data.Memberships {
		activeMembers[membership.UserID] = struct{}{}
		addG(userPrincipal(membership.UserID), tenantRole(membership.Role), tenantID)
		if membership.Role == "owner" || membership.Role == "admin" {
			addP(tenantRole(membership.Role), tenantID, "/knowledge-bases", "read|write|delete|manage_members", "allow")
		}
	}
	if len(knowledgeBases) > 0 {
		for _, role := range []string{"owner", "admin"} {
			addP(tenantRole(role), tenantID, "/knowledge-bases/:id", "read|write|delete|manage_members", "allow")
			addP(tenantRole(role), tenantID, "/knowledge-bases/:id/*", "read|write|delete|manage_members", "allow")
		}
	}
	for _, member := range data.KnowledgeBaseMembers {
		if _, ok := kbByID[member.KnowledgeBaseID]; !ok {
			continue
		}
		if _, active := activeMembers[member.UserID]; !active {
			continue
		}
		role := kbRole(member.Role, member.KnowledgeBaseID)
		addG(userPrincipal(member.UserID), role, tenantID)
		object := resourcePath(member.KnowledgeBaseID)
		actions := "read"
		if member.Role == "owner" || member.Role == "admin" {
			actions = "read|write|delete|manage_members"
		} else if member.Role == "editor" {
			actions = "read|write"
		}
		addP(role, tenantID, object, actions, "allow")
		if member.Role == "owner" || member.Role == "admin" {
			addP(role, tenantID, object+"/*", actions, "allow")
		} else {
			addP(role, tenantID, rootResourcePath(member.KnowledgeBaseID), actions, "allow")
			addP(role, tenantID, object+"/folders/*", actions, "allow")
		}
	}
	// B6-d department hierarchy and IdP group memberships project into Casbin
	// grouping policies so child-department members transitively inherit
	// parent-department folder grants in O(D + M + G).
	deptByID := make(map[string]struct{}, len(data.Departments))
	for _, dept := range data.Departments {
		deptByID[dept.ID] = struct{}{}
	}
	for _, dept := range data.Departments {
		if dept.ParentID != nil && *dept.ParentID != "" {
			if _, ok := deptByID[*dept.ParentID]; ok {
				addG(departmentPrincipal(dept.ID), departmentPrincipal(*dept.ParentID), tenantID)
			}
		}
	}
	for _, dm := range data.DepartmentMembers {
		if _, ok := deptByID[dm.DepartmentID]; !ok {
			continue
		}
		if _, active := activeMembers[dm.UserID]; !active {
			continue
		}
		addG(userPrincipal(dm.UserID), departmentPrincipal(dm.DepartmentID), tenantID)
	}
	for _, gm := range data.SCIMGroupMembers {
		if _, active := activeMembers[gm.UserID]; !active {
			continue
		}
		addG(userPrincipal(gm.UserID), groupPrincipal(gm.GroupID), tenantID)
	}

	for _, entry := range data.FolderACLEntries {
		meta, ok := folderPaths[entry.FolderID]
		if !ok {
			continue
		}
		if entry.Role != "viewer" && entry.Role != "editor" {
			continue
		}
		pType := entry.EffectivePrincipalType()
		pID := entry.EffectivePrincipalID()
		if pID == "" {
			continue
		}
		var subject string
		switch pType {
		case "department":
			if _, exists := deptByID[pID]; !exists {
				continue
			}
			subject = departmentPrincipal(pID)
		case "group":
			subject = groupPrincipal(pID)
		case "user":
			if _, active := activeMembers[pID]; !active {
				continue
			}
			subject = userPrincipal(pID)
		default:
			continue
		}
		role := folderACLRole(entry.Role, meta.KnowledgeBaseID, entry.FolderID)
		addG(subject, role, tenantID)
		addP(role, tenantID, resourcePath(meta.KnowledgeBaseID), "read", "allow")
		actions := "read"
		if entry.Role == "editor" {
			actions = "read|write"
		}
		addP(role, tenantID, folderSubtreePattern(meta.KnowledgeBaseID, meta.Path), actions, "allow")
	}
	// D4 per-document source ACLs grant read-only KB discovery so subjects
	// without KB membership or folder grants can list and search their granted
	// source-ACL documents; actual document visibility is enforced fail-closed
	// via FilterReadable and DocumentAccessSQL.
	for _, grant := range data.SourceACLGrants {
		if grant.KnowledgeBaseID == "" || grant.PrincipalID == "" {
			continue
		}
		if _, ok := kbByID[grant.KnowledgeBaseID]; !ok {
			continue
		}
		var subject string
		switch grant.PrincipalType {
		case "department":
			if _, exists := deptByID[grant.PrincipalID]; !exists {
				continue
			}
			subject = departmentPrincipal(grant.PrincipalID)
		case "group":
			subject = groupPrincipal(grant.PrincipalID)
		case "user":
			if _, active := activeMembers[grant.PrincipalID]; !active {
				continue
			}
			subject = userPrincipal(grant.PrincipalID)
		default:
			continue
		}
		role := sourceACLRole(grant.KnowledgeBaseID)
		addG(subject, role, tenantID)
		addP(role, tenantID, resourcePath(grant.KnowledgeBaseID), "read", "allow")
	}

	if len(pRules) > 0 {
		if _, err := next.AddPolicies(pRules); err != nil {
			return nil, nil, fmt.Errorf("add tenant policies: %w", err)
		}
	}
	if len(gRules) > 0 {
		if _, err := next.AddGroupingPolicies(gRules); err != nil {
			return nil, nil, fmt.Errorf("add tenant grouping policies: %w", err)
		}
	}
	if err := next.BuildRoleLinks(); err != nil {
		return nil, nil, fmt.Errorf("build tenant role links: %w", err)
	}
	return next, folderPaths, nil
}

func userPrincipal(userID string) string {
	return "user:" + userID
}

func departmentPrincipal(departmentID string) string {
	return "dept:" + departmentID
}

func groupPrincipal(groupID string) string {
	return "group:" + groupID
}

func (s *Service) cachedRevision(tenantID string, now time.Time) (int64, bool) {
	s.mu.RLock()
	entry, ok := s.revisionByTenant[tenantID]
	s.mu.RUnlock()
	if ok && now.Before(entry.expires) {
		return entry.revision, true
	}
	return 0, false
}

// putRevisionLocked caches tenantID's revision under the short TTL while
// keeping the map bounded for tenants whose Casbin projection is not resident.
// An unexpired higher revision is never regressed by an older out-of-order read.
// Must be called with s.mu held.
func (s *Service) putRevisionLocked(tenantID string, revision int64, observedAt time.Time) {
	if s.revisionByTenant == nil {
		s.revisionByTenant = map[string]revisionCacheEntry{}
	}
	expires := observedAt.Add(s.effectiveRevisionCacheTTL())
	if existing, exists := s.revisionByTenant[tenantID]; exists && observedAt.Before(existing.expires) {
		if existing.revision > revision {
			return
		}
		if existing.revision == revision && !expires.After(existing.expires) {
			return
		}
	}
	limit := s.tenantCacheLimit()
	if _, exists := s.revisionByTenant[tenantID]; !exists && len(s.revisionByTenant) >= limit*4 {
		for tid, entry := range s.revisionByTenant {
			if !observedAt.Before(entry.expires) {
				delete(s.revisionByTenant, tid)
			}
		}
		if len(s.revisionByTenant) >= limit*4 {
			for tid := range s.revisionByTenant {
				if _, cached := s.tenants[tid]; !cached {
					delete(s.revisionByTenant, tid)
					if len(s.revisionByTenant) < limit*2 {
						break
					}
				}
			}
		}
	}
	s.revisionByTenant[tenantID] = revisionCacheEntry{
		revision: revision,
		expires:  expires,
	}
}

// currentRevision reads the tenant's latest authorization revision directly
// without building the Casbin policy projection (used by BuildScope so
// retrieval scopes avoid unnecessary 9-table Casbin rebuilds). Fresh entries
// are served from the short-TTL in-process cache without querying PostgreSQL.
func (s *Service) currentRevision(ctx context.Context, tenantID string) (int64, error) {
	now := s.currentTime()
	if revision, ok := s.cachedRevision(tenantID, now); ok {
		return revision, nil
	}
	gen := s.invalidationGen.Load()
	observedAt := s.currentTime()
	revision, err := s.policyStore.CurrentRevision(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	if s.invalidationGen.Load() == gen {
		s.putRevisionLocked(tenantID, revision, observedAt)
	}
	s.mu.Unlock()
	return revision, nil
}

func (s *Service) tenantCacheLimit() int {
	if s != nil && s.maxCachedTenants > 0 {
		return s.maxCachedTenants
	}
	return defaultMaxCachedTenants
}

// evictTenantsIfFullLocked bounds s.tenants using oldest-access eviction so
// multi-tenant deployments never accumulate unbounded Casbin enforcers in RAM.
// Must be called with s.mu held.
func (s *Service) evictTenantsIfFullLocked() {
	limit := s.tenantCacheLimit()
	for len(s.tenants) >= limit {
		var oldestID string
		var oldestSeq int64
		first := true
		for tid, policy := range s.tenants {
			seq := int64(0)
			if policy != nil {
				seq = policy.lastAccess.Load()
			}
			if first || seq < oldestSeq {
				oldestID = tid
				oldestSeq = seq
				first = false
			}
		}
		if oldestID == "" {
			break
		}
		delete(s.tenants, oldestID)
		delete(s.scopes, oldestID)
		delete(s.revisionByTenant, oldestID)
	}
}

// authorizeState returns the current revision and that tenant's policy. The
// revision is read on every call, so a committed ACL change is visible without
// waiting for a cache TTL; only the expensive policy build is cached.
func (s *Service) authorizeState(ctx context.Context, tenantID string) (int64, *casbin.Enforcer, error) {
	policy, revision, err := s.authorizeStatePolicy(ctx, tenantID)
	if err != nil {
		return 0, nil, err
	}
	return revision, policy.enforcer, nil
}

func (s *Service) authorizeStatePolicy(ctx context.Context, tenantID string) (*tenantPolicy, int64, error) {
	revision, err := s.currentRevision(ctx, tenantID)
	if err != nil {
		return nil, 0, err
	}
	s.mu.RLock()
	policy := s.tenants[tenantID]
	s.mu.RUnlock()
	if policy != nil && policy.revision == revision {
		policy.lastAccess.Store(s.tenantAccessSeq.Add(1))
		return policy, revision, nil
	}

	tmu := s.tenantLock(tenantID)
	tmu.Lock()
	defer tmu.Unlock()
	// Another request may have built this tenant while we waited.
	revision, err = s.currentRevision(ctx, tenantID)
	if err != nil {
		return nil, 0, err
	}
	s.mu.RLock()
	policy = s.tenants[tenantID]
	s.mu.RUnlock()
	if policy != nil && policy.revision == revision {
		policy.lastAccess.Store(s.tenantAccessSeq.Add(1))
		return policy, revision, nil
	}
	gen := s.invalidationGen.Load()
	observedAt := s.currentTime()
	var (
		data        TenantPolicyData
		snapshotRev = revision
	)
	if snapshotStore, ok := s.policyStore.(SnapshotPolicyStore); ok {
		snapshotRev, data, err = snapshotStore.LoadTenantPolicySnapshot(ctx, tenantID)
		if err != nil {
			return nil, 0, err
		}
	} else {
		data, err = s.policyStore.LoadTenantPolicy(ctx, tenantID)
		if err != nil {
			return nil, 0, err
		}
	}
	next, folderPaths, err := buildTenantPolicy(tenantID, data)
	if err != nil {
		return nil, 0, err
	}
	built := &tenantPolicy{enforcer: next, revision: snapshotRev, folderPaths: folderPaths}
	built.lastAccess.Store(s.tenantAccessSeq.Add(1))
	s.mu.Lock()
	if s.invalidationGen.Load() == gen {
		if s.tenants == nil {
			s.tenants = map[string]*tenantPolicy{}
		}
		if _, exists := s.tenants[tenantID]; !exists {
			s.evictTenantsIfFullLocked()
		}
		s.tenants[tenantID] = built
		s.putRevisionLocked(tenantID, snapshotRev, observedAt)
	}
	s.mu.Unlock()
	return built, snapshotRev, nil
}

// BumpRevision is the single mutation point for authorization changes. It
// commits the new revision, refreshes this instance immediately and notifies
// the others. Call it after the business relationship change commits.
func (s *Service) BumpRevision(ctx context.Context, tenantID string) error {
	revision, err := s.policyStore.BumpRevision(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("bump authorization revision: %w", err)
	}
	// Drop this tenant's policy, scope and revision caches. Other tenants keep
	// their projections; the next check rebuilds only this tenant.
	s.InvalidateTenant(tenantID)
	s.mu.RLock()
	client := s.redis
	s.mu.RUnlock()
	if client != nil {
		payload, _ := json.Marshal(map[string]any{"tenantId": tenantID, "revision": revision})
		pubCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		_ = client.Publish(pubCtx, authorizationChangedChannel, payload).Err()
		cancel()
	}
	return nil
}

// RedisReady checks live connectivity to the invalidation/scope Redis primary.
// It returns "" when authorization Redis is not configured, "ok" when PING succeeds,
// or "unreachable" when PING fails.
func (s *Service) RedisReady(ctx context.Context) string {
	s.mu.RLock()
	client := s.redis
	s.mu.RUnlock()
	if client == nil {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pingCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if err := client.Ping(pingCtx).Err(); err != nil {
		return "unreachable"
	}
	return "ok"
}
