package datasource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	ACLModeKnowledgeBase        = "knowledge_base"
	ACLModeExternalGroupMapping = "external_group_mapping"
	ACLModeSourceItemACL        = "source_item_acl"

	maxExternalACLRules     = 200
	maxPathACLRules         = 100
	maxPrincipalsPerItem    = 200
	maxUnmappedKeysReported = 50
	maxTableCacheDBs        = 128
)

var (
	// aclUserBatchSize caps IN-clause bind parameters when loading tenant users
	// so large tenants (>65,535 users) never hit PostgreSQL's 65,535 param limit.
	aclUserBatchSize = 1000

	tablePresenceCache = struct {
		mu   sync.RWMutex
		byDB map[any]map[string]bool
	}{
		byDB: make(map[any]map[string]bool),
	}
)

func dbCacheIdentity(db *gorm.DB) any {
	if db == nil {
		return nil
	}
	if sqlDB, err := db.DB(); err == nil && sqlDB != nil {
		return sqlDB
	}
	if db.Config != nil {
		return db.Config
	}
	return db
}

// hasTableCached memoizes positive Migrator().HasTable checks per underlying
// database pool so sync runs do not issue repeated information_schema queries
// (including once per document in reconcileDocumentSourceACLsTx), while still
// discovering tables migrated lazily in unit tests.
func hasTableCached(db *gorm.DB, model any, tableName string) bool {
	if db == nil {
		return false
	}
	id := dbCacheIdentity(db)
	if id != nil {
		tablePresenceCache.mu.RLock()
		if tables, ok := tablePresenceCache.byDB[id]; ok && tables[tableName] {
			tablePresenceCache.mu.RUnlock()
			return true
		}
		tablePresenceCache.mu.RUnlock()
	}
	if !db.Migrator().HasTable(model) {
		return false
	}
	if id != nil {
		tablePresenceCache.mu.Lock()
		if _, ok := tablePresenceCache.byDB[id]; !ok {
			if len(tablePresenceCache.byDB) >= maxTableCacheDBs {
				tablePresenceCache.byDB = make(map[any]map[string]bool, 16)
			}
			tablePresenceCache.byDB[id] = make(map[string]bool, 8)
		}
		tablePresenceCache.byDB[id][tableName] = true
		tablePresenceCache.mu.Unlock()
	}
	return true
}

// SourceACLPrincipal describes one subject entry emitted by a remote source or
// configured on a connector path rule.
type SourceACLPrincipal struct {
	Type string `json:"type"` // user | department | group
	ID   string `json:"id"`
	Role string `json:"role,omitempty"` // viewer | editor (folder mapping only)
}

// SourceACL carries external permission metadata emitted by an OA/DMS/manifest
// or external plugin for either the whole feed (defaultAcl) or one item.
type SourceACL struct {
	Groups      []string             `json:"groups,omitempty"`
	Departments []string             `json:"departments,omitempty"`
	Users       []string             `json:"users,omitempty"`
	Principals  []SourceACLPrincipal `json:"principals,omitempty"`

	// hasUnrecognizedEntries marks that raw non-empty source ACL entries were
	// supplied (e.g. unrecognized principal types) and dropped during
	// normalization so resolveItemGrants fails closed instead of falling back
	// to broad manifest defaultAcl.
	hasUnrecognizedEntries bool
	unrecognizedKeys       []string
}

func (a *SourceACL) isEmpty() bool {
	return a == nil || (!a.hasUnrecognizedEntries && len(a.Groups) == 0 && len(a.Departments) == 0 && len(a.Users) == 0 && len(a.Principals) == 0)
}

// ExternalACLRule maps a remote group/department/user identifier (or "*" for
// static connector grants) onto an existing tenant principal.
type ExternalACLRule struct {
	ExternalKey   string `json:"externalKey"`
	PrincipalType string `json:"principalType"` // user | department | group
	PrincipalID   string `json:"principalId"`
	Role          string `json:"role,omitempty"` // viewer | editor
}

// PathACLRule assigns source ACL keys/principals to items whose normalized
// remote path starts with PathPrefix (enabling per-prefix ACL mapping on S3,
// WebDAV, and static feeds).
type PathACLRule struct {
	PathPrefix   string               `json:"pathPrefix"`
	ExternalKeys []string             `json:"externalKeys,omitempty"`
	Principals   []SourceACLPrincipal `json:"principals,omitempty"`
}

// ACLMappingConfig controls how external principals map onto platform folder
// ACLs (external_group_mapping) or per-document source ACLs (source_item_acl).
type ACLMappingConfig struct {
	DefaultRole           string            `json:"defaultRole,omitempty"` // viewer | editor (folder mapping)
	AutoMatchExternalKeys *bool             `json:"autoMatchExternalKeys,omitempty"`
	AllowEmailAutoMatch   bool              `json:"allowEmailAutoMatch,omitempty"`
	FallbackToDefaultACL  bool              `json:"fallbackToDefaultAcl,omitempty"`
	Rules                 []ExternalACLRule `json:"rules,omitempty"`
	PathRules             []PathACLRule     `json:"pathRules,omitempty"`
}

func (c *ACLMappingConfig) autoMatch() bool {
	if c == nil || c.AutoMatchExternalKeys == nil {
		return true
	}
	return *c.AutoMatchExternalKeys
}

func (c *ACLMappingConfig) effectiveDefaultRole() string {
	if c != nil && c.DefaultRole == "editor" {
		return "editor"
	}
	return "viewer"
}

// ManagedFolderGrantView reports one connector-managed folder ACL entry in
// GET /connectors/:id/permissions.
type ManagedFolderGrantView struct {
	FolderID      string `json:"folderId"`
	PrincipalType string `json:"principalType"`
	PrincipalID   string `json:"principalId"`
	PrincipalName string `json:"principalName,omitempty"`
	Role          string `json:"role"`
	ExternalKey   string `json:"externalKey,omitempty"`
}

// ItemACLSummaryView summarizes per-document source ACL enforcement for one
// connector without enumerating individual documents.
type ItemACLSummaryView struct {
	EnforcedDocuments  int64 `json:"enforcedDocuments"`
	TotalGrants        int64 `json:"totalGrants"`
	UnmappedDocuments  int64 `json:"unmappedDocuments"`
	DistinctPrincipals int64 `json:"distinctPrincipals"`
}

type resolvedGrant struct {
	PrincipalType string
	PrincipalID   string
	Role          string
	ExternalKey   string
}

