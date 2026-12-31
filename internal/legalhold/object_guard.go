package legalhold

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

const defaultObjectGuardActor = "object_guard"

type objectGuardActorKey struct{}

// WithObjectGuardActor attaches the initiating actor ID to ctx so blocked
// object-store deletion audits record the true caller instead of a generic
// guard identifier.
func WithObjectGuardActor(ctx context.Context, actorID string) context.Context {
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		return ctx
	}
	return context.WithValue(ctx, objectGuardActorKey{}, actorID)
}

func objectGuardActor(ctx context.Context) string {
	if ctx != nil {
		if actor, ok := ctx.Value(objectGuardActorKey{}).(string); ok {
			if trimmed := strings.TrimSpace(actor); trimmed != "" {
				return trimmed
			}
		}
	}
	return defaultObjectGuardActor
}

func normalizeObjectPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	trimmed = strings.ReplaceAll(trimmed, "\\", "/")
	cleaned := path.Clean("/" + trimmed)
	return strings.TrimPrefix(cleaned, "/")
}

func hasTrailingSlash(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return strings.HasSuffix(trimmed, "/") || strings.HasSuffix(trimmed, "\\")
}

func hasTraversalSegment(raw string) bool {
	normalized := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func isSafeEDiscoveryPath(raw, normalized string) bool {
	if normalized == "" || hasTraversalSegment(raw) {
		return false
	}
	return normalized == "ediscovery" || strings.HasPrefix(normalized, "ediscovery/")
}

var (
	tableKeyDocPattern               = regexp.MustCompile(`^(?:[^/]+/)*?tenant=([^/]+)/kb=([^/]+)/doc=([^/]+)(?:/ver=([^/]+))?(?:/|$)`)
	tablePrefixDocPattern            = regexp.MustCompile(`^(?:[^/]+/)*?tenant=([^/]+)/kb=([^/]+)/doc=([^/]+)(?:/|$)`)
	tablePrefixKBPattern             = regexp.MustCompile(`^(?:[^/]+/)*?tenant=([^/]+)/kb=([^/]+)(?:/|$)`)
	tablePrefixTenantPattern         = regexp.MustCompile(`^(?:[^/]+/)*?tenant=([^/]+)(?:/|$)`)
	canonicalObjectKeyPattern        = regexp.MustCompile(`^tenants/([^/]+)/knowledge-bases/([^/]+)/documents/([^/]+)/versions/([^/]+)/`)
	canonicalPrefixKBDocPattern      = regexp.MustCompile(`^tenants/([^/]+)/knowledge-bases/([^/]+)/documents/([^/]+)(?:/versions/([^/]+))?(?:/|$)`)
	canonicalPrefixGenericDocPattern = regexp.MustCompile(`^tenants/([^/]+)/(?:.+?/)??documents/([^/]+)(?:/versions/([^/]+))?(?:/|$)`)
	canonicalPrefixKBPattern         = regexp.MustCompile(`^tenants/([^/]+)/knowledge-bases/([^/]+)(?:/|$)`)
	canonicalPrefixTenantPattern     = regexp.MustCompile(`^tenants/([^/]+)(?:/knowledge-bases)?/?$`)
	canonicalPrefixStagingPattern    = regexp.MustCompile(`^tenants/([^/]+)/(?:tmp|uploads)(?:/|$)`)
)

func escapeLikeLiteral(value string) string {
	return strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(value)
}

// tableAssetStorageCandidates builds exact and scheme-relative storage_uri
// candidates for a key and all of its parent directory prefixes so non-canonical
// TableAsset URIs (exact file paths, directory prefixes, leading slashes, or
// s3://<bucket>/... URIs) cannot bypass legal holds on single-object delete or
// overwrite.
func tableAssetStorageCandidates(rawKey, normalizedKey string) (exact []string, schemeLike []string) {
	seenExact := map[string]struct{}{}
	seenLike := map[string]struct{}{}
	addExact := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		if _, dup := seenExact[v]; dup {
			return
		}
		seenExact[v] = struct{}{}
		exact = append(exact, v)
	}
	addLike := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		pattern := "s3://%/" + escapeLikeLiteral(v)
		if _, dup := seenLike[pattern]; dup {
			return
		}
		seenLike[pattern] = struct{}{}
		schemeLike = append(schemeLike, pattern)
	}
	addVariants := func(rel string) {
		rel = strings.TrimPrefix(strings.TrimSpace(rel), "/")
		if rel == "" {
			return
		}
		addExact(rel)
		addExact("/" + rel)
		addExact("s3://" + rel)
		addLike(rel)
	}

	addPathAndParents := func(p string) {
		p = strings.TrimPrefix(strings.TrimSpace(p), "/")
		if p == "" {
			return
		}
		addVariants(p)
		for i := 0; i < len(p); i++ {
			if p[i] != '/' {
				continue
			}
			addVariants(p[:i])
			addVariants(p[:i+1])
		}
	}

	trimmedRaw := strings.TrimSpace(rawKey)
	addExact(trimmedRaw)
	addPathAndParents(normalizedKey)
	if strings.HasPrefix(trimmedRaw, "s3://") {
		if withoutScheme := strings.TrimPrefix(trimmedRaw, "s3://"); withoutScheme != "" {
			addPathAndParents(normalizeObjectPath(withoutScheme))
			if _, rest, ok := strings.Cut(withoutScheme, "/"); ok && rest != "" {
				addPathAndParents(normalizeObjectPath(rest))
			}
		}
	}
	return exact, schemeLike
}

