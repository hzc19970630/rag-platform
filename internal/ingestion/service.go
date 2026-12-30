package ingestion

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/contracts/formats"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantquota"
	"github.com/hzc19970630/rag-platform/internal/projectionintent"
	"gorm.io/gorm"
)

var filenamePattern = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

type Service struct {
	db            *gorm.DB
	authz         *authz.Service
	objects       ObjectStore
	publisher     TaskPublisher
	maxBytes      int64
	retention     time.Duration
	quota         Quota
	quotas        QuotaResolver
	embedder      Embedder
	embeddings    EmbeddingResolver
	index         EvidenceIndexWriter
	formats       formats.Registry
	uploads       UploadSupport
	uploadGate    *uploadGate
	projection    ProjectionInvalidator
	embeddingTPM  int64
	charsPerToken int
	metrics       metrics.Recorder
	tables        ColumnarTableReader
	tablePrefix   string
	tableSQL      TableAskSQLOptions
	pageRenderer  PageRenderer
	ocr           OCRTranscriber
	legalHold     LegalHoldGuard
	dlp           DLPProcessor
}

// LegalHoldMatch identifies the active hold blocking a deletion or purge.
type LegalHoldMatch struct {
	HoldID     string
	CaseNumber string
	ScopeType  string
	CreatedBy  string
}

// AutoExpireRule describes a tenant/KB age-based expiration policy.
type AutoExpireRule struct {
	TenantID                 string
	KnowledgeBaseID          string
	AutoExpireDays           int
	ExpiryAction             string
	ExcludedKnowledgeBaseIDs []string
}

// BlockedDeletionRecord describes one legal-hold-blocked deletion event to audit.
type BlockedDeletionRecord struct {
	ActorID      string
	Action       string
	ResourceType string
	ResourceID   string
	RequestID    string
	IPAddress    string
	UserAgent    string
	Match        LegalHoldMatch
	Source       string
}

// LegalHoldGuard enforces B32 legal holds and tenant/KB retention policies
// without coupling ingestion to the legalhold package.
type LegalHoldGuard interface {
	CheckDocumentHold(ctx context.Context, tenantID, knowledgeBaseID, documentID string, versionIDs []string) (*LegalHoldMatch, error)
	BatchHeldDocumentIDs(ctx context.Context, tenantID string, docs []models.Document) (map[string]LegalHoldMatch, error)
	RecordBlockedDeletion(ctx context.Context, tenantID, actorID, action, resourceType, resourceID, requestID, ipAddress, userAgent string, match LegalHoldMatch, source string)
	RecordBlockedDeletions(ctx context.Context, tenantID string, entries []BlockedDeletionRecord)
	ResolveRetention(ctx context.Context, tenantID, knowledgeBaseID string) (retentionDays int, expiryAction string, err error)
	ListAutoExpirePolicies(ctx context.Context) ([]AutoExpireRule, error)
}

// SetLegalHoldGuard wires B32 legal-hold enforcement and custom retention policies.
func (s *Service) SetLegalHoldGuard(guard LegalHoldGuard) {
	s.legalHold = guard
}

// SetDLPProcessor wires B8 PII/DLP enforcement onto manual chunk revisions and
// historical revision rollbacks so chunk editing cannot bypass ingest DLP.
func (s *Service) SetDLPProcessor(processor DLPProcessor) {
	s.dlp = processor
}

// ProjectionInvalidator hides derived content immediately after a document
// delete or ACL change. The projection service implements it; ingestion keeps
// the port narrow so it never imports the projection domain.
type ProjectionInvalidator interface {
	InvalidateDocument(ctx context.Context, tenantID, knowledgeBaseID, documentID, documentVersionID, reason string) error
	MarkDocumentStale(ctx context.Context, tenantID, knowledgeBaseID, documentID, documentVersionID, reason string) error
}

// QuotaResolver reads the tenant's current limits. The service keeps the
// deployment defaults for tests and for a composition root that has no
// per-tenant store.
type QuotaResolver interface {
	Limits(ctx context.Context, tenantID string) (tenantquota.Limits, error)
}

func (s *Service) SetQuotaResolver(resolver QuotaResolver) {
	s.quotas = resolver
}

func (s *Service) SetProjectionInvalidator(invalidator ProjectionInvalidator) {
	s.projection = invalidator
}

// SetTablehouse wires the columnar copy reader used by /tables/query. Nil
// leaves table queries returning not_ready.
func (s *Service) SetTablehouse(reader ColumnarTableReader) {
	s.tables = reader
}

// SetTablehousePrefix wires the object-storage prefix of the columnar copy so
// document purge can remove it. Empty disables prefix cleanup.
func (s *Service) SetTablehousePrefix(prefix string) {
	s.tablePrefix = strings.Trim(strings.TrimSpace(prefix), "/")
}

// SetMetrics wires the process metrics recorder for table queries and mode
// switches. A nil recorder simply disables those counters.
func (s *Service) SetMetrics(recorder metrics.Recorder) {
	s.metrics = recorder
}

// SetPageRenderer wires docreader single-page rendering for B7a visual review
// and single-page OCR retries.
func (s *Service) SetPageRenderer(renderer PageRenderer) {
	s.pageRenderer = renderer
}

// SetOCR wires the vision OCR transcriber used by single-page retry actions.
func (s *Service) SetOCR(transcriber OCRTranscriber) {
	s.ocr = transcriber
}