func normalizeACLMode(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" {
		return ACLModeKnowledgeBase, nil
	}
	switch mode {
	case ACLModeKnowledgeBase, ACLModeExternalGroupMapping, ACLModeSourceItemACL:
		return mode, nil
	default:
		return "", apperror.Invalidf("unsupported ACL mode %q; must be knowledge_base, external_group_mapping, or source_item_acl", raw)
	}
}

func normalizeACLPrincipalType(raw string) (string, error) {
	t := strings.ToLower(strings.TrimSpace(raw))
	switch t {
	case models.FolderACLPrincipalUser, models.FolderACLPrincipalDepartment, models.FolderACLPrincipalGroup:
		return t, nil
	default:
		return "", apperror.Invalidf("unsupported ACL principalType %q; must be user, department, or group", raw)
	}
}

func normalizeACLRole(raw, fallback string) (string, error) {
	r := strings.ToLower(strings.TrimSpace(raw))
	if r == "" {
		r = fallback
	}
	if r == "" {
		r = "viewer"
	}
	if r != "viewer" && r != "editor" {
		return "", apperror.Invalidf("unsupported ACL role %q; must be viewer or editor", raw)
	}
	return r, nil
}

func normalizeACLPathPrefix(raw string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	if cleaned == "" {
		return ""
	}
	cleaned = path.Clean("/" + cleaned)
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

// normalizeACLMapping validates ACLMappingConfig in strict O(R + P).
func normalizeACLMapping(aclMode, targetFolderID string, input *ACLMappingConfig) (*ACLMappingConfig, error) {
	if aclMode == ACLModeExternalGroupMapping && strings.TrimSpace(targetFolderID) == "" {
		return nil, apperror.Invalidf("targetFolderId is required when aclMode is external_group_mapping")
	}
	if aclMode == ACLModeKnowledgeBase {
		if input == nil {
			return nil, nil
		}
		// Reject misconfigured rules when ACL mapping is inactive so operators
		// never think rules are enforced in knowledge_base mode.
		if len(input.Rules) > 0 || len(input.PathRules) > 0 {
			return nil, apperror.Invalidf("aclMapping rules require aclMode external_group_mapping or source_item_acl")
		}
		return nil, nil
	}
	if input == nil {
		auto := true
		return &ACLMappingConfig{
			DefaultRole:           "viewer",
			AutoMatchExternalKeys: &auto,
		}, nil
	}
	defaultRole, err := normalizeACLRole(input.DefaultRole, "viewer")
	if err != nil {
		return nil, err
	}
	if aclMode == ACLModeSourceItemACL {
		defaultRole = "viewer"
	}
	autoMatch := true
	if input.AutoMatchExternalKeys != nil {
		autoMatch = *input.AutoMatchExternalKeys
	}
	if len(input.Rules) > maxExternalACLRules {
		return nil, apperror.Invalidf("at most %d aclMapping.rules are allowed", maxExternalACLRules)
	}
	rules := make([]ExternalACLRule, 0, len(input.Rules))
	seenRules := make(map[string]struct{}, len(input.Rules))
	for _, r := range input.Rules {
		extKey := strings.TrimSpace(r.ExternalKey)
		if extKey == "" || utf8.RuneCountInString(extKey) > 255 {
			return nil, apperror.Invalidf("aclMapping rule externalKey must be between 1 and 255 characters")
		}
		pType, err := normalizeACLPrincipalType(r.PrincipalType)
		if err != nil {
			return nil, err
		}
		pID := strings.TrimSpace(r.PrincipalID)
		if pID == "" || len(pID) > 64 {
			return nil, apperror.Invalidf("aclMapping rule principalId must be between 1 and 64 characters")
		}
		role, err := normalizeACLRole(r.Role, defaultRole)
		if err != nil {
			return nil, err
		}
		if aclMode == ACLModeSourceItemACL {
			role = "viewer"
		}
		dedupKey := strings.ToLower(extKey) + "\x00" + pType + "\x00" + pID
		if _, dup := seenRules[dedupKey]; dup {
			continue
		}
		seenRules[dedupKey] = struct{}{}
		rules = append(rules, ExternalACLRule{
			ExternalKey:   extKey,
			PrincipalType: pType,
			PrincipalID:   pID,
			Role:          role,
		})
	}

	if len(input.PathRules) > maxPathACLRules {
		return nil, apperror.Invalidf("at most %d aclMapping.pathRules are allowed", maxPathACLRules)
	}
	pathRules := make([]PathACLRule, 0, len(input.PathRules))
	for _, pr := range input.PathRules {
		prefix := normalizeACLPathPrefix(pr.PathPrefix)
		if prefix == "" || len(prefix) > 512 {
			return nil, apperror.Invalidf("aclMapping pathRule pathPrefix must be between 1 and 512 characters")
		}
		extKeys := dedupeNonEmptyStrings(pr.ExternalKeys, 255, maxPrincipalsPerItem)
		principals := make([]SourceACLPrincipal, 0, len(pr.Principals))
		seenP := make(map[string]struct{}, len(pr.Principals))
		for _, p := range pr.Principals {
			pType, err := normalizeACLPrincipalType(p.Type)
			if err != nil {
				return nil, err
			}
			pID := strings.TrimSpace(p.ID)
			if pID == "" || len(pID) > 255 {
				return nil, apperror.Invalidf("aclMapping pathRule principal id must be between 1 and 255 characters")
			}
			role, err := normalizeACLRole(p.Role, defaultRole)
			if err != nil {
				return nil, err
			}
			if aclMode == ACLModeSourceItemACL {
				role = "viewer"
			}
			key := pType + "\x00" + strings.ToLower(pID)
			if _, dup := seenP[key]; dup {
				continue
			}
			seenP[key] = struct{}{}
			principals = append(principals, SourceACLPrincipal{Type: pType, ID: pID, Role: role})
		}
		if len(extKeys) == 0 && len(principals) == 0 {
			return nil, apperror.Invalidf("aclMapping pathRule %q must specify externalKeys or principals", prefix)
		}
		pathRules = append(pathRules, PathACLRule{
			PathPrefix:   prefix,
			ExternalKeys: extKeys,
			Principals:   principals,
		})
	}
	if len(rules) == 0 {
		rules = nil
	}
	if len(pathRules) == 0 {
		pathRules = nil
	}
	return &ACLMappingConfig{
		DefaultRole:           defaultRole,
		AutoMatchExternalKeys: &autoMatch,
		AllowEmailAutoMatch:   input.AllowEmailAutoMatch,
		FallbackToDefaultACL:  input.FallbackToDefaultACL,
		Rules:                 rules,
		PathRules:             pathRules,
	}, nil
}

func dedupeNonEmptyStrings(values []string, maxLen, maxCount int) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v == "" || utf8.RuneCountInString(v) > maxLen {
			continue
		}
		key := strings.ToLower(v)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, v)
		if maxCount > 0 && len(out) >= maxCount {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// normalizeSourceACL sanitizes and bounds external ACL entries in O(P).
// If raw input carried non-empty ACL entries that were all unrecognized or
// invalid (such as unknown principal types), it returns a fail-closed marker
// SourceACL so downstream ACL resolution does not fall back to defaultAcl.
func normalizeSourceACL(raw *SourceACL) *SourceACL {
	if raw == nil {
		return nil
	}
	hasUnrecognized := raw.hasUnrecognizedEntries
	var unrecognized []string
	unrecognizedSeen := make(map[string]struct{})
	recordUnrecognized := func(entry string) {
		hasUnrecognized = true
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" || len(unrecognized) >= maxUnmappedKeysReported {
			return
		}
		trimmed = truncate(trimmed, 255)
		key := strings.ToLower(trimmed)
		if _, dup := unrecognizedSeen[key]; dup {
			return
		}
		unrecognizedSeen[key] = struct{}{}
		unrecognized = append(unrecognized, trimmed)
	}
	for _, prev := range raw.unrecognizedKeys {
		recordUnrecognized(prev)
	}
	checkOversized := func(prefix string, values []string) {
		for _, v := range values {
			trimmed := strings.TrimSpace(v)
			if trimmed != "" && utf8.RuneCountInString(trimmed) > 255 {
				recordUnrecognized(prefix + ":" + trimmed)
			}
		}
	}
	checkOversized("group", raw.Groups)
	checkOversized("department", raw.Departments)
	checkOversized("user", raw.Users)

	groups := dedupeNonEmptyStrings(raw.Groups, 255, maxPrincipalsPerItem)
	depts := dedupeNonEmptyStrings(raw.Departments, 255, maxPrincipalsPerItem)
	users := dedupeNonEmptyStrings(raw.Users, 255, maxPrincipalsPerItem)
	principals := make([]SourceACLPrincipal, 0, len(raw.Principals))
	seen := make(map[string]struct{}, len(raw.Principals))
	for _, p := range raw.Principals {
		pType := strings.ToLower(strings.TrimSpace(p.Type))
		id := strings.TrimSpace(p.ID)
		if pType != models.FolderACLPrincipalUser && pType != models.FolderACLPrincipalDepartment && pType != models.FolderACLPrincipalGroup {
			if pType != "" || id != "" {
				if pType != "" && id != "" {
					recordUnrecognized(pType + ":" + id)
				} else if pType != "" {
					recordUnrecognized(pType)
				} else {
					recordUnrecognized(id)
				}
			}
			continue
		}
		if id == "" || utf8.RuneCountInString(id) > 255 {
			if id != "" {
				recordUnrecognized(pType + ":" + id)
			}
			continue
		}
		role := strings.ToLower(strings.TrimSpace(p.Role))
		if role != "editor" {
			role = "viewer"
		}
		key := pType + "\x00" + strings.ToLower(id)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		principals = append(principals, SourceACLPrincipal{Type: pType, ID: id, Role: role})
		if len(principals) >= maxPrincipalsPerItem {
			break
		}
	}
	if len(groups) == 0 && len(depts) == 0 && len(users) == 0 && len(principals) == 0 {
		if hasUnrecognized {
			return &SourceACL{
				hasUnrecognizedEntries: true,
				unrecognizedKeys:       unrecognized,
			}
		}
		return nil
	}
	return &SourceACL{
		Groups:                 groups,
		Departments:            depts,
		Users:                  users,
		Principals:             principals,
		hasUnrecognizedEntries: hasUnrecognized,
		unrecognizedKeys:       unrecognized,
	}
}