func applyTableAssetStorageFilter(q *gorm.DB, exact []string, schemeLike []string) *gorm.DB {
	if len(schemeLike) == 0 {
		return q.Where("storage_uri IN ?", exact)
	}
	clauses := make([]string, 0, len(schemeLike)+1)
	args := make([]any, 0, len(schemeLike)+1)
	if len(exact) > 0 {
		clauses = append(clauses, "storage_uri IN ?")
		args = append(args, exact)
	}
	for _, pat := range schemeLike {
		clauses = append(clauses, "storage_uri LIKE ? ESCAPE '!'")
		args = append(args, pat)
	}
	return q.Where("("+strings.Join(clauses, " OR ")+")", args...)
}

// FullObjectStore mirrors the object store operations required by ingestion.
type FullObjectStore interface {
	Put(ctx context.Context, key string, content []byte, contentType string) error
	Get(ctx context.Context, key string) ([]byte, error)
	Stat(ctx context.Context, key string) (int64, error)
	Open(ctx context.Context, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
	DeletePrefix(ctx context.Context, prefix string) error
}

// GuardedObjectStore wraps an ObjectStore and blocks object deletion whenever
// the target key or prefix belongs to a document covered by an active legal
// hold (B32 defense-in-depth at the storage boundary).
type GuardedObjectStore struct {
	inner FullObjectStore
	holds *Service
}

func NewGuardedObjectStore(inner FullObjectStore, holds *Service) *GuardedObjectStore {
	return &GuardedObjectStore{inner: inner, holds: holds}
}

type readerObjectStore interface {
	PutReader(ctx context.Context, key string, body io.Reader, size int64, contentType string) error
}

func (g *GuardedObjectStore) checkPutAllowed(ctx context.Context, key string) error {
	if g.holds == nil {
		return nil
	}
	normalizedKey := normalizeObjectPath(key)
	if isSafeEDiscoveryPath(key, normalizedKey) {
		return nil
	}
	if hasTraversalSegment(key) {
		return g.holds.checkObjectKeyHold(ctx, key, "overwrite_object", "object overwrite")
	}
	if normalizedKey == "" {
		return nil
	}
	exists, err := g.objectExists(ctx, key, normalizedKey)
	if err != nil {
		return err
	}
	if exists {
		if g.holds.isInFlightDerivedObjectOverwriteAllowed(ctx, normalizedKey) {
			return nil
		}
		return g.holds.checkObjectKeyHold(ctx, key, "overwrite_object", "object overwrite")
	}
	return nil
}

// isInFlightDerivedObjectOverwriteAllowed permits the ingestion pipeline to
// overwrite its own derived normalized.json artifact (for example StageParse ->
// StageNormalize or an idempotent retry) while the document version is still
// non-finalized. Source uploads, finalized EVIDENCE_READY versions, and all
// Delete/DeletePrefix operations remain strictly blocked under active holds.
func (s *Service) isInFlightDerivedObjectOverwriteAllowed(ctx context.Context, normalizedKey string) bool {
	if s == nil || s.db == nil {
		return false
	}
	parts := canonicalObjectKeyPattern.FindStringSubmatch(normalizedKey)
	if len(parts) != 5 {
		return false
	}
	tenantID, _, docID, versionID := parts[1], parts[2], parts[3], parts[4]
	prefix := fmt.Sprintf("tenants/%s/knowledge-bases/%s/documents/%s/versions/%s/", tenantID, parts[2], docID, versionID)
	suffix := strings.TrimPrefix(normalizedKey, prefix)
	if suffix != "normalized.json" {
		return false
	}
	if !s.hasTable(s.contextDB(ctx), &s.hasDocVersionsTable, &models.DocumentVersion{}) {
		return false
	}
	var status string
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, tenantID).Model(&models.DocumentVersion{}).
			Select("status").
			Where("id = ? AND document_id = ?", versionID, docID).
			Take(&status).Error
	})
	if err != nil {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "STORED", "PARSED", "NORMALIZED", "CHUNKED", "EMBEDDED":
		return true
	default:
		return false
	}
}

