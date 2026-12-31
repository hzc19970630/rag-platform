package knowledgeprojection

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/contracts/projectioncache"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/pipeline"
	"github.com/hzc19970630/rag-platform/internal/platform/evidencestore"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/inboxlease"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/relationstore"
	"gorm.io/gorm"
)

// Authorizer is the slice of the authorization service used by projection and
// graph queries. *authz.Service satisfies it; tests can substitute a fake to
// exercise per-chunk denial, which the current KB-level ACL cannot express.
type Authorizer interface {
	AuthorizeResource(ctx context.Context, principal authz.Principal, target authz.ResourceTarget, action string) (bool, error)
	BuildScope(ctx context.Context, principal authz.Principal, target authz.QueryTarget) (authz.AuthorizationScope, error)
	FilterReadable(ctx context.Context, scope authz.AuthorizationScope, refs []authz.ResourceRef) ([]authz.ResourceRef, error)
}

type Options struct {
	DB       *gorm.DB
	Authz    Authorizer
	Embedder ingestion.Embedder
	// Resolver selects the knowledge base's vector space. Nil keeps the single
	// deployment Embedder, which is what fixtures and single-space tests use.
	Resolver  embedding.Resolver
	Generator *Generator
	Extractor *Extractor
	Publisher Publisher
	Timeout   time.Duration
	// UnitTimeout bounds one relation extraction unit. Zero falls back to Timeout.
	UnitTimeout time.Duration
	// UnitChunks is how many evidence chunks one unit carries; clamped to 8..64.
	UnitChunks int
	// Store is the Relation Store port. Wiki-only deployments may leave it
	// nil; graph operations then fail with an explicit configuration error.
	Store relationstore.RelationStore
	// Evidence is the read port for published EvidencePackages. When omitted, a
	// PostgreSQL reader over DB is used.
	Evidence evidence.Reader
	// Cache is the per-package generation cache. Nil keeps full generation.
	Cache projectioncache.Cache
	// Metrics records cache hit/miss package counts.
	Metrics metrics.Recorder
	// BatchQuiet delays a batch run until evidence writes settle; BatchMaxWait
	// forces one when writes never stop. Zero uses 60s/30m defaults.
	BatchQuiet   time.Duration
	BatchMaxWait time.Duration
	// KeywordSearcher optionally replaces the default ParadeDB BM25 Wiki query.
	KeywordSearcher KnowledgeKeywordSearcher
	// IndexWriter optionally mirrors published/archived/invalidated wiki pages
	// into an external keyword index (such as OpenSearch).
	IndexWriter KnowledgeIndexWriter
}

type Service struct {
	db              *gorm.DB
	maintenanceDB   *gorm.DB
	authz           Authorizer
	embedder        ingestion.Embedder
	resolver        embedding.Resolver
	generator       *Generator
	relation        *Extractor
	publisher       Publisher
	timeout         time.Duration
	unitTimeout     time.Duration
	unitChunks      int
	store           relationstore.RelationStore
	evidence        evidence.Reader
	cache           projectioncache.Cache
	metrics         metrics.Recorder
	leaseOwner      inboxlease.Owner
	leaseTTL        time.Duration
	batchQuiet      time.Duration
	batchMaxWait    time.Duration
	keywordSearcher KnowledgeKeywordSearcher
	indexWriter     KnowledgeIndexWriter
}

// SetMaintenanceDB configures the BYPASSRLS handle used for cross-tenant
// projection scheduling and reconciliation sweeps while per-tenant projection
// runs execute on db under FORCE RLS.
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

// SetKeywordSearcher wires a pluggable Wiki keyword/BM25 searcher. When nil,
// Search falls back to the built-in ParadeDB BM25 query.
func (s *Service) SetKeywordSearcher(searcher KnowledgeKeywordSearcher) {
	s.keywordSearcher = searcher
}

// SetKnowledgeIndexWriter wires an optional external index writer (e.g.
// OpenSearch) that receives published/deleted wiki page updates after DB commit.
func (s *Service) SetKnowledgeIndexWriter(writer KnowledgeIndexWriter) {
	s.indexWriter = writer
}

func (s *Service) syncKnowledgeIndex(ctx context.Context, records []models.KnowledgeIndexRecord) {
	if s.indexWriter == nil || len(records) == 0 {
		return
	}
	entries := make([]KnowledgeIndexEntry, 0, len(records))
	for _, rec := range records {
		entries = append(entries, KnowledgeIndexEntry{
			PageID:          rec.WikiPageID,
			VersionID:       rec.WikiPageVersionID,
			TenantID:        rec.TenantID,
			KnowledgeBaseID: rec.KnowledgeBaseID,
			Title:           rec.Title,
			Content:         rec.Content,
			ACLVersion:      rec.ACLVersion,
			Status:          rec.Status,
		})
	}
	if err := s.indexWriter.IndexKnowledgeRecords(ctx, entries); err != nil {
		slog.Warn("knowledge_index_writer_upsert_failed", "count", len(entries), "error", err)
	}
}

func (s *Service) deleteKnowledgeIndex(ctx context.Context, tenantID string, pageIDs []string) {
	if s.indexWriter == nil || tenantID == "" || len(pageIDs) == 0 {
		return
	}
	if err := s.indexWriter.DeleteKnowledgeRecords(ctx, tenantID, pageIDs); err != nil {
		slog.Warn("knowledge_index_writer_delete_failed", "tenant_id", tenantID, "count", len(pageIDs), "error", err)
	}
}

func (s *Service) runtime() *pipeline.Runtime {
	return pipeline.NewRuntime(s.db, &s.leaseOwner, s.leaseTTL)
}

