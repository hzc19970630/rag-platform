package ingestion

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/contracts/formats"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantquota"
	"gorm.io/gorm"
)

type Service struct {
	db            *gorm.DB
	maintenanceDB *gorm.DB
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

// SetMaintenanceDB configures the BYPASSRLS handle used for cross-tenant
// retention, reconcile, and upload-session sweeps while per-tenant work stays on db.
func (s *Service) SetMaintenanceDB(db *gorm.DB) {
	if s != nil {
		s.maintenanceDB = db
	}
}

func (s *Service) maintDB() *gorm.DB {
	if s != nil && s.maintenanceDB != nil {
		return s.maintenanceDB
	}
	return s.db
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

// SetFormatRegistry replaces the accepted-format set. A nil registry keeps the
// built-in static list, which is what tests and single-format deployments use.
func (s *Service) SetFormatRegistry(registry formats.Registry) {
	if registry != nil {
		s.formats = registry
	}
}

// SetIndexWriter wires the Evidence Index write port. It is optional at
// construction because the API process only needs it for purge; the worker
// injects it before processing stages.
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
	// ContentReader provides an optional streaming source so callers (such as
	// multipart HTTP handlers) can avoid buffering large uploads in RAM.
	ContentReader io.Reader
	// StoredObject switches the write path to "object already stored".
	StoredObject *StoredObject
	// streamedFile is populated internally by UploadFromReader after spooling
	// ContentReader to a temporary file to compute exact size and SHA-256 hash.
	streamedFile *streamedUploadFile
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
	if len(input.Content) == 0 && input.ContentReader != nil {
		return s.UploadFromReader(ctx, principal, input, input.ContentReader)
	}
	if err := s.validateUpload(input); err != nil {
		return UploadResult{}, err
	}
	if strings.TrimSpace(input.IdempotencyKey) == "" {
		input.IdempotencyKey = "upload:" + principal.TenantID + ":" + input.KnowledgeBaseID + ":" + contentHash(input.Content)
	}
	knowledgeBase, input, err := s.authorizeUploadTarget(ctx, principal, input)
	if err != nil {
		return UploadResult{}, err
	}
	return s.storeVersion(ctx, principal, knowledgeBase, input, false, false)
}

// UploadDocumentFromReader is an alias for UploadFromReader that streams an
// upload from an io.Reader through a temporary disk spool instead of buffering
// the entire payload in memory.
func (s *Service) UploadDocumentFromReader(ctx context.Context, principal authz.Principal, input UploadInput, reader io.Reader) (UploadResult, error) {
	return s.UploadFromReader(ctx, principal, input, reader)
}

// createUploadSpool allocates a temporary disk spool when UploadFromReader
// receives a non-seekable io.Reader. Overridable in tests to verify seekable
// uploads create zero temporary files.
var createUploadSpool = func() (*os.File, error) {
	return os.CreateTemp("", "rag-upload-*")
}

// UploadFromReader validates upload metadata and authorization up front, then
// hashes and counts reader before storing the object so large uploads never
// require a full in-RAM io.ReadAll. Seekable readers (such as multipart.File
// or boundedUploadReadSeeker) are hashed and rewound in-place without creating
// a duplicate temporary file; non-seekable readers fall back to a temp spool.
func (s *Service) UploadFromReader(ctx context.Context, principal authz.Principal, input UploadInput, reader io.Reader) (UploadResult, error) {
	if reader == nil {
		return UploadResult{}, apperror.Invalidf("file is required")
	}
	if err := s.validateUploadMetadata(input); err != nil {
		return UploadResult{}, err
	}
	knowledgeBase, input, err := s.authorizeUploadTarget(ctx, principal, input)
	if err != nil {
		return UploadResult{}, err
	}

	hasher := sha256.New()
	var (
		spool   io.ReadSeeker
		written int64
	)
	if rs, ok := reader.(io.ReadSeeker); ok {
		if startPos, seekErr := rs.Seek(0, io.SeekCurrent); seekErr == nil && startPos == 0 {
			var src io.Reader = rs
			if s.maxBytes > 0 {
				src = io.LimitReader(rs, s.maxBytes+1)
			}
			written, err = io.Copy(hasher, src)
			if err != nil {
				return UploadResult{}, fmt.Errorf("read upload stream: %w", err)
			}
			if written == 0 {
				return UploadResult{}, apperror.Invalidf("file is required")
			}
			if s.maxBytes > 0 && written > s.maxBytes {
				return UploadResult{}, fmt.Errorf("%w: file exceeds maximum size", apperror.ErrPayloadTooLarge)
			}
			if _, err := rs.Seek(0, io.SeekStart); err != nil {
				return UploadResult{}, fmt.Errorf("rewind upload stream: %w", err)
			}
			spool = rs
		}
	}
	if spool == nil {
		tmp, err := createUploadSpool()
		if err != nil {
			return UploadResult{}, fmt.Errorf("create upload spool: %w", err)
		}
		tmpPath := tmp.Name()
		defer func() {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}()

		var src io.Reader = reader
		if s.maxBytes > 0 {
			src = io.LimitReader(reader, s.maxBytes+1)
		}
		written, err = io.Copy(io.MultiWriter(tmp, hasher), src)
		if err != nil {
			return UploadResult{}, fmt.Errorf("read upload stream: %w", err)
		}
		if written == 0 {
			return UploadResult{}, apperror.Invalidf("file is required")
		}
		if s.maxBytes > 0 && written > s.maxBytes {
			return UploadResult{}, fmt.Errorf("%w: file exceeds maximum size", apperror.ErrPayloadTooLarge)
		}
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			return UploadResult{}, fmt.Errorf("rewind upload spool: %w", err)
		}
		spool = tmp
	}
	hash := hex.EncodeToString(hasher.Sum(nil))
	if strings.TrimSpace(input.IdempotencyKey) == "" {
		input.IdempotencyKey = "upload:" + principal.TenantID + ":" + input.KnowledgeBaseID + ":" + hash
	}
	input.Content = nil
	input.ContentReader = nil
	input.streamedFile = &streamedUploadFile{
		file:        spool,
		sizeBytes:   written,
		contentHash: hash,
	}
	return s.storeVersion(ctx, principal, knowledgeBase, input, false, false)
}

