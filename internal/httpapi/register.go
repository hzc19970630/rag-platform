package httpapi

import (
	"log/slog"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/internal/config"
)

// RegisterRoutes composes every resource surface. cmd/api calls this once;
// route ownership is by resource, not by delivery milestone. Each handler gets
// only the service slice it owns.
func RegisterRoutes(router *gin.Engine, cfg config.Config, deps RouteDeps, logger *slog.Logger) {
	mw := MiddlewareDeps{
		Identity: deps.Identity, Authorization: deps.Authorization, Limiter: deps.Limiter,
		Ops: deps.Ops, Metrics: deps.Metrics,
	}
	api := router.Group("/api/v1")
	protected := api.Group("")
	protected.Use(authenticationMiddleware(cfg, mw))

	registerAuthRoutes(api, protected, cfg, AuthDeps{Identity: deps.Identity, Authorization: deps.Authorization}, mw, logger)
	RegisterSCIMRoutes(api, protected, cfg, AuthDeps{Identity: deps.Identity, Authorization: deps.Authorization}, mw, logger)
	RegisterDepartmentRoutes(protected, DepartmentDeps{Identity: deps.Identity})
	RegisterKnowledgeBaseRoutes(protected, cfg, KnowledgeBaseDeps{KnowledgeBase: deps.KnowledgeBase}, mw, logger)
	RegisterKnowledgeBaseConfigRoutes(protected, cfg, KnowledgeBaseDeps{KnowledgeBase: deps.KnowledgeBase}, mw, logger)
	RegisterDocumentRoutes(protected, cfg, IngestionDeps{Ingestion: deps.Ingestion}, mw, logger)
	RegisterUploadRoutes(protected, cfg, IngestionDeps{Ingestion: deps.Ingestion}, mw, logger)
	RegisterKnowledgeSpaceRoutes(protected, cfg, IngestionDeps{Ingestion: deps.Ingestion}, mw, logger)
	RegisterConversationRoutes(protected, cfg, ConversationDeps{Authorization: deps.Authorization, Conversation: deps.Conversation, Retrieval: deps.Retrieval, Quality: deps.Quality, Metrics: deps.Metrics}, mw, logger)
	RegisterConnectorRoutes(protected, cfg, DataSourceDeps{DataSources: deps.DataSources}, mw, logger)
	RegisterWikiProjectionRoutes(protected, cfg, ProjectionDeps{Projection: deps.Projection}, mw, logger)
	RegisterGraphProjectionRoutes(protected, cfg, ProjectionDeps{Projection: deps.Projection}, mw, logger)
	RegisterOperationsRoutes(protected, cfg, OperationsDeps{Ingestion: deps.Ingestion, Ops: deps.Ops, Queue: deps.Queue, Tasks: deps.Tasks, Metrics: deps.Metrics, Models: deps.Models, Quality: deps.Quality}, mw, logger)
	RegisterTenantRoutes(protected, TenantDeps{Tenant: deps.Tenant}, mw)
	RegisterConfigurationRoutes(protected, ConfigurationDeps{TenantConfig: deps.TenantConfig, Health: deps.ConfigHealth, Preview: deps.ConfigPreview}, mw)
	RegisterModelRoutes(protected, ModelDeps{Models: deps.Models}, mw)
	RegisterEmbeddingMigrationRoutes(protected, EmbeddingMigrationDeps{Embeddings: deps.Embeddings}, mw)
	RegisterPresetRoutes(protected, PresetDeps{Catalog: deps.Presets}, mw)
	RegisterAccessReviewRoutes(protected, AccessReviewDeps{AccessReview: deps.AccessReview}, mw)
	RegisterLegalHoldRoutes(protected, LegalHoldDeps{LegalHold: deps.LegalHold}, mw)
	RegisterComplianceHardeningRoutes(protected, ComplianceDeps{
		Authorization: deps.Authorization, Compliance: deps.Compliance, DLP: deps.DLP, Metrics: deps.Metrics,
	})
	RegisterProvenanceRoutes(protected, ProvenanceDeps{Provenance: deps.Provenance})
	RegisterMCPRemoteRoutes(api, cfg, MCPRemoteDeps{
		Identity: deps.Identity, Authorization: deps.Authorization, KnowledgeBase: deps.KnowledgeBase,
		Ingestion: deps.Ingestion, Retrieval: deps.Retrieval, Conversation: deps.Conversation,
		Ops: deps.Ops, Metrics: deps.Metrics, Limiter: deps.Limiter, Prompts: deps.Prompts,
	}, logger)

	openaiProtected := router.Group("/v1")
	openaiProtected.Use(authenticationMiddleware(cfg, mw))
	RegisterOpenAIRoutes(openaiProtected, cfg, OpenAIDeps{
		KnowledgeBase: deps.KnowledgeBase,
		Conversation:  deps.Conversation,
		Metrics:       deps.Metrics,
	}, logger)
}
