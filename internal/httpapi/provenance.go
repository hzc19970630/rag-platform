package httpapi

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/provenance"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
)

type ProvenanceDeps struct {
	Provenance *provenance.Service
}

func RegisterProvenanceRoutes(protected *gin.RouterGroup, deps ProvenanceDeps) {
	group := protected.Group("/provenance")

	group.GET("/answers/:messageId", func(c *gin.Context) {
		if deps.Provenance == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		includeText := parseBoolQuery(c.Query("includeText"))
		res, err := deps.Provenance.GetAnswerProvenance(c.Request.Context(), accessContext(c).Principal, c.Param("messageId"), includeText)
		if err != nil {
			writeError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, views.AnswerProvenance(res))
	})

	group.GET("/answers/:messageId/export", func(c *gin.Context) {
		if deps.Provenance == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		includeText := parseBoolQuery(c.Query("includeText"))
		exported, err := deps.Provenance.ExportAnswerProvenance(c.Request.Context(), accessContext(c).Principal, c.Param("messageId"), c.Query("format"), includeText)
		if err != nil {
			writeError(c, err)
			return
		}
		writeProvenanceExport(c, exported)
	})

	group.GET("/snapshots", func(c *gin.Context) {
		if deps.Provenance == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		atRaw := strings.TrimSpace(c.Query("at"))
		if atRaw == "" {
			writeError(c, apperror.Invalidf("at query parameter (RFC3339 timestamp) is required"))
			return
		}
		at, err := parseComplianceTime(atRaw)
		if err != nil {
			writeError(c, apperror.Invalidf("invalid at timestamp: %v", err))
			return
		}
		query := provenance.PointInTimeQuery{
			KnowledgeBaseID: c.Query("knowledgeBaseId"),
			At:              at,
			DocumentID:      c.Query("documentId"),
			Limit:           intQuery(c, "limit"),
			Offset:          intQuery(c, "offset"),
			IncludeText:     parseBoolQuery(c.Query("includeText")),
		}
		format := strings.ToLower(strings.TrimSpace(c.Query("format")))
		if format == provenance.FormatJSONLD || format == "json-ld" || format == provenance.FormatTurtle || format == "ttl" || format == "rdf" {
			exported, err := deps.Provenance.ExportPointInTimeSnapshot(c.Request.Context(), accessContext(c).Principal, query, format)
			if err != nil {
				writeError(c, err)
				return
			}
			writeProvenanceExport(c, exported)
			return
		}
		if format != "" && format != provenance.FormatJSON {
			writeError(c, apperror.Invalidf("format must be json, jsonld, or turtle"))
			return
		}
		snap, err := deps.Provenance.GetPointInTimeSnapshot(c.Request.Context(), accessContext(c).Principal, query)
		if err != nil {
			writeError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, views.PointInTimeSnapshot(snap))
	})
}

func writeProvenanceExport(c *gin.Context, exported provenance.ExportResult) {
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", sanitizeFilename(exported.Filename)))
	c.Header("X-Provenance-Format", exported.Format)
	if exported.SHA256 != "" {
		c.Header("X-Provenance-SHA256", exported.SHA256)
	}
	if exported.DigestAlg != "" {
		c.Header("X-Provenance-Digest-Alg", exported.DigestAlg)
	}
	if exported.Digest != "" {
		c.Header("X-Provenance-Digest", exported.Digest)
	}
	c.Header("X-Provenance-Signature", exported.Signature)
	c.Header("X-Provenance-Algorithm", exported.SignAlg)
	c.Header("X-Provenance-Signature-Version", persistence.ExportSignatureVersion)
	if exported.SignKID != "" {
		c.Header("X-Provenance-Key-ID", exported.SignKID)
	}
	c.Header("X-Provenance-Node-Count", strconv.Itoa(exported.NodeCount))
	c.Header("X-Provenance-Generated-At", exported.GeneratedAt.UTC().Format(time.RFC3339Nano))
	c.Data(http.StatusOK, exported.ContentType, exported.Body)
}

func parseBoolQuery(raw string) bool {
	v := strings.ToLower(strings.TrimSpace(raw))
	return v == "true" || v == "1" || v == "yes"
}
