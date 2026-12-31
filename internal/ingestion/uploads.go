package ingestion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

const (
	uploadStatusPending    = "pending"
	uploadStatusUploading  = "uploading"
	uploadStatusCompleting = "completing"
	uploadStatusCompleted  = "completed"
	uploadStatusAborted    = "aborted"
	uploadStatusExpired    = "expired"

	uploadTransportDirect = "direct"
	uploadTransportProxy  = "proxy"

	defaultUploadPartSize           = 16 << 20
	defaultUploadSessionTTL         = 24 * time.Hour
	defaultUploadPresignTTL         = time.Hour
	defaultUploadMaxActivePerTenant = 20
	defaultUploadMaxActivePerKB     = 10
	// proxyPartConcurrencyPerTenant and proxyPartConcurrencyGlobal keep the
	// proxy transport (bytes through the API) from crowding out interactive work.
	proxyPartConcurrencyPerTenant = 4
	proxyPartConcurrencyGlobal    = 8
	maxUploadParts                = 10000
	uploadCompletingStaleAfter    = 2 * time.Minute
)

// UploadSupport wires resumable uploads. Multipart is nil in tests and in
// compositions that only use the legacy single-shot endpoint.
type UploadSupport struct {
	Multipart          MultipartStore
	Direct             bool
	PartSize           int64
	PresignTTL         time.Duration
	SessionTTL         time.Duration
	MaxActivePerTenant int
	MaxActivePerKB     int
}

// UploadPart is the transport-neutral view of one part. URL is filled only for
// direct uploads; proxy uploads are sent to the API part endpoint.
type UploadPart struct {
	Number    int
	SizeBytes int64
	Uploaded  bool
	URL       string
}

type UploadSessionResult struct {
	Session models.UploadSession
	Parts   []UploadPart
}

type CreateUploadInput struct {
	KnowledgeBaseID string
	DocumentID      string
	FolderID        string
	TagIDs          []string
	TagNames        []string
	Filename        string
	MimeType        string
	SizeBytes       int64
	IdempotencyKey  string
}

// SetUploadSupport enables resumable uploads. Calling it more than once
// replaces the transport, which keeps tests and alternate compositions simple.
func (s *Service) SetUploadSupport(support UploadSupport) {
	if support.PartSize <= 0 {
		support.PartSize = defaultUploadPartSize
	}
	if support.PresignTTL <= 0 {
		support.PresignTTL = defaultUploadPresignTTL
	}
	if support.SessionTTL <= 0 {
		support.SessionTTL = defaultUploadSessionTTL
	}
	if support.MaxActivePerTenant <= 0 {
		support.MaxActivePerTenant = defaultUploadMaxActivePerTenant
	}
	if support.MaxActivePerKB <= 0 {
		support.MaxActivePerKB = defaultUploadMaxActivePerKB
	}
	s.uploads = support
	s.uploadGate = newUploadGate()
}

func (s *Service) uploadsEnabled() bool {
	return s.uploads.Multipart != nil
}

func (s *Service) uploadTransport() string {
	if s.uploads.Direct {
		return uploadTransportDirect
	}
	return uploadTransportProxy
}

