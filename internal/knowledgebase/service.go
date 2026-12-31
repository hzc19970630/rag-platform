package knowledgebase

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/configschema"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/presets"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Service struct {
	db                  *gorm.DB
	authz               *authz.Service
	projection          ProjectionLifecycle
	embedding           EmbeddingBinding
	catalog             ModelCatalog
	tenantParams        TenantParamsResolver
	deploymentRetrieval configschema.Tier
	quality             QualityGate
	presets             PresetCatalog
	uploads             UploadAborter
	legalHold           LegalHoldChecker
	searchCleaner       SearchIndexCleaner
}

// SearchIndexCleaner removes derived external search records (chunks and
// published wiki pages) after a knowledge base is deleted in PostgreSQL.
type SearchIndexCleaner interface {
	DeleteKnowledgeBase(ctx context.Context, tenantID, knowledgeBaseID string) error
}

func (s *Service) SetSearchIndexCleaner(cleaner SearchIndexCleaner) {
	s.searchCleaner = cleaner
}

// LegalHoldChecker blocks deleting a knowledge base covered by an active B32
// legal hold (directly or via any document/version inside it).
type LegalHoldChecker interface {
	CheckKnowledgeBaseHold(ctx context.Context, tenantID, knowledgeBaseID string) (held bool, holdID, caseNumber string, err error)
	RecordBlockedKBDeletion(ctx context.Context, principal authz.Principal, knowledgeBaseID, holdID, caseNumber string)
}

func (s *Service) SetLegalHoldChecker(checker LegalHoldChecker) {
	s.legalHold = checker
}

// UploadAborter collects active storage-side multipart uploads inside the
// knowledge-base delete transaction and returns a post-commit callback so
// external storage HTTP I/O never runs while PostgreSQL locks are held.
type UploadAborter interface {
	CollectKnowledgeBaseUploadsTx(ctx context.Context, tx *gorm.DB, tenantID, knowledgeBaseID string) (func(context.Context) error, error)
}

func (s *Service) SetUploadAborter(aborter UploadAborter) {
	s.uploads = aborter
}

// PresetCatalog resolves B23 preset packs.
type PresetCatalog interface {
	Get(ctx context.Context, tenantID, name, version string) (presets.Manifest, error)
}

func (s *Service) SetPresetCatalog(catalog PresetCatalog) { s.presets = catalog }

// QualityGate blocks high-risk retrieval saves without a recent evaluation.
type QualityGate interface {
	RequireRecentEval(ctx context.Context, tenantID, knowledgeBaseID string) error
}

func (s *Service) SetQualityGate(gate QualityGate) { s.quality = gate }

// TenantParamsResolver loads the tenant tier of the retrieval override chain.
// Nil keeps the deployment-plus-knowledge-base view used by tests.
type TenantParamsResolver interface {
	TenantRetrievalOverride(ctx context.Context, tenantID string) (string, error)
}

// DeploymentRetrievalTierProvider is an optional extension of
// TenantParamsResolver (implemented by *tenantconfig.Service) exposing the
// deployment retrieval tier so save-time quality gate checks resolve effective
// defaults identically to configpreview.
type DeploymentRetrievalTierProvider interface {
	DeploymentRetrievalTier() configschema.Tier
}

// ModelCatalog is the deployment and tenant model catalog. The knowledge-base
// service validates bindings against it but does not know which adapters
// implement the models, so a binding can never name a model this deployment
// cannot serve.
type ModelCatalog interface {
	ResolveBinding(ctx context.Context, tenantID string, capability model.Capability, requested string) (model.ModelRef, error)
	// ResolveEmbeddingModel returns the vector dimension a registered embedding
	// model produces, so a binding write cannot name a model with an
	// incompatible dimension.
	ResolveEmbeddingModel(ctx context.Context, tenantID, requested string) (model.EmbeddingBinding, error)
}

// FallbackModelCatalog is the optional B41 extension that validates ordered
// Chat and OCR fallback model lists against the tenant/deployment catalog.
type FallbackModelCatalog interface {
	ValidateChatFallbacks(ctx context.Context, tenantID string, requested []string) ([]string, error)
	ValidateOCRFallbacks(ctx context.Context, tenantID string, requested []string) ([]string, error)
}

// EmbeddingBinding is the model and dimension this deployment writes and
// queries. A knowledge base pins the pair at creation so vectors from two
// deployments can never be compared silently.
type EmbeddingBinding struct {
	Model     string
	Dimension int
}

type CreateInput struct {
	Name          string `json:"name" binding:"required,min=1,max=255"`
	Description   string `json:"description"`
	PresetName    string `json:"presetName"`
	PresetVersion string `json:"presetVersion"`
}