func NewService(options Options) *Service {
	reader := options.Evidence
	if reader == nil && options.DB != nil {
		reader = evidencestore.New(options.DB)
	}
	recorder := options.Metrics
	if recorder == nil {
		recorder = metrics.Nop{}
	}
	if options.Generator != nil {
		options.Generator.SetCache(options.Cache)
	}
	if options.Extractor != nil {
		options.Extractor.SetCache(options.Cache)
	}
	unitChunks := options.UnitChunks
	if unitChunks <= 0 {
		unitChunks = 32
	}
	if unitChunks < 8 {
		unitChunks = 8
	}
	if unitChunks > 64 {
		unitChunks = 64
	}
	unitTimeout := options.UnitTimeout
	if unitTimeout <= 0 {
		unitTimeout = options.Timeout
	}
	batchQuiet := options.BatchQuiet
	if batchQuiet <= 0 {
		batchQuiet = 60 * time.Second
	}
	batchMaxWait := options.BatchMaxWait
	if batchMaxWait <= 0 {
		batchMaxWait = 30 * time.Minute
	}
	return &Service{
		db: options.DB, authz: options.Authz, embedder: options.Embedder, resolver: options.Resolver,
		generator: options.Generator, relation: options.Extractor,
		publisher: options.Publisher, timeout: options.Timeout,
		unitTimeout: unitTimeout, unitChunks: unitChunks,
		store:    options.Store,
		evidence: reader, cache: options.Cache, metrics: recorder,
		batchQuiet: batchQuiet, batchMaxWait: batchMaxWait,
		keywordSearcher: options.KeywordSearcher,
		indexWriter:     options.IndexWriter,
	}
}

// recordGeneration reports how many packages a projection run regenerated
// versus reused. It is deliberately best-effort: observability must never fail
// a projection.
func (s *Service) recordGeneration(projectionType string, generated, reused int) {
	slog.Info("projection_generation",
		"projection_type", projectionType, "generated", generated, "reused", reused)
	if s.metrics == nil {
		return
	}
	record := func(name string, value int) {
		if value <= 0 {
			return
		}
		if adder, ok := s.metrics.(metrics.Adder); ok {
			adder.Add(name, int64(value), metrics.Labels("type", projectionType))
			return
		}
		for index := 0; index < value; index++ {
			s.metrics.Inc(name, metrics.Labels("type", projectionType))
		}
	}
	record("projection_cache_misses_total", generated)
	record("projection_cache_hits_total", reused)
}

// clearGenerationCache makes a manual rebuild a real regeneration. Automatic
// triggers keep the cache so unchanged packages stay reusable.
func (s *Service) clearGenerationCache(ctx context.Context, tenantID, knowledgeBaseID, projectionType string) error {
	if s.cache == nil {
		return nil
	}
	if err := s.cache.DeleteScope(ctx, tenantID, knowledgeBaseID, projectionType); err != nil {
		return fmt.Errorf("clear %s generation cache: %w", projectionType, err)
	}
	return nil
}

// PurgeGenerationCache removes cache rows whose EvidencePackage no longer
// exists. The optional interface keeps the generator-facing Cache contract
// small while the PostgreSQL adapter supplies the maintenance sweep.
func (s *Service) PurgeGenerationCache(ctx context.Context, limit int) (int64, error) {
	if s.cache == nil {
		return 0, nil
	}
	type purger interface {
		PurgeOrphans(context.Context, int) (int64, error)
	}
	store, ok := s.cache.(purger)
	if !ok {
		return 0, nil
	}
	return store.PurgeOrphans(ctx, limit)
}

func (s *Service) requireReviewer(ctx context.Context, principal authz.Principal, knowledgeBaseID string) (authz.AuthorizationScope, error) {
	if principal.CredentialType == "api_key" {
		return authz.AuthorizationScope{}, apperror.ErrForbidden
	}
	return s.authorize(ctx, principal, knowledgeBaseID, "manage_members")
}

func (s *Service) authorize(ctx context.Context, principal authz.Principal, knowledgeBaseID, action string) (authz.AuthorizationScope, error) {
	if s.authz == nil {
		return authz.AuthorizationScope{}, apperror.ErrForbidden
	}
	scope, err := s.authz.BuildScope(ctx, principal, authz.QueryTarget{KnowledgeBaseID: knowledgeBaseID})
	if err != nil {
		return authz.AuthorizationScope{}, err
	}
	allowed, err := s.authz.AuthorizeResource(ctx, principal, authz.ResourceTarget{KnowledgeBaseID: knowledgeBaseID}, action)
	if err != nil {
		return authz.AuthorizationScope{}, err
	}
	if !allowed {
		return authz.AuthorizationScope{}, apperror.ErrForbidden
	}
	return scope, nil
}

func (s *Service) recordAudit(ctx context.Context, principal authz.Principal, knowledgeBaseID, resourceID, reason string) {
	s.recordAuditResource(ctx, principal, knowledgeBaseID, "wiki_page", resourceID, reason)
}

func (s *Service) recordAuditResource(ctx context.Context, principal authz.Principal, knowledgeBaseID, resourceType, resourceID, reason string) {
	if s.db == nil {
		return
	}
	_ = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		return tx.Create(&models.AuditLog{
			TenantID: principal.TenantID, ActorID: principal.SubjectID, Action: "write",
			ResourceType: resourceType, ResourceID: resourceID, Allowed: true, Reason: reason + ":" + knowledgeBaseID,
			RequestID: principal.RequestID, IPAddress: principal.IPAddress, UserAgent: principal.UserAgent,
		}).Error
	})
}

func sha256Hex(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}