// CreateUploadSession reserves quota and starts a multipart upload before the
// document row exists. The generated document/version ids make the object key
// stable for the whole session, so a retry never targets a different object.
func (s *Service) CreateUploadSession(ctx context.Context, principal authz.Principal, input CreateUploadInput) (UploadSessionResult, error) {
	if !s.uploadsEnabled() {
		return UploadSessionResult{}, fmt.Errorf("resumable uploads are not configured")
	}
	if input.SizeBytes <= 0 {
		return UploadSessionResult{}, apperror.Invalidf("file size is required")
	}
	if s.maxBytes > 0 && input.SizeBytes > s.maxBytes {
		return UploadSessionResult{}, fmt.Errorf("%w: file exceeds maximum size", apperror.ErrPayloadTooLarge)
	}
	if strings.TrimSpace(input.Filename) == "" {
		return UploadSessionResult{}, apperror.Invalidf("filename is required")
	}
	mimeType, ok := s.supportedMime(input.Filename, input.MimeType)
	if !ok {
		return UploadSessionResult{}, apperror.Invalidf("unsupported mime type")
	}
	knowledgeBase, err := s.authorizedKnowledgeBase(ctx, principal, input.KnowledgeBaseID, "read")
	if err != nil {
		return UploadSessionResult{}, err
	}
	folderID := strings.TrimSpace(input.FolderID)
	if folderID != "" {
		if _, err := s.loadFolder(ctx, principal.TenantID, input.KnowledgeBaseID, folderID); err != nil {
			return UploadSessionResult{}, err
		}
		if _, err := s.authorizedFolder(ctx, principal, input.KnowledgeBaseID, folderID, "write"); err != nil {
			return UploadSessionResult{}, err
		}
	}
	documentID := strings.TrimSpace(input.DocumentID)
	isNewDocument := documentID == ""
	if !isNewDocument {
		var document models.Document
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
			Where("knowledge_base_id = ? AND id = ?", input.KnowledgeBaseID, documentID).First(&document).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return UploadSessionResult{}, apperror.ErrNotFound
			}
			return UploadSessionResult{}, fmt.Errorf("load document for upload: %w", err)
		}
		if _, err := s.authorizedDocument(ctx, principal, document, "write"); err != nil {
			return UploadSessionResult{}, err
		}
		if err := s.ensureNotUnderLegalHold(ctx, document, principal.SubjectID, "upload_new_version", principal.RequestID, principal.IPAddress, principal.UserAgent, "api"); err != nil {
			return UploadSessionResult{}, err
		}
	} else if folderID == "" {
		if _, err := s.authorizedFolder(ctx, principal, input.KnowledgeBaseID, "", "write"); err != nil {
			return UploadSessionResult{}, err
		}
	}
	var requestedTagIDs, requestedTagNames []string
	if len(input.TagIDs) > 0 || len(input.TagNames) > 0 {
		requestedTagIDs, requestedTagNames, err = s.validateRequestedTags(ctx, principal.TenantID, input.KnowledgeBaseID, input.TagIDs, input.TagNames)
		if err != nil {
			return UploadSessionResult{}, err
		}
	}
	partSize := s.uploads.PartSize
	partCount := int((input.SizeBytes + partSize - 1) / partSize)
	if partCount < 1 || partCount > maxUploadParts {
		return UploadSessionResult{}, apperror.Invalidf("file requires too many upload parts")
	}
	idempotencyKey := strings.TrimSpace(input.IdempotencyKey)
	if idempotencyKey == "" {
		generated, err := newID("upload-session")
		if err != nil {
			return UploadSessionResult{}, err
		}
		idempotencyKey = generated
	}
	if existing, err := s.loadSessionByIdempotencyKey(ctx, principal.TenantID, idempotencyKey); err == nil {
		if err := s.authorizeUploadSession(ctx, principal, existing); err != nil {
			return UploadSessionResult{}, err
		}
		return s.sessionResult(ctx, principal, existing, true)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return UploadSessionResult{}, err
	}
	if isNewDocument {
		if documentID, err = newID("doc"); err != nil {
			return UploadSessionResult{}, err
		}
	}
	versionID, err := newID("ver")
	if err != nil {
		return UploadSessionResult{}, err
	}
	sessionID, err := newID("upl")
	if err != nil {
		return UploadSessionResult{}, err
	}
	objectKey := objectKeyFor(principal.TenantID, input.KnowledgeBaseID, documentID, versionID, input.Filename)
	uploadID, err := s.uploads.Multipart.NewMultipart(ctx, objectKey, mimeType)
	if err != nil {
		return UploadSessionResult{}, err
	}
	abortMultipart := true
	defer func() {
		if abortMultipart {
			_ = s.uploads.Multipart.AbortMultipart(context.WithoutCancel(ctx), objectKey, uploadID)
		}
	}()
	session := models.UploadSession{
		ID: sessionID, TenantID: principal.TenantID, KnowledgeBaseID: input.KnowledgeBaseID,
		DocumentID: documentID, VersionID: versionID, FolderID: folderID, TagIDs: "[]",
		Filename: input.Filename, MimeType: mimeType, SizeBytes: input.SizeBytes,
		PartSize: partSize, PartCount: partCount, ObjectKey: objectKey, MultipartUploadID: uploadID,
		Transport: s.uploadTransport(), Status: uploadStatusPending, ReservedBytes: input.SizeBytes,
		IdempotencyKey: idempotencyKey, CreatedBy: principal.SubjectID,
		ExpiresAt: time.Now().UTC().Add(s.uploads.SessionTTL),
	}
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := lockTenantQuota(tx, principal.TenantID); err != nil {
			return err
		}
		reserved, err := reservedUploadBytes(tx, principal.TenantID)
		if err != nil {
			return err
		}
		if err := s.checkQuota(ctx, tx, principal.TenantID, input.SizeBytes+reserved); err != nil {
			return err
		}
		if err := s.checkActiveUploadSessions(tx, principal.TenantID, knowledgeBase.ID); err != nil {
			return err
		}
		if len(requestedTagIDs) > 0 || len(requestedTagNames) > 0 {
			resolvedTagIDs := append([]string(nil), requestedTagIDs...)
			if len(requestedTagNames) > 0 && tx.Migrator().HasTable(&models.Tag{}) {
				namedIDs, err := ensureTagIDsByNameTx(tx, principal.TenantID, input.KnowledgeBaseID, requestedTagNames)
				if err != nil {
					return err
				}
				resolvedTagIDs = uniqueStrings(append(resolvedTagIDs, namedIDs...))
			}
			if len(resolvedTagIDs) > 0 {
				encodedTags, err := json.Marshal(resolvedTagIDs)
				if err != nil {
					return fmt.Errorf("encode upload session tags: %w", err)
				}
				session.TagIDs = string(encodedTags)
			}
		}
		return tx.Create(&session).Error
	})
	if err != nil {
		// A concurrent create with the same idempotency key wins the unique
		// index; return that session only if this caller is authorized for it.
		if existing, lookupErr := s.loadSessionByIdempotencyKey(ctx, principal.TenantID, idempotencyKey); lookupErr == nil {
			if authErr := s.authorizeUploadSession(ctx, principal, existing); authErr != nil {
				return UploadSessionResult{}, authErr
			}
			return s.sessionResult(ctx, principal, existing, true)
		}
		return UploadSessionResult{}, fmt.Errorf("create upload session: %w", err)
	}
	abortMultipart = false
	result, err := s.sessionResult(ctx, principal, session, true)
	if err != nil {
		// URL signing failed after the row was written; do not leave a live
		// multipart upload behind.
		_ = s.uploads.Multipart.AbortMultipart(context.WithoutCancel(ctx), objectKey, uploadID)
		_ = tenantdb.MustScoped(s.db.WithContext(context.WithoutCancel(ctx)), principal.TenantID).
			Model(&models.UploadSession{}).Where("id = ?", session.ID).
			Updates(map[string]any{"status": uploadStatusAborted, "error_code": "presign_failed", "error_message": err.Error(), "updated_at": time.Now().UTC()}).Error
		return UploadSessionResult{}, err
	}
	if err := s.recordWorkspaceAudit(ctx, principal, "create", "upload_session", session.ID,
		fmt.Sprintf("filename=%s size=%d transport=%s", session.Filename, session.SizeBytes, session.Transport)); err != nil {
		return UploadSessionResult{}, err
	}
	return result, nil
}

