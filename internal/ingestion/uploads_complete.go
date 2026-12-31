package ingestion

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

// uploadCompletingLeaseRefresh controls how often CompleteUploadSession extends
// its completing lease while hashing large objects so multi-minute S3 downloads
// never appear stale to concurrent retries.
var uploadCompletingLeaseRefresh = uploadCompletingStaleAfter / 3

// CompleteUploadSession turns a fully uploaded multipart object into a
// document version through the same registration path as a regular upload.
// It is idempotent: a repeated call replays the stored result, and a retry
// after a crash continues from the already completed object.
func (s *Service) CompleteUploadSession(ctx context.Context, principal authz.Principal, id, requestID, traceID string) (UploadResult, error) {
	if !s.uploadsEnabled() {
		return UploadResult{}, fmt.Errorf("resumable uploads are not configured")
	}
	session, err := s.loadUploadSession(ctx, principal, id)
	if err != nil {
		return UploadResult{}, err
	}
	recovering := false
	switch session.Status {
	case uploadStatusCompleted:
		return s.replayCompletedUpload(ctx, principal, session)
	case uploadStatusAborted, uploadStatusExpired:
		return UploadResult{}, apperror.Invalidf("upload session is %s", session.Status)
	case uploadStatusCompleting:
		if result, ok, replayErr := s.replayCompletedUploadIfRegistered(ctx, principal, session); replayErr != nil {
			return UploadResult{}, replayErr
		} else if ok {
			return result, nil
		}
		if time.Since(session.UpdatedAt) < uploadCompletingStaleAfter {
			return UploadResult{}, fmt.Errorf("%w: upload session completion is already in progress", apperror.ErrConflict)
		}
		// A previous attempt died before registration and its completing lease
		// is stale. Reclaim the lease via CAS and continue recovery.
		recovering = true
	}
	if !session.ExpiresAt.After(time.Now().UTC()) {
		_ = s.expireSession(ctx, principal.TenantID, session)
		return UploadResult{}, apperror.Invalidf("upload session expired")
	}
	leaseAt, err := s.markUploadCompleting(ctx, principal.TenantID, session.ID, recovering)
	if err != nil {
		if result, ok, replayErr := s.replayCompletedUploadIfRegistered(ctx, principal, session); replayErr == nil && ok {
			return result, nil
		}
		return UploadResult{}, err
	}
	session.Status = uploadStatusCompleting
	session.UpdatedAt = leaseAt
	var leaseMu sync.Mutex
	currentLease := func() time.Time {
		leaseMu.Lock()
		defer leaseMu.Unlock()
		return leaseAt
	}
	registered := false
	defer func() {
		if !registered {
			// The reservation must stay live for a retry that has not written
			// a version yet. Detach cancellation so a client disconnect cannot
			// leave the session permanently stuck in completing, and guard by
			// our lease timestamp so a losing attempt never resets a newer lease.
			resetCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = s.resetUploadSession(resetCtx, principal.TenantID, session.ID, currentLease())
		}
	}()

	parts, err := s.uploads.Multipart.ListParts(ctx, session.ObjectKey, session.MultipartUploadID)
	if err != nil {
		// A concurrent complete may have already assembled the object. The size
		// check is the authority in that case.
		if !errors.Is(err, apperror.ErrNotFound) {
			return UploadResult{}, err
		}
		size, statErr := s.objects.Stat(ctx, session.ObjectKey)
		if statErr != nil || size != session.SizeBytes {
			return UploadResult{}, fmt.Errorf("complete upload: %w", err)
		}
	} else {
		if err := validateUploadParts(session, parts); err != nil {
			return UploadResult{}, err
		}
		if _, completeErr := s.uploads.Multipart.CompleteMultipart(ctx, session.ObjectKey, session.MultipartUploadID, parts); completeErr != nil {
			if statSize, statErr := s.objects.Stat(ctx, session.ObjectKey); statErr != nil || statSize != session.SizeBytes {
				return UploadResult{}, completeErr
			}
		}
		// S3 returns no object size on CompleteMultipartUpload, so the stored
		// object is the authority for both this and the retry path.
		storedSize, statErr := s.objects.Stat(ctx, session.ObjectKey)
		if statErr != nil {
			return UploadResult{}, fmt.Errorf("verify completed upload: %w", statErr)
		}
		if storedSize != session.SizeBytes {
			return UploadResult{}, apperror.Invalidf("uploaded size does not match the session")
		}
	}
	hash, err := s.hashObjectRefreshingLease(ctx, session.ObjectKey, principal.TenantID, session.ID, &leaseMu, &leaseAt)
	if err != nil {
		return UploadResult{}, err
	}
	session.UpdatedAt = currentLease()
	var knowledgeBase models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("id = ?", session.KnowledgeBaseID).First(&knowledgeBase).Error; err != nil {
		return UploadResult{}, fmt.Errorf("load knowledge base for upload: %w", err)
	}
	createDocument := false
	var document models.Document
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("knowledge_base_id = ? AND id = ?", session.KnowledgeBaseID, session.DocumentID).First(&document).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			createDocument = true
		} else {
			return UploadResult{}, fmt.Errorf("load document for upload: %w", err)
		}
	} else {
		if _, err := s.authorizedDocument(ctx, principal, document, "write"); err != nil {
			return UploadResult{}, err
		}
	}
	pipelineID, err := newID("pipe")
	if err != nil {
		return UploadResult{}, err
	}
	completedAt := time.Now().UTC()
	sessionTagIDs := decodeUploadSessionTagIDs(session.TagIDs)
	result, err := s.storeVersion(ctx, principal, knowledgeBase, UploadInput{
		KnowledgeBaseID: session.KnowledgeBaseID,
		DocumentID:      session.DocumentID,
		FolderID:        session.FolderID,
		TagIDs:          sessionTagIDs,
		Filename:        session.Filename,
		MimeType:        session.MimeType,
		StoredObject:    &StoredObject{Key: session.ObjectKey, SizeBytes: session.SizeBytes, ContentHash: hash},
		VersionID:       session.VersionID,
		PipelineID:      pipelineID,
		CreateDocument:  createDocument,
		IdempotencyKey:  "upload-session:" + session.ID,
		RequestID:       requestID,
		TraceID:         traceID,
		ActorID:         principal.SubjectID,
		RegisterStart: func(tx *gorm.DB) error {
			updated := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.UploadSession{}).
				Where("upload_sessions.id = ? AND upload_sessions.status = ? AND upload_sessions.updated_at = ?", session.ID, uploadStatusCompleting, currentLease()).
				Updates(map[string]any{
					"status": uploadStatusCompleted, "multipart_upload_id": "", "completed_at": completedAt,
					"result_document_id": session.DocumentID, "result_version_id": session.VersionID,
					"result_pipeline_id": pipelineID, "updated_at": completedAt,
				})
			if updated.Error != nil {
				return fmt.Errorf("settle upload session: %w", updated.Error)
			}
			if updated.RowsAffected == 0 {
				return apperror.Invalidf("upload session is no longer active")
			}
			return nil
		},
	}, false, false)
	if err != nil {
		// A concurrent complete may have registered the version first; replay it
		// rather than reporting a failure for data that exists.
		if replayed, ok, replayErr := s.replayCompletedUploadIfRegistered(ctx, principal, session); replayErr == nil && ok {
			registered = true
			return replayed, nil
		}
		return UploadResult{}, err
	}
	registered = true
	// Early-return paths inside storeVersion (idempotent replay, duplicate
	// content) skip RegisterStart, so settle with the actual result ids.
	if err := s.finalizeUploadSession(ctx, principal.TenantID, session.ID, result); err != nil {
		return UploadResult{}, err
	}
	if err := s.recordWorkspaceAudit(ctx, principal, "write", "upload_session", session.ID,
		fmt.Sprintf("document=%s version=%s", result.Document.ID, result.Version.ID)); err != nil {
		return UploadResult{}, err
	}
	return result, nil
}

