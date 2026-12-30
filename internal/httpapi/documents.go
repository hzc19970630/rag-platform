package httpapi

import (
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
)

func RegisterDocumentRoutes(protected *gin.RouterGroup, cfg config.Config, deps IngestionDeps, mw MiddlewareDeps, logger *slog.Logger) {
	protected.POST(documentUploadPath, func(c *gin.Context) {
		// The global JSON cap skips multipart, so the upload route bounds the
		// envelope itself before FormFile parses it into memory or temp files.
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, cfg.MaxFileBytes+maxMultipartEnvelopeBytes)
		file, header, err := c.Request.FormFile("file")
		if err != nil {
			writeError(c, err)
			return
		}
		defer file.Close()
		content, err := io.ReadAll(io.LimitReader(file, cfg.MaxFileBytes+1))
		if err != nil {
			writeError(c, err)
			return
		}
		if int64(len(content)) > cfg.MaxFileBytes {
			writeError(c, apperror.Invalidf("file exceeds maximum size"))
			return
		}
		idempotencyKey := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
		result, err := deps.Ingestion.Upload(c.Request.Context(), accessContext(c).Principal, ingestion.UploadInput{
			KnowledgeBaseID: c.Param("id"),
			DocumentID:      c.PostForm("document_id"),
			FolderID:        c.PostForm("folder_id"),
			TagIDs:          splitCSV(c.PostForm("tag_ids")),
			TagNames:        splitCSV(c.PostForm("tag_names")),
			Filename:        header.Filename,
			MimeType:        header.Header.Get("Content-Type"),
			Content:         content,
			IdempotencyKey:  idempotencyKey,
			RequestID:       c.GetHeader("X-Request-ID"),
			TraceID:         c.GetHeader("X-Trace-ID"),
			ActorID:         accessContext(c).Principal.SubjectID,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, views.UploadResult(result))
	})

	protected.GET("/knowledge-bases/:id/documents", func(c *gin.Context) {
		filter := ingestion.DocumentFilter{FolderID: strings.TrimSpace(c.Query("folder_id")), TagIDs: splitCSV(c.Query("tag_ids"))}
		page, err := deps.Ingestion.ListDocuments(c.Request.Context(), accessContext(c).Principal,
			c.Param("id"), filter, c.Query("cursor"), intQuery(c, "limit"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.DocumentPage(page))
	})

	protected.GET("/documents/:id", func(c *gin.Context) {
		result, err := deps.Ingestion.Get(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.DocumentView(result))
	})

	protected.DELETE("/documents/:id", func(c *gin.Context) {
		if err := deps.Ingestion.Delete(c.Request.Context(), accessContext(c).Principal, c.Param("id")); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	protected.GET("/knowledge-bases/:id/tables", func(c *gin.Context) {
		rows, err := deps.Ingestion.ListTableAssets(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, httpapi.TableAssetList{Items: views.TableAssets(rows)})
	})
	protected.POST("/knowledge-bases/:id/tables/query", func(c *gin.Context) {
		var input httpapi.TableQueryRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		filters := make([]ingestion.TableFilter, 0, len(input.Filters))
		for _, filter := range input.Filters {
			filters = append(filters, ingestion.TableFilter{Column: filter.Column, Op: filter.Op, Value: filter.Value})
		}
		result, err := deps.Ingestion.QueryTable(c.Request.Context(), accessContext(c).Principal, c.Param("id"), ingestion.TableQuery{
			AssetID: input.AssetID, Filters: filters, OrderBy: input.OrderBy, Desc: input.Desc, Limit: input.Limit,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.TableQueryResult(result))
	})
	protected.POST("/knowledge-bases/:id/tables/ask", func(c *gin.Context) {
		var input httpapi.TableAskRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		filters := make([]ingestion.TableFilter, 0, len(input.Filters))
		for _, filter := range input.Filters {
			filters = append(filters, ingestion.TableFilter{Column: filter.Column, Op: filter.Op, Value: filter.Value})
		}
		result, err := deps.Ingestion.AskTable(c.Request.Context(), accessContext(c).Principal, c.Param("id"), ingestion.TableAskInput{
			Question: input.Question, AssetID: input.AssetID, Filters: filters, Limit: input.Limit,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.TableAskResult(result))
	})
	protected.POST("/knowledge-bases/:id/tables/ask/sql", func(c *gin.Context) {
		var input httpapi.TableAskSQLRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		result, err := deps.Ingestion.AskTableSQL(c.Request.Context(), accessContext(c).Principal, c.Param("id"), ingestion.TableAskSQLInput{
			Question: input.Question, AssetID: input.AssetID, Preview: input.Preview,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.TableAskSQLResult(result))
	})
	protected.POST("/knowledge-bases/:id/tables/sql", func(c *gin.Context) {
		var input httpapi.TableSQLRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		result, err := deps.Ingestion.QueryTableSQL(c.Request.Context(), accessContext(c).Principal, c.Param("id"), ingestion.TableSQLQuery{
			AssetID: input.AssetID, SQL: input.SQL, Params: input.Params, Preview: input.Preview, Limit: input.Limit,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.TableSQLResult(result))
	})

	documents := protected.Group("/documents/:id")
	documents.GET("/preview", func(c *gin.Context) {
		source, err := deps.Ingestion.SourceDocument(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		// The body streams for as long as the client reads it; release any
		// active request transaction before the first response byte.
		if err := tenantdb.CommitRequestTx(c.Request.Context()); err != nil {
			if source.Body != nil {
				_ = source.Body.Close()
			}
			writeError(c, err)
			return
		}
		writeSourcePreview(c, source)
	})
	documents.GET("/content", func(c *gin.Context) {
		preview, err := deps.Ingestion.Preview(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.DocumentPreview(preview))
	})
	documents.GET("/chunks", func(c *gin.Context) {
		page, err := deps.Ingestion.Chunks(c.Request.Context(), accessContext(c).Principal, c.Param("id"), intQuery(c, "cursor"), intQuery(c, "limit"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.ChunkPage(page))
	})
	documents.GET("/status", func(c *gin.Context) {
		status, err := deps.Ingestion.Status(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.DocumentStatus(status))
	})
	documents.GET("/index-estimate", func(c *gin.Context) {
		estimate, err := deps.Ingestion.IndexEstimate(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.DocumentIndexEstimate(estimate))
	})
	documents.GET("/ocr-review", func(c *gin.Context) {
		review, err := deps.Ingestion.GetOCRReview(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.DocumentOCRReview(review))
	})
	documents.GET("/pages/:page/image", func(c *gin.Context) {
		pageNumber, ok := parsePositivePageParam(c)
		if !ok {
			return
		}
		image, err := deps.Ingestion.RenderDocumentPage(c.Request.Context(), accessContext(c).Principal, c.Param("id"), pageNumber)
		if err != nil {
			writeError(c, err)
			return
		}
		if err := tenantdb.CommitRequestTx(c.Request.Context()); err != nil {
			writeError(c, err)
			return
		}
		writeOCRPageImage(c, image)
	})
	documents.POST("/pages/:page/ocr-retry", func(c *gin.Context) {
		pageNumber, ok := parsePositivePageParam(c)
		if !ok {
			return
		}
		result, err := deps.Ingestion.RetryDocumentPageOCR(c.Request.Context(), accessContext(c).Principal, c.Param("id"), pageNumber)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, views.OCRPageRetryResult(result))
	})
	documents.POST("/index-mode", func(c *gin.Context) {
		var input httpapi.DocumentIndexModeRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		if _, err := deps.Ingestion.SetIndexMode(c.Request.Context(), accessContext(c).Principal, c.Param("id"), input.Mode); err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, httpapi.StartResult{Started: 1})
	})

	protected.GET("/chunks/:chunkID", func(c *gin.Context) {
		revision := 0
		if rawRevision := strings.TrimSpace(c.Query("revision")); rawRevision != "" {
			parsed, err := strconv.Atoi(rawRevision)
			if err != nil || parsed <= 0 {
				writeError(c, apperror.Invalidf("revision must be a positive integer"))
				return
			}
			revision = parsed
		}
		chunk, err := deps.Ingestion.ChunkDetailRevision(c.Request.Context(), accessContext(c).Principal, c.Param("chunkID"), revision)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.Chunk(chunk))
	})
	protected.GET("/chunks/:chunkID/revisions", func(c *gin.Context) {
		page, err := deps.Ingestion.ListChunkRevisions(c.Request.Context(), accessContext(c).Principal, c.Param("chunkID"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.ChunkRevisionPage(page))
	})
	protected.POST("/chunks/:chunkID/revisions", func(c *gin.Context) {
		var input httpapi.ChunkEditRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		chunk, err := deps.Ingestion.EditChunk(c.Request.Context(), accessContext(c).Principal, c.Param("chunkID"), ingestion.EditChunkInput{
			Content:          input.Content,
			Reason:           input.Reason,
			ExpectedRevision: input.ExpectedRevision,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.Chunk(chunk))
	})
	protected.POST("/chunks/:chunkID/revisions/:revision/activate", func(c *gin.Context) {
		revision, err := strconv.Atoi(strings.TrimSpace(c.Param("revision")))
		if err != nil || revision <= 0 {
			writeError(c, apperror.Invalidf("revision must be a positive integer"))
			return
		}
		chunk, err := deps.Ingestion.ActivateChunkRevision(c.Request.Context(), accessContext(c).Principal, c.Param("chunkID"), revision)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.Chunk(chunk))
	})

	documents.GET("/versions", func(c *gin.Context) {
		page, err := deps.Ingestion.ListVersions(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.DocumentVersionPage(page))
	})
	documents.POST("/reparse", func(c *gin.Context) {
		result, err := deps.Ingestion.Reparse(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, views.UploadResult(result))
	})
	documents.POST("/tables/rebuild", func(c *gin.Context) {
		result, err := deps.Ingestion.RebuildTables(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, views.UploadResult(result))
	})
	documents.POST("/versions/:versionID/activate", func(c *gin.Context) {
		view, err := deps.Ingestion.ActivateVersion(c.Request.Context(), accessContext(c).Principal, c.Param("id"), c.Param("versionID"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.DocumentView(view))
	})
	documents.POST("/restore", func(c *gin.Context) {
		document, err := deps.Ingestion.Restore(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.DocumentEnvelope(document))
	})
	documents.POST("/purge", func(c *gin.Context) {
		if err := deps.Ingestion.Purge(c.Request.Context(), accessContext(c).Principal, c.Param("id")); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})
}

func parsePositivePageParam(c *gin.Context) (int, bool) {
	pageNumber, err := strconv.Atoi(strings.TrimSpace(c.Param("page")))
	if err != nil || pageNumber <= 0 {
		writeError(c, apperror.Invalidf("page must be a positive integer"))
		return 0, false
	}
	return pageNumber, true
}