func (s *Service) GetUploadSession(ctx context.Context, principal authz.Principal, id string) (UploadSessionResult, error) {
	session, err := s.loadUploadSession(ctx, principal, id)
	if err != nil {
		return UploadSessionResult{}, err
	}
	return s.sessionResult(ctx, principal, session, false)
}

// RefreshUploadPartURLs re-signs only the parts that are still missing. Direct
// transport only; proxy parts are PUT to the API and need no signature.
func (s *Service) RefreshUploadPartURLs(ctx context.Context, principal authz.Principal, id string) (UploadSessionResult, error) {
	session, err := s.loadActiveUploadSession(ctx, principal, id)
	if err != nil {
		return UploadSessionResult{}, err
	}
	if session.Transport != uploadTransportDirect {
		return UploadSessionResult{}, apperror.Invalidf("upload session uses proxy transport")
	}
	return s.sessionResult(ctx, principal, session, true)
}

// PutUploadPart streams one proxy part into object storage. The per-session
// gate allows a single part in flight, so two retries cannot interleave writes
// for the same part.
func (s *Service) PutUploadPart(ctx context.Context, principal authz.Principal, id string, part int, body io.Reader, size int64) (models.UploadSession, error) {
	session, err := s.loadActiveUploadSession(ctx, principal, id)
	if err != nil {
		return models.UploadSession{}, err
	}
	if session.Transport != uploadTransportProxy {
		return models.UploadSession{}, apperror.Invalidf("upload session uses direct transport")
	}
	expected, err := sessionPartSize(session, part)
	if err != nil {
		return models.UploadSession{}, err
	}
	if size != expected {
		return models.UploadSession{}, apperror.Invalidf("upload part size mismatch")
	}
	if s.uploadGate == nil {
		return models.UploadSession{}, fmt.Errorf("upload concurrency is not configured")
	}
	release, ok := s.uploadGate.acquire(session.ID, principal.TenantID)
	if !ok {
		return models.UploadSession{}, fmt.Errorf("%w: too many concurrent upload parts", apperror.ErrRateLimited)
	}
	defer release()
	stored, err := s.uploads.Multipart.PutPart(ctx, session.ObjectKey, session.MultipartUploadID, part, body, size)
	if err != nil {
		return models.UploadSession{}, err
	}
	if stored.Size != expected {
		return models.UploadSession{}, apperror.Invalidf("upload part size mismatch")
	}
	if session.Status == uploadStatusPending {
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
			Model(&models.UploadSession{}).Where("id = ? AND status = ?", session.ID, uploadStatusPending).
			Updates(map[string]any{"status": uploadStatusUploading, "updated_at": time.Now().UTC()}).Error; err != nil {
			return models.UploadSession{}, fmt.Errorf("mark upload session uploading: %w", err)
		}
		session.Status = uploadStatusUploading
	}
	return session, nil
}