func (s *Service) authorizeUploadTarget(ctx context.Context, principal authz.Principal, input UploadInput) (models.KnowledgeBase, UploadInput, error) {
	knowledgeBase, err := s.authorizedKnowledgeBase(ctx, principal, input.KnowledgeBaseID, "read")
	if err != nil {
		return models.KnowledgeBase{}, input, err
	}
	folderID := strings.TrimSpace(input.FolderID)
	documentID := strings.TrimSpace(input.DocumentID)
	if folderID != "" {
		if _, err := s.loadFolder(ctx, principal.TenantID, input.KnowledgeBaseID, folderID); err != nil {
			return models.KnowledgeBase{}, input, err
		}
		if _, err := s.authorizedFolder(ctx, principal, input.KnowledgeBaseID, folderID, "write"); err != nil {
			return models.KnowledgeBase{}, input, err
		}
	}
	if documentID != "" {
		var existing models.Document
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
			Where("knowledge_base_id = ? AND id = ?", input.KnowledgeBaseID, documentID).First(&existing).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return models.KnowledgeBase{}, input, apperror.ErrNotFound
			}
			return models.KnowledgeBase{}, input, fmt.Errorf("load document: %w", err)
		}
		if _, err := s.authorizedDocument(ctx, principal, existing, "write"); err != nil {
			return models.KnowledgeBase{}, input, err
		}
	} else if folderID == "" {
		if _, err := s.authorizedFolder(ctx, principal, input.KnowledgeBaseID, "", "write"); err != nil {
			return models.KnowledgeBase{}, input, err
		}
	}
	if len(input.TagIDs) > 0 || len(input.TagNames) > 0 {
		tagIDs, tagNames, err := s.validateRequestedTags(ctx, principal.TenantID, input.KnowledgeBaseID, input.TagIDs, input.TagNames)
		if err != nil {
			return models.KnowledgeBase{}, input, err
		}
		input.TagIDs = tagIDs
		input.TagNames = tagNames
	}
	return knowledgeBase, input, nil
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

func (s *Service) validateUploadMetadata(input UploadInput) error {
	if strings.TrimSpace(input.Filename) == "" {
		return apperror.Invalidf("filename is required")
	}
	if _, ok := s.supportedMime(input.Filename, input.MimeType); !ok {
		return apperror.Invalidf("unsupported mime type")
	}
	return nil
}

func (s *Service) validateUpload(input UploadInput) error {
	if len(input.Content) == 0 {
		return apperror.Invalidf("file is required")
	}
	if s.maxBytes > 0 && int64(len(input.Content)) > s.maxBytes {
		return fmt.Errorf("%w: file exceeds maximum size", apperror.ErrPayloadTooLarge)
	}
	return s.validateUploadMetadata(input)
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