// SetIndexingBudget feeds the table index estimate endpoint. Zero TPM leaves
// the time estimate unavailable instead of guessing a provider quota.
func (s *Service) SetIndexingBudget(tpm int64, charsPerToken int) {
	if charsPerToken <= 0 {
		charsPerToken = 2
	}
	s.embeddingTPM = tpm
	s.charsPerToken = charsPerToken
}

// SetIndexWriter wires the Evidence Index write port. It is optional at
// construction because the API process only needs it for purge; the worker
// injects it before processing stages.
// SetFormatRegistry replaces the accepted-format set. A nil registry keeps the
// built-in static list, which is what tests and single-format deployments use.
func (s *Service) SetFormatRegistry(registry formats.Registry) {
	if registry != nil {
		s.formats = registry
	}
}

func (s *Service) SetIndexWriter(writer EvidenceIndexWriter) {
	s.index = writer
}

// SetEmbedder wires the default deployment embedder used by chunk edits and
// revision activation when a knowledge base has no dedicated resolver binding.
func (s *Service) SetEmbedder(embedder Embedder) {
	s.embedder = embedder
}

// SetEmbeddingResolver wires per-knowledge-base embedding space resolution for
// incremental chunk re-embedding.
func (s *Service) SetEmbeddingResolver(resolver EmbeddingResolver) {
	s.embeddings = resolver
}

func (s *Service) embeddingFor(ctx context.Context, tenantID, knowledgeBaseID string) (embedding.Binding, Embedder, error) {
	return resolveEmbeddingBinding(ctx, s.embeddings, s.embedder, tenantID, knowledgeBaseID)
}

// Quota is the tenant-level ceiling for durable content. Zero disables a limit.
type Quota struct {
	MaxDocuments    int64
	MaxStorageBytes int64
}

// StoredObject describes bytes that already exist in object storage, as with a
// completed resumable upload. When set, storeVersion skips the object write and
// registration becomes the only side effect.
type StoredObject struct {
	Key         string
	SizeBytes   int64
	ContentHash string
}

type UploadInput struct {
	KnowledgeBaseID string
	DocumentID      string
	FolderID        string
	TagIDs          []string
	TagNames        []string
	Filename        string
	MimeType        string
	Content         []byte
	// StoredObject switches the write path to "object already stored".
	StoredObject *StoredObject
	// VersionID lets a resumable session keep the id embedded in its object key.
	VersionID string
	// PipelineID lets a resumable session persist its result ids before insert.
	PipelineID string
	// CreateDocument creates the document row instead of requiring it to exist.
	CreateDocument bool
	// SourceACLEnforced marks the newly created document fail-closed under D4
	// per-item connector ACLs from the moment the row is inserted.
	SourceACLEnforced bool
	// RegisterStart runs inside the registration transaction before the quota
	// re-check. A resumable upload uses it to settle the session reservation.
	RegisterStart  func(tx *gorm.DB) error
	IdempotencyKey string
	RequestID      string
	TraceID        string
	ActorID        string
}

type UploadResult struct {
	Document models.Document        `json:"document"`
	Version  models.DocumentVersion `json:"version"`
	Pipeline models.PipelineRun     `json:"pipeline"`
	Stages   []models.StageRun      `json:"stages"`
}

// ExternalUploadInput is the connector-facing form of an upload. The caller is
// a background sync run, so there is no interactive principal; the connector's
// knowledge-base binding and tenant are rechecked here and in the datasource
// service, while the resulting document follows the exact same version,
// pipeline and outbox path as a user upload.
type ExternalUploadInput struct {
	TenantID          string
	KnowledgeBaseID   string
	DocumentID        string
	FolderID          string
	TagNames          []string
	Filename          string
	MimeType          string
	Content           []byte
	SourceACLEnforced bool
	IdempotencyKey    string
	RequestID         string
	TraceID           string
	ActorID           string
}

type DocumentView struct {
	Document models.Document        `json:"document"`
	Version  models.DocumentVersion `json:"version"`
	Pipeline models.PipelineRun     `json:"pipeline"`
	Stages   []models.StageRun      `json:"stages"`
	Tags     []TagRef               `json:"tags,omitempty"`
}

// ServiceOptions bundles required and optional dependencies for constructing a
// fully wired ingestion Service without chaining post-construction setters.
type ServiceOptions struct {
	DB                *gorm.DB
	Authz             *authz.Service
	Objects           ObjectStore
	Publisher         TaskPublisher
	MaxBytes          int64
	RetentionDays     int
	Quota             Quota
	QuotaResolver     QuotaResolver
	Embedder          Embedder
	EmbeddingResolver EmbeddingResolver
	IndexWriter       EvidenceIndexWriter
	Formats           formats.Registry
	Uploads           *UploadSupport
	Projection        ProjectionInvalidator
	EmbeddingTPM      int64
	CharsPerToken     int
	Metrics           metrics.Recorder
	Tablehouse        ColumnarTableReader
	TablehousePrefix  string
	TableAskSQL       *TableAskSQLOptions
	PageRenderer      PageRenderer
	OCR               OCRTranscriber
}

func NewService(db *gorm.DB, authorizer *authz.Service, objects ObjectStore, publisher TaskPublisher, maxBytes int64, retentionDays int, quota Quota) *Service {
	if retentionDays <= 0 {
		retentionDays = 30
	}
	return &Service{db: db, authz: authorizer, objects: objects, publisher: publisher, maxBytes: maxBytes, retention: time.Duration(retentionDays) * 24 * time.Hour, quota: quota, formats: formats.Default()}
}