type UpdateInput struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
	// RetrievalConfig is the knowledge-base tier of the retrieval parameter
	// override chain. It is stored in the database because it must be
	// runtime-changeable, tenant-scoped and audited.
	RetrievalConfig *retrieval.ParamsOverride `json:"retrieval_config"`
	// IndexingStrategy holds the IndexingStrategyV1 capability switches. Partial
	// updates replace the strategy as a whole so the four switches cannot drift
	// into an inconsistent combination.
	IndexingStrategy *retrieval.IndexingStrategy `json:"indexing_strategy"`
	// EmbeddingModel and EmbeddingDimension are accepted only to rebind an empty
	// knowledge base to this deployment's binding. Once documents exist the pair
	// is locked; the managed rebuild is the only path that moves it.
	EmbeddingModel     *string `json:"embedding_model"`
	EmbeddingDimension *int    `json:"embedding_dimension"`
	// ChatModel and RerankModel select a model registered by this deployment.
	// Empty inherits the deployment default. Both are runtime-changeable and
	// audited; embedding stays locked because it defines the vector contract.
	ChatModel   *string `json:"chat_model"`
	RerankModel *string `json:"rerank_model"`
	// ChatFallbackModels and OCRFallbackModels define ordered backup model chains
	// tried on 429 or pre-first-byte 5xx / pre-flight failure (B41).
	ChatFallbackModels *[]string `json:"chat_fallback_models"`
	OCRFallbackModels  *[]string `json:"ocr_fallback_models"`
	// TableQAEnabled is auto|on|off for the built-in tool layer.
	TableQAEnabled *string `json:"table_qa_enabled"`
}

// ProjectionLifecycle is the Pipeline B hook. It is separate from Pipeline A:
// invalidating or rebuilding Wiki pages or graph snapshots never changes
// Evidence Index rows.
type ProjectionLifecycle interface {
	InvalidateKnowledgeBase(ctx context.Context, tenantID, knowledgeBaseID, reason string) error
	RebuildKnowledgeBase(ctx context.Context, tenantID, knowledgeBaseID string) (int, error)
	RebuildRelations(ctx context.Context, tenantID, knowledgeBaseID string) (int, error)
}

type AddMemberInput struct {
	UserID string `json:"user_id" binding:"required"`
	Role   string `json:"role" binding:"required"`
}

func NewService(db *gorm.DB, authorizer *authz.Service, embedding EmbeddingBinding) *Service {
	return &Service{db: db, authz: authorizer, embedding: embedding}
}

// SetProjectionLifecycle wires Pipeline B without making the knowledge-base
// service depend on the projection package.
func (s *Service) SetProjectionLifecycle(lifecycle ProjectionLifecycle) {
	s.projection = lifecycle
}

// SetModelCatalog wires model binding validation without coupling the service
// to the registry implementation.
func (s *Service) SetModelCatalog(catalog ModelCatalog) {
	s.catalog = catalog
}

// SetTenantParamsResolver wires the tenant tier read without coupling the
// service to the configuration store.
func (s *Service) SetTenantParamsResolver(resolver TenantParamsResolver) {
	s.tenantParams = resolver
}

// SetDeploymentRetrievalTier configures the deployment retrieval tier directly
// when no DeploymentRetrievalTierProvider is attached via SetTenantParamsResolver.
func (s *Service) SetDeploymentRetrievalTier(tier configschema.Tier) {
	s.deploymentRetrieval = tier
}

func (s *Service) deploymentRetrievalTier() configschema.Tier {
	if len(s.deploymentRetrieval.Values) > 0 || len(s.deploymentRetrieval.Explicit) > 0 {
		return s.deploymentRetrieval
	}
	if provider, ok := s.tenantParams.(DeploymentRetrievalTierProvider); ok {
		return provider.DeploymentRetrievalTier()
	}
	return configschema.Tier{}
}

func (s *Service) Create(ctx context.Context, principal authz.Principal, input CreateInput) (models.KnowledgeBase, error) {
	if strings.TrimSpace(input.Name) == "" {
		return models.KnowledgeBase{}, apperror.Invalidf("name is required")
	}
	allowed, err := s.authz.AuthorizeKnowledgeBases(ctx, principal, "write")
	if err != nil {
		return models.KnowledgeBase{}, err
	}
	if !allowed {
		return models.KnowledgeBase{}, apperror.ErrForbidden
	}
	id, err := newID("kb")
	if err != nil {
		return models.KnowledgeBase{}, err
	}
	knowledgeBase := models.KnowledgeBase{ID: id, TenantID: principal.TenantID, OwnerID: principal.SubjectID, Name: input.Name, Description: input.Description, EmbeddingModel: s.embedding.Model, EmbeddingDimension: s.embedding.Dimension, ACLVersion: 1}
	if strings.TrimSpace(input.PresetName) != "" {
		if s.presets == nil {
			return models.KnowledgeBase{}, apperror.Invalidf("preset catalog is not configured")
		}
		manifest, err := s.presets.Get(ctx, principal.TenantID, input.PresetName, input.PresetVersion)
		if err != nil {
			return models.KnowledgeBase{}, err
		}
		retrievalConfig, err := json.Marshal(manifest.Retrieval)
		if err != nil {
			return models.KnowledgeBase{}, fmt.Errorf("encode preset retrieval defaults: %w", err)
		}
		chunkingConfig, err := json.Marshal(manifest.Chunking)
		if err != nil {
			return models.KnowledgeBase{}, fmt.Errorf("encode preset chunking defaults: %w", err)
		}
		nextRetrieval, err := retrieval.ParseOverride(string(retrievalConfig))
		if err != nil {
			return models.KnowledgeBase{}, err
		}
		if _, err := s.checkRetrievalQualityGate(ctx, principal.TenantID, "", "{}", nextRetrieval); err != nil {
			return models.KnowledgeBase{}, err
		}
		knowledgeBase.RetrievalConfig = string(retrievalConfig)
		knowledgeBase.ChunkingConfig = string(chunkingConfig)
		knowledgeBase.PresetName = manifest.Name
		knowledgeBase.PresetVersion = manifest.Version
	}
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := tx.Create(&knowledgeBase).Error; err != nil {
			return err
		}
		return tx.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: id, UserID: principal.SubjectID, Role: "owner"}).Error
	})
	if err != nil {
		return models.KnowledgeBase{}, fmt.Errorf("create knowledge base: %w", err)
	}
	if err := s.authz.BumpRevision(ctx, principal.TenantID); err != nil {
		return models.KnowledgeBase{}, err
	}
	return knowledgeBase, nil
}

