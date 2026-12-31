package knowledgeprojection

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection/relation"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/relationstore"
	"gorm.io/gorm"
)

// persistSnapshot writes one immutable graph snapshot. Relations without a
// valid source chunk are dropped and counted; they never reach a snapshot.
func (s *Service) persistSnapshot(ctx context.Context, run *models.ProjectionRun, knowledgeBase models.KnowledgeBase, packages []ingestion.EvidencePackage, projection RelationProjectionPackage, now time.Time) error {
	if s.store == nil {
		return fmt.Errorf("relation store is not configured")
	}
	chunks := evidenceSourceMap(packages)
	entities := make(map[string]ExtractedEntity, len(projection.Entities))
	for _, entity := range projection.Entities {
		entities[entity.Key] = entity
	}
	keptRelations := make([]ExtractedRelation, 0, len(projection.Relations))
	dropped := 0
	for _, relation := range projection.Relations {
		sources := filterSources(relation.SourceChunkIDs, chunks)
		if len(sources) == 0 {
			dropped++
			continue
		}
		relation.SourceChunkIDs = sources
		keptRelations = append(keptRelations, relation)
		// A relation endpoint must exist even when the model omitted it.
		for _, key := range []string{relation.SubjectKey, relation.ObjectKey} {
			if _, ok := entities[key]; !ok {
				entities[key] = ExtractedEntity{Key: key, Name: key}
			}
		}
	}
	if len(keptRelations) == 0 {
		return apperror.Terminalf("unsourced_relations", "every extracted relation lacked a source chunk")
	}

	snapshotID := stableID("gs", knowledgeBase.ID, run.ID)
	entityIDs := make(map[string]string, len(entities))
	for key := range entities {
		entityIDs[key] = stableID("ge", snapshotID, key)
	}
	keys := make([]string, 0, len(entities))
	for key := range entities {
		keys = append(keys, key)
	}
	sortStrings(keys)

	entityRows := make([]relationstore.Entity, 0, len(entities))
	aliasRows := make([]relationstore.Alias, 0)
	for _, key := range keys {
		entity := entities[key]
		entityRows = append(entityRows, relationstore.Entity{
			ID: entityIDs[key], TenantID: knowledgeBase.TenantID, KnowledgeBaseID: knowledgeBase.ID,
			CanonicalKey: key, Name: entity.Name, EntityType: entity.Type,
			Properties: entity.Properties, ACLVersion: knowledgeBase.ACLVersion,
		})
		seenAliases := map[string]bool{}
		for _, alias := range entity.Aliases {
			normalized := relation.NormalizeEntityKey(alias)
			if normalized == "" || normalized == key || seenAliases[normalized] {
				continue
			}
			seenAliases[normalized] = true
			rule := entity.AliasRules[normalized]
			if rule == "" {
				rule = "declared_alias"
			}
			mergedKey := ""
			if rule == "normalized_merge" {
				mergedKey = normalized
			}
			aliasRows = append(aliasRows, relationstore.Alias{
				TenantID: knowledgeBase.TenantID, KnowledgeBaseID: knowledgeBase.ID,
				EntityID: entityIDs[key], Alias: alias, Normalized: normalized,
				Rule: rule, MergedKey: mergedKey, CreatedAt: now,
			})
		}
	}

	relationRows := make([]relationstore.Relation, 0, len(keptRelations))
	sourceRows := make([]relationstore.Source, 0)
	for _, relation := range keptRelations {
		relationID := stableID("gr", snapshotID, relation.SubjectKey, strings.ToLower(relation.Predicate), relation.ObjectKey)
		confidence := relation.Confidence
		if confidence <= 0 {
			confidence = 1
		}
		relationRows = append(relationRows, relationstore.Relation{
			ID: relationID, TenantID: knowledgeBase.TenantID, KnowledgeBaseID: knowledgeBase.ID,
			SubjectID: entityIDs[relation.SubjectKey], Predicate: relation.Predicate, ObjectID: entityIDs[relation.ObjectKey],
			Properties: relation.Properties, Confidence: confidence, ACLVersion: knowledgeBase.ACLVersion,
		})
		for _, chunkID := range relation.SourceChunkIDs {
			chunk, ok := chunks[chunkID]
			if !ok {
				continue
			}
			sourceRows = append(sourceRows, relationstore.Source{
				TenantID: knowledgeBase.TenantID, KnowledgeBaseID: knowledgeBase.ID,
				RelationID: relationID, DocumentID: chunk.documentID, DocumentVersionID: chunk.documentVersionID,
				ChunkID: chunkID, SourcePath: chunk.sourcePath, HeadingPath: chunk.headingPath, PageNumber: chunk.pageNumber,
			})
		}
	}

	var stats struct {
		Entities                 int `json:"entities"`
		Relations                int `json:"relations"`
		Aliases                  int `json:"aliases"`
		DroppedUnsourcedRelation int `json:"droppedUnsourcedRelations"`
		Chunks                   int `json:"chunks"`
	}
	stats.Entities = len(entityRows)
	stats.Relations = len(relationRows)
	stats.Aliases = len(aliasRows)
	stats.DroppedUnsourcedRelation = dropped
	for _, relation := range keptRelations {
		stats.Chunks += len(relation.SourceChunkIDs)
	}
	statsJSON, err := json.Marshal(stats)
	if err != nil {
		return fmt.Errorf("encode graph stats: %w", err)
	}

	if err := s.store.ReplaceRunSnapshot(ctx, relationstore.SnapshotWrite{
		Snapshot: relationstore.Snapshot{
			ID: snapshotID, TenantID: knowledgeBase.TenantID, KnowledgeBaseID: knowledgeBase.ID,
			ProjectionRunID: run.ID, Status: models.GraphSnapshotBuilding, SourceHash: run.SourceHash,
			ACLVersion: knowledgeBase.ACLVersion, TargetEpoch: run.TargetEpoch,
			Model: s.relation.Model(), PromptVersion: s.relation.PromptVersion(),
			Stats: string(statsJSON), CreatedAt: now, UpdatedAt: now,
		},
		Entities: entityRows, Aliases: aliasRows, Relations: relationRows, Sources: sourceRows,
	}); err != nil {
		return err
	}
	return tenantdb.InTx(ctx, s.db, run.TenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, run.TenantID).Model(&models.ProjectionRun{}).Where("id = ?", run.ID).Updates(map[string]any{
			"acl_version": knowledgeBase.ACLVersion, "model": s.relation.Model(), "prompt_version": s.relation.PromptVersion(),
			"error_code": "", "error_message": "", "updated_at": now,
		}).Error
	})
}

