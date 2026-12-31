package views

import (
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
)

// ModelProvider maps one stored provider to the admin wire shape. Credentials
// never cross this boundary; APIKeySet only says whether one is stored.
func ModelProvider(provider modelregistry.Provider) httpapi.ModelProvider {
	models := make([]httpapi.ModelCatalogEntry, 0, len(provider.Models))
	for _, entry := range provider.Models {
		models = append(models, httpapi.ModelCatalogEntry{
			ID: entry.ID, ProviderID: provider.ID, Provider: provider.Name,
			Model: entry.Model, DisplayName: entry.DisplayName, Capability: string(entry.Capability),
			Version: entry.Version, Dimension: entry.Dimension, Source: "provider", Enabled: entry.Enabled,
			SupportsTools: entry.SupportsTools, SupportsVision: entry.SupportsVision,
			InputCostPerMillionUSD:  entry.InputCostPerMillionUSD,
			OutputCostPerMillionUSD: entry.OutputCostPerMillionUSD,
		})
	}
	return httpapi.ModelProvider{
		ID: provider.ID, Name: provider.Name, Kind: provider.Kind, BaseURL: provider.BaseURL,
		APIKeySet: provider.APIKeySet, HealthURL: provider.HealthURL, RerankProtocol: provider.RerankProtocol,
		Enabled: provider.Enabled, CreatedAt: provider.CreatedAt, UpdatedAt: provider.UpdatedAt, Models: models,
	}
}

func ModelProviders(providers []modelregistry.Provider) []httpapi.ModelProvider {
	items := make([]httpapi.ModelProvider, 0, len(providers))
	for _, provider := range providers {
		items = append(items, ModelProvider(provider))
	}
	return items
}

// ModelCatalog merges deployment and provider models for settings forms.
func ModelCatalog(models []modelregistry.CatalogModel) httpapi.ModelCatalog {
	items := make([]httpapi.ModelCatalogEntry, 0, len(models))
	for _, entry := range models {
		items = append(items, httpapi.ModelCatalogEntry{
			ID: entry.ID, ProviderID: entry.ProviderID, Provider: entry.Provider,
			Model: entry.Model, DisplayName: entry.DisplayName, Capability: string(entry.Capability),
			Version: entry.Version, Dimension: entry.Dimension, Source: entry.Source, Enabled: entry.Enabled,
			SupportsTools: entry.SupportsTools, SupportsVision: entry.SupportsVision,
			InputCostPerMillionUSD:  entry.InputCostPerMillionUSD,
			OutputCostPerMillionUSD: entry.OutputCostPerMillionUSD,
		})
	}
	return httpapi.ModelCatalog{Items: items}
}

// ModelProviderInput converts the whole-provider request into the domain shape.
func ModelProviderInput(input httpapi.ModelProviderUpsertRequest) modelregistry.ProviderInput {
	entries := make([]modelregistry.CatalogEntryInput, 0, len(input.Models))
	for _, entry := range input.Models {
		entries = append(entries, modelregistry.CatalogEntryInput{
			Model: entry.Model, DisplayName: entry.DisplayName, Capability: entry.Capability,
			Version: entry.Version, Dimension: entry.Dimension, Enabled: entry.Enabled,
			SupportsTools: entry.SupportsTools, SupportsVision: entry.SupportsVision,
			InputCostPerMillionUSD:  entry.InputCostPerMillionUSD,
			OutputCostPerMillionUSD: entry.OutputCostPerMillionUSD,
		})
	}
	return modelregistry.ProviderInput{
		Name: input.Name, Kind: input.Kind, BaseURL: input.BaseURL, APIKey: input.APIKey,
		HealthURL: input.HealthURL, RerankProtocol: input.RerankProtocol, Enabled: input.Enabled, Models: entries,
	}
}

func ModelProviderTestResult(result modelregistry.ProviderTestResult) httpapi.ModelProviderTestResult {
	return httpapi.ModelProviderTestResult{Healthy: result.Healthy, Error: result.Error, CheckedAt: result.CheckedAt}
}

func VisionModelSetting(setting modelregistry.VisionModelSetting) httpapi.VisionModelSetting {
	return httpapi.VisionModelSetting{
		Mode: setting.Mode, Model: setting.Model,
		EffectiveModel: setting.EffectiveModel, EffectiveSource: setting.EffectiveSource,
		DeploymentModel: setting.DeploymentModel,
		OfflineMode:     setting.OfflineMode, OfflineEngine: setting.OfflineEngine,
	}
}

func ModelBudgetPolicy(policy modelregistry.BudgetPolicy) httpapi.ModelBudgetPolicy {
	return httpapi.ModelBudgetPolicy{
		ID:                  policy.ID,
		TenantID:            policy.TenantID,
		KnowledgeBaseID:     policy.KnowledgeBaseID,
		KnowledgeBaseName:   policy.KnowledgeBaseName,
		DailyTokenWarn:      policy.DailyTokenWarn,
		DailyTokenLimit:     policy.DailyTokenLimit,
		MonthlyTokenWarn:    policy.MonthlyTokenWarn,
		MonthlyTokenLimit:   policy.MonthlyTokenLimit,
		DailyCostWarnUSD:    policy.DailyCostWarnUSD,
		DailyCostLimitUSD:   policy.DailyCostLimitUSD,
		MonthlyCostWarnUSD:  policy.MonthlyCostWarnUSD,
		MonthlyCostLimitUSD: policy.MonthlyCostLimitUSD,
		Enabled:             policy.Enabled,
		CreatedAt:           policy.CreatedAt,
		UpdatedAt:           policy.UpdatedAt,
	}
}