// canonicalizeSourceACL returns a normalized SourceACL with all slices sorted
// canonically so manifest hashing never drifts due to upstream ordering changes.
func canonicalizeSourceACL(raw *SourceACL) *SourceACL {
	norm := normalizeSourceACL(raw)
	if norm == nil {
		return nil
	}
	sortStringsCaseInsensitive := func(values []string) {
		sort.Slice(values, func(i, j int) bool {
			li, lj := strings.ToLower(values[i]), strings.ToLower(values[j])
			if li != lj {
				return li < lj
			}
			return values[i] < values[j]
		})
	}
	sortStringsCaseInsensitive(norm.Groups)
	sortStringsCaseInsensitive(norm.Departments)
	sortStringsCaseInsensitive(norm.Users)
	sortStringsCaseInsensitive(norm.unrecognizedKeys)
	sort.Slice(norm.Principals, func(i, j int) bool {
		if norm.Principals[i].Type != norm.Principals[j].Type {
			return norm.Principals[i].Type < norm.Principals[j].Type
		}
		li, lj := strings.ToLower(norm.Principals[i].ID), strings.ToLower(norm.Principals[j].ID)
		if li != lj {
			return li < lj
		}
		if norm.Principals[i].ID != norm.Principals[j].ID {
			return norm.Principals[i].ID < norm.Principals[j].ID
		}
		return norm.Principals[i].Role < norm.Principals[j].Role
	})
	return norm
}

func sourceACLCanonicalDigest(acl *SourceACL) string {
	norm := normalizeSourceACL(acl)
	if norm == nil {
		return ""
	}
	entries := make([]string, 0, len(norm.Groups)+len(norm.Departments)+len(norm.Users)+len(norm.Principals)+len(norm.unrecognizedKeys)+1)
	for _, g := range norm.Groups {
		entries = append(entries, "g:"+strings.ToLower(g))
	}
	for _, d := range norm.Departments {
		entries = append(entries, "d:"+strings.ToLower(d))
	}
	for _, u := range norm.Users {
		entries = append(entries, "u:"+strings.ToLower(u))
	}
	for _, p := range norm.Principals {
		entries = append(entries, "p:"+p.Type+":"+strings.ToLower(p.ID)+":"+p.Role)
	}
	if norm.hasUnrecognizedEntries {
		entries = append(entries, "unrecognized:1")
		for _, k := range norm.unrecognizedKeys {
			entries = append(entries, "x:"+strings.ToLower(k))
		}
	}
	sort.Strings(entries)
	sum := sha256.Sum256([]byte(strings.Join(entries, "\n")))
	return hex.EncodeToString(sum[:])
}

