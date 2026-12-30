package httpapi

import (
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/accessreview"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
)

type AccessReviewDeps struct {
	AccessReview *accessreview.Service
}

func RegisterAccessReviewRoutes(protected *gin.RouterGroup, deps AccessReviewDeps, mw MiddlewareDeps) {
	group := protected.Group("/access-reviews")
	group.GET("/findings", func(c *gin.Context) {
		if deps.AccessReview == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		report, err := deps.AccessReview.Findings(c.Request.Context(), accessContext(c).Principal, intQuery(c, "inactiveDays"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.AccessReviewFindings(report))
	})
	group.GET("/export", func(c *gin.Context) {
		if deps.AccessReview == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		result, err := deps.AccessReview.Export(
			c.Request.Context(),
			accessContext(c).Principal,
			c.Query("format"),
			c.Query("campaignId"),
			intQuery(c, "inactiveDays"),
		)
		if err != nil {
			writeError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", sanitizeFilename(result.Filename)))
		c.Data(http.StatusOK, result.ContentType, result.Body)
	})
	group.GET("", func(c *gin.Context) {
		if deps.AccessReview == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		rows, err := deps.AccessReview.ListCampaigns(c.Request.Context(), accessContext(c).Principal, c.Query("status"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, httpapi.AccessReviewCampaignList{Items: views.AccessReviewCampaigns(rows)})
	})
	group.POST("", func(c *gin.Context) {
		if deps.AccessReview == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		var input httpapi.AccessReviewCampaignCreateRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		campaign, err := deps.AccessReview.CreateCampaign(c.Request.Context(), accessContext(c).Principal, accessreview.CreateCampaignInput{
			Name:        input.Name,
			Description: input.Description,
			ScopeType:   input.ScopeType,
			ScopeID:     input.ScopeID,
			Cycle:       input.Cycle,
			ReviewerID:  input.ReviewerID,
			DueAt:       input.DueAt,
			StaleDays:   input.StaleDays,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusCreated, views.AccessReviewCampaign(campaign))
	})
	group.GET("/:id", func(c *gin.Context) {
		if deps.AccessReview == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		campaign, items, err := deps.AccessReview.GetCampaign(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, httpapi.AccessReviewCampaignDetail{
			Campaign: views.AccessReviewCampaign(campaign),
			Items:    views.AccessReviewItems(items),
		})
	})
	group.POST("/:id/items/:itemId/decision", func(c *gin.Context) {
		if deps.AccessReview == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		var input httpapi.AccessReviewDecisionRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		item, err := deps.AccessReview.DecideItem(c.Request.Context(), accessContext(c).Principal, c.Param("id"), c.Param("itemId"), accessreview.DecideItemInput{
			Decision:           input.Decision,
			Reason:             input.Reason,
			ExceptionExpiresAt: input.ExceptionExpiresAt,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.AccessReviewItem(item))
	})
	group.POST("/:id/complete", func(c *gin.Context) {
		if deps.AccessReview == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		campaign, err := deps.AccessReview.CompleteCampaign(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.AccessReviewCampaign(campaign))
	})
	group.POST("/:id/cancel", func(c *gin.Context) {
		if deps.AccessReview == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		campaign, err := deps.AccessReview.CancelCampaign(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.AccessReviewCampaign(campaign))
	})
}