// NewServiceWithOptions constructs a Service and applies all configured
// optional collaborators in a single call.
func NewServiceWithOptions(opts ServiceOptions) *Service {
	svc := NewService(opts.DB, opts.Authz, opts.Objects, opts.Publisher, opts.MaxBytes, opts.RetentionDays, opts.Quota)
	svc.SetQuotaResolver(opts.QuotaResolver)
	svc.SetEmbedder(opts.Embedder)
	svc.SetEmbeddingResolver(opts.EmbeddingResolver)
	svc.SetIndexWriter(opts.IndexWriter)
	svc.SetFormatRegistry(opts.Formats)
	svc.SetProjectionInvalidator(opts.Projection)
	svc.SetIndexingBudget(opts.EmbeddingTPM, opts.CharsPerToken)
	svc.SetMetrics(opts.Metrics)
	svc.SetTablehouse(opts.Tablehouse)
	if opts.TablehousePrefix != "" {
		svc.SetTablehousePrefix(opts.TablehousePrefix)
	}
	svc.SetPageRenderer(opts.PageRenderer)
	svc.SetOCR(opts.OCR)
	if opts.TableAskSQL != nil {
		svc.SetTableAskSQLOptions(*opts.TableAskSQL)
	}
	if opts.Uploads != nil {
		svc.SetUploadSupport(*opts.Uploads)
	}
	return svc
}

// checkQuota reads tenant usage. Deleted documents do not count: their space is
// either purgeable or still inside the retention window. The early caller is a
// fast-fail; the upload transaction calls it again under lock as the
// authoritative check.
func (s *Service) checkQuota(ctx context.Context, db *gorm.DB, tenantID string, additionalBytes int64) error {
	limits := s.quota
	if s.quotas != nil {
		resolved, err := s.quotas.Limits(ctx, tenantID)
		if err != nil {
			return fmt.Errorf("resolve tenant quota: %w", err)
		}
		limits = Quota{MaxDocuments: resolved.MaxDocuments, MaxStorageBytes: resolved.MaxStorageBytes}
	}
	if limits.MaxDocuments <= 0 && limits.MaxStorageBytes <= 0 {
		return nil
	}
	var stats struct {
		Documents int64
		Bytes     int64
	}
	query := `SELECT
	    (SELECT COUNT(*) FROM documents d WHERE d.tenant_id = ? AND d.deleted_at IS NULL) AS documents,
	    (SELECT COALESCE(SUM(v.size_bytes), 0) FROM document_versions v JOIN documents d ON d.id = v.document_id WHERE d.tenant_id = ? AND d.deleted_at IS NULL) AS bytes`
	if err := tenantdb.InTx(ctx, db, tenantID, func(tx *gorm.DB) error {
		return tx.Raw(query, tenantID, tenantID).Scan(&stats).Error
	}); err != nil {
		return fmt.Errorf("check tenant quota: %w", err)
	}
	if limits.MaxDocuments > 0 && stats.Documents >= limits.MaxDocuments {
		return fmt.Errorf("%w: the tenant document limit of %d has been reached", apperror.ErrQuotaExceeded, limits.MaxDocuments)
	}
	if limits.MaxStorageBytes > 0 && stats.Bytes+additionalBytes > limits.MaxStorageBytes {
		return fmt.Errorf("%w: the tenant storage limit has been reached", apperror.ErrQuotaExceeded)
	}
	return nil
}

// lockTenantQuota serializes quota checks for one tenant. PostgreSQL advisory
// locks are transaction-scoped; SQLite already serializes writers, so its
// development/test dialect needs no extra lock.
func lockTenantQuota(tx *gorm.DB, tenantID string) error {
	if tx.Dialector.Name() != "postgres" {
		return nil
	}
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", tenantID).Error; err != nil {
		return fmt.Errorf("lock tenant quota: %w", err)
	}
	return nil
}

func (s *Service) Upload(ctx context.Context, principal authz.Principal, input UploadInput) (UploadResult, error) {
	if err := s.validateUpload(input); err != nil {
		return UploadResult{}, err
	}
	if strings.TrimSpace(input.IdempotencyKey) == "" {
		input.IdempotencyKey = "upload:" + principal.TenantID + ":" + input.KnowledgeBaseID + ":" + contentHash(input.Content)
	}
	knowledgeBase, err := s.authorizedKnowledgeBase(ctx, principal, input.KnowledgeBaseID, "read")
	if err != nil {
		return UploadResult{}, err
	}
	folderID := strings.TrimSpace(input.FolderID)
	documentID := strings.TrimSpace(input.DocumentID)
	if folderID != "" {
		if _, err := s.loadFolder(ctx, principal.TenantID, input.KnowledgeBaseID, folderID); err != nil {
			return UploadResult{}, err
		}
		if _, err := s.authorizedFolder(ctx, principal, input.KnowledgeBaseID, folderID, "write"); err != nil {
			return UploadResult{}, err
		}
	}
	if documentID != "" {
		var existing models.Document
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
			Where("knowledge_base_id = ? AND id = ?", input.KnowledgeBaseID, documentID).First(&existing).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return UploadResult{}, apperror.ErrNotFound
			}
			return UploadResult{}, fmt.Errorf("load document: %w", err)
		}
		if _, err := s.authorizedDocument(ctx, principal, existing, "write"); err != nil {
			return UploadResult{}, err
		}
	} else if folderID == "" {
		if _, err := s.authorizedFolder(ctx, principal, input.KnowledgeBaseID, "", "write"); err != nil {
			return UploadResult{}, err
		}
	}
	if len(input.TagIDs) > 0 || len(input.TagNames) > 0 {
		tagIDs, tagNames, err := s.validateRequestedTags(ctx, principal.TenantID, input.KnowledgeBaseID, input.TagIDs, input.TagNames)
		if err != nil {
			return UploadResult{}, err
		}
		input.TagIDs = tagIDs
		input.TagNames = tagNames
	}
	return s.storeVersion(ctx, principal, knowledgeBase, input, false, false)
}

