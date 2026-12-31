package httpapi

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/compliance"
	"github.com/hzc19970630/rag-platform/internal/dlp"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
)

type ComplianceDeps struct {
	Authorization *authz.Service
	Compliance    *compliance.Service
	DLP           *dlp.Service
	Metrics       *observability.Registry
}

func RegisterComplianceHardeningRoutes(protected *gin.RouterGroup, deps ComplianceDeps) {
	protected.POST("/audit/verify", func(c *gin.Context) {
		if deps.Authorization == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		res, err := deps.Authorization.VerifyAuditChain(c.Request.Context(), accessContext(c).Principal)
		if err != nil {
			writeError(c, err)
			return
		}
		if !res.Valid && deps.Metrics != nil {
			deps.Metrics.Inc("audit_chain_verify_failures_total", nil)
		}
		c.JSON(http.StatusOK, views.AuditChainVerify(res))
	})

	protected.GET("/audit/export", func(c *gin.Context) {
		if deps.Authorization == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		query := authz.AuditExportQuery{
			ActorID:      c.Query("actorId"),
			Action:       c.Query("action"),
			ResourceType: c.Query("resourceType"),
			ResourceID:   c.Query("resourceId"),
			Format:       c.Query("format"),
			Limit:        intQuery(c, "limit"),
		}
		if raw := strings.TrimSpace(c.Query("allowed")); raw != "" {
			allowed := raw == "true" || raw == "1"
			query.Allowed = &allowed
		}
		if fromRaw := strings.TrimSpace(c.Query("from")); fromRaw != "" {
			t, err := parseComplianceTime(fromRaw)
			if err != nil {
				writeError(c, apperror.Invalidf("invalid from timestamp: %v", err))
				return
			}
			query.From = &t
		}
		if toRaw := strings.TrimSpace(c.Query("to")); toRaw != "" {
			t, err := parseComplianceTime(toRaw)
			if err != nil {
				writeError(c, apperror.Invalidf("invalid to timestamp: %v", err))
				return
			}
			query.To = &t
		}
		exported, err := deps.Authorization.ExportAudit(c.Request.Context(), accessContext(c).Principal, query)
		if err != nil {
			writeError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", sanitizeFilename(exported.Filename)))
		if exported.SHA256 != "" {
			c.Header("X-Audit-Export-SHA256", exported.SHA256)
		}
		if exported.DigestAlg != "" {
			c.Header("X-Audit-Export-Digest-Alg", exported.DigestAlg)
		}
		if exported.Digest != "" {
			c.Header("X-Audit-Export-Digest", exported.Digest)
		}
		c.Header("X-Audit-Export-Signature", exported.Signature)
		c.Header("X-Audit-Export-Algorithm", exported.SignAlg)
		if exported.SignatureVersion != "" {
			c.Header("X-Audit-Export-Signature-Version", exported.SignatureVersion)
		}
		if exported.SignKID != "" {
			c.Header("X-Audit-Export-Key-ID", exported.SignKID)
		}
		c.Header("X-Audit-Export-Count", strconv.FormatInt(exported.Count, 10))
		c.Header("X-Audit-Chain-Head-Seq", strconv.FormatInt(exported.HeadSeq, 10))
		c.Header("X-Audit-Chain-Head-Hash", exported.HeadHash)
		c.Header("X-Audit-Export-Truncated", strconv.FormatBool(exported.Truncated))
		c.Data(http.StatusOK, exported.ContentType, exported.Body)
	})

	comp := protected.Group("/compliance")
	comp.GET("/status", func(c *gin.Context) {
		if deps.Compliance == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		status, err := deps.Compliance.Status(c.Request.Context(), accessContext(c).Principal)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.ComplianceStatus(status))
	})

	comp.POST("/kms/rotate-credentials", func(c *gin.Context) {
		if deps.Compliance == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		report, err := deps.Compliance.RotateCredentials(c.Request.Context(), accessContext(c).Principal)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.KMSRotationReport(report))
	})

	comp.GET("/dlp-policies", func(c *gin.Context) {
		if deps.DLP == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		rows, err := deps.DLP.ListPolicies(c.Request.Context(), accessContext(c).Principal)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, httpapi.DLPPolicyList{Items: views.DLPPolicies(rows)})
	})

	comp.PUT("/dlp-policies", func(c *gin.Context) {
		if deps.DLP == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		var input httpapi.DLPPolicyUpsertRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		saved, err := deps.DLP.UpsertPolicy(c.Request.Context(), accessContext(c).Principal, toDLPUpsertInput(input))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.DLPPolicy(saved))
	})

	comp.DELETE("/dlp-policies/:id", func(c *gin.Context) {
		if deps.DLP == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		if err := deps.DLP.DeletePolicy(c.Request.Context(), accessContext(c).Principal, c.Param("id")); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	comp.POST("/dlp/test", func(c *gin.Context) {
		if deps.DLP == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		var input httpapi.DLPTestRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		var candidate *dlp.PolicySpec
		if input.Policy != nil {
			spec := toDLPPolicySpec(*input.Policy)
			candidate = &spec
		}
		res, err := deps.DLP.DryRun(c.Request.Context(), accessContext(c).Principal, input.KnowledgeBaseID, input.Text, candidate)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.DLPTest(res))
	})

	comp.GET("/egress-policy", func(c *gin.Context) {
		if deps.Compliance == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		view, err := deps.Compliance.GetEgressPolicy(c.Request.Context(), accessContext(c).Principal)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.EgressPolicy(view))
	})

	comp.PUT("/egress-policy", func(c *gin.Context) {
		if deps.Compliance == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		var input httpapi.EgressPolicyUpsertRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		view, err := deps.Compliance.UpsertEgressPolicy(c.Request.Context(), accessContext(c).Principal, compliance.EgressPolicyInput{
			Enabled:        input.Enabled,
			AllowedHosts:   input.AllowedHosts,
			DenyPrivateIPs: input.DenyPrivateIPs,
			RequireHTTPS:   input.RequireHTTPS,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.EgressPolicy(view))
	})

	comp.POST("/egress/check", func(c *gin.Context) {
		if deps.Compliance == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if !requireSessionCredential(c) {
			return
		}
		var input httpapi.EgressCheckRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		decision, err := deps.Compliance.CheckEgress(c.Request.Context(), accessContext(c).Principal, input.URL)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.EgressCheck(decision))
	})
}