func (s *Service) loadRunSnapshot(ctx context.Context, runID string) (*relationstore.Snapshot, error) {
	if s.store == nil {
		return nil, fmt.Errorf("relation store is not configured")
	}
	return s.store.SnapshotByRun(ctx, runID)
}

// validateSnapshotSources enforces the release gate: every relation has at
// least one source and every source is still the current, evidence-ready chunk.
func (s *Service) validateSnapshotSources(ctx context.Context, snapshotID string) error {
	if s.store == nil {
		return fmt.Errorf("relation store is not configured")
	}
	refs, err := s.store.SourceRefs(ctx, snapshotID)
	if err != nil {
		return err
	}
	if refs.SourcelessRelations > 0 {
		return apperror.Terminalf("untraceable_relation", "%d relations have no source chunk", refs.SourcelessRelations)
	}
	valid, err := s.currentEvidence(ctx, refs.Refs)
	if err != nil {
		return err
	}
	invalid := 0
	for _, ref := range refs.Refs {
		if !valid[sourceKey(ref.RelationID, ref.ChunkID)] {
			invalid++
		}
	}
	if invalid > 0 {
		return apperror.Terminalf("stale_relation_source", "%d relation sources are no longer current evidence", invalid)
	}
	return nil
}

type evidenceChunkSource struct {
	documentID        string
	documentVersionID string
	sourcePath        string
	headingPath       string
	pageNumber        int
}

func evidenceSourceMap(packages []ingestion.EvidencePackage) map[string]evidenceChunkSource {
	result := map[string]evidenceChunkSource{}
	for _, pkg := range packages {
		for _, chunk := range pkg.Chunks {
			result[chunk.ID] = evidenceChunkSource{
				documentID: pkg.DocumentID, documentVersionID: pkg.DocumentVersionID,
				sourcePath: chunk.SourcePath, headingPath: chunk.HeadingPath, pageNumber: chunk.PageNumber,
			}
		}
	}
	return result
}

func filterSources(ids []string, allowed map[string]evidenceChunkSource) []string {
	seen := map[string]bool{}
	var result []string
	for _, id := range ids {
		if _, ok := allowed[id]; !ok || seen[id] {
			continue
		}
		seen[id] = true
		result = append(result, id)
	}
	return result
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}