func (s *Service) IngestExternal(ctx context.Context, input ExternalUploadInput) (UploadResult, error) {
	if strings.TrimSpace(input.TenantID) == "" || strings.TrimSpace(input.KnowledgeBaseID) == "" || strings.TrimSpace(input.DocumentID) == "" || strings.TrimSpace(input.ActorID) == "" {
		return UploadResult{}, apperror.Invalidf("connector tenant, knowledge base, document and actor are required")
	}
	tagNames, err := normalizeTagNames(input.TagNames)
	if err != nil {
		return UploadResult{}, err
	}
	upload := UploadInput{
		KnowledgeBaseID: input.KnowledgeBaseID, DocumentID: input.DocumentID, FolderID: input.FolderID, TagNames: tagNames, Filename: input.Filename,
		MimeType: input.MimeType, Content: input.Content, SourceACLEnforced: input.SourceACLEnforced, IdempotencyKey: input.IdempotencyKey,
		RequestID: input.RequestID, TraceID: input.TraceID, ActorID: input.ActorID,
	}
	if err := s.validateUpload(upload); err != nil {
		return UploadResult{}, err
	}
	if strings.TrimSpace(upload.IdempotencyKey) == "" {
		upload.IdempotencyKey = "connector:" + input.ActorID + ":" + contentHash(input.Content)
	}
	var knowledgeBase models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), input.TenantID).Where("id = ?", input.KnowledgeBaseID).First(&knowledgeBase).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return UploadResult{}, apperror.ErrNotFound
		}
		return UploadResult{}, fmt.Errorf("load connector knowledge base: %w", err)
	}
	principal := authz.Principal{SubjectID: input.ActorID, TenantID: input.TenantID, CredentialType: "connector"}
	return s.storeVersion(ctx, principal, knowledgeBase, upload, true, true)
}

func (s *Service) validateUpload(input UploadInput) error {
	if len(input.Content) == 0 {
		return apperror.Invalidf("file is required")
	}
	if s.maxBytes > 0 && int64(len(input.Content)) > s.maxBytes {
		return apperror.Invalidf("file exceeds maximum size")
	}
	if strings.TrimSpace(input.Filename) == "" {
		return apperror.Invalidf("filename is required")
	}
	if _, ok := s.supportedMime(input.Filename, input.MimeType); !ok {
		return apperror.Invalidf("unsupported mime type")
	}
	return nil
}

