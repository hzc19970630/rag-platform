package views

import (
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/knowledgebase"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
)

func KnowledgeBase(row models.KnowledgeBase) httpapi.KnowledgeBase {
	return httpapi.KnowledgeBase{
		ID:                 row.ID,
		TenantID:           row.TenantID,
		OwnerID:            row.OwnerID,
		Name:               row.Name,
		Description:        row.Description,
		EmbeddingModel:     row.EmbeddingModel,
		EmbeddingDimension: row.EmbeddingDimension,
		ACLVersion:         row.ACLVersion,
		RetrievalConfig:    row.RetrievalConfig,
		IndexingStrategy:   row.IndexingStrategy,
		TableQAEnabled:     row.TableQAEnabled,
		PresetName:         row.PresetName,
		PresetVersion:      row.PresetVersion,
		CreatedAt:          row.CreatedAt,
		UpdatedAt:          row.UpdatedAt,
	}
}

func KnowledgeBases(rows []models.KnowledgeBase) []httpapi.KnowledgeBase {
	items := make([]httpapi.KnowledgeBase, 0, len(rows))
	for _, row := range rows {
		items = append(items, KnowledgeBase(row))
	}
	return items
}

func KnowledgeBaseMember(row models.KnowledgeBaseMember) httpapi.KnowledgeBaseMember {
	return httpapi.KnowledgeBaseMember{
		KnowledgeBaseID: row.KnowledgeBaseID,
		UserID:          row.UserID,
		Role:            row.Role,
		CreatedAt:       row.CreatedAt,
		UpdatedAt:       row.UpdatedAt,
	}
}

func KnowledgeBaseMembers(rows []models.KnowledgeBaseMember) []httpapi.KnowledgeBaseMember {
	items := make([]httpapi.KnowledgeBaseMember, 0, len(rows))
	for _, row := range rows {
		items = append(items, KnowledgeBaseMember(row))
	}
	return items
}

func CreateKnowledgeBaseInput(input httpapi.KnowledgeBaseCreateRequest) knowledgebase.CreateInput {
	return knowledgebase.CreateInput{Name: input.Name, Description: input.Description, PresetName: input.PresetName, PresetVersion: input.PresetVersion}
}

func UpdateKnowledgeBaseInput(input httpapi.KnowledgeBaseUpdateRequest) knowledgebase.UpdateInput {
	result := knowledgebase.UpdateInput{
		Name:               input.Name,
		Description:        input.Description,
		EmbeddingModel:     input.EmbeddingModel,
		EmbeddingDimension: input.EmbeddingDimension,
		ChatModel:          input.ChatModel,
		RerankModel:        input.RerankModel,
		ChatFallbackModels: input.ChatFallbackModels,
		OCRFallbackModels:  input.OCRFallbackModels,
		TableQAEnabled:     input.TableQAEnabled,
	}
	if input.RetrievalConfig != nil {
		override := ParamsOverride(*input.RetrievalConfig)
		result.RetrievalConfig = &override
	}
	if input.IndexingStrategy != nil {
		strategy := IndexingStrategyInput(*input.IndexingStrategy)
		result.IndexingStrategy = &strategy
	}
	return result
}

func AddKnowledgeBaseMemberInput(input httpapi.KnowledgeBaseMemberCreateRequest) knowledgebase.AddMemberInput {
	return knowledgebase.AddMemberInput{UserID: input.UserID, Role: input.Role}
}

func KnowledgeBaseConfiguration(view knowledgebase.KnowledgeBaseConfigurationV1) httpapi.KnowledgeBaseConfiguration {
	return httpapi.KnowledgeBaseConfiguration{
		SchemaVersion:    view.SchemaVersion,
		KnowledgeBaseID:  view.KnowledgeBaseID,
		ACLVersion:       view.ACLVersion,
		IndexingStrategy: IndexingStrategy(view.IndexingStrategy),
		Retrieval:        RetrievalConfiguration(view.Retrieval),
		ModelBinding:     ModelBinding(view.ModelBinding),
		ReadOnly:         ReadOnlySystemConfiguration(view.ReadOnly),
		PresetName:       view.PresetName,
		PresetVersion:    view.PresetVersion,
	}
}

func ModelBinding(view knowledgebase.ModelBindingV1) httpapi.ModelBinding {
	entry := func(item knowledgebase.ModelBindingEntryV1) httpapi.ModelBindingEntry {
		return httpapi.ModelBindingEntry{Model: item.Model, Version: item.Version, Source: item.Source}
	}
	return httpapi.ModelBinding{
		Chat:                entry(view.Chat),
		Rerank:              entry(view.Rerank),
		Embedding:           entry(view.Embedding),
		EmbeddingDimension:  view.EmbeddingDimension,
		EmbeddingLocked:     view.EmbeddingLocked,
		EmbeddingLockReason: view.EmbeddingLockReason,
		ChatFallbacks:       cloneStrings(view.ChatFallbacks),
		OCRFallbacks:        cloneStrings(view.OCRFallbacks),
	}
}