func (s *Service) replayCompletedUpload(ctx context.Context, principal authz.Principal, session models.UploadSession) (UploadResult, error) {
	result, err := s.loadResult(ctx, principal.TenantID, session.ResultDocumentID, session.ResultVersionID, session.ResultPipelineID)
	if err != nil {
		return UploadResult{}, err
	}
	return result, nil
}

// replayCompletedUploadIfRegistered finds the pipeline this session already
// registered (by its idempotency key) and settles the row with those ids.
func (s *Service) replayCompletedUploadIfRegistered(ctx context.Context, principal authz.Principal, session models.UploadSession) (UploadResult, bool, error) {
	var pipeline models.PipelineRun
	err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("idempotency_key = ?", "upload-session:"+session.ID).First(&pipeline).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return UploadResult{}, false, nil
	}
	if err != nil {
		return UploadResult{}, false, fmt.Errorf("find completed upload pipeline: %w", err)
	}
	result, err := s.loadResult(ctx, principal.TenantID, pipeline.DocumentID, pipeline.DocumentVersionID, pipeline.ID)
	if err != nil {
		return UploadResult{}, false, err
	}
	if err := s.finalizeUploadSession(ctx, principal.TenantID, session.ID, result); err != nil {
		return UploadResult{}, false, err
	}
	return result, true, nil
}