func ModelBudgetPolicies(policies []modelregistry.BudgetPolicy) []httpapi.ModelBudgetPolicy {
	items := make([]httpapi.ModelBudgetPolicy, 0, len(policies))
	for _, policy := range policies {
		items = append(items, ModelBudgetPolicy(policy))
	}
	return items
}

func ModelBudgetPolicyInput(input httpapi.ModelBudgetPolicyUpsertRequest) modelregistry.BudgetPolicyInput {
	return modelregistry.BudgetPolicyInput{
		KnowledgeBaseID:     input.KnowledgeBaseID,
		DailyTokenWarn:      input.DailyTokenWarn,
		DailyTokenLimit:     input.DailyTokenLimit,
		MonthlyTokenWarn:    input.MonthlyTokenWarn,
		MonthlyTokenLimit:   input.MonthlyTokenLimit,
		DailyCostWarnUSD:    input.DailyCostWarnUSD,
		DailyCostLimitUSD:   input.DailyCostLimitUSD,
		MonthlyCostWarnUSD:  input.MonthlyCostWarnUSD,
		MonthlyCostLimitUSD: input.MonthlyCostLimitUSD,
		Enabled:             input.Enabled,
	}
}

func ModelUsageSummaryResponse(report modelregistry.ModelUsageSummaryReport) httpapi.ModelUsageSummaryResponse {
	totals := func(t modelregistry.UsageTotals) httpapi.ModelUsageTotals {
		return httpapi.ModelUsageTotals{
			PromptTokens:     t.PromptTokens,
			CompletionTokens: t.CompletionTokens,
			TotalTokens:      t.TotalTokens,
			EstimatedCostUSD: t.EstimatedCostUSD,
			RequestCount:     t.RequestCount,
			FallbackCount:    t.FallbackCount,
		}
	}
	byKB := make([]httpapi.KnowledgeBaseModelUsage, 0, len(report.ByKnowledgeBase))
	for _, item := range report.ByKnowledgeBase {
		byKB = append(byKB, httpapi.KnowledgeBaseModelUsage{
			KnowledgeBaseID:   item.KnowledgeBaseID,
			KnowledgeBaseName: item.KnowledgeBaseName,
			DailyTokens:       item.DailyTokens,
			MonthlyTokens:     item.MonthlyTokens,
			WindowTokens:      item.WindowTokens,
			DailyCostUSD:      item.DailyCostUSD,
			MonthlyCostUSD:    item.MonthlyCostUSD,
			WindowCostUSD:     item.WindowCostUSD,
			RequestCount:      item.RequestCount,
			FallbackCount:     item.FallbackCount,
		})
	}
	byModel := make([]httpapi.ModelUsageByModel, 0, len(report.ByModel))
	for _, item := range report.ByModel {
		byModel = append(byModel, httpapi.ModelUsageByModel{
			Model:          item.Model,
			Provider:       item.Provider,
			Operation:      item.Operation,
			DailyTokens:    item.DailyTokens,
			MonthlyTokens:  item.MonthlyTokens,
			WindowTokens:   item.WindowTokens,
			DailyCostUSD:   item.DailyCostUSD,
			MonthlyCostUSD: item.MonthlyCostUSD,
			WindowCostUSD:  item.WindowCostUSD,
			RequestCount:   item.RequestCount,
			FallbackCount:  item.FallbackCount,
		})
	}
	statuses := make([]httpapi.ModelBudgetStatus, 0, len(report.BudgetStatuses))
	for _, st := range report.BudgetStatuses {
		alerts := make([]httpapi.ModelBudgetAlert, 0, len(st.Alerts))
		for _, alert := range st.Alerts {
			alerts = append(alerts, httpapi.ModelBudgetAlert{
				Scope:           alert.Scope,
				KnowledgeBaseID: alert.KnowledgeBaseID,
				Window:          alert.Window,
				Metric:          alert.Metric,
				Level:           alert.Level,
				Current:         alert.Current,
				Threshold:       alert.Threshold,
			})
		}
		statuses = append(statuses, httpapi.ModelBudgetStatus{
			Policy:         ModelBudgetPolicy(st.Policy),
			DailyTokens:    st.DailyTokens,
			MonthlyTokens:  st.MonthlyTokens,
			DailyCostUSD:   st.DailyCostUSD,
			MonthlyCostUSD: st.MonthlyCostUSD,
			Status:         st.Status,
			Alerts:         alerts,
		})
	}
	return httpapi.ModelUsageSummaryResponse{
		WindowDays:      report.WindowDays,
		Today:           totals(report.Today),
		Month:           totals(report.Month),
		Window:          totals(report.Window),
		ByKnowledgeBase: byKB,
		ByModel:         byModel,
		BudgetStatuses:  statuses,
	}
}