func RetrievalConfiguration(view knowledgebase.RetrievalConfigurationV1) httpapi.RetrievalConfiguration {
	return httpapi.RetrievalConfiguration{
		GlobalDefaults:        RetrievalParams(view.GlobalDefaults),
		TenantOverride:        RetrievalOverride(view.TenantOverride),
		KnowledgeBaseOverride: RetrievalOverride(view.KnowledgeBaseOverride),
		Effective:             RetrievalParams(view.Effective),
		Sources:               cloneMap(view.Sources),
		Schema:                ConfigFieldDefinitions(view.Schema),
		Fields:                ConfigFieldStates(view.Fields),
	}
}

func RetrievalParams(view knowledgebase.RetrievalParamsV1) httpapi.RetrievalParams {
	return httpapi.RetrievalParams{
		TopK:                 view.TopK,
		EmbeddingTopK:        view.EmbeddingTopK,
		KeywordTopK:          view.KeywordTopK,
		VectorThreshold:      view.VectorThreshold,
		KeywordThreshold:     view.KeywordThreshold,
		RerankEnabled:        view.RerankEnabled,
		RerankTopK:           view.RerankTopK,
		RerankThreshold:      view.RerankThreshold,
		VectorEFSearch:       view.VectorEFSearch,
		VectorOversample:     view.VectorOversample,
		VectorIterativeScan:  view.VectorIterativeScan,
		ContextTokenLimit:    view.ContextTokenLimit,
		AdjacentExpansion:    view.AdjacentExpansion,
		MaxAdjacentChunks:    view.MaxAdjacentChunks,
		MaxPerDocument:       view.MaxPerDocument,
		RRFK:                 view.RRFK,
		ExpansionScoreFactor: view.ExpansionScoreFactor,
	}
}

func IndexingStrategy(view retrieval.IndexingStrategy) httpapi.IndexingStrategy {
	return httpapi.IndexingStrategy{
		VectorEnabled:        view.VectorEnabled,
		KeywordEnabled:       view.KeywordEnabled,
		WikiEnabled:          view.WikiEnabled,
		GraphEnabled:         view.GraphEnabled,
		RequiredCapabilities: cloneStrings(view.RequiredCapabilities),
	}
}

func IndexingStrategyInput(input httpapi.IndexingStrategy) retrieval.IndexingStrategy {
	return retrieval.IndexingStrategy{
		VectorEnabled:        input.VectorEnabled,
		KeywordEnabled:       input.KeywordEnabled,
		WikiEnabled:          input.WikiEnabled,
		GraphEnabled:         input.GraphEnabled,
		RequiredCapabilities: cloneStrings(input.RequiredCapabilities),
	}
}

func RetrievalOverride(view retrieval.ParamsOverride) httpapi.RetrievalConfigOverride {
	return httpapi.RetrievalConfigOverride{
		TopK:                 view.TopK,
		EmbeddingTopK:        view.EmbeddingTopK,
		KeywordTopK:          view.KeywordTopK,
		VectorThreshold:      view.VectorThreshold,
		KeywordThreshold:     view.KeywordThreshold,
		RerankEnabled:        view.RerankEnabled,
		RerankTopK:           view.RerankTopK,
		RerankThreshold:      view.RerankThreshold,
		VectorEFSearch:       view.VectorEFSearch,
		VectorOversample:     view.VectorOversample,
		VectorIterativeScan:  view.VectorIterativeScan,
		ContextTokenLimit:    view.ContextTokenLimit,
		AdjacentExpansion:    view.AdjacentExpansion,
		MaxAdjacentChunks:    view.MaxAdjacentChunks,
		MaxPerDocument:       view.MaxPerDocument,
		RRFK:                 view.RRFK,
		ExpansionScoreFactor: view.ExpansionScoreFactor,
	}
}

func ParamsOverride(view httpapi.RetrievalConfigOverride) retrieval.ParamsOverride {
	return retrieval.ParamsOverride{
		TopK:                 view.TopK,
		EmbeddingTopK:        view.EmbeddingTopK,
		KeywordTopK:          view.KeywordTopK,
		VectorThreshold:      view.VectorThreshold,
		KeywordThreshold:     view.KeywordThreshold,
		RerankEnabled:        view.RerankEnabled,
		RerankTopK:           view.RerankTopK,
		RerankThreshold:      view.RerankThreshold,
		VectorEFSearch:       view.VectorEFSearch,
		VectorOversample:     view.VectorOversample,
		VectorIterativeScan:  view.VectorIterativeScan,
		ContextTokenLimit:    view.ContextTokenLimit,
		AdjacentExpansion:    view.AdjacentExpansion,
		MaxAdjacentChunks:    view.MaxAdjacentChunks,
		MaxPerDocument:       view.MaxPerDocument,
		RRFK:                 view.RRFK,
		ExpansionScoreFactor: view.ExpansionScoreFactor,
	}
}