// canonicalResolvedACLHash computes a stable digest of resolved platform grants
// so ACL-only changes trigger fast reconciliation without re-downloading files.
func canonicalResolvedACLHash(grants []resolvedGrant) string {
	if len(grants) == 0 {
		sum := sha256.Sum256([]byte("d4-acl-v1:empty"))
		return hex.EncodeToString(sum[:])
	}
	parts := make([]string, len(grants))
	for i, g := range grants {
		parts[i] = g.PrincipalType + ":" + g.PrincipalID + ":" + g.Role
	}
	sort.Strings(parts)
	sum := sha256.Sum256([]byte("d4-acl-v1\n" + strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])
}

// tenantPrincipalResolver maps external keys to validated tenant-local
// principals in O(1) per lookup after at most 3 batched DB queries.
type tenantPrincipalResolver struct {
	deptByID          map[string]string
	deptByExternalKey map[string]string
	groupByID         map[string]string
	groupByExternalID map[string]string
	groupByName       map[string]string
	memberUserIDs     map[string]struct{}
	userByEmail       map[string]string
	userNameByID      map[string]string
}

func loadTenantPrincipalResolver(ctx context.Context, db *gorm.DB, tenantID string) (*tenantPrincipalResolver, error) {
	res := &tenantPrincipalResolver{
		deptByID:          make(map[string]string),
		deptByExternalKey: make(map[string]string),
		groupByID:         make(map[string]string),
		groupByExternalID: make(map[string]string),
		groupByName:       make(map[string]string),
		memberUserIDs:     make(map[string]struct{}),
		userByEmail:       make(map[string]string),
		userNameByID:      make(map[string]string),
	}
	if db == nil || strings.TrimSpace(tenantID) == "" {
		return res, nil
	}
	if hasTableCached(db, &models.Department{}, "departments") {
		var depts []models.Department
		if err := tenantdb.MustScoped(db.WithContext(ctx), tenantID).
			Select("id, name, external_group_key").
			Order("id ASC").
			Find(&depts).Error; err != nil {
			return nil, fmt.Errorf("load tenant departments for acl resolver: %w", err)
		}
		for _, d := range depts {
			res.deptByID[d.ID] = d.Name
			if key := strings.ToLower(strings.TrimSpace(d.ExternalGroupKey)); key != "" {
				res.deptByExternalKey[key] = d.ID
			}
		}
	}
	if hasTableCached(db, &models.SCIMGroup{}, "scim_groups") {
		var groups []models.SCIMGroup
		if err := tenantdb.MustScoped(db.WithContext(ctx), tenantID).
			Select("id, external_id, display_name").
			Order("id ASC").
			Find(&groups).Error; err != nil {
			return nil, fmt.Errorf("load tenant scim groups for acl resolver: %w", err)
		}
		for _, g := range groups {
			res.groupByID[g.ID] = g.DisplayName
			if ext := strings.ToLower(strings.TrimSpace(g.ExternalID)); ext != "" {
				res.groupByExternalID[ext] = g.ID
			}
			if name := strings.ToLower(strings.TrimSpace(g.DisplayName)); name != "" {
				if _, exists := res.groupByName[name]; !exists {
					res.groupByName[name] = g.ID
				}
			}
		}
	}
	if hasTableCached(db, &models.Membership{}, "memberships") {
		var memberships []models.Membership
		if err := tenantdb.MustScoped(db.WithContext(ctx), tenantID).
			Select("user_id").
			Find(&memberships).Error; err != nil {
			return nil, fmt.Errorf("load tenant memberships for acl resolver: %w", err)
		}
		userIDs := make([]string, 0, len(memberships))
		for _, m := range memberships {
			if m.UserID == "" {
				continue
			}
			if _, seen := res.memberUserIDs[m.UserID]; !seen {
				res.memberUserIDs[m.UserID] = struct{}{}
				userIDs = append(userIDs, m.UserID)
			}
		}
		if len(userIDs) > 0 && hasTableCached(db, &models.User{}, "users") {
			batchSize := aclUserBatchSize
			if batchSize <= 0 || batchSize > 1000 {
				batchSize = 1000
			}
			for start := 0; start < len(userIDs); start += batchSize {
				end := start + batchSize
				if end > len(userIDs) {
					end = len(userIDs)
				}
				var users []models.User
				if err := db.WithContext(ctx).Select("id, email, display_name").Where("id IN ?", userIDs[start:end]).Find(&users).Error; err != nil {
					return nil, fmt.Errorf("load tenant user emails for acl resolver: %w", err)
				}
				for _, u := range users {
					if email := strings.ToLower(strings.TrimSpace(u.Email)); email != "" {
						res.userByEmail[email] = u.ID
					}
					name := strings.TrimSpace(u.DisplayName)
					if name == "" {
						name = strings.TrimSpace(u.Email)
					}
					if name != "" {
						res.userNameByID[u.ID] = name
					}
				}
			}
		}
	}
	return res, nil
}

func (r *tenantPrincipalResolver) hasPrincipal(pType, pID string) bool {
	if r == nil {
		return false
	}
	switch pType {
	case models.FolderACLPrincipalUser:
		_, ok := r.memberUserIDs[pID]
		return ok
	case models.FolderACLPrincipalDepartment:
		_, ok := r.deptByID[pID]
		return ok
	case models.FolderACLPrincipalGroup:
		_, ok := r.groupByID[pID]
		return ok
	default:
		return false
	}
}

func (r *tenantPrincipalResolver) validateRuleTargets(cfg *ACLMappingConfig) error {
	if cfg == nil {
		return nil
	}
	for _, rule := range cfg.Rules {
		if !r.hasPrincipal(rule.PrincipalType, rule.PrincipalID) {
			return apperror.Invalidf("aclMapping rule target %s:%s does not exist in this organization", rule.PrincipalType, rule.PrincipalID)
		}
	}
	for _, pr := range cfg.PathRules {
		for _, p := range pr.Principals {
			if !r.hasPrincipal(p.Type, p.ID) {
				return apperror.Invalidf("aclMapping pathRule %q principal %s:%s does not exist in this organization", pr.PathPrefix, p.Type, p.ID)
			}
		}
	}
	return nil
}