// AbortUploadSession is idempotent: aborting a completed session keeps the
// document, aborting an already aborted one succeeds, and the multipart upload
// is removed either way.
func (s *Service) AbortUploadSession(ctx context.Context, principal authz.Principal, id string) error {
	var session models.UploadSession
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", id).First(&session).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperror.ErrNotFound
		}
		return fmt.Errorf("load upload session: %w", err)
	}
	if err := s.authorizeUploadSession(ctx, principal, session); err != nil {
		return err
	}
	switch session.Status {
	case uploadStatusCompleted, uploadStatusAborted, uploadStatusExpired:
		return nil
	}
	if session.MultipartUploadID != "" {
		if err := s.uploads.Multipart.AbortMultipart(ctx, session.ObjectKey, session.MultipartUploadID); err != nil && !s.isIgnorableAbortError(ctx, session.ObjectKey, err) {
			return err
		}
	}
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Model(&models.UploadSession{}).Where("upload_sessions.id = ? AND upload_sessions.status IN ?", id, activeUploadStatuses()).
		Updates(map[string]any{
			"status": uploadStatusAborted, "error_code": "aborted", "error_message": "aborted by user",
			"multipart_upload_id": "", "updated_at": time.Now().UTC(),
		}).Error; err != nil {
		return err
	}
	return s.recordWorkspaceAudit(ctx, principal, "delete", "upload_session", session.ID, "aborted by user")
}

// ExpireUploadSessions is the maintenance pass: abort the multipart upload and
// mark the row expired so its quota reservation stops counting. It is
// cross-tenant, so the caller must use the maintenance connection.
func (s *Service) ExpireUploadSessions(ctx context.Context, now time.Time, limit int) (int, error) {
	if !s.uploadsEnabled() {
		return 0, nil
	}
	if limit <= 0 {
		limit = 100
	}
	var sessions []models.UploadSession
	if err := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "upload session expiry sweep").
		Where("status IN ? AND expires_at < ?", activeUploadStatuses(), now.UTC()).
		Order("expires_at").Limit(limit).Find(&sessions).Error; err != nil {
		return 0, fmt.Errorf("list expired upload sessions: %w", err)
	}
	expired := 0
	for _, session := range sessions {
		if session.MultipartUploadID != "" {
			if err := s.uploads.Multipart.AbortMultipart(ctx, session.ObjectKey, session.MultipartUploadID); err != nil && !s.isIgnorableAbortError(ctx, session.ObjectKey, err) {
				continue
			}
		}
		// A fresh query per row: reusing the list query would carry its WHERE
		// clause into the update and produce UPDATE ... FROM.
		result := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "upload session expiry sweep").
			Model(&models.UploadSession{}).
			Where("id = ? AND status IN ?", session.ID, activeUploadStatuses()).
			Updates(map[string]any{
				"status": uploadStatusExpired, "error_code": "expired", "error_message": "upload session expired",
				"multipart_upload_id": "", "updated_at": time.Now().UTC(),
			})
		if result.Error != nil {
			return expired, fmt.Errorf("expire upload session %s: %w", session.ID, result.Error)
		}
		expired += int(result.RowsAffected)
	}
	return expired, nil
}

