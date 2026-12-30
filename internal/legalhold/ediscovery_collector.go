package legalhold

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

type exportRelatedRecords struct {
	versions        []models.DocumentVersion
	citations       []models.MessageCitation
	audits          []models.AuditLog
	auditsTruncated bool
}

func (s *Service) loadExportRelatedRecords(ctx context.Context, job models.EDiscoveryExport, docIDs, kbIDs, holdIDs []string) (exportRelatedRecords, error) {
	var rec exportRelatedRecords
	if err := tenantdb.InTx(ctx, s.db, job.TenantID, func(tx *gorm.DB) error {
		if len(docIDs) > 0 {
			if err := forEachBatch(docIDs, sqlInBatchSize, func(batch []string) error {
				var part []models.DocumentVersion
				if err := tenantdb.MustScoped(tx, job.TenantID).
					Where("document_id IN ?", batch).
					Find(&part).Error; err != nil {
					return fmt.Errorf("load export versions: %w", err)
				}
				rec.versions = append(rec.versions, part...)
				return nil
			}); err != nil {
				return err
			}
			sort.Slice(rec.versions, func(i, j int) bool {
				if rec.versions[i].DocumentID != rec.versions[j].DocumentID {
					return rec.versions[i].DocumentID < rec.versions[j].DocumentID
				}
				if rec.versions[i].Version != rec.versions[j].Version {
					return rec.versions[i].Version < rec.versions[j].Version
				}
				return rec.versions[i].ID < rec.versions[j].ID
			})
			if err := forEachBatch(docIDs, sqlInBatchSize, func(batch []string) error {
				var part []models.MessageCitation
				if err := tenantdb.MustScoped(tx, job.TenantID).
					Where("document_id IN ?", batch).
					Find(&part).Error; err != nil {
					return fmt.Errorf("load export citations: %w", err)
				}
				rec.citations = append(rec.citations, part...)
				return nil
			}); err != nil {
				return err
			}
			sort.Slice(rec.citations, func(i, j int) bool {
				if !rec.citations[i].CreatedAt.Equal(rec.citations[j].CreatedAt) {
					return rec.citations[i].CreatedAt.Before(rec.citations[j].CreatedAt)
				}
				return rec.citations[i].ID < rec.citations[j].ID
			})
		}

		// Related audit events strictly within this tenant targeting exported
		// documents, their knowledge bases, or matched legal holds.
		resourceIDs := make([]string, 0, len(docIDs)+len(kbIDs)+len(holdIDs)+1)
		resourceIDs = append(resourceIDs, docIDs...)
		resourceIDs = append(resourceIDs, kbIDs...)
		resourceIDs = append(resourceIDs, holdIDs...)
		resourceIDs = append(resourceIDs, job.ID)
		resourceIDs = dedupeStrings(resourceIDs)
		if len(resourceIDs) > 0 {
			maxAuditEvents := s.maxExportAuditEvents()
			if err := forEachBatch(resourceIDs, sqlInBatchSize, func(batch []string) error {
				if rec.auditsTruncated {
					return nil
				}
				remaining := maxAuditEvents - len(rec.audits)
				auditQuery := tenantdb.MustScoped(tx, job.TenantID).Where("resource_id IN ?", batch)
				if job.DateFrom != nil {
					auditQuery = auditQuery.Where("created_at >= ?", *job.DateFrom)
				}
				if job.DateTo != nil {
					auditQuery = auditQuery.Where("created_at <= ?", *job.DateTo)
				}
				var part []models.AuditLog
				// Fetch remaining+1 rows so truncation is detected accurately
				// even when the total equals maxAuditEvents exactly.
				if err := auditQuery.Order("created_at ASC, id ASC").Limit(remaining + 1).Find(&part).Error; err != nil {
					return fmt.Errorf("load export audit logs: %w", err)
				}
				if len(part) > remaining {
					rec.auditsTruncated = true
					part = part[:remaining]
				}
				rec.audits = append(rec.audits, part...)
				return nil
			}); err != nil {
				return err
			}
			sort.Slice(rec.audits, func(i, j int) bool {
				if !rec.audits[i].CreatedAt.Equal(rec.audits[j].CreatedAt) {
					return rec.audits[i].CreatedAt.Before(rec.audits[j].CreatedAt)
				}
				return rec.audits[i].ID < rec.audits[j].ID
			})
		}
		return nil
	}); err != nil {
		return exportRelatedRecords{}, err
	}
	return rec, nil
}