// BackfillEmbeddingBinding adopts the deployment binding for knowledge bases
// created before the binding columns existed. An existing binding is never
// rewritten here: the managed rebuild is the only path that moves it.
func BackfillEmbeddingBinding(ctx context.Context, db *gorm.DB, binding EmbeddingBinding) (int64, error) {
	if binding.Model == "" || binding.Dimension <= 0 {
		return 0, nil
	}
	result := tenantdb.Unscoped(db.WithContext(ctx), "startup: backfill embedding binding for pre-upgrade knowledge bases").
		Model(&models.KnowledgeBase{}).
		Where("embedding_model = ''").
		Updates(map[string]any{
			"embedding_model":     binding.Model,
			"embedding_dimension": binding.Dimension,
			"updated_at":          time.Now(),
		})
	if result.Error != nil {
		return 0, fmt.Errorf("backfill knowledge base embedding binding: %w", result.Error)
	}
	return result.RowsAffected, nil
}

func (s *Service) List(ctx context.Context, principal authz.Principal) ([]models.KnowledgeBase, error) {
	scope, err := s.authz.BuildScope(ctx, principal, authz.QueryTarget{})
	if err != nil {
		return nil, err
	}
	if len(scope.KnowledgeBaseIDs) == 0 {
		return []models.KnowledgeBase{}, nil
	}
	var rows []models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id IN ?", scope.KnowledgeBaseIDs).Order("created_at DESC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list knowledge bases: %w", err)
	}
	return rows, nil
}

func (s *Service) Get(ctx context.Context, principal authz.Principal, id string) (models.KnowledgeBase, error) {
	if _, err := s.authorizedScope(ctx, principal, id, "read"); err != nil {
		return models.KnowledgeBase{}, err
	}
	var row models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", id).First(&row).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return models.KnowledgeBase{}, apperror.ErrNotFound
		}
		return models.KnowledgeBase{}, fmt.Errorf("get knowledge base: %w", err)
	}
	return row, nil
}