// CollectKnowledgeBaseUploadsTx collects active multipart uploads belonging to
// a knowledge base inside the caller's delete transaction and returns a
// post-commit cleanup closure so external storage AbortMultipart HTTP calls
// never hold PostgreSQL locks or abort live uploads on transaction rollback.
func (s *Service) CollectKnowledgeBaseUploadsTx(ctx context.Context, tx *gorm.DB, tenantID, knowledgeBaseID string) (func(context.Context) error, error) {
	if !s.uploadsEnabled() {
		return nil, nil
	}
	var sessions []models.UploadSession
	if err := tenantdb.MustScoped(tx.WithContext(ctx), tenantID).
		Select("object_key", "multipart_upload_id").
		Where("knowledge_base_id = ? AND status IN ?", knowledgeBaseID, activeUploadStatuses()).
		Find(&sessions).Error; err != nil {
		return nil, fmt.Errorf("list active upload sessions: %w", err)
	}
	type abortTarget struct {
		objectKey string
		uploadID  string
	}
	targets := make([]abortTarget, 0, len(sessions))
	for _, session := range sessions {
		if session.MultipartUploadID == "" {
			continue
		}
		targets = append(targets, abortTarget{
			objectKey: session.ObjectKey,
			uploadID:  session.MultipartUploadID,
		})
	}
	if len(targets) == 0 {
		return nil, nil
	}
	return func(abortCtx context.Context) error {
		var failures []error
		for _, item := range targets {
			if err := s.uploads.Multipart.AbortMultipart(abortCtx, item.objectKey, item.uploadID); err != nil && !s.isIgnorableAbortError(abortCtx, item.objectKey, err) {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	}, nil
}

// AbortKnowledgeBaseUploadsTx aborts every active multipart upload belonging to
// a knowledge base. Callers holding a DB transaction should prefer
// CollectKnowledgeBaseUploadsTx and run the returned closure strictly after commit.
func (s *Service) AbortKnowledgeBaseUploadsTx(ctx context.Context, tx *gorm.DB, tenantID, knowledgeBaseID string) error {
	abortFn, err := s.CollectKnowledgeBaseUploadsTx(ctx, tx, tenantID, knowledgeBaseID)
	if err != nil || abortFn == nil {
		return err
	}
	return abortFn(ctx)
}

// UploadSessionStats reports active sessions and their reserved bytes across
// tenants. The worker publishes it as gauges; the caller must use the
// maintenance connection.
func (s *Service) UploadSessionStats(ctx context.Context) (int64, int64, error) {
	var row struct {
		Active   int64
		Reserved int64
	}
	err := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "upload session metrics").Model(&models.UploadSession{}).
		Select("COUNT(*) AS active, COALESCE(SUM(reserved_bytes), 0) AS reserved").
		Where("status IN ?", activeUploadStatuses()).Scan(&row).Error
	if err != nil {
		return 0, 0, fmt.Errorf("upload session stats: %w", err)
	}
	return row.Active, row.Reserved, nil
}

// PurgeUploadSessions deletes terminal sessions older than the cutoff. Active
// sessions are never touched; the caller must use the maintenance connection.
func (s *Service) PurgeUploadSessions(ctx context.Context, before time.Time, limit int) (int64, error) {
	if limit <= 0 {
		limit = 1000
	}
	terminalStatuses := []string{uploadStatusCompleted, uploadStatusAborted, uploadStatusExpired}
	var ids []string
	if err := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "upload session retention purge").
		Model(&models.UploadSession{}).
		Where("status IN ? AND updated_at < ?", terminalStatuses, before.UTC()).
		Order("updated_at ASC, id ASC").
		Limit(limit).
		Pluck("id", &ids).Error; err != nil {
		return 0, fmt.Errorf("list upload sessions to purge: %w", err)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	result := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "upload session retention purge").
		Where("id IN ? AND status IN ?", ids, terminalStatuses).
		Delete(&models.UploadSession{})
	if result.Error != nil {
		return 0, fmt.Errorf("purge upload sessions: %w", result.Error)
	}
	return result.RowsAffected, nil
}

func (s *Service) loadSessionByIdempotencyKey(ctx context.Context, tenantID, key string) (models.UploadSession, error) {
	var session models.UploadSession
	err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Where("idempotency_key = ?", key).First(&session).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return models.UploadSession{}, err
	}
	if err != nil {
		return models.UploadSession{}, fmt.Errorf("load upload session by idempotency key: %w", err)
	}
	return session, nil
}