func (g *GuardedObjectStore) Put(ctx context.Context, key string, content []byte, contentType string) error {
	if err := g.checkPutAllowed(ctx, key); err != nil {
		return err
	}
	return g.inner.Put(ctx, key, content, contentType)
}

// PutReader streams an object write through the underlying store when it
// implements PutReader, enforcing the same legal-hold overwrite guard as Put.
func (g *GuardedObjectStore) PutReader(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	if err := g.checkPutAllowed(ctx, key); err != nil {
		return err
	}
	if rs, ok := g.inner.(readerObjectStore); ok {
		return rs.PutReader(ctx, key, body, size, contentType)
	}
	if body == nil {
		if size > 0 {
			return fmt.Errorf("read object %s: nil body for size %d", key, size)
		}
		return g.inner.Put(ctx, key, nil, contentType)
	}
	var src io.Reader = body
	if size >= 0 {
		src = io.LimitReader(body, size+1)
	}
	data, err := io.ReadAll(src)
	if err != nil {
		return fmt.Errorf("read object %s: %w", key, err)
	}
	if size >= 0 && int64(len(data)) != size {
		return fmt.Errorf("read object %s: size mismatch (read %d, expected %d)", key, len(data), size)
	}
	return g.inner.Put(ctx, key, data, contentType)
}

func (g *GuardedObjectStore) objectExists(ctx context.Context, rawKey, normalizedKey string) (bool, error) {
	if _, err := g.inner.Stat(ctx, rawKey); err == nil {
		return true, nil
	} else if !isObjectNotFoundErr(err) {
		return false, fmt.Errorf("stat object before put: %w", err)
	}
	if normalizedKey != "" && normalizedKey != rawKey {
		if _, err := g.inner.Stat(ctx, normalizedKey); err == nil {
			return true, nil
		} else if !isObjectNotFoundErr(err) {
			return false, fmt.Errorf("stat normalized object before put: %w", err)
		}
	}
	return false, nil
}

func isObjectNotFoundErr(err error) bool {
	return errors.Is(err, apperror.ErrContentUnavailable) || errors.Is(err, apperror.ErrNotFound) || errors.Is(err, os.ErrNotExist)
}