func indexRulesByKey(cfg *ACLMappingConfig) (map[string][]ExternalACLRule, []ExternalACLRule) {
	if cfg == nil || len(cfg.Rules) == 0 {
		return nil, nil
	}
	byKey := make(map[string][]ExternalACLRule, len(cfg.Rules))
	var wildcard []ExternalACLRule
	for _, rule := range cfg.Rules {
		k := strings.ToLower(strings.TrimSpace(rule.ExternalKey))
		if k == "*" {
			wildcard = append(wildcard, rule)
			continue
		}
		byKey[k] = append(byKey[k], rule)
	}
	return byKey, wildcard
}

func mergeGrant(acc map[string]resolvedGrant, g resolvedGrant) {
	key := g.PrincipalType + "\x00" + g.PrincipalID
	if prev, ok := acc[key]; ok {
		if prev.Role != "editor" && g.Role == "editor" {
			prev.Role = "editor"
			acc[key] = prev
		}
		return
	}
	acc[key] = g
}

func sortedGrants(acc map[string]resolvedGrant) []resolvedGrant {
	if len(acc) == 0 {
		return nil
	}
	out := make([]resolvedGrant, 0, len(acc))
	for _, g := range acc {
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].PrincipalType != out[j].PrincipalType {
			return out[i].PrincipalType < out[j].PrincipalType
		}
		return out[i].PrincipalID < out[j].PrincipalID
	})
	return out
}

func (r *tenantPrincipalResolver) resolveOneExternalKey(extKey, hintType, role string, cfg *ACLMappingConfig, byKey map[string][]ExternalACLRule, acc map[string]resolvedGrant) bool {
	trimmed := strings.TrimSpace(extKey)
	if trimmed == "" {
		return true
	}
	lower := strings.ToLower(trimmed)
	matched := false
	// 1. Explicit rules always win (and can map one external key to multiple principals).
	// When an explicit rule exists for this external key, never fall through to
	// auto-match even if all configured target principals were deleted.
	if rules, ok := byKey[lower]; ok {
		for _, rule := range rules {
			if !r.hasPrincipal(rule.PrincipalType, rule.PrincipalID) {
				continue
			}
			effectiveRole := rule.Role
			if effectiveRole == "" {
				effectiveRole = role
			}
			mergeGrant(acc, resolvedGrant{
				PrincipalType: rule.PrincipalType,
				PrincipalID:   rule.PrincipalID,
				Role:          effectiveRole,
				ExternalKey:   trimmed,
			})
			matched = true
		}
		return matched
	}
	if cfg != nil && !cfg.autoMatch() {
		return false
	}
	// 2. Auto-match against existing tenant-local departments, SCIM groups, and users.
	switch hintType {
	case models.FolderACLPrincipalDepartment:
		if id, ok := r.deptByExternalKey[lower]; ok {
			mergeGrant(acc, resolvedGrant{PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: id, Role: role, ExternalKey: trimmed})
			return true
		}
		if _, ok := r.deptByID[trimmed]; ok {
			mergeGrant(acc, resolvedGrant{PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: trimmed, Role: role, ExternalKey: trimmed})
			return true
		}
	case models.FolderACLPrincipalGroup:
		if id, ok := r.groupByExternalID[lower]; ok {
			mergeGrant(acc, resolvedGrant{PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: id, Role: role, ExternalKey: trimmed})
			return true
		}
		if id, ok := r.groupByName[lower]; ok {
			mergeGrant(acc, resolvedGrant{PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: id, Role: role, ExternalKey: trimmed})
			return true
		}
		if _, ok := r.groupByID[trimmed]; ok {
			mergeGrant(acc, resolvedGrant{PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: trimmed, Role: role, ExternalKey: trimmed})
			return true
		}
		// External group keys may also bind to B6-d departments via external_group_key.
		if id, ok := r.deptByExternalKey[lower]; ok {
			mergeGrant(acc, resolvedGrant{PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: id, Role: role, ExternalKey: trimmed})
			return true
		}
	case models.FolderACLPrincipalUser:
		if _, ok := r.memberUserIDs[trimmed]; ok {
			mergeGrant(acc, resolvedGrant{PrincipalType: models.FolderACLPrincipalUser, PrincipalID: trimmed, Role: role, ExternalKey: trimmed})
			return true
		}
		if cfg != nil && cfg.AllowEmailAutoMatch {
			if id, ok := r.userByEmail[lower]; ok {
				mergeGrant(acc, resolvedGrant{PrincipalType: models.FolderACLPrincipalUser, PrincipalID: id, Role: role, ExternalKey: trimmed})
				return true
			}
		}
	default:
		// Unhinted external key (e.g., pathRule externalKeys): department key -> SCIM group -> user (if email match enabled).
		if id, ok := r.deptByExternalKey[lower]; ok {
			mergeGrant(acc, resolvedGrant{PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: id, Role: role, ExternalKey: trimmed})
			return true
		}
		if id, ok := r.groupByExternalID[lower]; ok {
			mergeGrant(acc, resolvedGrant{PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: id, Role: role, ExternalKey: trimmed})
			return true
		}
		if id, ok := r.groupByName[lower]; ok {
			mergeGrant(acc, resolvedGrant{PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: id, Role: role, ExternalKey: trimmed})
			return true
		}
		if _, ok := r.deptByID[trimmed]; ok {
			mergeGrant(acc, resolvedGrant{PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: trimmed, Role: role, ExternalKey: trimmed})
			return true
		}
		if _, ok := r.groupByID[trimmed]; ok {
			mergeGrant(acc, resolvedGrant{PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: trimmed, Role: role, ExternalKey: trimmed})
			return true
		}
		if cfg != nil && cfg.AllowEmailAutoMatch {
			if id, ok := r.userByEmail[lower]; ok {
				mergeGrant(acc, resolvedGrant{PrincipalType: models.FolderACLPrincipalUser, PrincipalID: id, Role: role, ExternalKey: trimmed})
				return true
			}
		}
	}
	return false
}