func (s *Service) loadUploadSession(ctx context.Context, principal authz.Principal, id string) (models.UploadSession, error) {
	if !s.uploadsEnabled() {
		return models.UploadSession{}, fmt.Errorf("resumable uploads are not configured")
	}
	var session models.UploadSession
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", id).First(&session).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.UploadSession{}, apperror.ErrNotFound
		}
		return models.UploadSession{}, fmt.Errorf("load upload session: %w", err)
	}
	if err := s.authorizeUploadSession(ctx, principal, session); err != nil {
		return models.UploadSession{}, err
	}
	return session, nil
}

func (s *Service) authorizeUploadSession(ctx context.Context, principal authz.Principal, session models.UploadSession) error {
	if session.DocumentID != "" {
		var document models.Document
		err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
			Where("knowledge_base_id = ? AND id = ?", session.KnowledgeBaseID, session.DocumentID).
			First(&document).Error
		if err == nil {
			_, authErr := s.authorizedDocument(ctx, principal, document, "write")
			return authErr
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("load document for upload session: %w", err)
		}
	}
	_, err := s.authorizedFolder(ctx, principal, session.KnowledgeBaseID, session.FolderID, "write")
	return err
}

func (s *Service) loadActiveUploadSession(ctx context.Context, principal authz.Principal, id string) (models.UploadSession, error) {
	session, err := s.loadUploadSession(ctx, principal, id)
	if err != nil {
		return models.UploadSession{}, err
	}
	if !isActiveUploadStatus(session.Status) {
		return models.UploadSession{}, apperror.Invalidf("upload session is %s", session.Status)
	}
	if !session.ExpiresAt.After(time.Now().UTC()) {
		_ = s.expireSession(ctx, principal.TenantID, session)
		return models.UploadSession{}, apperror.Invalidf("upload session expired")
	}
	return session, nil
}

func (s *Service) expireSession(ctx context.Context, tenantID string, session models.UploadSession) error {
	if session.MultipartUploadID != "" {
		if err := s.uploads.Multipart.AbortMultipart(ctx, session.ObjectKey, session.MultipartUploadID); err != nil && !s.isIgnorableAbortError(ctx, session.ObjectKey, err) {
			return err
		}
	}
	return tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.UploadSession{}).
		Where("upload_sessions.id = ? AND upload_sessions.status IN ?", session.ID, activeUploadStatuses()).
		Updates(map[string]any{
			"status": uploadStatusExpired, "error_code": "expired", "error_message": "upload session expired",
			"multipart_upload_id": "", "updated_at": time.Now().UTC(),
		}).Error
}

func (s *Service) isIgnorableAbortError(ctx context.Context, objectKey string, err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, apperror.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"nosuchupload",
		"nosuchkey",
		"upload not found",
		"key not found",
		"object not found",
		"already completed",
		"already been completed",
		"upload does not exist",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	// If the multipart upload was already composed into the final object, abort
	// may fail on storage; treat it as already finished so quota isn't leaked.
	if s.objects != nil && objectKey != "" {
		if _, statErr := s.objects.Stat(ctx, objectKey); statErr == nil {
			return true
		}
	}
	return false
}

func (s *Service) sessionResult(ctx context.Context, principal authz.Principal, session models.UploadSession, withURLs bool) (UploadSessionResult, error) {
	uploaded := map[int]int64{}
	if s.uploadsEnabled() && session.MultipartUploadID != "" {
		parts, err := s.uploads.Multipart.ListParts(ctx, session.ObjectKey, session.MultipartUploadID)
		if err != nil && !errors.Is(err, apperror.ErrNotFound) {
			return UploadSessionResult{}, err
		}
		for _, part := range parts {
			uploaded[part.Number] = part.Size
		}
	}
	result := UploadSessionResult{Session: session}
	for number := 1; number <= session.PartCount; number++ {
		expected, err := sessionPartSize(session, number)
		if err != nil {
			return UploadSessionResult{}, err
		}
		part := UploadPart{Number: number, SizeBytes: expected, Uploaded: uploaded[number] == expected}
		if withURLs && !part.Uploaded && session.Transport == uploadTransportDirect && isActiveUploadStatus(session.Status) {
			url, err := s.uploads.Multipart.PresignPart(ctx, session.ObjectKey, session.MultipartUploadID, number, s.uploads.PresignTTL)
			if err != nil {
				return UploadSessionResult{}, err
			}
			part.URL = url
		}
		result.Parts = append(result.Parts, part)
	}
	return result, nil
}