func (s *Service) Update(ctx context.Context, principal authz.Principal, id string, input UpdateInput) (models.KnowledgeBase, error) {
	if _, err := s.authorizedScope(ctx, principal, id, "write"); err != nil {
		return models.KnowledgeBase{}, err
	}
	var initial models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", id).First(&initial).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.KnowledgeBase{}, apperror.ErrNotFound
		}
		return models.KnowledgeBase{}, fmt.Errorf("load knowledge base: %w", err)
	}
	if input.Name != nil && strings.TrimSpace(*input.Name) == "" {
		return models.KnowledgeBase{}, apperror.Invalidf("name cannot be empty")
	}
	var (
		hasEmbeddingUpdate bool
		nextEmbedding      EmbeddingBinding
	)
	if input.EmbeddingModel != nil || input.EmbeddingDimension != nil {
		next := EmbeddingBinding{Model: initial.EmbeddingModel, Dimension: initial.EmbeddingDimension}
		if input.EmbeddingModel != nil {
			next.Model = strings.TrimSpace(*input.EmbeddingModel)
		}
		if input.EmbeddingDimension != nil {
			next.Dimension = *input.EmbeddingDimension
		}
		if s.catalog == nil {
			// Without a catalog only the deployment space is known.
			if next.Model == "" {
				next.Model = s.embedding.Model
			}
			if next.Model != s.embedding.Model || (next.Dimension != 0 && next.Dimension != s.embedding.Dimension) {
				return models.KnowledgeBase{}, apperror.Invalidf("unsupported embedding binding %q/%d: this deployment serves %q/%d", next.Model, next.Dimension, s.embedding.Model, s.embedding.Dimension)
			}
			next.Dimension = s.embedding.Dimension
		} else {
			resolved, err := s.catalog.ResolveEmbeddingModel(ctx, principal.TenantID, next.Model)
			if err != nil {
				return models.KnowledgeBase{}, err
			}
			if input.EmbeddingDimension != nil && *input.EmbeddingDimension != resolved.Dimension {
				return models.KnowledgeBase{}, apperror.Invalidf("embedding dimension %d does not match model %q dimension %d", *input.EmbeddingDimension, resolved.Model, resolved.Dimension)
			}
			next = EmbeddingBinding{Model: resolved.Model, Dimension: resolved.Dimension}
		}
		hasEmbeddingUpdate = true
		nextEmbedding = next
	}
	var (
		resolvedChat   model.ModelRef
		resolvedRerank model.ModelRef
		err            error
	)
	if input.ChatModel != nil {
		_, resolvedChat, err = s.nextModelBinding(ctx, principal.TenantID, model.CapabilityChat, *input.ChatModel, initial.ChatModel, initial.ChatModelVersion)
		if err != nil {
			return models.KnowledgeBase{}, err
		}
	}
	if input.RerankModel != nil {
		_, resolvedRerank, err = s.nextModelBinding(ctx, principal.TenantID, model.CapabilityRerank, *input.RerankModel, initial.RerankModel, initial.RerankModelVersion)
		if err != nil {
			return models.KnowledgeBase{}, err
		}
	}
	var validatedChatFallbacks, validatedOCRFallbacks []string
	if input.ChatFallbackModels != nil {
		validatedChatFallbacks, err = s.validateFallbackModels(ctx, principal.TenantID, *input.ChatFallbackModels, false)
		if err != nil {
			return models.KnowledgeBase{}, err
		}
	}
	if input.OCRFallbackModels != nil {
		validatedOCRFallbacks, err = s.validateFallbackModels(ctx, principal.TenantID, *input.OCRFallbackModels, true)
		if err != nil {
			return models.KnowledgeBase{}, err
		}
	}
	qualityPassed := false
	if input.RetrievalConfig != nil {
		if err := retrieval.ValidateOverride(*input.RetrievalConfig); err != nil {
			return models.KnowledgeBase{}, err
		}
		existing, err := retrieval.ParseOverride(initial.RetrievalConfig)
		if err != nil {
			return models.KnowledgeBase{}, err
		}
		merged := existing.Overlay(*input.RetrievalConfig)
		passed, err := s.checkRetrievalQualityGate(ctx, principal.TenantID, id, initial.RetrievalConfig, merged)
		if err != nil {
			return models.KnowledgeBase{}, err
		}
		qualityPassed = passed
	}
	var encodedStrategy string
	var nextStrategy retrieval.IndexingStrategy
	if input.IndexingStrategy != nil {
		nextStrategy = *input.IndexingStrategy
		if len(nextStrategy.RequiredCapabilities) == 0 {
			nextStrategy.RequiredCapabilities = []string{retrieval.CapabilityEvidence}
		}
		if err := retrieval.ValidateIndexingStrategy(nextStrategy); err != nil {
			return models.KnowledgeBase{}, err
		}
		encoded, err := json.Marshal(nextStrategy)
		if err != nil {
			return models.KnowledgeBase{}, fmt.Errorf("encode indexing strategy: %w", err)
		}
		encodedStrategy = string(encoded)
	}
	var tableQAValue string
	if input.TableQAEnabled != nil {
		tableQAValue = strings.ToLower(strings.TrimSpace(*input.TableQAEnabled))
		switch tableQAValue {
		case "auto", "on", "off":
		default:
			return models.KnowledgeBase{}, apperror.Invalidf("table_qa_enabled must be auto, on or off")
		}
	}

	var (
		row               models.KnowledgeBase
		bindingAudits     []modelBindingAudit
		fallbackAudits    []fallbackBindingAudit
		projectionChanged bool
	)
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		query := tenantdb.MustScoped(tx, principal.TenantID).Where("id = ?", id)
		if tx.Dialector.Name() == "postgres" {
			query = query.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := query.First(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return fmt.Errorf("load knowledge base: %w", err)
		}
		updates := map[string]any{}
		if input.Name != nil {
			updates["name"] = *input.Name
		}
		if input.Description != nil {
			updates["description"] = *input.Description
		}
		if hasEmbeddingUpdate && nextEmbedding != (EmbeddingBinding{Model: row.EmbeddingModel, Dimension: row.EmbeddingDimension}) {
			// An empty binding is a pre-upgrade row, not a contract; adopting the
			// deployment binding is safe even when documents already exist.
			if row.EmbeddingModel != "" {
				// Soft-deleted documents are still restorable, so they keep their
				// vectors and must count as evidence that the binding is in use.
				var documents int64
				if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Document{}).
					Where("knowledge_base_id = ?", id).
					Count(&documents).Error; err != nil {
					return fmt.Errorf("count knowledge base documents: %w", err)
				}
				if documents > 0 {
					return fmt.Errorf("embedding binding cannot be changed once documents exist")
				}
			}
			updates["embedding_model"] = nextEmbedding.Model
			updates["embedding_dimension"] = nextEmbedding.Dimension
		}
		bindingAudits = bindingAudits[:0]
		if input.ChatModel != nil && (resolvedChat.Model != row.ChatModel || resolvedChat.Version != row.ChatModelVersion) {
			updates["chat_model"] = resolvedChat.Model
			updates["chat_model_version"] = resolvedChat.Version
			bindingAudits = append(bindingAudits, modelBindingAudit{
				Capability: model.CapabilityChat, Model: resolvedChat.Model, Provider: resolvedChat.Provider, Version: resolvedChat.Version,
				PreviousModel: row.ChatModel, PreviousVersion: row.ChatModelVersion,
			})
		}
		if input.RerankModel != nil && (resolvedRerank.Model != row.RerankModel || resolvedRerank.Version != row.RerankModelVersion) {
			updates["rerank_model"] = resolvedRerank.Model
			updates["rerank_model_version"] = resolvedRerank.Version
			bindingAudits = append(bindingAudits, modelBindingAudit{
				Capability: model.CapabilityRerank, Model: resolvedRerank.Model, Provider: resolvedRerank.Provider, Version: resolvedRerank.Version,
				PreviousModel: row.RerankModel, PreviousVersion: row.RerankModelVersion,
			})
		}
		fallbackAudits = fallbackAudits[:0]
		if input.ChatFallbackModels != nil {
			prev := decodeFallbackModels(row.ChatFallbackModels)
			encoded := encodeFallbackModels(validatedChatFallbacks)
			if encoded != encodeFallbackModels(prev) {
				updates["chat_fallback_models"] = encoded
				fallbackAudits = append(fallbackAudits, fallbackBindingAudit{
					Capability: "chat_fallback", Models: validatedChatFallbacks, PreviousModels: prev,
				})
			}
		}
		if input.OCRFallbackModels != nil {
			prev := decodeFallbackModels(row.OCRFallbackModels)
			encoded := encodeFallbackModels(validatedOCRFallbacks)
			if encoded != encodeFallbackModels(prev) {
				updates["ocr_fallback_models"] = encoded
				fallbackAudits = append(fallbackAudits, fallbackBindingAudit{
					Capability: "ocr_fallback", Models: validatedOCRFallbacks, PreviousModels: prev,
				})
			}
		}
		if input.RetrievalConfig != nil {
			existing, err := retrieval.ParseOverride(row.RetrievalConfig)
			if err != nil {
				return err
			}
			merged := existing.Overlay(*input.RetrievalConfig)
			if !qualityPassed {
				if _, err := s.checkRetrievalQualityGate(tenantdb.WithTx(ctx, tx), principal.TenantID, id, row.RetrievalConfig, merged); err != nil {
					return err
				}
			}
			encoded, err := json.Marshal(merged)
			if err != nil {
				return fmt.Errorf("encode retrieval config: %w", err)
			}
			updates["retrieval_config"] = string(encoded)
		}
		projectionChanged = false
		if input.IndexingStrategy != nil {
			previous, err := retrieval.ParseIndexingStrategy(row.IndexingStrategy)
			if err != nil {
				return err
			}
			updates["indexing_strategy"] = encodedStrategy
			// Only projection-producing switches change derived content. The
			// vector/keyword channels affect the next retrieval plan but leave
			// existing pages, snapshots and their ACL version intact.
			projectionChanged = previous.WikiEnabled != nextStrategy.WikiEnabled || previous.GraphEnabled != nextStrategy.GraphEnabled
		}
		if input.TableQAEnabled != nil {
			updates["table_qa_enabled"] = tableQAValue
		}
		if projectionChanged {
			updates["acl_version"] = gorm.Expr("acl_version + 1")
		}
		if len(updates) > 0 {
			updates["updated_at"] = time.Now().UTC()
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Model(&models.KnowledgeBase{}).
				Where("id = ?", id).
				Updates(updates).Error; err != nil {
				return fmt.Errorf("update knowledge base: %w", err)
			}
		}
		return tenantdb.MustScoped(tx, principal.TenantID).Where("id = ?", id).First(&row).Error
	})
	if err != nil {
		return models.KnowledgeBase{}, err
	}
	for _, audit := range bindingAudits {
		if err := s.recordModelBindingAudit(ctx, principal, id, audit); err != nil {
			return models.KnowledgeBase{}, err
		}
	}
	for _, audit := range fallbackAudits {
		if err := s.recordFallbackBindingAudit(ctx, principal, id, audit); err != nil {
			return models.KnowledgeBase{}, err
		}
	}
	if input.RetrievalConfig != nil {
		if err := s.recordRetrievalConfigAudit(ctx, principal, id, row.RetrievalConfig); err != nil {
			return models.KnowledgeBase{}, err
		}
	}
	if input.IndexingStrategy != nil {
		if err := s.recordIndexingStrategyAudit(ctx, principal, id, row.IndexingStrategy); err != nil {
			return models.KnowledgeBase{}, err
		}
	}
	if projectionChanged {
		if err := s.refreshProjection(ctx, principal.TenantID, row, "indexing_strategy_updated"); err != nil {
			return models.KnowledgeBase{}, err
		}
	}
	return row, nil
}