func (r *tenantPrincipalResolver) resolveSourceACL(acl *SourceACL, cfg *ACLMappingConfig, forceViewer bool, byKey map[string][]ExternalACLRule) ([]resolvedGrant, []string) {
	acc := make(map[string]resolvedGrant)
	var unmapped []string
	unmappedSeen := make(map[string]struct{})
	recordUnmapped := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" || len(unmapped) >= maxUnmappedKeysReported {
			return
		}
		lk := strings.ToLower(k)
		if _, dup := unmappedSeen[lk]; dup {
			return
		}
		unmappedSeen[lk] = struct{}{}
		unmapped = append(unmapped, k)
	}

	defaultRole := "viewer"
	if !forceViewer {
		defaultRole = cfg.effectiveDefaultRole()
	}
	norm := normalizeSourceACL(acl)
	if norm == nil {
		return nil, nil
	}
	for _, g := range norm.Groups {
		if !r.resolveOneExternalKey(g, models.FolderACLPrincipalGroup, defaultRole, cfg, byKey, acc) {
			recordUnmapped(g)
		}
	}
	for _, d := range norm.Departments {
		if !r.resolveOneExternalKey(d, models.FolderACLPrincipalDepartment, defaultRole, cfg, byKey, acc) {
			recordUnmapped(d)
		}
	}
	for _, u := range norm.Users {
		if !r.resolveOneExternalKey(u, models.FolderACLPrincipalUser, defaultRole, cfg, byKey, acc) {
			recordUnmapped(u)
		}
	}
	for _, p := range norm.Principals {
		role := p.Role
		if forceViewer || role == "" {
			role = defaultRole
		}
		if !r.resolveOneExternalKey(p.ID, p.Type, role, cfg, byKey, acc) {
			recordUnmapped(p.Type + ":" + p.ID)
		}
	}
	for _, rawUnrecognized := range norm.unrecognizedKeys {
		recordUnmapped(rawUnrecognized)
	}
	return sortedGrants(acc), unmapped
}

// resolveFolderMappingGrants computes desired managed folder_acl_entries for
// aclMode='external_group_mapping'.
func (r *tenantPrincipalResolver) resolveFolderMappingGrants(cfg *ACLMappingConfig, manifestDefaultACL *SourceACL) ([]resolvedGrant, []string) {
	byKey, wildcard := indexRulesByKey(cfg)
	acc := make(map[string]resolvedGrant)
	var unmapped []string

	// Wildcard rules ("*") always apply to the connector's target folder.
	for _, rule := range wildcard {
		if !r.hasPrincipal(rule.PrincipalType, rule.PrincipalID) {
			continue
		}
		mergeGrant(acc, resolvedGrant{
			PrincipalType: rule.PrincipalType,
			PrincipalID:   rule.PrincipalID,
			Role:          rule.Role,
			ExternalKey:   rule.ExternalKey,
		})
	}
	if !manifestDefaultACL.isEmpty() {
		resolved, missing := r.resolveSourceACL(manifestDefaultACL, cfg, false, byKey)
		for _, g := range resolved {
			mergeGrant(acc, g)
		}
		unmapped = append(unmapped, missing...)
	}
	return sortedGrants(acc), unmapped
}

// resolveItemGrants computes per-document source ACL grants for
// aclMode='source_item_acl' in O(P + R). Returns fail-closed empty grants when
// no principals resolve.
func (r *tenantPrincipalResolver) resolveItemGrants(cfg *ACLMappingConfig, item ManifestItem, manifestDefaultACL *SourceACL, byKey map[string][]ExternalACLRule, wildcard []ExternalACLRule) ([]resolvedGrant, string, []string) {
	acc := make(map[string]resolvedGrant)
	var unmapped []string
	unmappedSeen := make(map[string]struct{})
	addUnmapped := func(keys []string) {
		for _, k := range keys {
			lk := strings.ToLower(k)
			if _, dup := unmappedSeen[lk]; dup || len(unmapped) >= maxUnmappedKeysReported {
				continue
			}
			unmappedSeen[lk] = struct{}{}
			unmapped = append(unmapped, k)
		}
	}

	hasAnySourceInput := false
	if !item.ACL.isEmpty() {
		hasAnySourceInput = true
		grants, missing := r.resolveSourceACL(item.ACL, cfg, true, byKey)
		for _, g := range grants {
			mergeGrant(acc, g)
		}
		addUnmapped(missing)
	}

	// Merge matching path prefix rules (supports S3/WebDAV/generic feeds).
	if cfg != nil && len(cfg.PathRules) > 0 {
		matchTarget := normalizeACLPathPrefix(item.Path)
		if matchTarget == "" {
			matchTarget = normalizeACLPathPrefix(item.ExternalID)
		}
		for _, pr := range cfg.PathRules {
			prefix := normalizeACLPathPrefix(pr.PathPrefix)
			if prefix == "" {
				continue
			}
			if matchTarget == prefix || strings.HasPrefix(matchTarget, prefix+"/") {
				hasAnySourceInput = true
				for _, extKey := range pr.ExternalKeys {
					if !r.resolveOneExternalKey(extKey, "", "viewer", cfg, byKey, acc) {
						addUnmapped([]string{extKey})
					}
				}
				for _, p := range pr.Principals {
					if !r.resolveOneExternalKey(p.ID, p.Type, "viewer", cfg, byKey, acc) {
						addUnmapped([]string{p.Type + ":" + p.ID})
					}
				}
			}
		}
	}

	if !hasAnySourceInput && cfg != nil && cfg.FallbackToDefaultACL {
		for _, rule := range wildcard {
			if r.hasPrincipal(rule.PrincipalType, rule.PrincipalID) {
				mergeGrant(acc, resolvedGrant{
					PrincipalType: rule.PrincipalType,
					PrincipalID:   rule.PrincipalID,
					Role:          "viewer",
					ExternalKey:   rule.ExternalKey,
				})
			}
		}
		if !manifestDefaultACL.isEmpty() {
			grants, missing := r.resolveSourceACL(manifestDefaultACL, cfg, true, byKey)
			for _, g := range grants {
				mergeGrant(acc, g)
			}
			addUnmapped(missing)
		}
	}

	finalGrants := sortedGrants(acc)
	return finalGrants, canonicalResolvedACLHash(finalGrants), unmapped
}