func (s *Service) finalizeUploadSession(ctx context.Context, tenantID, sessionID string, result UploadResult) error {
	if result.Pipeline.ID == "" {
		return nil
	}
	return tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.UploadSession{}).
		Where("upload_sessions.id = ? AND upload_sessions.status IN ?", sessionID, []string{uploadStatusCompleting, uploadStatusCompleted}).
		Updates(map[string]any{
			"status": uploadStatusCompleted, "multipart_upload_id": "", "completed_at": time.Now().UTC(),
			"result_document_id": result.Document.ID, "result_version_id": result.Version.ID,
			"result_pipeline_id": result.Pipeline.ID, "updated_at": time.Now().UTC(),
		}).Error
}

func (s *Service) markUploadCompleting(ctx context.Context, tenantID, sessionID string, recovering bool) (time.Time, error) {
	leaseAt := time.Now().UTC().Truncate(time.Microsecond)
	query := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.UploadSession{})
	if recovering {
		staleBefore := leaseAt.Add(-uploadCompletingStaleAfter)
		query = query.Where("upload_sessions.id = ? AND upload_sessions.status = ? AND upload_sessions.updated_at <= ?",
			sessionID, uploadStatusCompleting, staleBefore)
	} else {
		query = query.Where("upload_sessions.id = ? AND upload_sessions.status IN ?",
			sessionID, []string{uploadStatusPending, uploadStatusUploading})
	}
	result := query.Updates(map[string]any{"status": uploadStatusCompleting, "updated_at": leaseAt})
	if result.Error != nil {
		return time.Time{}, fmt.Errorf("mark upload session completing: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return time.Time{}, fmt.Errorf("%w: upload session completion is already in progress or no longer active", apperror.ErrConflict)
	}
	return leaseAt, nil
}

func (s *Service) resetUploadSession(ctx context.Context, tenantID, sessionID string, leaseAt time.Time) error {
	return tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.UploadSession{}).
		Where("upload_sessions.id = ? AND upload_sessions.status = ? AND upload_sessions.updated_at = ?",
			sessionID, uploadStatusCompleting, leaseAt).
		Updates(map[string]any{"status": uploadStatusUploading, "updated_at": time.Now().UTC().Truncate(time.Microsecond)}).Error
}

func (s *Service) refreshUploadCompletingLease(ctx context.Context, tenantID, sessionID string, expectedLease time.Time) (time.Time, error) {
	nextLease := time.Now().UTC().Truncate(time.Microsecond)
	if !nextLease.After(expectedLease) {
		nextLease = expectedLease.Add(time.Microsecond)
	}
	result := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.UploadSession{}).
		Where("upload_sessions.id = ? AND upload_sessions.status = ? AND upload_sessions.updated_at = ?",
			sessionID, uploadStatusCompleting, expectedLease).
		Updates(map[string]any{"updated_at": nextLease})
	if result.Error != nil {
		return expectedLease, fmt.Errorf("refresh upload completing lease: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return expectedLease, fmt.Errorf("%w: upload session completing lease lost", apperror.ErrConflict)
	}
	return nextLease, nil
}

func (s *Service) hashObjectRefreshingLease(ctx context.Context, key, tenantID, sessionID string, leaseMu *sync.Mutex, leaseAt *time.Time) (string, error) {
	interval := uploadCompletingLeaseRefresh
	if interval <= 0 {
		return s.hashObject(ctx, key)
	}
	hashCtx, cancelHash := context.WithCancel(ctx)
	defer cancelHash()
	stopRefresh := make(chan struct{})
	refreshDone := make(chan struct{})
	var leaseLostErr error
	var leaseErrMu sync.Mutex

	go func() {
		defer close(refreshDone)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopRefresh:
				return
			case <-hashCtx.Done():
				return
			case <-ticker.C:
				leaseMu.Lock()
				cur := *leaseAt
				refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(hashCtx), 5*time.Second)
				next, err := s.refreshUploadCompletingLease(refreshCtx, tenantID, sessionID, cur)
				cancel()
				if err == nil {
					*leaseAt = next
				}
				leaseMu.Unlock()
				if errors.Is(err, apperror.ErrConflict) {
					leaseErrMu.Lock()
					leaseLostErr = err
					leaseErrMu.Unlock()
					cancelHash()
					return
				}
			}
		}
	}()

	hash, err := s.hashObject(hashCtx, key)
	close(stopRefresh)
	<-refreshDone
	if err != nil {
		leaseErrMu.Lock()
		lostErr := leaseLostErr
		leaseErrMu.Unlock()
		if lostErr != nil {
			return "", lostErr
		}
		return "", err
	}
	return hash, nil
}