func (s *Service) checkRetrievalQualityGate(ctx context.Context, tenantID, knowledgeBaseID, existingRaw string, next retrieval.ParamsOverride) (bool, error) {
	if s.quality == nil {
		return false, nil
	}
	tenantRaw := ""
	if s.tenantParams != nil {
		raw, err := s.tenantParams.TenantRetrievalOverride(ctx, tenantID)
		if err != nil {
			return false, err
		}
		tenantRaw = raw
	}
	tenantValues, err := rawObject(tenantRaw)
	if err != nil {
		return false, err
	}
	existingValues, err := rawObject(existingRaw)
	if err != nil {
		return false, err
	}
	nextBytes, err := json.Marshal(next)
	if err != nil {
		return false, fmt.Errorf("encode next retrieval config: %w", err)
	}
	nextValues, err := rawObject(string(nextBytes))
	if err != nil {
		return false, err
	}
	deployment := s.deploymentRetrievalTier()
	beforeEffective := effectiveRerankEnabled(deployment, tenantValues, existingValues)
	afterEffective := effectiveRerankEnabled(deployment, tenantValues, nextValues)
	if !beforeEffective && afterEffective {
		if err := s.quality.RequireRecentEval(ctx, tenantID, knowledgeBaseID); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func effectiveRerankEnabled(deployment configschema.Tier, tenantValues, kbValues map[string]json.RawMessage) bool {
	states := configschema.Resolve(configschema.DomainRetrieval, deployment, tenantValues, kbValues, nil)
	var enabled bool
	if state, ok := states["rerank_enabled"]; ok {
		_ = json.Unmarshal(state.Value, &enabled)
	}
	return enabled
}

// refreshProjection invalidates derived pages and graph snapshots after an
// ACL/revision change and starts fresh runs for the enabled projections. The
// invalidation happens first so a removed member can never read an old page or
// graph while regeneration is pending. The two rebuilds are independent: a
// relation failure must not prevent the Wiki rebuild.
func (s *Service) refreshProjection(ctx context.Context, tenantID string, knowledgeBase models.KnowledgeBase, reason string) error {
	if s.projection == nil {
		return nil
	}
	if err := s.projection.InvalidateKnowledgeBase(ctx, tenantID, knowledgeBase.ID, reason); err != nil {
		return fmt.Errorf("invalidate knowledge projection: %w", err)
	}
	strategy, err := retrieval.ParseIndexingStrategy(knowledgeBase.IndexingStrategy)
	if err != nil {
		return err
	}
	var rebuildErr error
	if strategy.WikiEnabled {
		if _, err := s.projection.RebuildKnowledgeBase(ctx, tenantID, knowledgeBase.ID); err != nil {
			rebuildErr = errors.Join(rebuildErr, fmt.Errorf("rebuild knowledge projection: %w", err))
		}
	}
	if strategy.GraphEnabled {
		if _, err := s.projection.RebuildRelations(ctx, tenantID, knowledgeBase.ID); err != nil {
			rebuildErr = errors.Join(rebuildErr, fmt.Errorf("rebuild relation projection: %w", err))
		}
	}
	return rebuildErr
}

type modelBindingAudit struct {
	Capability      model.Capability `json:"capability"`
	Model           string           `json:"model"`
	Provider        string           `json:"provider"`
	Version         string           `json:"version"`
	PreviousModel   string           `json:"previousModel"`
	PreviousVersion string           `json:"previousVersion"`
}

type fallbackBindingAudit struct {
	Capability     string   `json:"capability"`
	Models         []string `json:"models"`
	PreviousModels []string `json:"previousModels"`
}

func (s *Service) validateFallbackModels(ctx context.Context, tenantID string, requested []string, requireVision bool) ([]string, error) {
	if len(requested) == 0 {
		return []string{}, nil
	}
	if s.catalog == nil {
		return nil, apperror.Invalidf("model registry is not configured")
	}
	if validator, ok := s.catalog.(FallbackModelCatalog); ok {
		if requireVision {
			return validator.ValidateOCRFallbacks(ctx, tenantID, requested)
		}
		return validator.ValidateChatFallbacks(ctx, tenantID, requested)
	}
	if requireVision {
		return nil, apperror.Invalidf("vision fallback validation is not supported by this model catalog")
	}
	cleaned := make([]string, 0, len(requested))
	seen := make(map[string]struct{}, len(requested))
	for _, raw := range requested {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			return nil, apperror.Invalidf("fallback model %q is listed more than once", name)
		}
		seen[name] = struct{}{}
		if _, err := s.catalog.ResolveBinding(ctx, tenantID, model.CapabilityChat, name); err != nil {
			return nil, err
		}
		cleaned = append(cleaned, name)
	}
	if len(cleaned) > 5 {
		return nil, apperror.Invalidf("at most 5 fallback models may be configured")
	}
	return cleaned, nil
}

func (s *Service) recordFallbackBindingAudit(ctx context.Context, principal authz.Principal, id string, audit fallbackBindingAudit) error {
	encoded, err := json.Marshal(audit)
	if err != nil {
		return fmt.Errorf("encode fallback binding audit: %w", err)
	}
	return s.db.WithContext(ctx).Create(&models.AuditLog{
		TenantID: principal.TenantID, ActorID: principal.SubjectID, Action: "write",
		ResourceType: "model_binding", ResourceID: id, Allowed: true, Reason: "model_fallback_updated: " + string(encoded),
		RequestID: principal.RequestID, IPAddress: principal.IPAddress, UserAgent: principal.UserAgent,
	}).Error
}

func decodeFallbackModels(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" || raw == "null" {
		return []string{}
	}
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return []string{}
	}
	if values == nil {
		return []string{}
	}
	return values
}