func (g *GuardedObjectStore) Get(ctx context.Context, key string) ([]byte, error) {
	return g.inner.Get(ctx, key)
}

func (g *GuardedObjectStore) Stat(ctx context.Context, key string) (int64, error) {
	return g.inner.Stat(ctx, key)
}

func (g *GuardedObjectStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	return g.inner.Open(ctx, key)
}

func (g *GuardedObjectStore) Delete(ctx context.Context, key string) error {
	if g.holds != nil {
		if err := g.holds.CheckObjectKeyDeletion(ctx, key); err != nil {
			return err
		}
	}
	return g.inner.Delete(ctx, key)
}

func (g *GuardedObjectStore) DeletePrefix(ctx context.Context, prefix string) error {
	if g.holds != nil {
		if err := g.holds.CheckObjectPrefixDeletion(ctx, prefix); err != nil {
			return err
		}
	}
	return g.inner.DeletePrefix(ctx, prefix)
}

// CheckObjectKeyDeletion enforces legal holds before any single object is
// deleted from object storage. Canonical keys are checked in O(1) without
// scanning document_versions; non-canonical keys fall back to a scoped lookup.
func (s *Service) CheckObjectKeyDeletion(ctx context.Context, key string) error {
	return s.checkObjectKeyHold(ctx, key, "delete_object", "object deletion")
}

