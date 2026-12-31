package httpapi

import (
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/legalhold"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
)

type LegalHoldDeps struct {
	LegalHold *legalhold.Service
}

func RegisterLegalHoldRoutes(protected *gin.RouterGroup, deps LegalHoldDeps, mw MiddlewareDeps) {
	holds := protected.Group("/legal-holds")
	holds.GET("", func(c *gin.Context) {
		if deps.LegalHold == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		rows, err := deps.LegalHold.ListHolds(c.Request.Context(), accessContext(c).Principal, c.Query("status"), c.Query("caseNumber"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, httpapi.LegalHoldList{Items: views.LegalHolds(rows)})
	})
	holds.POST("", func(c *gin.Context) {
		if deps.LegalHold == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		var input httpapi.LegalHoldCreateRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		hold, err := deps.LegalHold.CreateHold(c.Request.Context(), accessContext(c).Principal, legalhold.CreateHoldInput{
			ScopeType:   input.ScopeType,
			ScopeID:     input.ScopeID,
			CaseNumber:  input.CaseNumber,
			Reason:      input.Reason,
			Custodian:   input.Custodian,
			StartsAt:    input.StartsAt,
			EndsAt:      input.EndsAt,
			DualControl: input.DualControl,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusCreated, views.LegalHold(hold))
	})
	holds.GET("/:id", func(c *gin.Context) {
		if deps.LegalHold == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		hold, err := deps.LegalHold.GetHold(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.LegalHold(hold))
	})
	holds.POST("/:id/release", func(c *gin.Context) {
		if deps.LegalHold == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		var input httpapi.LegalHoldReleaseRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		hold, err := deps.LegalHold.ReleaseHold(c.Request.Context(), accessContext(c).Principal, c.Param("id"), legalhold.ReleaseHoldInput{
			Reason: input.Reason,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.LegalHold(hold))
	})

	policies := protected.Group("/retention-policies")
	policies.GET("", func(c *gin.Context) {
		if deps.LegalHold == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		rows, err := deps.LegalHold.ListRetentionPolicies(c.Request.Context(), accessContext(c).Principal)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, httpapi.RetentionPolicyList{Items: views.RetentionPolicies(rows)})
	})
	policies.PUT("", func(c *gin.Context) {
		if deps.LegalHold == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		var input httpapi.RetentionPolicyUpsertRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		policy, err := deps.LegalHold.UpsertRetentionPolicy(c.Request.Context(), accessContext(c).Principal, legalhold.RetentionPolicyInput{
			KnowledgeBaseID:    input.KnowledgeBaseID,
			RetentionDays:      input.RetentionDays,
			ExpiryAction:       input.ExpiryAction,
			AutoExpireDays:     input.AutoExpireDays,
			DualControlRelease: input.DualControlRelease,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.RetentionPolicy(policy))
	})

	exports := protected.Group("/ediscovery/exports")
	exports.GET("", func(c *gin.Context) {
		if deps.LegalHold == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		rows, err := deps.LegalHold.ListExports(c.Request.Context(), accessContext(c).Principal, c.Query("status"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, httpapi.EDiscoveryExportList{Items: views.EDiscoveryExports(rows)})
	})
	exports.POST("", func(c *gin.Context) {
		if deps.LegalHold == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		var input httpapi.EDiscoveryExportCreateRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		exportJob, err := deps.LegalHold.CreateExport(c.Request.Context(), accessContext(c).Principal, legalhold.CreateExportInput{
			LegalHoldID:     input.LegalHoldID,
			CaseNumber:      input.CaseNumber,
			Custodian:       input.Custodian,
			KnowledgeBaseID: input.KnowledgeBaseID,
			DocumentIDs:     input.DocumentIDs,
			DateFrom:        input.DateFrom,
			DateTo:          input.DateTo,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, views.EDiscoveryExport(exportJob))
	})
	exports.GET("/:id", func(c *gin.Context) {
		if deps.LegalHold == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		exportJob, err := deps.LegalHold.GetExport(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.EDiscoveryExport(exportJob))
	})
	exports.POST("/:id/download-link", func(c *gin.Context) {
		if deps.LegalHold == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		link, err := deps.LegalHold.IssueDownloadLink(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.EDiscoveryDownloadLink(link))
	})
	exports.GET("/:id/download", func(c *gin.Context) {
		if deps.LegalHold == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		dl, err := deps.LegalHold.OpenExportDownload(c.Request.Context(), accessContext(c).Principal, c.Param("id"), c.Query("token"))
		if err != nil {
			writeError(c, err)
			return
		}
		defer dl.Body.Close()
		c.Header("Cache-Control", "no-store")
		c.Header("Content-Type", "application/zip")
		c.Header("Content-Disposition", contentDisposition("attachment", dl.Filename))
		digestAlg := strings.ToLower(strings.TrimSpace(dl.DigestAlg))
		if digestAlg == "" {
			digestAlg = cryptoagile.DigestAlgorithm(cryptoagile.DefaultProfile())
		}
		c.Header("X-Bundle-Digest-Alg", digestAlg)
		if dl.BundleSHA256 != "" {
			c.Header("X-Bundle-Digest", dl.BundleSHA256)
			if digestAlg == cryptoagile.DigestAlgSHA256 {
				c.Header("X-Bundle-SHA256", dl.BundleSHA256)
			}
		}
		if dl.SizeBytes > 0 {
			c.Header("Content-Length", strconv.FormatInt(dl.SizeBytes, 10))
		}
		c.Status(http.StatusOK)
		_, _ = io.Copy(c.Writer, dl.Body)
	})
}