func (s *Service) loadExportChunkFallbacks(ctx context.Context, tenantID string, versions []models.DocumentVersion) (map[string][]models.Chunk, error) {
	chunksByVersion := make(map[string][]models.Chunk, len(versions))
	if len(versions) == 0 {
		return chunksByVersion, nil
	}
	fallbackIDs := make([]string, 0, len(versions))
	for _, ver := range versions {
		fallbackIDs = append(fallbackIDs, ver.ID)
	}
	var chunks []models.Chunk
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return forEachBatch(fallbackIDs, sqlInBatchSize, func(batch []string) error {
			var part []models.Chunk
			if err := tenantdb.MustScoped(tx, tenantID).
				Select("id, document_version_id, ordinal, heading_path, content").
				Where("document_version_id IN ?", batch).
				Order("document_version_id ASC, ordinal ASC, id ASC").
				Find(&part).Error; err != nil {
				return fmt.Errorf("load export chunks: %w", err)
			}
			chunks = append(chunks, part...)
			return nil
		})
	}); err != nil {
		return nil, err
	}
	for _, chunk := range chunks {
		chunksByVersion[chunk.DocumentVersionID] = append(chunksByVersion[chunk.DocumentVersionID], chunk)
	}
	return chunksByVersion, nil
}

// collectAuthorizedExportDocuments resolves matching holds and streams candidate
// documents in bounded keyset pages, filtering each page against the requester's
// authorization scope so large tenants never load unbounded document lists into memory.
func (s *Service) collectAuthorizedExportDocuments(ctx context.Context, requester authz.Principal, job models.EDiscoveryExport) ([]models.LegalHold, []models.Document, int, bool, error) {
	var scope *authz.AuthorizationScope
	if s.authz != nil {
		built, err := s.authz.BuildScope(ctx, requester, authz.QueryTarget{})
		if err != nil {
			return nil, nil, 0, false, err
		}
		scope = &built
	}

	var matchedHolds []models.LegalHold
	explicitDocIDs := decodeIDList(job.DocumentIDs)
	hasHoldCriteria := job.LegalHoldID != "" || job.CaseNumber != "" || job.Custodian != ""
	tenantWide := false
	kbSet := map[string]struct{}{}
	docSet := map[string]struct{}{}
	var custodianUserIDs []string

	if hasHoldCriteria {
		err := tenantdb.InTx(ctx, s.db, job.TenantID, func(tx *gorm.DB) error {
			holdQuery := tenantdb.MustScoped(tx, job.TenantID)
			if job.LegalHoldID != "" {
				holdQuery = holdQuery.Where("id = ?", job.LegalHoldID)
			}
			if job.CaseNumber != "" {
				holdQuery = holdQuery.Where("case_number = ?", job.CaseNumber)
			}
			if job.Custodian != "" {
				holdQuery = holdQuery.Where("LOWER(custodian) = ?", strings.ToLower(job.Custodian))
			}
			if err := holdQuery.Find(&matchedHolds).Error; err != nil {
				return fmt.Errorf("load matching legal holds: %w", err)
			}
			verIDs := make([]string, 0)
			for _, hold := range matchedHolds {
				switch hold.ScopeType {
				case ScopeTenant:
					tenantWide = true
				case ScopeKnowledgeBase:
					kbSet[hold.ScopeID] = struct{}{}
				case ScopeDocument:
					docSet[hold.ScopeID] = struct{}{}
				case ScopeDocumentVersion:
					verIDs = append(verIDs, hold.ScopeID)
				}
			}
			if len(verIDs) > 0 {
				if err := forEachBatch(verIDs, sqlInBatchSize, func(batch []string) error {
					var verDocIDs []string
					if err := tenantdb.MustScoped(tx, job.TenantID).Model(&models.DocumentVersion{}).
						Distinct("document_id").
						Where("id IN ?", batch).
						Pluck("document_id", &verDocIDs).Error; err != nil {
						return err
					}
					for _, did := range verDocIDs {
						docSet[did] = struct{}{}
					}
					return nil
				}); err != nil {
					return err
				}
			}
			if job.Custodian != "" {
				custodianUserIDs = append(custodianUserIDs, job.Custodian)
				var matchedUserIDs []string
				if err := tx.Model(&models.User{}).
					Where("LOWER(email) = ? OR LOWER(display_name) = ?", strings.ToLower(job.Custodian), strings.ToLower(job.Custodian)).
					Pluck("id", &matchedUserIDs).Error; err == nil {
					custodianUserIDs = append(custodianUserIDs, matchedUserIDs...)
				}
				custodianUserIDs = dedupeStrings(custodianUserIDs)
			}
			return nil
		})
		if err != nil {
			return nil, nil, 0, false, err
		}
	}

	// Fast-path when hold criteria matched zero scopes/owners.
	var holdClauses []string
	var holdArgs []any
	if hasHoldCriteria && !tenantWide {
		if len(kbSet) > 0 {
			appendChunkedIn(&holdClauses, &holdArgs, "knowledge_base_id", sortedKeys(kbSet))
		}
		if len(docSet) > 0 {
			appendChunkedIn(&holdClauses, &holdArgs, "id", sortedKeys(docSet))
		}
		if len(custodianUserIDs) > 0 && job.LegalHoldID == "" && job.CaseNumber == "" {
			appendChunkedIn(&holdClauses, &holdArgs, "owner_id", custodianUserIDs)
		}
		if len(holdClauses) == 0 {
			return matchedHolds, nil, 0, false, nil
		}
	}

	pageSize := s.maxExportDocs
	if pageSize > sqlInBatchSize {
		pageSize = sqlInBatchSize
	}
	if pageSize <= 0 {
		pageSize = 200
	}
	maxScan := s.maxExportDocs * 5
	if maxScan < pageSize {
		maxScan = pageSize
	}

	authorizedDocs := make([]models.Document, 0)
	excludedUnauthorized := 0
	documentsTruncated := false
	scanned := 0
	var cursorCreated *time.Time
	cursorID := ""

	for !documentsTruncated && scanned < maxScan {
		var page []models.Document
		if err := tenantdb.InTx(ctx, s.db, job.TenantID, func(tx *gorm.DB) error {
			docQuery := tenantdb.MustScoped(tx, job.TenantID)
			if job.KnowledgeBaseID != "" {
				docQuery = docQuery.Where("knowledge_base_id = ?", job.KnowledgeBaseID)
			}
			if len(explicitDocIDs) > 0 {
				var idClauses []string
				var idArgs []any
				appendChunkedIn(&idClauses, &idArgs, "id", explicitDocIDs)
				docQuery = docQuery.Where("("+strings.Join(idClauses, " OR ")+")", idArgs...)
			}
			if job.DateFrom != nil {
				docQuery = docQuery.Where("created_at >= ?", *job.DateFrom)
			}
			if job.DateTo != nil {
				docQuery = docQuery.Where("created_at <= ?", *job.DateTo)
			}
			if len(holdClauses) > 0 {
				docQuery = docQuery.Where("("+strings.Join(holdClauses, " OR ")+")", holdArgs...)
			}
			if cursorCreated != nil {
				docQuery = docQuery.Where("(created_at > ? OR (created_at = ? AND id > ?))", *cursorCreated, *cursorCreated, cursorID)
			}
			return docQuery.Order("created_at ASC, id ASC").Limit(pageSize + 1).Find(&page).Error
		}); err != nil {
			return nil, nil, 0, false, fmt.Errorf("load candidate export documents: %w", err)
		}
		if len(page) == 0 {
			break
		}
		hasMore := len(page) > pageSize
		if hasMore {
			page = page[:pageSize]
		}
		last := page[len(page)-1]
		ts := last.CreatedAt
		cursorCreated = &ts
		cursorID = last.ID
		scanned += len(page)

		allowedPage, err := s.filterAuthorizedWithScope(ctx, scope, page)
		if err != nil {
			return nil, nil, 0, false, err
		}
		excludedUnauthorized += len(page) - len(allowedPage)
		for _, doc := range allowedPage {
			if len(authorizedDocs) >= s.maxExportDocs {
				documentsTruncated = true
				break
			}
			authorizedDocs = append(authorizedDocs, doc)
		}
		if !hasMore {
			break
		}
		if scanned >= maxScan {
			documentsTruncated = true
			break
		}
	}
	return matchedHolds, authorizedDocs, excludedUnauthorized, documentsTruncated, nil
}

