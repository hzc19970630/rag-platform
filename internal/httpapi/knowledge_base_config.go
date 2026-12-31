package httpapi

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/configschema"
	"github.com/hzc19970630/rag-platform/internal/knowledgebase"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
)

// readOnlySystemConfiguration projects the non-secret environment/YAML surface.
// It deliberately carries no model endpoints, credentials or object keys.
func readOnlySystemConfiguration(cfg config.Config) knowledgebase.ReadOnlySystemConfigurationV1 {
	parserVersion := strings.TrimSpace(cfg.ParserVersion)
	if parserVersion == "" {
		parserVersion = config.DefaultParserVersion
	}
	return knowledgebase.ReadOnlySystemConfigurationV1{
		Embedding: knowledgebase.ReadOnlyEmbeddingV1{Source: cfg.Embedding.Source, Model: cfg.Embedding.Model, Dimension: cfg.Embedding.Dimension},
		Chunking:  knowledgebase.ReadOnlyChunkingV1{Size: cfg.Chunk.Size, Overlap: cfg.Chunk.Overlap, SplitMarkers: strings.Join(cfg.Chunk.Markers, ","), MinSize: cfg.Chunk.MinSize},
		Chat:      knowledgebase.ReadOnlyChatV1{Source: cfg.Chat.Source, Model: cfg.Chat.Model},
		Rerank:    knowledgebase.ReadOnlyRerankV1{Source: cfg.Rerank.Source, Model: cfg.Rerank.Model},
		Parser:    knowledgebase.ReadOnlyParserV1{Version: parserVersion, SupportedFormats: append([]string(nil), cfg.SupportedFormats...)},
	}
}

func RegisterKnowledgeBaseConfigRoutes(protected *gin.RouterGroup, cfg config.Config, deps KnowledgeBaseDeps, mw MiddlewareDeps, logger *slog.Logger) {
	byID := protected.Group("/knowledge-bases/:id")
	byID.GET("/configuration", func(c *gin.Context) {
		view, err := deps.KnowledgeBase.ConfigurationWithTenant(
			c.Request.Context(),
			accessContext(c).Principal,
			c.Param("id"),
			retrieval.Params(cfg.Retrieval),
			cfg.RetrievalTier(),
			readOnlySystemConfiguration(cfg),
		)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.KnowledgeBaseConfiguration(view))
	})

	byID.PUT("/retrieval-config", func(c *gin.Context) {
		// Validate the schema-keyed document before decoding it into the typed
		// override, so a typo or an unknown parameter is rejected instead of
		// silently dropped by encoding/json.
		var values map[string]json.RawMessage
		if err := c.ShouldBindJSON(&values); err != nil {
			writeError(c, err)
			return
		}
		if values == nil {
			values = map[string]json.RawMessage{}
		}
		if err := configschema.Validate(configschema.DomainRetrieval, values); err != nil {
			writeError(c, err)
			return
		}
		encoded, err := json.Marshal(values)
		if err != nil {
			writeError(c, err)
			return
		}
		var input httpapi.RetrievalConfigOverride
		if err := json.Unmarshal(encoded, &input); err != nil {
			writeError(c, err)
			return
		}
		if _, err := deps.KnowledgeBase.ReplaceRetrievalConfig(c.Request.Context(), accessContext(c).Principal, c.Param("id"), views.ParamsOverride(input)); err != nil {
			writeError(c, err)
			return
		}
		view, err := deps.KnowledgeBase.ConfigurationWithTenant(
			c.Request.Context(),
			accessContext(c).Principal,
			c.Param("id"),
			retrieval.Params(cfg.Retrieval),
			cfg.RetrievalTier(),
			readOnlySystemConfiguration(cfg),
		)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.KnowledgeBaseConfiguration(view))
	})

}