func (s *Service) checkObjectKeyHold(ctx context.Context, key, action, verb string) error {
	if s == nil || s.db == nil || strings.TrimSpace(key) == "" {
		return nil
	}
	normalizedKey := normalizeObjectPath(key)
	if isSafeEDiscoveryPath(key, normalizedKey) {
		return nil
	}
	if !s.hasTable(s.contextDB(ctx), &s.hasLegalHoldsTable, &models.LegalHold{}) {
		return nil
	}
	if hasTraversalSegment(key) && (normalizedKey == "" || normalizedKey == "ediscovery" || strings.HasPrefix(normalizedKey, "ediscovery/")) {
		if tenantID, ok := tenantdb.TenantFrom(ctx); ok && strings.TrimSpace(tenantID) != "" {
			if err := s.enforceTenantHold(ctx, tenantID, action, verb); err != nil {
				return err
			}
		}
		if err := s.enforceAnyActiveHold(ctx, action, verb); err != nil {
			return err
		}
		return fmt.Errorf("%w: traversal %s key %q blocked by fail-closed legal hold guard", apperror.ErrLegalHoldActive, verb, key)
	}
	if normalizedKey == "" {
		return nil
	}
	if parts := canonicalObjectKeyPattern.FindStringSubmatch(normalizedKey); len(parts) == 5 {
		tenantID, kbID, docID, versionID := parts[1], parts[2], parts[3], parts[4]
		return s.enforceDocumentHold(ctx, tenantID, kbID, docID, []string{versionID}, action, verb)
	}
	if parts := canonicalPrefixKBDocPattern.FindStringSubmatch(normalizedKey); len(parts) == 5 {
		tenantID, kbID, docID, versionID := parts[1], parts[2], parts[3], parts[4]
		var versionIDs []string
		if versionID != "" {
			versionIDs = []string{versionID}
		}
		return s.enforceDocumentHold(ctx, tenantID, kbID, docID, versionIDs, action, verb)
	}
	if parts := canonicalPrefixGenericDocPattern.FindStringSubmatch(normalizedKey); len(parts) == 4 {
		tenantID, docID, versionID := parts[1], parts[2], parts[3]
		kbID, err := s.lookupDocumentKnowledgeBaseID(ctx, tenantID, docID)
		if err != nil {
			return err
		}
		var versionIDs []string
		if versionID != "" {
			versionIDs = []string{versionID}
		}
		return s.enforceDocumentHold(ctx, tenantID, kbID, docID, versionIDs, action, verb)
	}
	if !hasTraversalSegment(key) && canonicalPrefixStagingPattern.MatchString(normalizedKey) {
		return nil
	}
	if parts := canonicalPrefixKBPattern.FindStringSubmatch(normalizedKey); len(parts) == 3 {
		tenantID, kbID := parts[1], parts[2]
		return s.enforceKBHold(ctx, tenantID, kbID, action, verb)
	}
	if !strings.HasPrefix(normalizedKey, "tenants/") {
		if parts := tableKeyDocPattern.FindStringSubmatch(normalizedKey); len(parts) == 5 {
			tenantID, kbID, docID, versionID := parts[1], parts[2], parts[3], parts[4]
			var versionIDs []string
			if versionID != "" {
				versionIDs = []string{versionID}
			}
			return s.enforceDocumentHold(ctx, tenantID, kbID, docID, versionIDs, action, verb)
		}
		if parts := tablePrefixKBPattern.FindStringSubmatch(normalizedKey); len(parts) == 3 {
			tenantID, kbID := parts[1], parts[2]
			return s.enforceKBHold(ctx, tenantID, kbID, action, verb)
		}
		if parts := tablePrefixTenantPattern.FindStringSubmatch(normalizedKey); len(parts) == 2 {
			tenantID := parts[1]
			return s.enforceTenantHold(ctx, tenantID, action, verb)
		}
	}

	ctxDB := s.contextDB(ctx)
	hasDocVersions := s.hasTable(ctxDB, &s.hasDocVersionsTable, &models.DocumentVersion{})
	hasTableAssets := s.hasTable(ctxDB, &s.hasTableAssetsTable, &models.TableAsset{})
	if !hasDocVersions && !hasTableAssets {
		return nil
	}
	lookupKeys := []string{normalizedKey}
	if trimmedKey := strings.TrimSpace(key); trimmedKey != "" && trimmedKey != normalizedKey {
		lookupKeys = append(lookupKeys, trimmedKey)
	}
	tableExactURIs, tableSchemePatterns := tableAssetStorageCandidates(key, normalizedKey)
	var versions []models.DocumentVersion
	var tableAssets []models.TableAsset
	applyKeyFilter := func(q *gorm.DB) *gorm.DB {
		if len(lookupKeys) == 1 {
			return q.Where("source_object_key = ? OR normalized_key = ?", normalizedKey, normalizedKey)
		}
		return q.Where("source_object_key IN ? OR normalized_key IN ?", lookupKeys, lookupKeys)
	}
	if tenantID, ok := tenantdb.TenantFrom(ctx); ok && strings.TrimSpace(tenantID) != "" {
		if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
			if hasDocVersions {
				if err := applyKeyFilter(tenantdb.MustScoped(tx, tenantID).
					Select("id, tenant_id, knowledge_base_id, document_id")).
					Find(&versions).Error; err != nil {
					return err
				}
			}
			if hasTableAssets {
				if err := applyTableAssetStorageFilter(
					tenantdb.MustScoped(tx, tenantID).
						Select("tenant_id, knowledge_base_id, document_id, document_version_id"),
					tableExactURIs, tableSchemePatterns,
				).Find(&tableAssets).Error; err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("lookup object key for legal hold check: %w", err)
		}
	} else {
		// Under RLSModeEnforce, an unscoped lookup without app.current_tenant_id
		// returns 0 RLS-filtered rows on PostgreSQL and would silently allow
		// deleting or overwriting a held non-canonical object. Fail closed.
		if tenantdb.CurrentRLSMode() == tenantdb.RLSModeEnforce {
			return fmt.Errorf("%w: non-canonical %s key %q requires tenant context under RLS enforce mode", apperror.ErrLegalHoldActive, verb, key)
		}
		if hasDocVersions {
			if err := applyKeyFilter(tenantdb.Unscoped(s.db.WithContext(ctx), "legal_hold: guard object deletion by non-canonical object key").
				Select("id, tenant_id, knowledge_base_id, document_id")).
				Find(&versions).Error; err != nil {
				return fmt.Errorf("lookup object key for legal hold check: %w", err)
			}
		}
		if hasTableAssets {
			if err := applyTableAssetStorageFilter(
				tenantdb.Unscoped(s.db.WithContext(ctx), "legal_hold: guard table asset deletion by non-canonical storage uri").
					Model(&models.TableAsset{}).
					Select("tenant_id, knowledge_base_id, document_id, document_version_id"),
				tableExactURIs, tableSchemePatterns,
			).Find(&tableAssets).Error; err != nil {
				return fmt.Errorf("lookup table asset key for legal hold check: %w", err)
			}
		}
	}
	if len(versions) == 0 && len(tableAssets) == 0 {
		return nil
	}
	docsByTenant := map[string][]models.Document{}
	seenDoc := map[string]struct{}{}
	addDoc := func(tenantID, kbID, docID string) {
		if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(docID) == "" {
			return
		}
		pair := tenantID + "\x00" + docID
		if _, dup := seenDoc[pair]; dup {
			return
		}
		seenDoc[pair] = struct{}{}
		docsByTenant[tenantID] = append(docsByTenant[tenantID], models.Document{
			ID:              docID,
			TenantID:        tenantID,
			KnowledgeBaseID: kbID,
		})
	}
	for _, ver := range versions {
		addDoc(ver.TenantID, ver.KnowledgeBaseID, ver.DocumentID)
	}
	for _, asset := range tableAssets {
		addDoc(asset.TenantID, asset.KnowledgeBaseID, asset.DocumentID)
	}
	for tenantID, docs := range docsByTenant {
		held, err := s.BatchHeldDocumentIDs(ctx, tenantID, docs)
		if err != nil {
			return err
		}
		for _, doc := range docs {
			if match, ok := held[doc.ID]; ok {
				s.RecordBlockedDeletion(ctx, tenantID, objectGuardActor(ctx), action, "document", doc.ID, "", "", "", match, "object_store")
				return fmt.Errorf("%w: %s blocked by legal hold %s (case %s)", apperror.ErrLegalHoldActive, verb, match.HoldID, match.CaseNumber)
			}
		}
	}
	return nil
}