func ReadOnlySystemConfiguration(view knowledgebase.ReadOnlySystemConfigurationV1) httpapi.ReadOnlySystemConfiguration {
	return httpapi.ReadOnlySystemConfiguration{
		Embedding: httpapi.ReadOnlyEmbedding{
			Source: view.Embedding.Source, Model: view.Embedding.Model, Dimension: view.Embedding.Dimension,
		},
		Chunking: httpapi.ReadOnlyChunking{
			Size: view.Chunking.Size, Overlap: view.Chunking.Overlap,
			SplitMarkers: view.Chunking.SplitMarkers, MinSize: view.Chunking.MinSize,
		},
		Chat:   httpapi.ReadOnlyChat{Source: view.Chat.Source, Model: view.Chat.Model},
		Rerank: httpapi.ReadOnlyRerank{Source: view.Rerank.Source, Model: view.Rerank.Model},
		Parser: httpapi.ReadOnlyParser{Version: view.Parser.Version, SupportedFormats: cloneStrings(view.Parser.SupportedFormats)},
	}
}

func FolderACLEntry(row models.FolderACLEntry) httpapi.FolderACLEntry {
	return folderACLEntryWithName(row, "")
}

func folderACLEntryWithName(row models.FolderACLEntry, principalName string) httpapi.FolderACLEntry {
	pType := row.EffectivePrincipalType()
	pID := row.EffectivePrincipalID()
	uid := ""
	if pType == models.FolderACLPrincipalUser {
		uid = pID
	}
	return httpapi.FolderACLEntry{
		TenantID:        row.TenantID,
		KnowledgeBaseID: row.KnowledgeBaseID,
		FolderID:        row.FolderID,
		PrincipalType:   pType,
		PrincipalID:     pID,
		PrincipalName:   principalName,
		UserID:          uid,
		Role:            row.Role,
		CreatedAt:       row.CreatedAt,
		UpdatedAt:       row.UpdatedAt,
	}
}

func FolderACLView(view knowledgebase.FolderACLView) httpapi.FolderACLEntryList {
	items := make([]httpapi.FolderACLEntry, 0, len(view.Items))
	for _, item := range view.Items {
		key := item.EffectivePrincipalType() + ":" + item.EffectivePrincipalID()
		items = append(items, folderACLEntryWithName(item, view.PrincipalNames[key]))
	}
	inherited := make([]httpapi.InheritedFolderACLEntry, 0, len(view.Inherited))
	for _, row := range view.Inherited {
		inherited = append(inherited, httpapi.InheritedFolderACLEntry{
			SourceFolderID:   row.SourceFolderID,
			SourceFolderName: row.SourceFolderName,
			SourceFolderPath: row.SourceFolderPath,
			PrincipalType:    row.PrincipalType,
			PrincipalID:      row.PrincipalID,
			PrincipalName:    row.PrincipalName,
			UserID:           row.UserID,
			Role:             row.Role,
		})
	}
	return httpapi.FolderACLEntryList{
		FolderID:        view.FolderID,
		KnowledgeBaseID: view.KnowledgeBaseID,
		Items:           items,
		Inherited:       inherited,
	}
}

func KnowledgeBaseFolderACLList(rows []knowledgebase.KnowledgeBaseFolderACL) httpapi.KnowledgeBaseFolderACLList {
	items := make([]httpapi.KnowledgeBaseFolderACLItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, httpapi.KnowledgeBaseFolderACLItem{
			Entry:      folderACLEntryWithName(row.Entry, row.PrincipalName),
			FolderName: row.FolderName,
			FolderPath: row.FolderPath,
		})
	}
	return httpapi.KnowledgeBaseFolderACLList{Items: items}
}

func SetFolderACLInput(request httpapi.FolderACLUpsertRequest) knowledgebase.FolderACLInput {
	return knowledgebase.FolderACLInput{
		UserID:        request.UserID,
		PrincipalType: request.PrincipalType,
		PrincipalID:   request.PrincipalID,
		Role:          request.Role,
	}
}

func cloneMap(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	result := make(map[string]string, len(values))
	for key, value := range values {
		result[key] = value
	}
	return result
}