// storeVersion is the single write path for user uploads and connector syncs.
// Keeping one implementation is what guarantees a connector cannot skip
// document versioning, the ingestion pipeline, quota, or the outbox.
// createMissing lets a connector supply a deterministic document ID before the
// row exists; interactive uploads keep the stricter "document must exist"
// behavior when a caller names an ID.
func (s *Service) storeVersion(ctx context.Context, principal authz.Principal, knowledgeBase models.KnowledgeBase, input UploadInput, restoreDeleted, createMissing bool) (UploadResult, error) {
	mimeType, _ := s.supportedMime(input.Filename, input.MimeType)
	if strings.TrimSpace(input.RequestID) == "" {
		input.RequestID = input.IdempotencyKey
	}
	if strings.TrimSpace(input.TraceID) == "" {
		input.TraceID = input.RequestID
	}

	var existing models.PipelineRun
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("idempotency_key = ?", input.IdempotencyKey).First(&existing).Error; err == nil {
		if restoreDeleted {
			if err := s.clearTombstone(ctx, principal.TenantID, existing.DocumentID); err != nil {
				return UploadResult{}, err
			}
			if _, err := s.restartDeletionCancelledPipeline(ctx, principal, existing.ID); err != nil {
				return UploadResult{}, err
			}
		}
		return s.loadResult(ctx, principal.TenantID, existing.DocumentID, existing.DocumentVersionID, existing.ID)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return UploadResult{}, fmt.Errorf("check upload idempotency: %w", err)
	}
	sizeBytes := int64(len(input.Content))
	hash := contentHash(input.Content)
	if input.StoredObject != nil {
		sizeBytes = input.StoredObject.SizeBytes
		hash = input.StoredObject.ContentHash
	} else if err := s.checkQuota(ctx, s.db, principal.TenantID, sizeBytes); err != nil {
		// A resumable upload already holds a quota reservation; its settlement
		// check runs inside the registration transaction instead.
		return UploadResult{}, err
	}

	documentID := input.DocumentID
	var document models.Document
	isNewDocument := documentID == "" || input.CreateDocument
	if input.CreateDocument {
		document = models.Document{
			ID: documentID, TenantID: principal.TenantID, KnowledgeBaseID: input.KnowledgeBaseID,
			OwnerID: principal.SubjectID, Filename: input.Filename, MimeType: mimeType, Status: StatusReceived, FolderID: input.FolderID,
			SourceACLEnforced: input.SourceACLEnforced,
		}
	}
	if !isNewDocument {
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("knowledge_base_id = ? AND id = ?", input.KnowledgeBaseID, documentID).First(&document).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) && createMissing {
				document = models.Document{
					ID: documentID, TenantID: principal.TenantID, KnowledgeBaseID: input.KnowledgeBaseID,
					OwnerID: principal.SubjectID, Filename: input.Filename, MimeType: mimeType, Status: StatusReceived, FolderID: input.FolderID,
					SourceACLEnforced: input.SourceACLEnforced,
				}
				isNewDocument = true
			} else if errors.Is(err, gorm.ErrRecordNotFound) {
				return UploadResult{}, apperror.ErrNotFound
			} else {
				return UploadResult{}, fmt.Errorf("load document: %w", err)
			}
		}
	}
	if !isNewDocument {
		if restoreDeleted && document.DeletedAt != nil {
			if err := s.clearTombstone(ctx, principal.TenantID, document.ID); err != nil {
				return UploadResult{}, err
			}
			document.DeletedAt = nil
			document.DeletedBy = ""
			document.PurgeAfter = nil
			document.Status = StatusStored
		}
		var duplicate models.DocumentVersion
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("document_id = ? AND content_hash = ?", documentID, hash).First(&duplicate).Error; err == nil {
			var pipeline models.PipelineRun
			if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("document_version_id = ?", duplicate.ID).Order("created_at DESC").First(&pipeline).Error; err != nil {
				return UploadResult{}, fmt.Errorf("load duplicate pipeline: %w", err)
			}
			if restoreDeleted {
				if _, err := s.restartDeletionCancelledPipeline(ctx, principal, pipeline.ID); err != nil {
					return UploadResult{}, err
				}
			}
			if input.StoredObject != nil {
				// The identical content already exists; the composed object is
				// redundant, so drop it instead of leaving an orphan.
				_ = s.objects.Delete(ctx, input.StoredObject.Key)
			}
			if len(input.TagIDs) > 0 || len(input.TagNames) > 0 {
				if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
					return attachDocumentTagsTx(tx, principal.TenantID, input.KnowledgeBaseID, duplicate.DocumentID, input.TagIDs, input.TagNames)
				}); err != nil {
					return UploadResult{}, err
				}
			}
			return s.loadResult(ctx, principal.TenantID, duplicate.DocumentID, duplicate.ID, pipeline.ID)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return UploadResult{}, fmt.Errorf("check document duplicate: %w", err)
		}
	} else if documentID == "" {
		var err error
		documentID, err = newID("doc")
		if err != nil {
			return UploadResult{}, err
		}
		document = models.Document{
			ID: documentID, TenantID: principal.TenantID, KnowledgeBaseID: input.KnowledgeBaseID,
			OwnerID: principal.SubjectID, Filename: input.Filename, MimeType: mimeType, Status: StatusReceived,
			FolderID: input.FolderID, SourceACLEnforced: input.SourceACLEnforced,
		}
	}

	versionID := input.VersionID
	if versionID == "" {
		var err error
		if versionID, err = newID("ver"); err != nil {
			return UploadResult{}, err
		}
	}
	pipelineID := input.PipelineID
	if pipelineID == "" {
		var err error
		if pipelineID, err = newID("pipe"); err != nil {
			return UploadResult{}, err
		}
	}
	stageKey := pipelineID + ":" + StageParse
	objectKey := ""
	if input.StoredObject != nil {
		objectKey = input.StoredObject.Key
	} else {
		objectKey = objectKeyFor(principal.TenantID, input.KnowledgeBaseID, documentID, versionID, input.Filename)
		if err := s.objects.Put(ctx, objectKey, input.Content, mimeType); err != nil {
			return UploadResult{}, err
		}
	}
	cleanupObject := input.StoredObject == nil
	defer func() {
		if cleanupObject {
			_ = s.objects.Delete(context.Background(), objectKey)
		}
	}()

	version := models.DocumentVersion{ID: versionID, DocumentID: documentID, TenantID: principal.TenantID, KnowledgeBaseID: input.KnowledgeBaseID, Version: 1, ContentHash: hash, SizeBytes: sizeBytes, SourceObjectKey: objectKey, Status: StatusStored, ACLVersion: knowledgeBase.ACLVersion}
	pipeline := models.PipelineRun{ID: pipelineID, PipelineType: PipelineTypeEvidence, TenantID: principal.TenantID, KnowledgeBaseID: input.KnowledgeBaseID, DocumentID: documentID, DocumentVersionID: versionID, RequestID: input.RequestID, TraceID: input.TraceID, IdempotencyKey: input.IdempotencyKey, Status: StatusStored}
	stage := models.StageRun{PipelineRunID: pipelineID, Stage: StageParse, Status: StagePending, IdempotencyKey: stageKey}
	err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		// The pre-transaction check can race with another upload. Re-check under
		// a tenant-scoped lock so the count and the insert are one serial unit.
		if err := lockTenantQuota(tx, principal.TenantID); err != nil {
			return err
		}
		if input.RegisterStart != nil {
			if err := input.RegisterStart(tx); err != nil {
				return err
			}
		}
		if err := s.checkQuota(ctx, tx, principal.TenantID, sizeBytes); err != nil {
			return err
		}
		if !isNewDocument || (createMissing && documentID != "") {
			var lockedDoc models.Document
			loadErr := tenantdb.MustScoped(tx, principal.TenantID).
				Where("knowledge_base_id = ? AND id = ?", input.KnowledgeBaseID, documentID).
				First(&lockedDoc).Error
			switch {
			case loadErr == nil:
				if !restoreDeleted && lockedDoc.DeletedAt != nil {
					return apperror.ErrNotFound
				}
				document = lockedDoc
				isNewDocument = false
			case errors.Is(loadErr, gorm.ErrRecordNotFound) && isNewDocument:
				// Document still does not exist under lock; create it below.
			case errors.Is(loadErr, gorm.ErrRecordNotFound):
				return apperror.ErrNotFound
			default:
				return fmt.Errorf("reload document: %w", loadErr)
			}
		}
		if isNewDocument {
			if err := tx.Create(&document).Error; err != nil {
				return err
			}
		} else {
			var currentVersion models.DocumentVersion
			if document.LatestVersionID != "" && tenantdb.MustScoped(tx, principal.TenantID).First(&currentVersion, "id = ?", document.LatestVersionID).Error == nil {
				if err := tx.Model(&currentVersion).Updates(map[string]any{"status": StatusCancelled, "error_code": "superseded", "error_message": "superseded by a newer document version"}).Error; err != nil {
					return err
				}
				if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Chunk{}).Where("document_version_id = ?", currentVersion.ID).Update("status", StatusStale).Error; err != nil {
					return err
				}
				if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.EvidencePackage{}).Where("document_version_id = ?", currentVersion.ID).Update("status", StatusStale).Error; err != nil {
					return err
				}
			}
			now := time.Now()
			updates := map[string]any{"filename": input.Filename, "mime_type": mimeType, "status": StatusStored, "latest_version_id": versionID, "updated_at": now}
			if input.FolderID != "" {
				updates["folder_id"] = input.FolderID
			}
			if input.SourceACLEnforced && !document.SourceACLEnforced {
				updates["source_acl_enforced"] = true
				document.SourceACLEnforced = true
			}
			if restoreDeleted && document.DeletedAt != nil {
				updates["deleted_at"] = nil
				updates["deleted_by"] = ""
				updates["purge_after"] = nil
				updates["restored_at"] = &now
			}
			if err := tx.Model(&document).Where("tenant_id = ?", principal.TenantID).Updates(updates).Error; err != nil {
				return err
			}
		}
		var count int64
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.DocumentVersion{}).Where("document_id = ?", documentID).Count(&count).Error; err != nil {
			return err
		}
		version.Version = int(count) + 1
		if err := tx.Create(&version).Error; err != nil {
			return err
		}
		if err := tx.Model(&document).Where("tenant_id = ?", principal.TenantID).Updates(map[string]any{"status": StatusStored, "latest_version_id": versionID, "updated_at": time.Now()}).Error; err != nil {
			return err
		}
		if err := attachDocumentTagsTx(tx, principal.TenantID, input.KnowledgeBaseID, documentID, input.TagIDs, input.TagNames); err != nil {
			return err
		}
		changeKind := projectionintent.KindUpdate
		if isNewDocument {
			changeKind = projectionintent.KindAdd
		}
		if _, err := projectionintent.RecordTx(tx, projectionintent.Input{
			TenantID: principal.TenantID, KnowledgeBaseID: input.KnowledgeBaseID, Kind: changeKind,
			DocumentID: documentID, DocumentVersionID: versionID, ContentHash: hash,
		}); err != nil {
			return err
		}
		if err := tx.Create(&pipeline).Error; err != nil {
			return err
		}
		if err := tx.Create(&stage).Error; err != nil {
			return err
		}
		task := s.taskFor(principal, document, version, pipeline, stage, StageParse)
		task.TraceParent = observability.InjectTraceParent(ctx)
		payload, err := json.Marshal(task)
		if err != nil {
			return fmt.Errorf("marshal parse task: %w", err)
		}
		return tx.Create(&models.OutboxEvent{TenantID: principal.TenantID, AggregateType: "document_version", AggregateID: versionID, EventType: "document.parse", IdempotencyKey: stageKey, Payload: string(payload)}).Error
	})
	if err != nil {
		return UploadResult{}, fmt.Errorf("create ingestion transaction: %w", err)
	}
	cleanupObject = false
	return s.loadResult(ctx, principal.TenantID, documentID, versionID, pipelineID)
}