// CheckObjectPrefixDeletion enforces legal holds before any document,
// knowledge-base, or tenant prefix (both tablehouse Parquet prefixes and
// canonical tenants/<t>/.../documents/<d>/ prefixes) is removed from object
// storage. Unrecognized non-ediscovery prefixes fail closed.
func (s *Service) CheckObjectPrefixDeletion(ctx context.Context, prefix string) error {
	if s == nil || s.db == nil {
		return nil
	}
	normalizedPrefix := normalizeObjectPath(prefix)
	// Require a directory boundary (trailing slash) and no path traversal
	// before exempting ediscovery or matching scoped prefixes: S3 ListObjects
	// performs raw string-prefix matching, so a slashless prefix such as
	// "tenants/t1/knowledge-bases/kb1/documents/doc" would sweep sibling held
	// documents like "doc-a1/...". Empty/whitespace prefixes also fail closed.
	if hasTrailingSlash(prefix) && isSafeEDiscoveryPath(prefix, normalizedPrefix) {
		return nil
	}
	if !s.hasTable(s.contextDB(ctx), &s.hasLegalHoldsTable, &models.LegalHold{}) {
		return nil
	}

	if hasTrailingSlash(prefix) && !hasTraversalSegment(prefix) {
		if parts := canonicalPrefixKBDocPattern.FindStringSubmatch(normalizedPrefix); len(parts) == 5 {
			tenantID, kbID, docID, versionID := parts[1], parts[2], parts[3], parts[4]
			var versionIDs []string
			if versionID != "" {
				versionIDs = []string{versionID}
			}
			return s.enforceDocumentPrefixHold(ctx, tenantID, kbID, docID, versionIDs)
		}
		if parts := canonicalPrefixGenericDocPattern.FindStringSubmatch(normalizedPrefix); len(parts) == 4 {
			tenantID, docID, versionID := parts[1], parts[2], parts[3]
			kbID, err := s.lookupDocumentKnowledgeBaseID(ctx, tenantID, docID)
			if err != nil {
				return err
			}
			var versionIDs []string
			if versionID != "" {
				versionIDs = []string{versionID}
			}
			return s.enforceDocumentPrefixHold(ctx, tenantID, kbID, docID, versionIDs)
		}
		if parts := canonicalPrefixKBPattern.FindStringSubmatch(normalizedPrefix); len(parts) == 3 {
			tenantID, kbID := parts[1], parts[2]
			return s.enforceKBPrefixHold(ctx, tenantID, kbID)
		}
		if parts := canonicalPrefixTenantPattern.FindStringSubmatch(normalizedPrefix); len(parts) == 2 {
			tenantID := parts[1]
			return s.enforceTenantPrefixHold(ctx, tenantID)
		}
		if !hasTraversalSegment(prefix) && canonicalPrefixStagingPattern.MatchString(normalizedPrefix) {
			return nil
		}
		if !strings.HasPrefix(normalizedPrefix, "tenants/") {
			if parts := tablePrefixDocPattern.FindStringSubmatch(normalizedPrefix); len(parts) == 4 {
				tenantID, kbID, docID := parts[1], parts[2], parts[3]
				return s.enforceDocumentPrefixHold(ctx, tenantID, kbID, docID, nil)
			}
			if parts := tablePrefixKBPattern.FindStringSubmatch(normalizedPrefix); len(parts) == 3 {
				tenantID, kbID := parts[1], parts[2]
				return s.enforceKBPrefixHold(ctx, tenantID, kbID)
			}
			if parts := tablePrefixTenantPattern.FindStringSubmatch(normalizedPrefix); len(parts) == 2 {
				tenantID := parts[1]
				return s.enforceTenantPrefixHold(ctx, tenantID)
			}
		}
	}

	// Unrecognized or non-directory-bounded non-ediscovery prefix (including
	// bucket-root traversals such as "/" or "ediscovery/..", bare "tenants/"
	// or "tablehouse/", slashless partial prefixes, and legacy non-canonical
	// prefixes): check tenant/global holds for audit attribution and fail
	// closed so unknown prefixes can never bypass legal holds.
	if tenantID, ok := tenantdb.TenantFrom(ctx); ok && strings.TrimSpace(tenantID) != "" {
		if err := s.enforceTenantPrefixHold(ctx, tenantID); err != nil {
			return err
		}
	}
	if err := s.enforceAnyActiveHoldForPrefix(ctx); err != nil {
		return err
	}
	return fmt.Errorf("%w: unrecognized prefix deletion %q blocked by fail-closed legal hold guard", apperror.ErrLegalHoldActive, normalizedPrefix)
}

