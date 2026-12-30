package legalhold

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

var safeFilenamePattern = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

type downloadTokenClaims struct {
	ExportID  string `json:"e"`
	TenantID  string `json:"t"`
	SubjectID string `json:"s"`
	ExpiresAt int64  `json:"x"`
}

type manifestEntry struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"sizeBytes"`
	SHA256    string `json:"sha256,omitempty"`
	DigestAlg string `json:"digestAlg,omitempty"`
	Digest    string `json:"digest,omitempty"`
}

type manifestDocument struct {
	ExportID        string          `json:"exportId"`
	TenantID        string          `json:"tenantId"`
	GeneratedAt     time.Time       `json:"generatedAt"`
	DigestAlg       string          `json:"digestAlg,omitempty"`
	BundleScopeHash string          `json:"bundleScopeHash"`
	FileCount       int             `json:"fileCount"`
	Files           []manifestEntry `json:"files"`
}

// CreateExport queues an asynchronous eDiscovery export job strictly scoped to
// the caller's tenant and authorized documents.
func (s *Service) CreateExport(ctx context.Context, principal authz.Principal, input CreateExportInput) (ExportView, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return ExportView{}, err
	}
	holdID := strings.TrimSpace(input.LegalHoldID)
	caseNumber := strings.TrimSpace(input.CaseNumber)
	custodian := strings.TrimSpace(input.Custodian)
	kbID := strings.TrimSpace(input.KnowledgeBaseID)
	docIDs := dedupeStrings(input.DocumentIDs)
	if holdID == "" && caseNumber == "" && custodian == "" && kbID == "" && len(docIDs) == 0 {
		return ExportView{}, apperror.Invalidf("at least one export scope filter (legalHoldId, caseNumber, custodian, knowledgeBaseId, or documentIds) is required")
	}
	if len(docIDs) > s.maxExportDocs {
		return ExportView{}, apperror.Invalidf("documentIds exceeds maximum export limit (%d)", s.maxExportDocs)
	}
	if input.DateFrom != nil && input.DateTo != nil && input.DateFrom.After(*input.DateTo) {
		return ExportView{}, apperror.Invalidf("dateFrom must not be after dateTo")
	}

	if holdID != "" {
		var hold models.LegalHold
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", holdID).First(&hold).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ExportView{}, apperror.ErrNotFound
			}
			return ExportView{}, fmt.Errorf("validate export legal hold: %w", err)
		}
		if caseNumber == "" {
			caseNumber = hold.CaseNumber
		}
	}
	if kbID != "" {
		var kb models.KnowledgeBase
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", kbID).First(&kb).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ExportView{}, apperror.ErrNotFound
			}
			return ExportView{}, fmt.Errorf("validate export knowledge base: %w", err)
		}
		if s.authz != nil {
			allowed, err := s.authz.AuthorizeResource(ctx, principal, authz.ResourceTarget{KnowledgeBaseID: kbID}, "read")
			if err != nil {
				return ExportView{}, err
			}
			if !allowed {
				return ExportView{}, apperror.ErrForbidden
			}
		}
	}
	if len(docIDs) > 0 {
		var docs []models.Document
		if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
			return forEachBatch(docIDs, sqlInBatchSize, func(batch []string) error {
				var part []models.Document
				if err := tenantdb.MustScoped(tx, principal.TenantID).Where("id IN ?", batch).Find(&part).Error; err != nil {
					return fmt.Errorf("validate export documents: %w", err)
				}
				docs = append(docs, part...)
				return nil
			})
		}); err != nil {
			return ExportView{}, err
		}
		if len(docs) != len(docIDs) {
			return ExportView{}, apperror.ErrNotFound
		}
		authorizedDocs, err := s.filterAuthorizedDocuments(ctx, principal, docs)
		if err != nil {
			return ExportView{}, err
		}
		if len(authorizedDocs) != len(docs) {
			return ExportView{}, apperror.ErrForbidden
		}
	}

	id, err := newComplianceID("ed")
	if err != nil {
		return ExportView{}, err
	}
	now := s.currentTime()
	docIDsJSON, _ := json.Marshal(docIDs)
	row := models.EDiscoveryExport{
		ID:               id,
		TenantID:         principal.TenantID,
		LegalHoldID:      holdID,
		CaseNumber:       caseNumber,
		Custodian:        custodian,
		KnowledgeBaseID:  kbID,
		DocumentIDs:      string(docIDsJSON),
		DateFrom:         normalizeOptTime(input.DateFrom),
		DateTo:           normalizeOptTime(input.DateTo),
		Status:           ExportStatusQueued,
		ScopeDeclaration: "{}",
		RequestedBy:      principal.SubjectID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := tx.Create(&row).Error; err != nil {
			return fmt.Errorf("create ediscovery export: %w", err)
		}
		return recordAuditTx(tx, principal, "ediscovery_export_requested", "ediscovery_export", row.ID, true,
			fmt.Sprintf("hold=%s;case=%s;custodian=%s;kb=%s;docs=%d", holdID, caseNumber, custodian, kbID, len(docIDs)))
	})
	if err != nil {
		return ExportView{}, err
	}
	if s.publisher != nil {
		if err := s.publisher.EnqueueEDiscoveryExport(ctx, principal.TenantID, row.ID); err != nil {
			_ = s.markExportFailed(ctx, principal.TenantID, row.ID, "enqueue_failed", err.Error())
			return ExportView{}, fmt.Errorf("enqueue ediscovery export: %w", err)
		}
	}
	return toExportView(row), nil
}

// ListExports lists tenant-scoped eDiscovery export jobs.
func (s *Service) ListExports(ctx context.Context, principal authz.Principal) ([]ExportView, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return nil, err
	}
	var rows []models.EDiscoveryExport
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Order("created_at DESC").
		Limit(100).
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list ediscovery exports: %w", err)
	}
	views := make([]ExportView, 0, len(rows))
	for _, row := range rows {
		views = append(views, toExportView(row))
	}
	return views, nil
}

// GetExport returns one tenant-scoped eDiscovery export job.
func (s *Service) GetExport(ctx context.Context, principal authz.Principal, exportID string) (ExportView, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return ExportView{}, err
	}
	var row models.EDiscoveryExport
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", exportID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ExportView{}, apperror.ErrNotFound
		}
		return ExportView{}, fmt.Errorf("load ediscovery export: %w", err)
	}
	return toExportView(row), nil
}

// ProcessExport builds the deterministic ZIP archive with JSONL metadata,
// original files, parsed text, version chains, citations, related audit logs,
// scope declaration, and SHA-256 manifest, then stores it in object storage.
func (s *Service) ProcessExport(ctx context.Context, tenantID, exportID string) error {
	if s.objects == nil {
		return fmt.Errorf("object storage is not configured for ediscovery export")
	}
	var job models.EDiscoveryExport
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Where("id = ?", exportID).First(&job).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return fmt.Errorf("load ediscovery export: %w", err)
	}
	if job.Status == ExportStatusCompleted || job.Status == ExportStatusExpired {
		return nil
	}
	startedAt := s.currentTime()
	var claimed int64
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		res := tenantdb.MustScoped(tx, tenantID).Model(&models.EDiscoveryExport{}).
			Where("id = ? AND status = ?", job.ID, ExportStatusQueued).
			Updates(map[string]any{"status": ExportStatusRunning, "started_at": &startedAt, "updated_at": startedAt})
		if res.Error != nil {
			return res.Error
		}
		claimed = res.RowsAffected
		return nil
	}); err != nil {
		return fmt.Errorf("mark ediscovery export running: %w", err)
	}
	if claimed == 0 {
		return nil
	}

	if err := s.assembleAndStoreExport(ctx, job, startedAt); err != nil {
		_ = s.markExportFailed(ctx, tenantID, job.ID, "export_build_failed", err.Error())
		return err
	}
	return nil
}

func (s *Service) assembleAndStoreExport(ctx context.Context, job models.EDiscoveryExport, now time.Time) error {
	requester := authz.Principal{
		SubjectID:      job.RequestedBy,
		TenantID:       job.TenantID,
		CredentialType: "session",
	}
	matchedHolds, authorizedDocs, excludedUnauthorized, err := s.collectAuthorizedExportDocuments(ctx, requester, job)
	if err != nil {
		return err
	}
	sort.Slice(authorizedDocs, func(i, j int) bool { return authorizedDocs[i].ID < authorizedDocs[j].ID })

	docIDs := make([]string, 0, len(authorizedDocs))
	kbIDSet := map[string]struct{}{}
	for _, doc := range authorizedDocs {
		docIDs = append(docIDs, doc.ID)
		kbIDSet[doc.KnowledgeBaseID] = struct{}{}
	}
	kbIDs := sortedKeys(kbIDSet)
	holdIDs := make([]string, 0, len(matchedHolds))
	for _, hold := range matchedHolds {
		holdIDs = append(holdIDs, hold.ID)
	}

	var versions []models.DocumentVersion
	var citations []models.MessageCitation
	var audits []models.AuditLog
	if err := tenantdb.InTx(ctx, s.db, job.TenantID, func(tx *gorm.DB) error {
		if len(docIDs) > 0 {
			if err := forEachBatch(docIDs, sqlInBatchSize, func(batch []string) error {
				var part []models.DocumentVersion
				if err := tenantdb.MustScoped(tx, job.TenantID).
					Where("document_id IN ?", batch).
					Find(&part).Error; err != nil {
					return fmt.Errorf("load export versions: %w", err)
				}
				versions = append(versions, part...)
				return nil
			}); err != nil {
				return err
			}
			sort.Slice(versions, func(i, j int) bool {
				if versions[i].DocumentID != versions[j].DocumentID {
					return versions[i].DocumentID < versions[j].DocumentID
				}
				if versions[i].Version != versions[j].Version {
					return versions[i].Version < versions[j].Version
				}
				return versions[i].ID < versions[j].ID
			})
			if err := forEachBatch(docIDs, sqlInBatchSize, func(batch []string) error {
				var part []models.MessageCitation
				if err := tenantdb.MustScoped(tx, job.TenantID).
					Where("document_id IN ?", batch).
					Find(&part).Error; err != nil {
					return fmt.Errorf("load export citations: %w", err)
				}
				citations = append(citations, part...)
				return nil
			}); err != nil {
				return err
			}
			sort.Slice(citations, func(i, j int) bool {
				if !citations[i].CreatedAt.Equal(citations[j].CreatedAt) {
					return citations[i].CreatedAt.Before(citations[j].CreatedAt)
				}
				return citations[i].ID < citations[j].ID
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
			const maxAuditEvents = 10000
			if err := forEachBatch(resourceIDs, sqlInBatchSize, func(batch []string) error {
				if len(audits) >= maxAuditEvents {
					return nil
				}
				auditQuery := tenantdb.MustScoped(tx, job.TenantID).Where("resource_id IN ?", batch)
				if job.DateFrom != nil {
					auditQuery = auditQuery.Where("created_at >= ?", *job.DateFrom)
				}
				if job.DateTo != nil {
					auditQuery = auditQuery.Where("created_at <= ?", *job.DateTo)
				}
				var part []models.AuditLog
				if err := auditQuery.Order("created_at ASC, id ASC").Limit(maxAuditEvents - len(audits)).Find(&part).Error; err != nil {
					return fmt.Errorf("load export audit logs: %w", err)
				}
				audits = append(audits, part...)
				return nil
			}); err != nil {
				return err
			}
			sort.Slice(audits, func(i, j int) bool {
				if !audits[i].CreatedAt.Equal(audits[j].CreatedAt) {
					return audits[i].CreatedAt.Before(audits[j].CreatedAt)
				}
				return audits[i].ID < audits[j].ID
			})
		}
		return nil
	}); err != nil {
		return err
	}

	docByID := make(map[string]models.Document, len(authorizedDocs))
	for _, doc := range authorizedDocs {
		docByID[doc.ID] = doc
	}

	// Stream files directly into a temp-file ZIP archive while hashing each byte
	// once so peak memory stays bounded even for large corpora.
	bundle, err := newZipBundleBuilder(now)
	if err != nil {
		return err
	}
	defer bundle.cleanup()
	missingObjects := make([]map[string]any, 0)

	// 1. Metadata JSONL files (sorted order).
	metadataEntries := []struct {
		path string
		data []byte
	}{
		{"metadata/audit_logs.jsonl", encodeAuditsJSONL(audits)},
		{"metadata/citations.jsonl", encodeCitationsJSONL(citations)},
		{"metadata/documents.jsonl", encodeDocumentsJSONL(authorizedDocs)},
		{"metadata/versions.jsonl", encodeVersionsJSONL(versions)},
	}
	for _, entry := range metadataEntries {
		if _, err := bundle.writeBytes(entry.path, entry.data); err != nil {
			_ = bundle.close()
			return fmt.Errorf("write %s: %w", entry.path, err)
		}
	}

	// 2. Original source files (streamed via Open) + normalized parsed text.
	// Only versions missing readable normalized objects need a batched chunk query.
	chunkFallbackVersions := make([]models.DocumentVersion, 0)
	for _, ver := range versions {
		doc := docByID[ver.DocumentID]
		safeName := sanitizeArchiveFilename(doc.Filename)
		if ver.SourceObjectKey != "" && !doc.MetadataOnly {
			rc, openErr := s.objects.Open(ctx, ver.SourceObjectKey)
			if openErr == nil {
				_, writeErr := bundle.writeStream(fmt.Sprintf("files/%s/v%d_%s", ver.DocumentID, ver.Version, safeName), rc)
				_ = rc.Close()
				if writeErr != nil {
					_ = bundle.close()
					return fmt.Errorf("stream source object %s: %w", ver.SourceObjectKey, writeErr)
				}
			} else {
				missingObjects = append(missingObjects, map[string]any{
					"documentId": ver.DocumentID,
					"versionId":  ver.ID,
					"kind":       "source",
					"reason":     "object_unavailable",
				})
			}
		}
		wroteParsed := false
		if ver.NormalizedKey != "" && !doc.MetadataOnly {
			if rawParsed, getErr := s.objects.Get(ctx, ver.NormalizedKey); getErr == nil && len(rawParsed) > 0 {
				if _, err := bundle.writeBytes(fmt.Sprintf("parsed/%s/v%d.txt", ver.DocumentID, ver.Version), rawParsed); err != nil {
					_ = bundle.close()
					return fmt.Errorf("write parsed object %s: %w", ver.NormalizedKey, err)
				}
				wroteParsed = true
			}
		}
		if !wroteParsed && !doc.MetadataOnly {
			chunkFallbackVersions = append(chunkFallbackVersions, ver)
		}
	}

	if len(chunkFallbackVersions) > 0 {
		fallbackIDs := make([]string, 0, len(chunkFallbackVersions))
		for _, ver := range chunkFallbackVersions {
			fallbackIDs = append(fallbackIDs, ver.ID)
		}
		var chunks []models.Chunk
		if err := tenantdb.InTx(ctx, s.db, job.TenantID, func(tx *gorm.DB) error {
			return forEachBatch(fallbackIDs, sqlInBatchSize, func(batch []string) error {
				var part []models.Chunk
				if err := tenantdb.MustScoped(tx, job.TenantID).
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
			_ = bundle.close()
			return err
		}
		chunksByVersion := make(map[string][]models.Chunk, len(chunkFallbackVersions))
		for _, chunk := range chunks {
			chunksByVersion[chunk.DocumentVersionID] = append(chunksByVersion[chunk.DocumentVersionID], chunk)
		}
		for _, ver := range chunkFallbackVersions {
			verChunks := chunksByVersion[ver.ID]
			if len(verChunks) == 0 {
				continue
			}
			var builder strings.Builder
			for i, ch := range verChunks {
				if i > 0 {
					builder.WriteString("\n\n")
				}
				if ch.HeadingPath != "" {
					builder.WriteString("# " + ch.HeadingPath + "\n")
				}
				builder.WriteString(ch.Content)
			}
			if _, err := bundle.writeBytes(fmt.Sprintf("parsed/%s/v%d.txt", ver.DocumentID, ver.Version), []byte(builder.String())); err != nil {
				_ = bundle.close()
				return fmt.Errorf("write chunk parsed fallback: %w", err)
			}
		}
	}

	// 3. Scope declaration JSON.
	scopeDecl := map[string]any{
		"exportId":    job.ID,
		"tenantId":    job.TenantID,
		"requestedBy": job.RequestedBy,
		"generatedAt": now.UTC().Format(time.RFC3339),
		"filters": map[string]any{
			"legalHoldId":     job.LegalHoldID,
			"caseNumber":      job.CaseNumber,
			"custodian":       job.Custodian,
			"knowledgeBaseId": job.KnowledgeBaseID,
			"documentIds":     decodeIDList(job.DocumentIDs),
			"dateFrom":        job.DateFrom,
			"dateTo":          job.DateTo,
		},
		"matchedHoldIds":            holdIDs,
		"excludedUnauthorizedCount": excludedUnauthorized,
		"counts": map[string]int{
			"documents":   len(authorizedDocs),
			"versions":    len(versions),
			"citations":   len(citations),
			"auditEvents": len(audits),
		},
		"missingObjects": missingObjects,
	}
	scopeBytes, err := json.MarshalIndent(scopeDecl, "", "  ")
	if err != nil {
		_ = bundle.close()
		return fmt.Errorf("encode scope declaration: %w", err)
	}
	scopeHash, err := bundle.writeBytes("scope_declaration.json", scopeBytes)
	if err != nil {
		_ = bundle.close()
		return fmt.Errorf("write scope declaration: %w", err)
	}

	// 4. Deterministic manifest.json + digest manifest (manifest.sha256 under
	// standard profile, manifest.sm3 + optional SM2 manifest.sig under sm)
	// reusing the single-pass digests recorded during streaming.
	digestAlg := cryptoagile.DigestAlgorithm(bundle.profile)
	sort.Slice(bundle.entries, func(i, j int) bool { return bundle.entries[i].Path < bundle.entries[j].Path })
	manifestObj := manifestDocument{
		ExportID:        job.ID,
		TenantID:        job.TenantID,
		GeneratedAt:     now.UTC(),
		DigestAlg:       digestAlg,
		BundleScopeHash: scopeHash,
		FileCount:       len(bundle.entries),
		Files:           append([]manifestEntry(nil), bundle.entries...),
	}
	manifestJSONBytes, err := json.MarshalIndent(manifestObj, "", "  ")
	if err != nil {
		_ = bundle.close()
		return fmt.Errorf("encode manifest json: %w", err)
	}
	if _, err := bundle.writeBytes("manifest.json", manifestJSONBytes); err != nil {
		_ = bundle.close()
		return fmt.Errorf("write manifest json: %w", err)
	}

	sort.Slice(bundle.entries, func(i, j int) bool { return bundle.entries[i].Path < bundle.entries[j].Path })
	var digestLines strings.Builder
	for _, entry := range bundle.entries {
		lineDigest := entry.Digest
		if lineDigest == "" {
			lineDigest = entry.SHA256
		}
		digestLines.WriteString(fmt.Sprintf("%s  %s\n", lineDigest, entry.Path))
	}
	manifestDigestName := "manifest.sha256"
	if bundle.profile.IsSM() {
		manifestDigestName = "manifest.sm3"
	}
	manifestDigestBytes := []byte(digestLines.String())
	manifestDigest, err := bundle.writeBytes(manifestDigestName, manifestDigestBytes)
	if err != nil {
		_ = bundle.close()
		return fmt.Errorf("write %s: %w", manifestDigestName, err)
	}
	if bundle.profile.IsSM() {
		signer := persistence.DefaultAuditChainSigner()
		if signer.SM2SigningEnabled() {
			sigHex, sigAlg, sigKID, err := signer.SignExportPayloadStrict(manifestDigestBytes)
			if err != nil {
				_ = bundle.close()
				return fmt.Errorf("sign ediscovery manifest: %w", err)
			}
			sigDoc, _ := json.MarshalIndent(map[string]string{
				"target":    manifestDigestName,
				"digestAlg": digestAlg,
				"digest":    manifestDigest,
				"algorithm": sigAlg,
				"keyId":     sigKID,
				"signature": sigHex,
			}, "", "  ")
			if _, err := bundle.writeBytes("manifest.sig.json", sigDoc); err != nil {
				_ = bundle.close()
				return fmt.Errorf("write manifest.sig.json: %w", err)
			}
		}
	}

	if err := bundle.close(); err != nil {
		return fmt.Errorf("finalize ediscovery zip: %w", err)
	}
	bundleDigest := bundle.bundleDigest
	bundleSize := bundle.bundleSize
	objectKey := fmt.Sprintf("ediscovery/tenant=%s/export=%s/bundle.zip", job.TenantID, job.ID)
	if err := s.storeExportBundle(ctx, objectKey, bundle.path, bundleSize); err != nil {
		return fmt.Errorf("store ediscovery bundle: %w", err)
	}

	completedAt := s.currentTime()
	expiresAt := completedAt.Add(s.exportTTL)
	if err := tenantdb.InTx(ctx, s.db, job.TenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, job.TenantID).Model(&models.EDiscoveryExport{}).
			Where("id = ?", job.ID).
			Updates(map[string]any{
				"status":            ExportStatusCompleted,
				"scope_declaration": string(scopeBytes),
				"object_key":        objectKey,
				"bundle_sha256":     bundleDigest,
				"manifest_sha256":   manifestDigest,
				"bundle_size_bytes": bundleSize,
				"document_count":    len(authorizedDocs),
				"version_count":     len(versions),
				"citation_count":    len(citations),
				"audit_event_count": len(audits),
				"expires_at":        &expiresAt,
				"completed_at":      &completedAt,
				"updated_at":        completedAt,
			}).Error; err != nil {
			return fmt.Errorf("finalize ediscovery export: %w", err)
		}
		return tx.Create(&models.AuditLog{
			TenantID:     job.TenantID,
			ActorID:      job.RequestedBy,
			Action:       "ediscovery_export_completed",
			ResourceType: "ediscovery_export",
			ResourceID:   job.ID,
			Allowed:      true,
			Reason:       fmt.Sprintf("docs=%d;versions=%d;citations=%d;audits=%d;%s=%s", len(authorizedDocs), len(versions), len(citations), len(audits), digestAlg, bundleDigest),
		}).Error
	}); err != nil {
		_ = s.objects.Delete(ctx, objectKey)
		return err
	}
	return nil
}

// IssueDownloadLink generates a short-lived HMAC-signed download URL bound to
// (exportId, tenantId, principal.SubjectID).
func (s *Service) IssueDownloadLink(ctx context.Context, principal authz.Principal, exportID string) (DownloadLinkView, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return DownloadLinkView{}, err
	}
	var job models.EDiscoveryExport
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", exportID).First(&job).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return DownloadLinkView{}, apperror.ErrNotFound
		}
		return DownloadLinkView{}, fmt.Errorf("load ediscovery export: %w", err)
	}
	now := s.currentTime()
	if job.Status != ExportStatusCompleted || job.ObjectKey == "" {
		return DownloadLinkView{}, apperror.ErrNotReady
	}
	if job.ExpiresAt != nil && !job.ExpiresAt.After(now) {
		return DownloadLinkView{}, fmt.Errorf("%w: ediscovery export has expired", apperror.ErrConflict)
	}
	linkExp := now.Add(s.downloadTTL)
	if job.ExpiresAt != nil && job.ExpiresAt.Before(linkExp) {
		linkExp = *job.ExpiresAt
	}
	token, err := s.signDownloadToken(downloadTokenClaims{
		ExportID:  job.ID,
		TenantID:  principal.TenantID,
		SubjectID: principal.SubjectID,
		ExpiresAt: linkExp.Unix(),
	})
	if err != nil {
		return DownloadLinkView{}, err
	}
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		return recordAuditTx(tx, principal, "ediscovery_export_link_issued", "ediscovery_export", job.ID, true,
			fmt.Sprintf("expiresAt=%s", linkExp.UTC().Format(time.RFC3339)))
	}); err != nil {
		return DownloadLinkView{}, err
	}
	return DownloadLinkView{
		ExportID:       job.ID,
		DownloadURL:    fmt.Sprintf("/api/v1/ediscovery/exports/%s/download?token=%s", url.PathEscape(job.ID), url.QueryEscape(token)),
		ExpiresAt:      linkExp.UTC(),
		BundleSHA256:   job.BundleSHA256,
		ManifestSHA256: job.ManifestSHA256,
		SizeBytes:      job.BundleSizeBytes,
	}, nil
}

// OpenExportDownload verifies the short-lived download token and tenant
// operator identity, then streams the stored ZIP bundle.
func (s *Service) OpenExportDownload(ctx context.Context, principal authz.Principal, exportID, rawToken string) (ExportDownload, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return ExportDownload{}, err
	}
	claims, err := s.verifyDownloadToken(rawToken)
	if err != nil {
		return ExportDownload{}, apperror.ErrForbidden
	}
	now := s.currentTime()
	if claims.ExportID != exportID || claims.TenantID != principal.TenantID || claims.SubjectID != principal.SubjectID || now.Unix() > claims.ExpiresAt {
		return ExportDownload{}, apperror.ErrForbidden
	}
	var job models.EDiscoveryExport
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", exportID).First(&job).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ExportDownload{}, apperror.ErrNotFound
		}
		return ExportDownload{}, fmt.Errorf("load ediscovery export: %w", err)
	}
	if job.Status != ExportStatusCompleted || job.ObjectKey == "" {
		return ExportDownload{}, apperror.ErrNotReady
	}
	if job.ExpiresAt != nil && !job.ExpiresAt.After(now) {
		return ExportDownload{}, fmt.Errorf("%w: ediscovery export has expired", apperror.ErrConflict)
	}
	if s.objects == nil {
		return ExportDownload{}, apperror.ErrContentUnavailable
	}
	reader, err := s.objects.Open(ctx, job.ObjectKey)
	if err != nil {
		return ExportDownload{}, err
	}
	_ = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		return recordAuditTx(tx, principal, "ediscovery_export_downloaded", "ediscovery_export", job.ID, true,
			fmt.Sprintf("bundleSha256=%s", job.BundleSHA256))
	})
	return ExportDownload{
		Body:         reader,
		Filename:     fmt.Sprintf("ediscovery-%s.zip", job.ID),
		SizeBytes:    job.BundleSizeBytes,
		BundleSHA256: job.BundleSHA256,
	}, nil
}

// ExpireExports removes expired eDiscovery export bundles from object storage
// and marks their DB rows EXPIRED.
func (s *Service) ExpireExports(ctx context.Context, limit int) (int, error) {
	if !s.hasTable(s.db, &s.hasExportsTable, &models.EDiscoveryExport{}) {
		return 0, nil
	}
	if limit <= 0 {
		limit = 50
	}
	now := s.currentTime()
	var rows []models.EDiscoveryExport
	if err := tenantdb.Unscoped(s.db.WithContext(ctx), "ediscovery: expire completed bundles across tenants").
		Where("status = ? AND expires_at IS NOT NULL AND expires_at <= ?", ExportStatusCompleted, now).
		Order("expires_at ASC").
		Limit(limit).
		Find(&rows).Error; err != nil {
		return 0, fmt.Errorf("list expired ediscovery exports: %w", err)
	}
	expired := 0
	var errs []error
	for _, row := range rows {
		if row.ObjectKey != "" && s.objects != nil {
			if err := s.objects.Delete(ctx, row.ObjectKey); err != nil {
				slog.Warn("ediscovery_expire_delete_object_failed",
					"tenant_id", row.TenantID,
					"export_id", row.ID,
					"object_key", row.ObjectKey,
					"error", err,
				)
				errs = append(errs, fmt.Errorf("delete expired export %s object: %w", row.ID, err))
				continue
			}
		}
		if err := tenantdb.InTx(ctx, s.db, row.TenantID, func(tx *gorm.DB) error {
			return tenantdb.MustScoped(tx, row.TenantID).Model(&models.EDiscoveryExport{}).
				Where("id = ?", row.ID).
				Updates(map[string]any{"status": ExportStatusExpired, "object_key": "", "updated_at": now}).Error
		}); err != nil {
			slog.Warn("ediscovery_expire_update_failed",
				"tenant_id", row.TenantID,
				"export_id", row.ID,
				"error", err,
			)
			errs = append(errs, fmt.Errorf("mark export %s expired: %w", row.ID, err))
			continue
		}
		expired++
	}
	return expired, errors.Join(errs...)
}

// collectAuthorizedExportDocuments resolves matching holds and streams candidate
// documents in bounded keyset pages, filtering each page against the requester's
// authorization scope so large tenants never load unbounded document lists into memory.
func (s *Service) collectAuthorizedExportDocuments(ctx context.Context, requester authz.Principal, job models.EDiscoveryExport) ([]models.LegalHold, []models.Document, int, error) {
	var scope *authz.AuthorizationScope
	if s.authz != nil {
		built, err := s.authz.BuildScope(ctx, requester, authz.QueryTarget{})
		if err != nil {
			return nil, nil, 0, err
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
			return nil, nil, 0, err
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
			return matchedHolds, nil, 0, nil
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
	scanned := 0
	var cursorCreated *time.Time
	cursorID := ""

	for len(authorizedDocs) < s.maxExportDocs && scanned < maxScan {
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
			return docQuery.Order("created_at ASC, id ASC").Limit(pageSize).Find(&page).Error
		}); err != nil {
			return nil, nil, 0, fmt.Errorf("load candidate export documents: %w", err)
		}
		if len(page) == 0 {
			break
		}
		last := page[len(page)-1]
		ts := last.CreatedAt
		cursorCreated = &ts
		cursorID = last.ID
		scanned += len(page)

		allowedPage, err := s.filterAuthorizedWithScope(ctx, scope, page)
		if err != nil {
			return nil, nil, 0, err
		}
		excludedUnauthorized += len(page) - len(allowedPage)
		for _, doc := range allowedPage {
			authorizedDocs = append(authorizedDocs, doc)
			if len(authorizedDocs) >= s.maxExportDocs {
				break
			}
		}
		if len(page) < pageSize {
			break
		}
	}
	return matchedHolds, authorizedDocs, excludedUnauthorized, nil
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

func (s *Service) markExportFailed(ctx context.Context, tenantID, exportID, code, message string) error {
	now := s.currentTime()
	return tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, tenantID).Model(&models.EDiscoveryExport{}).
			Where("id = ?", exportID).
			Updates(map[string]any{
				"status":        ExportStatusFailed,
				"error_code":    code,
				"error_message": message,
				"updated_at":    now,
			}).Error
	})
}

func (s *Service) signDownloadToken(claims downloadTokenClaims) (string, error) {
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	encodedPayload := base64.RawURLEncoding.EncodeToString(payload)
	mac := cryptoagile.NewHMAC(cryptoagile.DefaultProfile(), s.signingKey)
	_, _ = mac.Write([]byte(encodedPayload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encodedPayload + "." + sig, nil
}

func (s *Service) verifyDownloadToken(raw string) (downloadTokenClaims, error) {
	parts := strings.Split(strings.TrimSpace(raw), ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return downloadTokenClaims{}, apperror.ErrForbidden
	}
	mac := cryptoagile.NewHMAC(cryptoagile.DefaultProfile(), s.signingKey)
	_, _ = mac.Write([]byte(parts[0]))
	expectedSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(parts[1]), []byte(expectedSig)) {
		return downloadTokenClaims{}, apperror.ErrForbidden
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return downloadTokenClaims{}, apperror.ErrForbidden
	}
	var claims downloadTokenClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return downloadTokenClaims{}, apperror.ErrForbidden
	}
	return claims, nil
}

type streamObjectPutter interface {
	PutReader(ctx context.Context, key string, body io.Reader, size int64, contentType string) error
}

func (s *Service) storeExportBundle(ctx context.Context, objectKey, tempPath string, size int64) error {
	if sp, ok := s.objects.(streamObjectPutter); ok {
		f, err := os.Open(tempPath)
		if err != nil {
			return fmt.Errorf("open temp ediscovery zip: %w", err)
		}
		defer f.Close()
		return sp.PutReader(ctx, objectKey, f, size, "application/zip")
	}
	zipBytes, err := os.ReadFile(tempPath)
	if err != nil {
		return fmt.Errorf("read temp ediscovery zip: %w", err)
	}
	return s.objects.Put(ctx, objectKey, zipBytes, "application/zip")
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

type zipBundleBuilder struct {
	profile      cryptoagile.Profile
	file         *os.File
	path         string
	bundleHasher hash.Hash
	counter      *countingWriter
	zw           *zip.Writer
	modTime      time.Time
	entries      []manifestEntry
	seen         map[string]struct{}
	closed       bool
	bundleDigest string
	bundleSize   int64
}

func newZipBundleBuilder(modified time.Time) (*zipBundleBuilder, error) {
	tmpFile, err := os.CreateTemp("", "ediscovery-*.zip")
	if err != nil {
		return nil, fmt.Errorf("create temp ediscovery zip: %w", err)
	}
	profile := cryptoagile.DefaultProfile()
	bundleHasher := cryptoagile.NewHash(profile)
	counter := &countingWriter{w: io.MultiWriter(tmpFile, bundleHasher)}
	b := &zipBundleBuilder{
		profile:      profile,
		file:         tmpFile,
		path:         tmpFile.Name(),
		bundleHasher: bundleHasher,
		counter:      counter,
		modTime:      modified.UTC(),
		entries:      make([]manifestEntry, 0, 16),
		seen:         map[string]struct{}{},
	}
	b.zw = zip.NewWriter(counter)
	return b, nil
}

func (b *zipBundleBuilder) uniquePath(name string) string {
	if _, exists := b.seen[name]; !exists {
		b.seen[name] = struct{}{}
		return name
	}
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s_%d%s", stem, i, ext)
		if _, exists := b.seen[candidate]; !exists {
			b.seen[candidate] = struct{}{}
			return candidate
		}
	}
}

func (b *zipBundleBuilder) recordEntry(actual string, sizeBytes int64, digest string) {
	entry := manifestEntry{
		Path:      actual,
		SizeBytes: sizeBytes,
		DigestAlg: cryptoagile.DigestAlgorithm(b.profile),
		Digest:    digest,
	}
	if !b.profile.IsSM() {
		entry.SHA256 = digest
	}
	b.entries = append(b.entries, entry)
}

func (b *zipBundleBuilder) writeBytes(name string, data []byte) (string, error) {
	actual := b.uniquePath(name)
	writer, err := b.zw.CreateHeader(&zip.FileHeader{
		Name:     actual,
		Method:   zip.Deflate,
		Modified: b.modTime,
	})
	if err != nil {
		return "", err
	}
	if _, err := writer.Write(data); err != nil {
		return "", err
	}
	digest := cryptoagile.DigestHex(b.profile, data)
	b.recordEntry(actual, int64(len(data)), digest)
	return digest, nil
}

func (b *zipBundleBuilder) writeStream(name string, src io.Reader) (string, error) {
	actual := b.uniquePath(name)
	writer, err := b.zw.CreateHeader(&zip.FileHeader{
		Name:     actual,
		Method:   zip.Deflate,
		Modified: b.modTime,
	})
	if err != nil {
		return "", err
	}
	hasher := cryptoagile.NewHash(b.profile)
	written, err := io.Copy(io.MultiWriter(writer, hasher), src)
	if err != nil {
		return "", err
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	b.recordEntry(actual, written, digest)
	return digest, nil
}

func (b *zipBundleBuilder) close() error {
	if b.closed {
		return nil
	}
	b.closed = true
	zwErr := b.zw.Close()
	if zwErr == nil {
		b.bundleSize = b.counter.n
		b.bundleDigest = hex.EncodeToString(b.bundleHasher.Sum(nil))
	}
	var fileErr error
	if b.file != nil {
		fileErr = b.file.Close()
	}
	if zwErr != nil {
		return zwErr
	}
	return fileErr
}

func (b *zipBundleBuilder) cleanup() {
	if b == nil {
		return
	}
	if !b.closed {
		_ = b.close()
	}
	if b.path != "" {
		_ = os.Remove(b.path)
	}
}

func encodeDocumentsJSONL(docs []models.Document) []byte {
	var buf bytes.Buffer
	for _, doc := range docs {
		line, _ := json.Marshal(map[string]any{
			"id":              doc.ID,
			"tenantId":        doc.TenantID,
			"knowledgeBaseId": doc.KnowledgeBaseID,
			"ownerId":         doc.OwnerID,
			"filename":        doc.Filename,
			"mimeType":        doc.MimeType,
			"status":          doc.Status,
			"latestVersionId": doc.LatestVersionID,
			"folderId":        doc.FolderID,
			"deletedAt":       doc.DeletedAt,
			"deletedBy":       doc.DeletedBy,
			"purgeAfter":      doc.PurgeAfter,
			"metadataOnly":    doc.MetadataOnly,
			"purgedContentAt": doc.PurgedContentAt,
			"createdAt":       doc.CreatedAt,
			"updatedAt":       doc.UpdatedAt,
		})
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func encodeVersionsJSONL(versions []models.DocumentVersion) []byte {
	var buf bytes.Buffer
	for _, ver := range versions {
		line, _ := json.Marshal(map[string]any{
			"id":              ver.ID,
			"documentId":      ver.DocumentID,
			"tenantId":        ver.TenantID,
			"knowledgeBaseId": ver.KnowledgeBaseID,
			"version":         ver.Version,
			"contentHash":     ver.ContentHash,
			"sizeBytes":       ver.SizeBytes,
			"status":          ver.Status,
			"aclVersion":      ver.ACLVersion,
			"indexMode":       ver.IndexMode,
			"storageMode":     ver.StorageMode,
			"parseStatus":     ver.ParseStatus,
			"createdAt":       ver.CreatedAt,
			"updatedAt":       ver.UpdatedAt,
		})
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func encodeCitationsJSONL(citations []models.MessageCitation) []byte {
	var buf bytes.Buffer
	for _, c := range citations {
		line, _ := json.Marshal(map[string]any{
			"id":                c.ID,
			"messageId":         c.MessageID,
			"tenantId":          c.TenantID,
			"knowledgeBaseId":   c.KnowledgeBaseID,
			"documentId":        c.DocumentID,
			"documentVersionId": c.DocumentVersionID,
			"chunkId":           c.ChunkID,
			"citationIndex":     c.CitationIndex,
			"rank":              c.Rank,
			"score":             c.Score,
			"quote":             c.Quote,
			"createdAt":         c.CreatedAt,
		})
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func encodeAuditsJSONL(audits []models.AuditLog) []byte {
	var buf bytes.Buffer
	for _, a := range audits {
		line, _ := json.Marshal(map[string]any{
			"id":           a.ID,
			"tenantId":     a.TenantID,
			"actorId":      a.ActorID,
			"action":       a.Action,
			"resourceType": a.ResourceType,
			"resourceId":   a.ResourceID,
			"allowed":      a.Allowed,
			"reason":       a.Reason,
			"requestId":    a.RequestID,
			"ipAddress":    a.IPAddress,
			"createdAt":    a.CreatedAt,
		})
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func toExportView(row models.EDiscoveryExport) ExportView {
	var scopeDecl map[string]any
	if trimmed := strings.TrimSpace(row.ScopeDeclaration); trimmed != "" && trimmed != "{}" {
		_ = json.Unmarshal([]byte(trimmed), &scopeDecl)
	}
	return ExportView{
		ID:               row.ID,
		TenantID:         row.TenantID,
		LegalHoldID:      row.LegalHoldID,
		CaseNumber:       row.CaseNumber,
		Custodian:        row.Custodian,
		KnowledgeBaseID:  row.KnowledgeBaseID,
		DocumentIDs:      decodeIDList(row.DocumentIDs),
		DateFrom:         row.DateFrom,
		DateTo:           row.DateTo,
		Status:           row.Status,
		ScopeDeclaration: scopeDecl,
		BundleSHA256:     row.BundleSHA256,
		ManifestSHA256:   row.ManifestSHA256,
		BundleSizeBytes:  row.BundleSizeBytes,
		DocumentCount:    row.DocumentCount,
		VersionCount:     row.VersionCount,
		CitationCount:    row.CitationCount,
		AuditEventCount:  row.AuditEventCount,
		ErrorCode:        row.ErrorCode,
		ErrorMessage:     row.ErrorMessage,
		RequestedBy:      row.RequestedBy,
		ExpiresAt:        row.ExpiresAt,
		StartedAt:        row.StartedAt,
		CompletedAt:      row.CompletedAt,
		CreatedAt:        row.CreatedAt,
		UpdatedAt:        row.UpdatedAt,
	}
}

func sha256Hex(data []byte) string {
	return cryptoagile.DigestHex(cryptoagile.ProfileStandard, data)
}

func sanitizeArchiveFilename(name string) string {
	base := path.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == "/" {
		return "document.bin"
	}
	cleaned := safeFilenamePattern.ReplaceAllString(base, "_")
	if len(cleaned) > 120 {
		cleaned = cleaned[len(cleaned)-120:]
	}
	return cleaned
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

func normalizeOptTime(ts *time.Time) *time.Time {
	if ts == nil || ts.IsZero() {
		return nil
	}
	utc := ts.UTC()
	return &utc
}