// clearTombstone reactivates a document when the same connector item appears
// again. The remote source is authoritative for its own items, so a reappearing
// item restores the existing document instead of creating a duplicate. A
// current version whose evidence survived the delete comes back searchable; one
// without evidence comes back STORED and must be processed again.
func (s *Service) clearTombstone(ctx context.Context, tenantID, documentID string) error {
	var document models.Document
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Where("id = ?", documentID).First(&document).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return fmt.Errorf("load document for restore: %w", err)
	}
	if document.DeletedAt == nil {
		return nil
	}
	status := StatusStored
	if document.LatestVersionID != "" {
		var version models.DocumentVersion
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&version, "id = ?", document.LatestVersionID).Error; err == nil {
			ready, readyErr := s.versionReady(ctx, tenantID, version)
			if readyErr != nil {
				return readyErr
			}
			if ready {
				status = StatusEvidenceReady
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("load document version for restore: %w", err)
		}
	}
	now := time.Now()
	return tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.Document{}).
		Where("id = ? AND deleted_at IS NOT NULL", documentID).
		Updates(map[string]any{"status": status, "deleted_at": nil, "deleted_by": "", "purge_after": nil, "restored_at": &now, "updated_at": now}).Error
}

func (s *Service) Get(ctx context.Context, principal authz.Principal, documentID string) (DocumentView, error) {
	var document models.Document
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ? AND deleted_at IS NULL", documentID).First(&document).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return DocumentView{}, apperror.ErrNotFound
		}
		return DocumentView{}, fmt.Errorf("load document: %w", err)
	}
	if _, err := s.authorizedDocument(ctx, principal, document, "read"); err != nil {
		return DocumentView{}, err
	}
	var docTags []TagRef
	if s.db.Migrator().HasTable(&models.Tag{}) && s.db.Migrator().HasTable(&models.DocumentTag{}) {
		tagMap, err := s.documentTags(ctx, principal.TenantID, document.KnowledgeBaseID, []models.Document{document})
		if err != nil {
			return DocumentView{}, err
		}
		docTags = tagMap[document.ID]
	}
	if document.LatestVersionID == "" {
		return DocumentView{Document: document, Tags: docTags}, nil
	}
	var version models.DocumentVersion
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).First(&version, "id = ?", document.LatestVersionID).Error; err != nil {
		return DocumentView{}, fmt.Errorf("load document version: %w", err)
	}
	var pipeline models.PipelineRun
	var stages []models.StageRun
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("document_version_id = ?", version.ID).Order("created_at DESC").First(&pipeline).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return DocumentView{}, fmt.Errorf("load pipeline: %w", err)
		}
	} else {
		if err := s.db.WithContext(ctx).Where("pipeline_run_id = ?", pipeline.ID).Order("id").Find(&stages).Error; err != nil {
			return DocumentView{}, fmt.Errorf("load stages: %w", err)
		}
	}
	return DocumentView{Document: document, Version: version, Pipeline: pipeline, Stages: stages, Tags: docTags}, nil
}