func (s *Service) enforceKBPrefixHold(ctx context.Context, tenantID, kbID string) error {
	return s.enforceKBHold(ctx, tenantID, kbID, "delete_object", "prefix deletion")
}

func (s *Service) enforceKBHold(ctx context.Context, tenantID, kbID, action, verb string) error {
	match, err := s.CheckKnowledgeBaseHold(ctx, tenantID, kbID)
	if err != nil {
		return err
	}
	if match != nil {
		s.RecordBlockedDeletion(ctx, tenantID, objectGuardActor(ctx), action, "knowledge_base", kbID, "", "", "", *match, "object_store")
		return fmt.Errorf("%w: %s blocked by legal hold %s (case %s)", apperror.ErrLegalHoldActive, verb, match.HoldID, match.CaseNumber)
	}
	return nil
}

func (s *Service) enforceTenantPrefixHold(ctx context.Context, tenantID string) error {
	return s.enforceTenantHold(ctx, tenantID, "delete_object", "prefix deletion")
}

func (s *Service) enforceTenantHold(ctx context.Context, tenantID, action, verb string) error {
	var holds []models.LegalHold
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return activeHoldsOn(tx, tenantID, s.currentTime()).Limit(1).Find(&holds).Error
	}); err != nil {
		return fmt.Errorf("check tenant prefix legal hold: %w", err)
	}
	if len(holds) > 0 {
		match := matchFromHold(holds[0])
		s.RecordBlockedDeletion(ctx, tenantID, objectGuardActor(ctx), action, "tenant", tenantID, "", "", "", *match, "object_store")
		return fmt.Errorf("%w: %s blocked by legal hold %s (case %s)", apperror.ErrLegalHoldActive, verb, match.HoldID, match.CaseNumber)
	}
	return nil
}