func encodeFallbackModels(values []string) string {
	if values == nil {
		values = []string{}
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

// nextModelBinding validates the requested model and reports whether the
// binding changed. An empty request clears the knowledge-base override so the
// row follows the deployment default again.
func (s *Service) nextModelBinding(ctx context.Context, tenantID string, capability model.Capability, requested, currentModel, currentVersion string) (*modelBindingAudit, model.ModelRef, error) {
	requested = strings.TrimSpace(requested)
	next := model.ModelRef{}
	if requested != "" {
		if s.catalog == nil {
			return nil, model.ModelRef{}, apperror.Invalidf("model registry is not configured")
		}
		resolved, err := s.catalog.ResolveBinding(ctx, tenantID, capability, requested)
		if err != nil {
			return nil, model.ModelRef{}, err
		}
		next = resolved
	}
	if next.Model == currentModel && next.Version == currentVersion {
		return nil, next, nil
	}
	return &modelBindingAudit{
		Capability: capability, Model: next.Model, Provider: next.Provider, Version: next.Version,
		PreviousModel: currentModel, PreviousVersion: currentVersion,
	}, next, nil
}

func (s *Service) recordModelBindingAudit(ctx context.Context, principal authz.Principal, id string, audit modelBindingAudit) error {
	encoded, err := json.Marshal(audit)
	if err != nil {
		return fmt.Errorf("encode model binding audit: %w", err)
	}
	return s.db.WithContext(ctx).Create(&models.AuditLog{
		TenantID: principal.TenantID, ActorID: principal.SubjectID, Action: "write",
		ResourceType: "model_binding", ResourceID: id, Allowed: true, Reason: "model_binding_updated: " + string(encoded),
		RequestID: principal.RequestID, IPAddress: principal.IPAddress, UserAgent: principal.UserAgent,
	}).Error
}

func (s *Service) recordIndexingStrategyAudit(ctx context.Context, principal authz.Principal, id, strategy string) error {
	return s.db.WithContext(ctx).Create(&models.AuditLog{
		TenantID: principal.TenantID, ActorID: principal.SubjectID, Action: "write",
		ResourceType: "indexing_strategy", ResourceID: id, Allowed: true, Reason: "indexing_strategy_updated: " + strategy,
		RequestID: principal.RequestID, IPAddress: principal.IPAddress, UserAgent: principal.UserAgent,
	}).Error
}

// recordRetrievalConfigAudit records who changed the knowledge-base retrieval
// parameters and when, which is why the database tier exists rather than a
// plain settings table.
func (s *Service) recordRetrievalConfigAudit(ctx context.Context, principal authz.Principal, id, config string) error {
	return s.db.WithContext(ctx).Create(&models.AuditLog{
		TenantID: principal.TenantID, ActorID: principal.SubjectID, Action: "write",
		ResourceType: "retrieval_config", ResourceID: id, Allowed: true, Reason: "retrieval_config_updated: " + config,
		RequestID: principal.RequestID, IPAddress: principal.IPAddress, UserAgent: principal.UserAgent,
	}).Error
}

func (s *Service) Delete(ctx context.Context, principal authz.Principal, id string) error {
	if _, err := s.authorizedScope(ctx, principal, id, "delete"); err != nil {
		return err
	}
	var (
		abortUploads func(context.Context) error
		blockedHold  bool
		blockedID    string
		blockedCase  string
	)
	// The tenant lock is the same one uploads take, so an in-flight upload
	// either commits before the delete (and is cascaded) or starts after it and
	// fails authorization cleanly instead of hitting a foreign-key error.
	err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		abortUploads = nil
		blockedHold = false
		blockedID = ""
		blockedCase = ""
		if err := persistence.LockTenantXact(tx, principal.TenantID); err != nil {
			return err
		}
		if err := persistence.LockKnowledgeBaseXact(tx, principal.TenantID, id); err != nil {
			return err
		}
		if s.legalHold != nil {
			held, holdID, caseNumber, err := s.legalHold.CheckKnowledgeBaseHold(tenantdb.WithTx(ctx, tx), principal.TenantID, id)
			if err != nil {
				return err
			}
			if held {
				blockedHold = true
				blockedID = holdID
				blockedCase = caseNumber
				return fmt.Errorf("%w: hold=%s case=%s", apperror.ErrLegalHoldActive, holdID, caseNumber)
			}
		}
		if s.uploads != nil {
			abortFn, err := s.uploads.CollectKnowledgeBaseUploadsTx(ctx, tx, principal.TenantID, id)
			if err != nil {
				return fmt.Errorf("collect knowledge base uploads: %w", err)
			}
			abortUploads = abortFn
		}
		result := tenantdb.MustScoped(tx, principal.TenantID).Where("id = ?", id).Delete(&models.KnowledgeBase{})
		if result.Error != nil {
			return fmt.Errorf("delete knowledge base: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return apperror.ErrNotFound
		}
		// knowledge_base_members is a child table without its own tenant_id; the
		// tenant-scoped transaction and RLS policy provide the isolation.
		if err := tx.Where("knowledge_base_id = ?", id).Delete(&models.KnowledgeBaseMember{}).Error; err != nil {
			return fmt.Errorf("delete knowledge base members: %w", err)
		}
		if tx.Migrator().HasTable(&models.FolderACLEntry{}) {
			if err := tenantdb.MustScoped(tx, principal.TenantID).Where("knowledge_base_id = ?", id).Delete(&models.FolderACLEntry{}).Error; err != nil {
				return fmt.Errorf("delete knowledge base folder acl entries: %w", err)
			}
		}
		if tx.Migrator().HasTable(&models.ModelBudgetPolicy{}) {
			if err := tenantdb.MustScoped(tx, principal.TenantID).Where("knowledge_base_id = ?", id).Delete(&models.ModelBudgetPolicy{}).Error; err != nil {
				return fmt.Errorf("delete knowledge base model budget policy: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		if blockedHold && s.legalHold != nil {
			s.legalHold.RecordBlockedKBDeletion(ctx, principal, id, blockedID, blockedCase)
		}
		return err
	}
	bumpErr := s.authz.BumpRevision(ctx, principal.TenantID)
	if abortUploads != nil {
		abortCtx, abortCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		if abortErr := abortUploads(abortCtx); abortErr != nil {
			slog.Warn("knowledge_base_delete_abort_uploads_failed",
				"tenant_id", principal.TenantID,
				"knowledge_base_id", id,
				"error", abortErr,
			)
		}
		abortCancel()
	}
	if s.searchCleaner != nil {
		cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		if cleanErr := s.searchCleaner.DeleteKnowledgeBase(cleanCtx, principal.TenantID, id); cleanErr != nil {
			slog.Error("knowledge_base_delete_search_cleanup_failed",
				"tenant_id", principal.TenantID,
				"knowledge_base_id", id,
				"error", cleanErr,
			)
		}
		cleanCancel()
	}
	return bumpErr
}

func (s *Service) ListMembers(ctx context.Context, principal authz.Principal, id string) ([]models.KnowledgeBaseMember, error) {
	if _, err := s.authorizedScope(ctx, principal, id, "manage_members"); err != nil {
		return nil, err
	}
	var rows []models.KnowledgeBaseMember
	if err := s.db.WithContext(ctx).Where("knowledge_base_id = ?", id).Order("created_at").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list knowledge base members: %w", err)
	}
	return rows, nil
}

func (s *Service) AddMember(ctx context.Context, principal authz.Principal, id string, input AddMemberInput) (models.KnowledgeBaseMember, error) {
	if _, err := s.authorizedScope(ctx, principal, id, "manage_members"); err != nil {
		return models.KnowledgeBaseMember{}, err
	}
	if input.Role != "admin" && input.Role != "editor" && input.Role != "viewer" {
		return models.KnowledgeBaseMember{}, apperror.Invalidf("unsupported knowledge base role")
	}
	var knowledgeBase models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", id).First(&knowledgeBase).Error; err != nil {
		return models.KnowledgeBaseMember{}, apperror.ErrNotFound
	}
	var membership models.Membership
	if err := s.db.WithContext(ctx).First(&membership, "tenant_id = ? AND user_id = ?", knowledgeBase.TenantID, input.UserID).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return models.KnowledgeBaseMember{}, apperror.ErrNotFound
		}
		return models.KnowledgeBaseMember{}, fmt.Errorf("load tenant member: %w", err)
	}
	member := models.KnowledgeBaseMember{KnowledgeBaseID: id, UserID: input.UserID, Role: input.Role}
	if err := tenantdb.InTx(ctx, s.db, knowledgeBase.TenantID, func(tx *gorm.DB) error {
		if err := tx.Save(&member).Error; err != nil {
			return err
		}
		return tenantdb.MustScoped(tx, principal.TenantID).Model(&models.KnowledgeBase{}).Where("id = ?", knowledgeBase.ID).UpdateColumn("acl_version", gorm.Expr("acl_version + 1")).Error
	}); err != nil {
		return models.KnowledgeBaseMember{}, fmt.Errorf("add knowledge base member: %w", err)
	}
	if err := s.authz.BumpRevision(ctx, principal.TenantID); err != nil {
		return models.KnowledgeBaseMember{}, err
	}
	if err := s.projectionInvalidate(ctx, principal.TenantID, id, "membership_changed"); err != nil {
		return models.KnowledgeBaseMember{}, err
	}
	return member, nil
}