func toDLPUpsertInput(in httpapi.DLPPolicyUpsertRequest) dlp.UpsertInput {
	spec := toDLPPolicySpec(in)
	return dlp.UpsertInput{
		KnowledgeBaseID: in.KnowledgeBaseID,
		Enabled:         spec.Enabled,
		Mode:            spec.Mode,
		ApplyOnIngest:   spec.ApplyOnIngest,
		ApplyOnQuery:    spec.ApplyOnQuery,
		ApplyOnOutput:   spec.ApplyOnOutput,
		BuiltinRules:    spec.BuiltinRules,
		CustomRules:     spec.CustomRules,
	}
}

func toDLPPolicySpec(in httpapi.DLPPolicyUpsertRequest) dlp.PolicySpec {
	builtins := make([]dlp.BuiltinRuleConfig, 0, len(in.BuiltinRules))
	for _, r := range in.BuiltinRules {
		builtins = append(builtins, dlp.BuiltinRuleConfig{ID: r.ID, Enabled: r.Enabled, Action: r.Action})
	}
	var customs []dlp.CustomRuleConfig
	if in.CustomRules != nil {
		customs = make([]dlp.CustomRuleConfig, 0, len(*in.CustomRules))
		for _, r := range *in.CustomRules {
			customs = append(customs, dlp.CustomRuleConfig{
				Name: r.Name, Pattern: r.Pattern, Action: r.Action, Replacement: r.Replacement, Enabled: r.Enabled,
			})
		}
	}
	return dlp.PolicySpec{
		Enabled:       in.Enabled,
		Mode:          in.Mode,
		ApplyOnIngest: in.ApplyOnIngest,
		ApplyOnQuery:  in.ApplyOnQuery,
		ApplyOnOutput: in.ApplyOnOutput,
		BuiltinRules:  builtins,
		CustomRules:   customs,
	}
}

func parseComplianceTime(raw string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("expected RFC3339 or YYYY-MM-DD")
}