func (s *Service) authorizedKnowledgeBase(ctx context.Context, principal authz.Principal, id, action string) (models.KnowledgeBase, error) {
	return s.authorizedTarget(ctx, principal, authz.ResourceTarget{KnowledgeBaseID: id}, action)
}

func (s *Service) authorizedFolder(ctx context.Context, principal authz.Principal, knowledgeBaseID, folderID, action string) (models.KnowledgeBase, error) {
	return s.authorizedTarget(ctx, principal, authz.ResourceTarget{
		KnowledgeBaseID: knowledgeBaseID,
		FolderID:        folderID,
		FolderScoped:    true,
	}, action)
}

// authorizedDocument enforces D4 fail-closed per-document source ACLs across
// both read and mutation actions. Non-tenant-admins lacking a source-ACL grant
// on a source_acl_enforced document are denied even if they hold KB/folder
// editor or delete permissions; mutations additionally require authorizedFolder.
func (s *Service) authorizedDocument(ctx context.Context, principal authz.Principal, document models.Document, action string) (models.KnowledgeBase, error) {
	if document.SourceACLEnforced {
		scope, err := s.authz.BuildScope(ctx, principal, authz.QueryTarget{KnowledgeBaseID: document.KnowledgeBaseID})
		if err != nil {
			return models.KnowledgeBase{}, err
		}
		if scope.BypassSourceACL {
			// Tenant owners/admins bypass source ACLs, but still pass through
			// authorizedFolder so API-key capabilities (including
			// knowledge_base:read) remain enforced on every action.
			return s.authorizedFolder(ctx, principal, document.KnowledgeBaseID, document.FolderID, action)
		}
		if document.DeletedAt != nil {
			// authz.CanRead intentionally filters deleted_at IS NULL, so verify
			// the caller's explicit document_source_acls grant directly for
			// soft-deleted lifecycle actions (Restore/Purge) before falling
			// through to authorizedFolder.
			granted, err := s.hasDirectSourceACLGrant(ctx, scope, document)
			if err != nil {
				return models.KnowledgeBase{}, err
			}
			if !granted {
				return models.KnowledgeBase{}, apperror.ErrForbidden
			}
		} else {
			checkScope := scope
			if !checkScope.SourceACLRestrictedKBs[document.KnowledgeBaseID] {
				restricted := make(map[string]bool, len(scope.SourceACLRestrictedKBs)+1)
				for k, v := range scope.SourceACLRestrictedKBs {
					restricted[k] = v
				}
				restricted[document.KnowledgeBaseID] = true
				checkScope.SourceACLRestrictedKBs = restricted
			}
			allowed, err := s.authz.CanRead(ctx, checkScope, authz.ResourceRef{
				TenantID:        principal.TenantID,
				KnowledgeBaseID: document.KnowledgeBaseID,
				FolderID:        document.FolderID,
				ResourceID:      document.ID,
				ResourceType:    "document",
			})
			if err != nil {
				return models.KnowledgeBase{}, err
			}
			if !allowed {
				return models.KnowledgeBase{}, apperror.ErrForbidden
			}
		}
		if action == "read" {
			var knowledgeBase models.KnowledgeBase
			if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", document.KnowledgeBaseID).First(&knowledgeBase).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return models.KnowledgeBase{}, apperror.ErrNotFound
				}
				return models.KnowledgeBase{}, fmt.Errorf("load knowledge base: %w", err)
			}
			return knowledgeBase, nil
		}
	}
	return s.authorizedFolder(ctx, principal, document.KnowledgeBaseID, document.FolderID, action)
}