func (s *Service) enforceAnyActiveHoldForPrefix(ctx context.Context) error {
	return s.enforceAnyActiveHold(ctx, "delete_object", "unrecognized prefix deletion")
}

func (s *Service) enforceAnyActiveHold(ctx context.Context, action, verb string) error {
	now := s.currentTime()
	var holds []models.LegalHold
	if err := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "legal_hold: check active holds before unrecognized prefix deletion").
		Where("status IN ? AND starts_at <= ? AND (ends_at IS NULL OR ends_at > ?)",
			[]string{HoldStatusActive, HoldStatusReleasePending}, now, now).
		Limit(1).
		Find(&holds).Error; err != nil {
		return fmt.Errorf("check active legal holds for unrecognized prefix: %w", err)
	}
	if len(holds) > 0 {
		match := matchFromHold(holds[0])
		callerTenant, hasCallerTenant := tenantdb.TenantFrom(ctx)
		if !hasCallerTenant || strings.TrimSpace(callerTenant) == "" || callerTenant == holds[0].TenantID {
			s.RecordBlockedDeletion(ctx, holds[0].TenantID, objectGuardActor(ctx), action, "tenant", holds[0].TenantID, "", "", "", *match, "object_store")
			return fmt.Errorf("%w: %s blocked by legal hold %s (case %s)", apperror.ErrLegalHoldActive, verb, match.HoldID, match.CaseNumber)
		}
		// Never disclose another tenant's HoldID/CaseNumber or attribute a
		// cross-tenant caller into another tenant's audit log.
		return fmt.Errorf("%w: %s blocked by active legal hold", apperror.ErrLegalHoldActive, verb)
	}
	return nil
}

func (s *Service) enforceDocumentPrefixHold(ctx context.Context, tenantID, kbID, docID string, versionIDs []string) error {
	return s.enforceDocumentHold(ctx, tenantID, kbID, docID, versionIDs, "delete_object", "prefix deletion")
}

func (s *Service) enforceDocumentHold(ctx context.Context, tenantID, kbID, docID string, versionIDs []string, action, verb string) error {
	match, err := s.CheckDocumentHold(ctx, tenantID, kbID, docID, versionIDs)
	if err != nil {
		return err
	}
	if match != nil {
		s.RecordBlockedDeletion(ctx, tenantID, objectGuardActor(ctx), action, "document", docID, "", "", "", *match, "object_store")
		return fmt.Errorf("%w: %s blocked by legal hold %s (case %s)", apperror.ErrLegalHoldActive, verb, match.HoldID, match.CaseNumber)
	}
	return nil
}

func (s *Service) lookupDocumentKnowledgeBaseID(ctx context.Context, tenantID, docID string) (string, error) {
	if !s.hasTable(s.contextDB(ctx), &s.hasDocumentsTable, &models.Document{}) {
		return "", nil
	}
	var docs []models.Document
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, tenantID).
			Select("knowledge_base_id").
			Where("id = ?", docID).
			Limit(1).
			Find(&docs).Error
	}); err != nil {
		return "", fmt.Errorf("lookup document kb for prefix hold check: %w", err)
	}
	if len(docs) == 0 {
		return "", nil
	}
	return docs[0].KnowledgeBaseID, nil
}
