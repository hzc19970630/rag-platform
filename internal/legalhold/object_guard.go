package legalhold

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

var (
	tablePrefixDocPattern     = regexp.MustCompile(`tenant=([^/]+)/kb=([^/]+)/doc=([^/]+)/?`)
	canonicalObjectKeyPattern = regexp.MustCompile(`^tenants/([^/]+)/knowledge-bases/([^/]+)/documents/([^/]+)/versions/([^/]+)/`)
)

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

func (g *GuardedObjectStore) Put(ctx context.Context, key string, content []byte, contentType string) error {
	return g.inner.Put(ctx, key, content, contentType)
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
	if s == nil || s.db == nil || strings.TrimSpace(key) == "" || strings.HasPrefix(key, "ediscovery/") {
		return nil
	}
	if !s.hasTable(s.db, &s.hasLegalHoldsTable, &models.LegalHold{}) {
		return nil
	}
	if parts := canonicalObjectKeyPattern.FindStringSubmatch(key); len(parts) == 5 {
		tenantID, kbID, docID, versionID := parts[1], parts[2], parts[3], parts[4]
		match, err := s.CheckDocumentHold(ctx, tenantID, kbID, docID, []string{versionID})
		if err != nil {
			return err
		}
		if match != nil {
			s.RecordBlockedDeletion(ctx, tenantID, match.CreatedBy, "delete_object", "document", docID, "", "", "", *match, "object_store")
			return fmt.Errorf("%w: object deletion blocked by legal hold %s (case %s)", apperror.ErrLegalHoldActive, match.HoldID, match.CaseNumber)
		}
		return nil
	}

	if !s.hasTable(s.db, &s.hasDocVersionsTable, &models.DocumentVersion{}) {
		return nil
	}
	var versions []models.DocumentVersion
	if tenantID, ok := tenantdb.TenantFrom(ctx); ok && tenantID != "" {
		if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
			return tenantdb.MustScoped(tx, tenantID).
				Select("id, tenant_id, knowledge_base_id, document_id").
				Where("source_object_key = ? OR normalized_key = ?", key, key).
				Find(&versions).Error
		}); err != nil {
			return fmt.Errorf("lookup object key for legal hold check: %w", err)
		}
	} else {
		if err := tenantdb.Unscoped(s.db.WithContext(ctx), "legal_hold: guard object deletion by non-canonical object key").
			Select("id, tenant_id, knowledge_base_id, document_id").
			Where("source_object_key = ? OR normalized_key = ?", key, key).
			Find(&versions).Error; err != nil {
			return fmt.Errorf("lookup object key for legal hold check: %w", err)
		}
	}
	if len(versions) == 0 {
		return nil
	}
	docsByTenant := map[string][]models.Document{}
	seenDoc := map[string]struct{}{}
	for _, ver := range versions {
		pair := ver.TenantID + "\x00" + ver.DocumentID
		if _, dup := seenDoc[pair]; dup {
			continue
		}
		seenDoc[pair] = struct{}{}
		docsByTenant[ver.TenantID] = append(docsByTenant[ver.TenantID], models.Document{
			ID:              ver.DocumentID,
			TenantID:        ver.TenantID,
			KnowledgeBaseID: ver.KnowledgeBaseID,
		})
	}
	for tenantID, docs := range docsByTenant {
		held, err := s.BatchHeldDocumentIDs(ctx, tenantID, docs)
		if err != nil {
			return err
		}
		for _, doc := range docs {
			if match, ok := held[doc.ID]; ok {
				s.RecordBlockedDeletion(ctx, tenantID, match.CreatedBy, "delete_object", "document", doc.ID, "", "", "", match, "object_store")
				return fmt.Errorf("%w: object deletion blocked by legal hold %s (case %s)", apperror.ErrLegalHoldActive, match.HoldID, match.CaseNumber)
			}
		}
	}
	return nil
}

// CheckObjectPrefixDeletion enforces legal holds before any document prefix
// (such as tablehouse columnar Parquet files) is removed from object storage.
func (s *Service) CheckObjectPrefixDeletion(ctx context.Context, prefix string) error {
	if s == nil || s.db == nil || strings.TrimSpace(prefix) == "" || strings.HasPrefix(prefix, "ediscovery/") {
		return nil
	}
	parts := tablePrefixDocPattern.FindStringSubmatch(prefix)
	if len(parts) != 4 {
		return nil
	}
	tenantID, kbID, docID := parts[1], parts[2], parts[3]
	match, err := s.CheckDocumentHold(ctx, tenantID, kbID, docID, nil)
	if err != nil {
		return err
	}
	if match != nil {
		s.RecordBlockedDeletion(ctx, tenantID, match.CreatedBy, "delete_object", "document", docID, "", "", "", *match, "object_store")
		return fmt.Errorf("%w: prefix deletion blocked by legal hold %s (case %s)", apperror.ErrLegalHoldActive, match.HoldID, match.CaseNumber)
	}
	return nil
}