func (s *Service) hasDirectSourceACLGrant(ctx context.Context, scope authz.AuthorizationScope, document models.Document) (bool, error) {
	if !s.db.Migrator().HasTable(&models.DocumentSourceACL{}) {
		return false, nil
	}
	clauses := []string{"(principal_type = ? AND principal_id = ?)"}
	args := []any{models.FolderACLPrincipalUser, scope.SubjectID}
	if len(scope.EffectiveDepartmentIDs) > 0 {
		clauses = append(clauses, "(principal_type = ? AND principal_id IN ?)")
		args = append(args, models.FolderACLPrincipalDepartment, scope.EffectiveDepartmentIDs)
	}
	if len(scope.EffectiveGroupIDs) > 0 {
		clauses = append(clauses, "(principal_type = ? AND principal_id IN ?)")
		args = append(args, models.FolderACLPrincipalGroup, scope.EffectiveGroupIDs)
	}
	var count int64
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), scope.TenantID).
		Model(&models.DocumentSourceACL{}).
		Where("knowledge_base_id = ? AND document_id = ?", document.KnowledgeBaseID, document.ID).
		Where(strings.Join(clauses, " OR "), args...).
		Count(&count).Error; err != nil {
		return false, fmt.Errorf("check source acl grant: %w", err)
	}
	return count > 0, nil
}

func (s *Service) authorizedTarget(ctx context.Context, principal authz.Principal, target authz.ResourceTarget, action string) (models.KnowledgeBase, error) {
	if _, err := s.authz.BuildScope(ctx, principal, authz.QueryTarget{KnowledgeBaseID: target.KnowledgeBaseID}); err != nil {
		return models.KnowledgeBase{}, err
	}
	allowed, err := s.authz.AuthorizeResource(ctx, principal, target, action)
	if err != nil {
		return models.KnowledgeBase{}, err
	}
	if !allowed {
		return models.KnowledgeBase{}, apperror.ErrForbidden
	}
	var knowledgeBase models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", target.KnowledgeBaseID).First(&knowledgeBase).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.KnowledgeBase{}, apperror.ErrNotFound
		}
		return models.KnowledgeBase{}, fmt.Errorf("load knowledge base: %w", err)
	}
	return knowledgeBase, nil
}

func (s *Service) authorizedKnowledgeBaseScope(ctx context.Context, principal authz.Principal, id, action string) (authz.AuthorizationScope, models.KnowledgeBase, error) {
	scope, err := s.authz.BuildScope(ctx, principal, authz.QueryTarget{KnowledgeBaseID: id})
	if err != nil {
		return authz.AuthorizationScope{}, models.KnowledgeBase{}, err
	}
	allowed, err := s.authz.AuthorizeResource(ctx, principal, authz.ResourceTarget{KnowledgeBaseID: id}, action)
	if err != nil {
		return authz.AuthorizationScope{}, models.KnowledgeBase{}, err
	}
	if !allowed {
		return authz.AuthorizationScope{}, models.KnowledgeBase{}, apperror.ErrForbidden
	}
	var knowledgeBase models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", id).First(&knowledgeBase).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return authz.AuthorizationScope{}, models.KnowledgeBase{}, apperror.ErrNotFound
		}
		return authz.AuthorizationScope{}, models.KnowledgeBase{}, fmt.Errorf("load knowledge base: %w", err)
	}
	return scope, knowledgeBase, nil
}

func (s *Service) bumpAuthorization(ctx context.Context, tenantID string) error {
	if s.authz == nil {
		return nil
	}
	return s.authz.BumpRevision(ctx, tenantID)
}

func (s *Service) taskFor(principal authz.Principal, document models.Document, version models.DocumentVersion, pipeline models.PipelineRun, stage models.StageRun, stageName string) Task {
	return Task{Envelope: Envelope{SchemaVersion: SchemaTask, TenantID: principal.TenantID, KnowledgeBaseID: version.KnowledgeBaseID, DocumentID: version.DocumentID, DocumentVersionID: version.ID, PipelineRunID: pipeline.ID, StageRunID: fmt.Sprint(stage.ID), TraceID: pipeline.TraceID, RequestID: pipeline.RequestID, ActorID: principal.SubjectID, IdempotencyKey: stage.IdempotencyKey, ContentHash: version.ContentHash, CreatedAt: time.Now().UTC()}, TaskType: TypeTask, Stage: stageName, ObjectKey: version.SourceObjectKey, PackageID: stableID("pkg", version.ID)}
}

func (s *Service) loadResult(ctx context.Context, tenantID, documentID, versionID, pipelineID string) (UploadResult, error) {
	var document models.Document
	var version models.DocumentVersion
	var pipeline models.PipelineRun
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&document, "id = ?", documentID).Error; err != nil {
		return UploadResult{}, err
	}
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&version, "id = ?", versionID).Error; err != nil {
		return UploadResult{}, err
	}
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&pipeline, "id = ?", pipelineID).Error; err != nil {
		return UploadResult{}, err
	}
	var stages []models.StageRun
	if err := s.db.WithContext(ctx).Where("pipeline_run_id = ?", pipeline.ID).Order("id").Find(&stages).Error; err != nil {
		return UploadResult{}, err
	}
	return UploadResult{Document: document, Version: version, Pipeline: pipeline, Stages: stages}, nil
}

func (s *Service) supportedMime(filename, mimeType string) (string, bool) {
	registry := s.formats
	if registry == nil {
		registry = formats.Default()
	}
	return registry.Canonicalize(filename, mimeType)
}

func objectKeyFor(tenantID, knowledgeBaseID, documentID, versionID, filename string) string {
	clean := filenamePattern.ReplaceAllString(path.Base(filename), "_")
	return fmt.Sprintf("tenants/%s/knowledge-bases/%s/documents/%s/versions/%s/source/%s", tenantID, knowledgeBaseID, documentID, versionID, clean)
}

func contentHash(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}

func newID(prefix string) (string, error) {
	buffer := make([]byte, 12)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("generate %s id: %w", prefix, err)
	}
	return prefix + "-" + hex.EncodeToString(buffer), nil
}