func (s *Service) hashObject(ctx context.Context, key string) (string, error) {
	reader, err := s.objects.Open(ctx, key)
	if err != nil {
		return "", fmt.Errorf("open uploaded object: %w", err)
	}
	defer reader.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, reader); err != nil {
		return "", fmt.Errorf("hash uploaded object: %w", err)
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func (s *Service) checkActiveUploadSessions(tx *gorm.DB, tenantID, knowledgeBaseID string) error {
	var tenantCount, knowledgeBaseCount int64
	if err := tx.Model(&models.UploadSession{}).
		Where("tenant_id = ? AND status IN ?", tenantID, activeUploadStatuses()).
		Count(&tenantCount).Error; err != nil {
		return fmt.Errorf("count tenant upload sessions: %w", err)
	}
	if tenantCount >= int64(s.uploads.MaxActivePerTenant) {
		return fmt.Errorf("%w: too many active upload sessions", apperror.ErrRateLimited)
	}
	if err := tx.Model(&models.UploadSession{}).
		Where("tenant_id = ? AND knowledge_base_id = ? AND status IN ?", tenantID, knowledgeBaseID, activeUploadStatuses()).
		Count(&knowledgeBaseCount).Error; err != nil {
		return fmt.Errorf("count knowledge base upload sessions: %w", err)
	}
	if knowledgeBaseCount >= int64(s.uploads.MaxActivePerKB) {
		return fmt.Errorf("%w: too many active upload sessions for this knowledge base", apperror.ErrRateLimited)
	}
	return nil
}

func reservedUploadBytes(db *gorm.DB, tenantID string) (int64, error) {
	var reserved int64
	if err := db.Model(&models.UploadSession{}).
		Where("tenant_id = ? AND status IN ?", tenantID, activeUploadStatuses()).
		Select("COALESCE(SUM(reserved_bytes), 0)").Scan(&reserved).Error; err != nil {
		return 0, fmt.Errorf("sum reserved upload bytes: %w", err)
	}
	return reserved, nil
}

func activeUploadStatuses() []string {
	return []string{uploadStatusPending, uploadStatusUploading, uploadStatusCompleting}
}

func isActiveUploadStatus(status string) bool {
	switch status {
	case uploadStatusPending, uploadStatusUploading, uploadStatusCompleting:
		return true
	}
	return false
}

func sessionPartSize(session models.UploadSession, part int) (int64, error) {
	if part < 1 || part > session.PartCount {
		return 0, apperror.Invalidf("upload part is out of range")
	}
	if part < session.PartCount {
		return session.PartSize, nil
	}
	size := session.SizeBytes - session.PartSize*int64(session.PartCount-1)
	if size <= 0 {
		return 0, apperror.Invalidf("upload part is out of range")
	}
	return size, nil
}

func validateUploadParts(session models.UploadSession, parts []MultipartPart) error {
	if len(parts) != session.PartCount {
		return apperror.Invalidf("upload is missing parts")
	}
	ordered := append([]MultipartPart(nil), parts...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Number < ordered[j].Number })
	for index, part := range ordered {
		expected, err := sessionPartSize(session, index+1)
		if err != nil {
			return err
		}
		if part.Number != index+1 || part.Size != expected {
			return apperror.Invalidf("upload part %d is missing or has the wrong size", index+1)
		}
	}
	return nil
}

// uploadGate bounds proxy part concurrency: one part per session in flight, a
// tenant cap, and a process-wide cap. It is a single-process guard; multi-replica
// coordination remains the B1 rate-limit decision.
type uploadGate struct {
	mu       sync.Mutex
	sessions map[string]struct{}
	tenants  map[string]int
	slots    chan struct{}
}

func newUploadGate() *uploadGate {
	return &uploadGate{
		sessions: map[string]struct{}{},
		tenants:  map[string]int{},
		slots:    make(chan struct{}, proxyPartConcurrencyGlobal),
	}
}

func (g *uploadGate) acquire(sessionID, tenantID string) (func(), bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, busy := g.sessions[sessionID]; busy {
		return nil, false
	}
	if g.tenants[tenantID] >= proxyPartConcurrencyPerTenant {
		return nil, false
	}
	select {
	case g.slots <- struct{}{}:
	default:
		return nil, false
	}
	g.sessions[sessionID] = struct{}{}
	g.tenants[tenantID]++
	return func() {
		g.mu.Lock()
		delete(g.sessions, sessionID)
		g.tenants[tenantID]--
		if g.tenants[tenantID] <= 0 {
			delete(g.tenants, tenantID)
		}
		<-g.slots
		g.mu.Unlock()
	}, true
}

// DecodeUploadSessionTagIDs parses the JSON array stored on upload_sessions.tag_ids.
func DecodeUploadSessionTagIDs(raw string) []string {
	return decodeUploadSessionTagIDs(raw)
}

func decodeUploadSessionTagIDs(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(trimmed), &ids); err != nil {
		return nil
	}
	return uniqueStrings(ids)
}
