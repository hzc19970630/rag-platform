package legalhold

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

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

// ListExports lists tenant-scoped eDiscovery export jobs with an optional
// status filter.
func (s *Service) ListExports(ctx context.Context, principal authz.Principal, status ...string) ([]ExportView, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return nil, err
	}
	var rows []models.EDiscoveryExport
	query := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID)
	if len(status) > 0 {
		if trimmed := strings.ToUpper(strings.TrimSpace(status[0])); trimmed != "" {
			query = query.Where("status = ?", trimmed)
		}
	}
	if err := query.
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
	matchedHolds, authorizedDocs, excludedUnauthorized, docsTruncated, err := s.collectAuthorizedExportDocuments(ctx, requester, job)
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

	related, err := s.loadExportRelatedRecords(ctx, job, docIDs, kbIDs, holdIDs)
	if err != nil {
		return err
	}

	out, err := s.buildAndStoreExportBundle(ctx, job, now, holdIDs, authorizedDocs, excludedUnauthorized, docsTruncated, related)
	if err != nil {
		return err
	}

	completedAt := s.currentTime()
	expiresAt := completedAt.Add(s.exportTTL)
	if err := tenantdb.InTx(ctx, s.db, job.TenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, job.TenantID).Model(&models.EDiscoveryExport{}).
			Where("id = ?", job.ID).
			Updates(map[string]any{
				"status":            ExportStatusCompleted,
				"scope_declaration": string(out.scopeBytes),
				"object_key":        out.objectKey,
				"bundle_sha256":     out.bundleDigest,
				"manifest_sha256":   out.manifestDigest,
				"bundle_size_bytes": out.bundleSize,
				"document_count":    len(authorizedDocs),
				"version_count":     len(related.versions),
				"citation_count":    len(related.citations),
				"audit_event_count": len(related.audits),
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
			Reason:       fmt.Sprintf("docs=%d;versions=%d;citations=%d;audits=%d;%s=%s", len(authorizedDocs), len(related.versions), len(related.citations), len(related.audits), out.digestAlg, out.bundleDigest),
		}).Error
	}); err != nil {
		_ = s.objects.Delete(ctx, out.objectKey)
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
	digestAlg := exportDigestAlgFromScope(job.ScopeDeclaration)
	return ExportDownload{
		Body:         reader,
		Filename:     fmt.Sprintf("ediscovery-%s.zip", job.ID),
		SizeBytes:    job.BundleSizeBytes,
		BundleSHA256: job.BundleSHA256,
		DigestAlg:    digestAlg,
	}, nil
}

func exportDigestAlgFromScope(scopeRaw string) string {
	trimmed := strings.TrimSpace(scopeRaw)
	if trimmed != "" && trimmed != "{}" {
		var parsed struct {
			DigestAlg string `json:"digestAlg"`
		}
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
			switch alg := strings.ToLower(strings.TrimSpace(parsed.DigestAlg)); alg {
			case cryptoagile.DigestAlgSHA256, cryptoagile.DigestAlgSM3:
				return alg
			}
		}
	}
	return cryptoagile.DigestAlgorithm(cryptoagile.DefaultProfile())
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
	if err := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "ediscovery: expire completed bundles across tenants").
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
			if err := s.objects.Delete(ctx, row.ObjectKey); err != nil && !isObjectNotFoundErr(err) {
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

func normalizeOptTime(ts *time.Time) *time.Time {
	if ts == nil || ts.IsZero() {
		return nil
	}
	utc := ts.UTC()
	return &utc
}