// reconcileConnectorFolderACLs syncs connector-managed folder_acl_entries on
// targetFolderID while strictly preserving manual admin entries.
func reconcileConnectorFolderACLs(ctx context.Context, db *gorm.DB, tenantID, knowledgeBaseID, connectorID, folderID string, desired []resolvedGrant) (bool, error) {
	if db == nil || !hasTableCached(db, &models.FolderACLEntry{}, "folder_acl_entries") || strings.TrimSpace(folderID) == "" {
		return false, nil
	}
	now := time.Now().UTC()
	changed := false
	err := tenantdb.InTx(ctx, db, tenantID, func(tx *gorm.DB) error {
		var existing []models.FolderACLEntry
		if err := tenantdb.MustScoped(tx, tenantID).
			Where("knowledge_base_id = ? AND folder_id = ?", knowledgeBaseID, folderID).
			Find(&existing).Error; err != nil {
			return fmt.Errorf("load folder acl entries for connector sync: %w", err)
		}
		existingByKey := make(map[string]models.FolderACLEntry, len(existing))
		for _, row := range existing {
			existingByKey[row.EffectivePrincipalType()+"\x00"+row.EffectivePrincipalID()] = row
		}
		desiredByKey := make(map[string]resolvedGrant, len(desired))
		for _, g := range desired {
			desiredByKey[g.PrincipalType+"\x00"+g.PrincipalID] = g
		}
		// Delete stale entries owned exclusively by this connector.
		for key, row := range existingByKey {
			if row.SourceConnectorID != connectorID {
				continue
			}
			if _, keep := desiredByKey[key]; !keep {
				if err := tenantdb.MustScoped(tx, tenantID).
					Where("folder_id = ? AND principal_type = ? AND principal_id = ? AND source_connector_id = ?",
						folderID, row.EffectivePrincipalType(), row.EffectivePrincipalID(), connectorID).
					Delete(&models.FolderACLEntry{}).Error; err != nil {
					return fmt.Errorf("delete stale connector folder acl: %w", err)
				}
				changed = true
			}
		}
		// Upsert desired entries without overwriting manual or foreign-connector rows.
		for key, g := range desiredByKey {
			if row, exists := existingByKey[key]; exists {
				if row.SourceConnectorID != connectorID {
					continue
				}
				if row.Role == g.Role && row.ExternalKey == truncate(g.ExternalKey, 255) {
					continue
				}
				if err := tenantdb.MustScoped(tx, tenantID).
					Model(&models.FolderACLEntry{}).
					Where("folder_id = ? AND principal_type = ? AND principal_id = ? AND source_connector_id = ?",
						folderID, g.PrincipalType, g.PrincipalID, connectorID).
					Updates(map[string]any{
						"role":         g.Role,
						"external_key": truncate(g.ExternalKey, 255),
						"updated_at":   now,
					}).Error; err != nil {
					return fmt.Errorf("update connector folder acl: %w", err)
				}
				changed = true
				continue
			}
			entry := models.FolderACLEntry{
				TenantID:          tenantID,
				KnowledgeBaseID:   knowledgeBaseID,
				FolderID:          folderID,
				PrincipalType:     g.PrincipalType,
				PrincipalID:       g.PrincipalID,
				Role:              g.Role,
				SourceConnectorID: connectorID,
				ExternalKey:       truncate(g.ExternalKey, 255),
				CreatedAt:         now,
				UpdatedAt:         now,
			}
			if g.PrincipalType == models.FolderACLPrincipalUser {
				entry.UserID = g.PrincipalID
			}
			if err := tx.Create(&entry).Error; err != nil {
				return fmt.Errorf("create connector folder acl: %w", err)
			}
			changed = true
		}
		return nil
	})
	return changed, err
}

// revokeConnectorFolderACLs removes only folder_acl_entries owned by connectorID.
func revokeConnectorFolderACLs(ctx context.Context, db *gorm.DB, tenantID, connectorID string) (int64, error) {
	if db == nil {
		return 0, nil
	}
	return revokeConnectorFolderACLsTx(db.WithContext(ctx), tenantID, connectorID)
}

func revokeConnectorFolderACLsTx(tx *gorm.DB, tenantID, connectorID string) (int64, error) {
	if tx == nil || !hasTableCached(tx, &models.FolderACLEntry{}, "folder_acl_entries") {
		return 0, nil
	}
	res := tenantdb.MustScoped(tx, tenantID).
		Where("source_connector_id = ?", connectorID).
		Delete(&models.FolderACLEntry{})
	if res.Error != nil {
		return 0, fmt.Errorf("revoke connector folder acls: %w", res.Error)
	}
	return res.RowsAffected, nil
}

// clearConnectorSourceACLsTx removes document_source_acls owned by connectorID,
// clears documents.source_acl_enforced for affected documents that do not retain
// grants from another connector, resets connector_items.acl_hash, and returns
// the sorted document IDs whose external search index metadata (source_acl_enforced
// or allowed_principals) must be refreshed after commit.
func clearConnectorSourceACLsTx(tx *gorm.DB, tenantID, connectorID string, now time.Time) (bool, []string, error) {
	if tx == nil {
		return false, nil, nil
	}
	changed := false
	docIDSet := map[string]struct{}{}
	affectedIndexDocs := map[string]struct{}{}
	if hasTableCached(tx, &models.ConnectorItem{}, "connector_items") {
		var itemDocIDs []string
		if err := tenantdb.MustScoped(tx, tenantID).
			Model(&models.ConnectorItem{}).
			Where("connector_id = ? AND document_id IS NOT NULL AND document_id <> ''", connectorID).
			Distinct().
			Pluck("document_id", &itemDocIDs).Error; err != nil {
			return false, nil, fmt.Errorf("load connector item document ids: %w", err)
		}
		for _, id := range itemDocIDs {
			if id != "" {
				docIDSet[id] = struct{}{}
			}
		}
		if err := tenantdb.MustScoped(tx, tenantID).
			Model(&models.ConnectorItem{}).
			Where("connector_id = ? AND acl_hash <> ''", connectorID).
			Updates(map[string]any{"acl_hash": "", "updated_at": now}).Error; err != nil {
			return false, nil, fmt.Errorf("clear connector item acl hashes: %w", err)
		}
	}
	hasSourceACL := hasTableCached(tx, &models.DocumentSourceACL{}, "document_source_acls")
	if hasSourceACL {
		var aclDocIDs []string
		if err := tenantdb.MustScoped(tx, tenantID).
			Model(&models.DocumentSourceACL{}).
			Where("connector_id = ?", connectorID).
			Distinct().
			Pluck("document_id", &aclDocIDs).Error; err != nil {
			return false, nil, fmt.Errorf("load connector source acl document ids: %w", err)
		}
		for _, id := range aclDocIDs {
			if id != "" {
				docIDSet[id] = struct{}{}
				affectedIndexDocs[id] = struct{}{}
			}
		}
		del := tenantdb.MustScoped(tx, tenantID).
			Where("connector_id = ?", connectorID).
			Delete(&models.DocumentSourceACL{})
		if del.Error != nil {
			return false, nil, fmt.Errorf("delete connector document source acls: %w", del.Error)
		}
		if del.RowsAffected > 0 {
			changed = true
		}
	}
	if len(docIDSet) > 0 && hasTableCached(tx, &models.Document{}, "documents") {
		docIDs := make([]string, 0, len(docIDSet))
		for id := range docIDSet {
			docIDs = append(docIDs, id)
		}
		sort.Strings(docIDs)
		const batchSize = 500
		for start := 0; start < len(docIDs); start += batchSize {
			end := start + batchSize
			if end > len(docIDs) {
				end = len(docIDs)
			}
			batch := docIDs[start:end]
			selectQuery := tenantdb.MustScoped(tx, tenantID).
				Model(&models.Document{}).
				Where("id IN ? AND source_acl_enforced = ?", batch, true)
			if hasSourceACL {
				selectQuery = selectQuery.Where("NOT EXISTS (SELECT 1 FROM document_source_acls dsa WHERE dsa.tenant_id = ? AND dsa.document_id = documents.id)", tenantID)
			}
			var clearedBatch []string
			if err := selectQuery.Pluck("id", &clearedBatch).Error; err != nil {
				return false, nil, fmt.Errorf("select documents clearing source_acl_enforced: %w", err)
			}
			if len(clearedBatch) == 0 {
				continue
			}
			upd := tenantdb.MustScoped(tx, tenantID).
				Model(&models.Document{}).
				Where("id IN ?", clearedBatch).
				Updates(map[string]any{"source_acl_enforced": false, "updated_at": now})
			if upd.Error != nil {
				return false, nil, fmt.Errorf("clear document source_acl_enforced: %w", upd.Error)
			}
			if upd.RowsAffected > 0 {
				changed = true
				for _, id := range clearedBatch {
					affectedIndexDocs[id] = struct{}{}
				}
			}
		}
	}
	syncDocIDs := make([]string, 0, len(affectedIndexDocs))
	for id := range affectedIndexDocs {
		syncDocIDs = append(syncDocIDs, id)
	}
	sort.Strings(syncDocIDs)
	return changed, syncDocIDs, nil
}