func (s *Service) filterAuthorizedDocuments(ctx context.Context, principal authz.Principal, docs []models.Document) ([]models.Document, error) {
	if len(docs) == 0 || s.authz == nil {
		return docs, nil
	}
	scope, err := s.authz.BuildScope(ctx, principal, authz.QueryTarget{})
	if err != nil {
		return nil, err
	}
	return s.filterAuthorizedWithScope(ctx, &scope, docs)
}

func (s *Service) filterAuthorizedWithScope(ctx context.Context, scope *authz.AuthorizationScope, docs []models.Document) ([]models.Document, error) {
	if len(docs) == 0 || s.authz == nil || scope == nil {
		return docs, nil
	}
	refs := make([]authz.ResourceRef, 0, len(docs))
	byID := make(map[string]models.Document, len(docs))
	for _, doc := range docs {
		byID[doc.ID] = doc
		refs = append(refs, authz.ResourceRef{
			TenantID:        doc.TenantID,
			KnowledgeBaseID: doc.KnowledgeBaseID,
			FolderID:        doc.FolderID,
			ResourceID:      doc.ID,
			ResourceType:    "document",
		})
	}
	allowed, err := s.authz.FilterReadable(ctx, *scope, refs)
	if err != nil {
		return nil, err
	}
	out := make([]models.Document, 0, len(allowed))
	for _, ref := range allowed {
		if doc, ok := byID[ref.ResourceID]; ok {
			out = append(out, doc)
		}
	}
	return out, nil
}

func dedupeStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func decodeIDList(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil
	}
	return out
}

func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func appendChunkedIn(clauses *[]string, args *[]any, column string, values []string) {
	_ = forEachBatch(values, sqlInBatchSize, func(batch []string) error {
		*clauses = append(*clauses, column+" IN ?")
		*args = append(*args, batch)
		return nil
	})
}
