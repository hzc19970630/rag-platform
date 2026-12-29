package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	contract "github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
)

// RegisterKnowledgeSpaceRoutes owns the folder tree, manual tags and batch
// document actions. Authorization stays at the knowledge-base role until B6-b
// introduces the resource-level seam.
func RegisterKnowledgeSpaceRoutes(protected *gin.RouterGroup, cfg config.Config, deps IngestionDeps, mw MiddlewareDeps, logger *slog.Logger) {
	protected.GET("/knowledge-bases/:id/folders", func(c *gin.Context) {
		rows, err := deps.Ingestion.ListFolders(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.FolderList(rows))
	})

	protected.POST("/knowledge-bases/:id/folders", func(c *gin.Context) {
		var input contract.FolderCreateRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		row, err := deps.Ingestion.CreateFolder(c.Request.Context(), accessContext(c).Principal, c.Param("id"), input.Name, input.ParentID)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusCreated, views.Folder(row))
	})

	protected.PATCH("/folders/:folderID", func(c *gin.Context) {
		var input contract.FolderUpdateRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		row, err := deps.Ingestion.UpdateFolder(c.Request.Context(), accessContext(c).Principal, c.Param("folderID"), ingestion.FolderUpdate{
			Name: input.Name, ParentID: input.ParentID,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.Folder(row))
	})

	protected.DELETE("/folders/:folderID", func(c *gin.Context) {
		if err := deps.Ingestion.DeleteFolder(c.Request.Context(), accessContext(c).Principal, c.Param("folderID"), c.Query("recursive") == "true"); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	protected.GET("/knowledge-bases/:id/tags", func(c *gin.Context) {
		rows, err := deps.Ingestion.ListTags(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.TagList(rows))
	})

	protected.POST("/knowledge-bases/:id/tags", func(c *gin.Context) {
		var input contract.TagCreateRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		row, err := deps.Ingestion.CreateTag(c.Request.Context(), accessContext(c).Principal, c.Param("id"), input.Name)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusCreated, views.Tag(row))
	})

	protected.PATCH("/tags/:tagID", func(c *gin.Context) {
		var input contract.TagUpdateRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		row, err := deps.Ingestion.UpdateTag(c.Request.Context(), accessContext(c).Principal, c.Param("tagID"), input.Name)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.Tag(row))
	})

	protected.DELETE("/tags/:tagID", func(c *gin.Context) {
		if err := deps.Ingestion.DeleteTag(c.Request.Context(), accessContext(c).Principal, c.Param("tagID")); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	protected.POST("/knowledge-bases/:id/documents/batch", func(c *gin.Context) {
		var input contract.BatchDocumentsRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		access := accessContext(c)
		if access.Principal.CredentialType == "api_key" && len(access.Principal.APIKeyAllowedMCPTools) > 0 {
			actionTool := batchActionToMCPTool(input.Action)
			if actionTool == "" || !mcptools.AllowsWriteTool(access.Principal.APIKeyAllowedMCPTools, access.Principal.Capabilities, access.Principal.CredentialType, cfg.MCP.WriteToolsEnabled, actionTool) {
				deniedName := actionTool
				if deniedName == "" {
					deniedName = "batch:" + strings.TrimSpace(input.Action)
				}
				if mw.Authorization != nil {
					auditCtx, cancel := context.WithTimeout(tenantdb.WithTenant(c.Request.Context(), access.Principal.TenantID), 2*time.Second)
					_ = mw.Authorization.RecordMCPToolDenied(auditCtx, access.Principal, deniedName, routePathForAudit(c))
					cancel()
				}
				writeError(c, newMCPToolDeniedError(deniedName))
				return
			}
		}
		results, err := deps.Ingestion.BatchDocuments(c.Request.Context(), access.Principal, c.Param("id"), ingestion.BatchInput{
			Action: input.Action, DocumentIDs: input.DocumentIDs, FolderID: strings.TrimSpace(input.FolderID), TagIDs: input.TagIDs,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.BatchResults(results))
	})
}

func batchActionToMCPTool(action string) string {
	switch strings.TrimSpace(action) {
	case ingestion.BatchMove:
		return mcptools.MoveDocuments
	case ingestion.BatchTag:
		return mcptools.TagDocuments
	case ingestion.BatchUntag:
		return mcptools.UntagDocuments
	default:
		return ""
	}
}

func splitCSV(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}