// reconcileDocumentSourceACLsTx atomically enables source_acl_enforced on the
// document and syncs its exact document_source_acls grant set in O(K).
func reconcileDocumentSourceACLsTx(tx *gorm.DB, tenantID, knowledgeBaseID, connectorID, documentID string, desired []resolvedGrant, now time.Time) (bool, error) {
	if tx == nil || !hasTableCached(tx, &models.DocumentSourceACL{}, "document_source_acls") {
		return false, nil
	}
	changed := false
	upd := tenantdb.MustScoped(tx, tenantID).
		Model(&models.Document{}).
		Where("id = ? AND source_acl_enforced = ?", documentID, false).
		Updates(map[string]any{"source_acl_enforced": true, "updated_at": now})
	if upd.Error != nil {
		return false, fmt.Errorf("mark document source_acl_enforced: %w", upd.Error)
	}
	if upd.RowsAffected > 0 {
		changed = true
	}

	var existing []models.DocumentSourceACL
	if err := tenantdb.MustScoped(tx, tenantID).
		Where("document_id = ?", documentID).
		Find(&existing).Error; err != nil {
		return false, fmt.Errorf("load document source acls: %w", err)
	}
	existingByKey := make(map[string]models.DocumentSourceACL, len(existing))
	for _, row := range existing {
		existingByKey[row.PrincipalType+"\x00"+row.PrincipalID] = row
	}
	desiredByKey := make(map[string]resolvedGrant, len(desired))
	for _, g := range desired {
		desiredByKey[g.PrincipalType+"\x00"+g.PrincipalID] = g
	}
	for key, row := range existingByKey {
		if _, keep := desiredByKey[key]; !keep {
			if err := tenantdb.MustScoped(tx, tenantID).
				Where("document_id = ? AND principal_type = ? AND principal_id = ?", documentID, row.PrincipalType, row.PrincipalID).
				Delete(&models.DocumentSourceACL{}).Error; err != nil {
				return false, fmt.Errorf("delete stale document source acl: %w", err)
			}
			changed = true
		}
	}
	toCreate := make([]models.DocumentSourceACL, 0, len(desiredByKey))
	for key, g := range desiredByKey {
		if _, exists := existingByKey[key]; exists {
			continue
		}
		toCreate = append(toCreate, models.DocumentSourceACL{
			TenantID:        tenantID,
			KnowledgeBaseID: knowledgeBaseID,
			DocumentID:      documentID,
			ConnectorID:     connectorID,
			PrincipalType:   g.PrincipalType,
			PrincipalID:     g.PrincipalID,
			ExternalKey:     truncate(g.ExternalKey, 255),
			CreatedAt:       now,
		})
	}
	if len(toCreate) > 0 {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&toCreate).Error; err != nil {
			return false, fmt.Errorf("insert document source acls: %w", err)
		}
		changed = true
	}
	return changed, nil
}

// extractSourceACLFromMap parses flexible JSON ACL shapes emitted by OA/DMS
// REST APIs (arrays of strings, comma-separated strings, or structured
// principal objects) in O(P).
func extractSourceACLFromMap(raw map[string]any, groupsField, deptsField, usersField, principalsField string) *SourceACL {
	if raw == nil {
		return nil
	}
	acl := &SourceACL{}
	if groupsField != "" {
		acl.Groups = lookupJSONStringSlice(raw, groupsField)
	}
	if deptsField != "" {
		acl.Departments = lookupJSONStringSlice(raw, deptsField)
	}
	if usersField != "" {
		acl.Users = lookupJSONStringSlice(raw, usersField)
	}
	if principalsField != "" {
		if v, ok := lookupJSONValue(raw, principalsField); ok {
			if items, ok := v.([]any); ok {
				for _, entry := range items {
					m, ok := entry.(map[string]any)
					if !ok {
						continue
					}
					pType := strings.TrimSpace(lookupJSONString(m, "type"))
					pID := strings.TrimSpace(lookupJSONString(m, "id"))
					pRole := strings.TrimSpace(lookupJSONString(m, "role"))
					if pType != "" && pID != "" {
						acl.Principals = append(acl.Principals, SourceACLPrincipal{Type: pType, ID: pID, Role: pRole})
					}
				}
			}
		}
	}
	return normalizeSourceACL(acl)
}

func lookupJSONStringSlice(root any, fieldPath string) []string {
	val, ok := lookupJSONValue(root, fieldPath)
	if !ok || val == nil {
		return nil
	}
	switch v := val.(type) {
	case []any:
		out := make([]string, 0, len(v))
		for _, elem := range v {
			if s, ok := elem.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		return out
	case string:
		parts := strings.Split(v, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	default:
		return nil
	}
}