func (s *Service) RemoveMember(ctx context.Context, principal authz.Principal, id, userID string) error {
	if _, err := s.authorizedScope(ctx, principal, id, "manage_members"); err != nil {
		return err
	}
	var knowledgeBase models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", id).First(&knowledgeBase).Error; err != nil {
		return apperror.ErrNotFound
	}
	if knowledgeBase.OwnerID == userID {
		return fmt.Errorf("knowledge base owner cannot be removed")
	}
	if err := tenantdb.InTx(ctx, s.db, knowledgeBase.TenantID, func(tx *gorm.DB) error {
		result := tx.Where("knowledge_base_id = ? AND user_id = ?", id, userID).Delete(&models.KnowledgeBaseMember{})
		if result.Error != nil {
			return fmt.Errorf("remove knowledge base member: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return apperror.ErrNotFound
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.KnowledgeBase{}).Where("id = ?", knowledgeBase.ID).UpdateColumn("acl_version", gorm.Expr("acl_version + 1")).Error; err != nil {
			return fmt.Errorf("update acl version: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := s.authz.BumpRevision(ctx, principal.TenantID); err != nil {
		return err
	}
	return s.projectionInvalidate(ctx, principal.TenantID, id, "membership_changed")
}

func (s *Service) projectionInvalidate(ctx context.Context, tenantID, knowledgeBaseID, reason string) error {
	if s.projection == nil {
		return nil
	}
	if err := s.projection.InvalidateKnowledgeBase(ctx, tenantID, knowledgeBaseID, reason); err != nil {
		return fmt.Errorf("invalidate knowledge projection: %w", err)
	}
	return nil
}

func (s *Service) authorizedScope(ctx context.Context, principal authz.Principal, id, action string) (authz.AuthorizationScope, error) {
	scope, err := s.authz.BuildScope(ctx, principal, authz.QueryTarget{KnowledgeBaseID: id})
	if err != nil {
		return authz.AuthorizationScope{}, err
	}
	allowed, err := s.authz.AuthorizeResource(ctx, principal, authz.ResourceTarget{KnowledgeBaseID: id}, action)
	if err != nil {
		return authz.AuthorizationScope{}, err
	}
	if !allowed {
		return authz.AuthorizationScope{}, apperror.ErrForbidden
	}
	return scope, nil
}

func newID(prefix string) (string, error) {
	buffer := make([]byte, 12)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("generate id: %w", err)
	}
	return prefix + "-" + hex.EncodeToString(buffer), nil
}
