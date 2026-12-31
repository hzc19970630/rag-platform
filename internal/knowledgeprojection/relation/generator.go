package relation

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/contracts/projectioncache"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/token"
	"github.com/hzc19970630/rag-platform/internal/prompts"
)

const (
	// maxRelationChunksPerCall is the hard upper bound on chunks per model call.
	maxRelationChunksPerCall = 8
	// defaultRelationCharsPerCall bounds the prompt by content size. Dense
	// documents (a 500-rune page per chunk) would otherwise send ~4k runes in
	// one request and exceed slow gateways' latency budget.
	defaultRelationCharsPerCall = 1500
)

// BudgetGovernance enforces tenant/KB model budgets and records token usage
// for relation extraction LLM calls.
type BudgetGovernance interface {
	CheckBudget(ctx context.Context, tenantID, knowledgeBaseID, operation, requestID, actorID string) (modelregistry.BudgetCheckResult, error)
	RecordUsage(ctx context.Context, input modelregistry.UsageRecordInput) error
	ReleaseBudgetReservation(ctx context.Context, tenantID, knowledgeBaseID, requestID string)
}

// Extractor is the Relation Projection generator. It asks the configured chat
// adapter for RelationProjectionPackageV1 JSON and always merges deterministic
// [[subject|predicate|object]] triples. The deterministic path keeps local and
// acceptance runs reproducible; a remote model can extract natural-language
// relations in the same schema.
type Extractor struct {
	chatter       Chatter
	template      string
	promptVersion string
	cache         projectioncache.Cache
	governance    BudgetGovernance
	charBudget    int
}

// ExtractStats reports package-level cache effectiveness for one run.
type ExtractStats struct {
	Generated int
	Reused    int
}

// SetCache enables per-package extraction caching. A nil cache keeps the
// previous full-extraction behavior.
func (e *Extractor) SetCache(cache projectioncache.Cache) { e.cache = cache }

// SetGovernance attaches optional model budget enforcement and usage metering
// for relation extraction calls.
func (e *Extractor) SetGovernance(gov BudgetGovernance) {
	if e != nil {
		e.governance = gov
	}
}

// SetCharBudget bounds one model call by content size. Values outside 500..6000
// fall back to the default; the chunk-count cap still applies.
func (e *Extractor) SetCharBudget(chars int) {
	if chars <= 0 {
		e.charBudget = defaultRelationCharsPerCall
		return
	}
	if chars < 500 {
		chars = 500
	}
	if chars > 6000 {
		chars = 6000
	}
	e.charBudget = chars
}

func NewExtractor(chatter Chatter, registry *prompts.Registry) (*Extractor, error) {
	if chatter == nil {
		return nil, fmt.Errorf("relation extraction requires a chat adapter")
	}
	if registry == nil {
		return nil, fmt.Errorf("relation extraction requires prompt templates")
	}
	template, ok := registry.Raw(prompts.RelationExtraction)
	if !ok || strings.TrimSpace(template) == "" {
		return nil, fmt.Errorf("prompt template %q is required for relation extraction", prompts.RelationExtraction)
	}
	digest := sha256.Sum256([]byte(template))
	return &Extractor{
		chatter: chatter, template: template,
		promptVersion: prompts.RelationExtraction + "/" + hex.EncodeToString(digest[:])[:12],
	}, nil
}

func (e *Extractor) PromptVersion() string { return e.promptVersion }
func (e *Extractor) Model() string         { return e.chatter.Name() }

// Extract consumes only EvidencePackage chunks. Relations produced by the model
// without a literal source chunk are dropped; the deterministic triples carry
// the chunk they were read from.
func (e *Extractor) Extract(ctx context.Context, tenantID, knowledgeBaseID string, aclVersion int64, packages []evidence.Package) (RelationProjectionPackage, ExtractStats, error) {
	result := RelationProjectionPackage{
		SchemaVersion: SchemaRelationProjection, TenantID: tenantID,
		KnowledgeBaseID: knowledgeBaseID, ACLVersion: aclVersion,
	}
	stats := ExtractStats{}
	sorted := append([]evidence.Package(nil), packages...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].DocumentID < sorted[j].DocumentID })
	for _, pkg := range sorted {
		if len(evidenceChunks(pkg)) == 0 {
			continue
		}
		key := e.cacheKey(pkg)
		if payload, ok := e.cached(ctx, key); ok {
			var extracted RelationProjectionPackage
			if err := json.Unmarshal(payload, &extracted); err == nil {
				result.Entities = append(result.Entities, extracted.Entities...)
				result.Relations = append(result.Relations, extracted.Relations...)
				stats.Reused++
				continue
			}
			slog.Warn("relation_cache_decode_failed", "package_id", pkg.ID)
		}
		extracted, err := e.ExtractPackage(ctx, pkg)
		if err != nil {
			return RelationProjectionPackage{}, stats, err
		}
		result.Entities = append(result.Entities, extracted.Entities...)
		result.Relations = append(result.Relations, extracted.Relations...)
		e.store(ctx, key, extracted)
		stats.Generated++
	}
	return MergeExtraction(result), stats, nil
}

// ExtractPackage extracts one EvidencePackage's batches and deterministic
// fallback triples. The global MergeExtraction still runs once over all
// packages, so a cached package result is indistinguishable from a fresh one.
func (e *Extractor) ExtractPackage(ctx context.Context, pkg evidence.Package) (RelationProjectionPackage, error) {
	return e.extractChunks(ctx, pkg, evidenceChunks(pkg))
}

// ExtractUnit extracts one work unit: an ordered slice of a package's chunks.
// It deliberately does not merge; FINALIZE runs MergeExtraction once over the
// union of unit payloads, which keeps normalization identical to the old
// whole-knowledge-base path. The unit key makes each batch a distinct cache
// variant so retries reuse finished batches.
func (e *Extractor) ExtractUnit(ctx context.Context, pkg evidence.Package, unitKey string, chunks []evidence.Chunk) (RelationProjectionPackage, ExtractStats, error) {
	result := RelationProjectionPackage{
		SchemaVersion: SchemaRelationProjection, TenantID: pkg.TenantID,
		KnowledgeBaseID: pkg.KnowledgeBaseID, ACLVersion: pkg.ACLVersion,
	}
	stats := ExtractStats{}
	if len(chunks) == 0 {
		return result, stats, nil
	}
	key := e.unitCacheKey(pkg, unitKey, chunks)
	if payload, ok := e.cached(ctx, key); ok {
		var extracted RelationProjectionPackage
		if err := json.Unmarshal(payload, &extracted); err == nil {
			stats.Reused = 1
			return extracted, stats, nil
		}
		slog.Warn("relation_cache_decode_failed", "package_id", pkg.ID, "unit_key", unitKey)
	}
	extracted, err := e.extractChunks(ctx, pkg, chunks)
	if err != nil {
		return RelationProjectionPackage{}, stats, err
	}
	e.store(ctx, key, extracted)
	stats.Generated = 1
	return extracted, stats, nil
}

func (e *Extractor) extractChunks(ctx context.Context, pkg evidence.Package, chunks []evidence.Chunk) (RelationProjectionPackage, error) {
	result := RelationProjectionPackage{
		SchemaVersion: SchemaRelationProjection, TenantID: pkg.TenantID,
		KnowledgeBaseID: pkg.KnowledgeBaseID, ACLVersion: pkg.ACLVersion,
	}
	for _, batch := range e.batches(chunks) {
		extracted, err := e.extractBatch(ctx, pkg, batch)
		if err != nil {
			return RelationProjectionPackage{}, err
		}
		fallback := DeterministicExtraction(batch)
		result.Entities = append(result.Entities, extracted.Entities...)
		result.Entities = append(result.Entities, fallback.Entities...)
		result.Relations = append(result.Relations, extracted.Relations...)
		result.Relations = append(result.Relations, fallback.Relations...)
	}
	return result, nil
}

// batches groups chunks by the configured rune budget and the hard chunk cap.
// A single chunk larger than the budget still gets its own call so no content
// is dropped; the alternative (splitting a chunk) would break source ids.
func (e *Extractor) batches(chunks []evidence.Chunk) [][]evidence.Chunk {
	budget := e.charBudget
	if budget <= 0 {
		budget = defaultRelationCharsPerCall
	}
	result := make([][]evidence.Chunk, 0, len(chunks)/2+1)
	start := 0
	for start < len(chunks) {
		end := start
		chars := 0
		for end < len(chunks) && end-start < maxRelationChunksPerCall {
			next := len([]rune(chunks[end].Content))
			if end > start && chars+next > budget {
				break
			}
			chars += next
			end++
		}
		result = append(result, chunks[start:end])
		start = end
	}
	return result
}

func (e *Extractor) cacheKey(pkg evidence.Package) projectioncache.Key {
	digest := sha256.New()
	for _, part := range []string{
		"relation", pkg.ID, projectioncache.PackageDigest(pkg),
		e.chatter.Name(), e.promptVersion, fmt.Sprint(pkg.ACLVersion),
	} {
		digest.Write([]byte(part))
		digest.Write([]byte{0})
	}
	return projectioncache.Key{
		TenantID: pkg.TenantID, KnowledgeBaseID: pkg.KnowledgeBaseID,
		ProjectionType: "relation", Artifact: "extraction", PackageID: pkg.ID,
		InputHash:     hex.EncodeToString(digest.Sum(nil)),
		PromptVersion: e.promptVersion, Model: e.chatter.Name(), ACLVersion: pkg.ACLVersion,
	}
}

// unitCacheKey scopes a cached extraction to one batch. The artifact column is
// the cache's variant key (wiki already stores "document"/"overview-block"), so
// units do not need a schema change; the package id stays real so the orphan
// sweep still works.
func (e *Extractor) unitCacheKey(pkg evidence.Package, unitKey string, chunks []evidence.Chunk) projectioncache.Key {
	digest := sha256.New()
	for _, part := range []string{
		"relation-unit-v2", pkg.ID, unitKey,
		e.chatter.Name(), e.promptVersion, fmt.Sprint(pkg.ACLVersion),
	} {
		digest.Write([]byte(part))
		digest.Write([]byte{0})
	}
	for _, chunk := range chunks {
		fmt.Fprintf(digest, "%s=%s\n", chunk.ID, chunk.ContentHash)
	}
	sum := hex.EncodeToString(digest.Sum(nil))
	return projectioncache.Key{
		TenantID: pkg.TenantID, KnowledgeBaseID: pkg.KnowledgeBaseID,
		ProjectionType: "relation", Artifact: "extraction:" + sum[:12], PackageID: pkg.ID,
		InputHash:     sum,
		PromptVersion: e.promptVersion, Model: e.chatter.Name(), ACLVersion: pkg.ACLVersion,
	}
}

func (e *Extractor) cached(ctx context.Context, key projectioncache.Key) ([]byte, bool) {
	if e.cache == nil {
		return nil, false
	}
	payload, ok, err := e.cache.Get(ctx, key)
	if err != nil {
		slog.Warn("relation_cache_get_failed", "package_id", key.PackageID, "error", err)
		return nil, false
	}
	return payload, ok
}

func (e *Extractor) store(ctx context.Context, key projectioncache.Key, value any) {
	if e.cache == nil {
		return
	}
	payload, err := json.Marshal(value)
	if err != nil {
		slog.Warn("relation_cache_encode_failed", "package_id", key.PackageID, "error", err)
		return
	}
	if err := e.cache.Put(ctx, key, payload); err != nil {
		slog.Warn("relation_cache_put_failed", "package_id", key.PackageID, "error", err)
	}
}

func (e *Extractor) extractBatch(ctx context.Context, pkg evidence.Package, chunks []evidence.Chunk) (RelationProjectionPackage, error) {
	evidence := make([]model.EvidenceItem, 0, len(chunks))
	byIndex := map[int]string{}
	for index, chunk := range chunks {
		evidence = append(evidence, model.EvidenceItem{Index: index + 1, ChunkID: chunk.ID, HeadingPath: chunk.HeadingPath, Text: chunk.Content})
		byIndex[index+1] = chunk.ID
	}
	const relationQuery = "Extract entities and relations from the evidence. Return the JSON object only."
	var (
		budgetReserved bool
		usageRecorded  bool
		reqID          string
	)
	tenantID := strings.TrimSpace(pkg.TenantID)
	if e.governance != nil && tenantID != "" {
		reqID = newRelationBudgetRequestID()
		checkRes, budgetErr := e.governance.CheckBudget(ctx, tenantID, pkg.KnowledgeBaseID, "relation_extraction", reqID, "system")
		if budgetErr != nil {
			return RelationProjectionPackage{}, fmt.Errorf("relation extraction budget check: %w", budgetErr)
		}
		if strings.TrimSpace(checkRes.ReservationID) != "" {
			reqID = checkRes.ReservationID
		}
		budgetReserved = true
		defer func() {
			if budgetReserved && !usageRecorded {
				e.governance.ReleaseBudgetReservation(context.WithoutCancel(ctx), tenantID, pkg.KnowledgeBaseID, reqID)
			}
		}()
	}
	response, err := e.chatter.Complete(ctx, model.ChatRequest{
		ContextTemplate: e.template,
		Query:           relationQuery,
		Evidence:        evidence,
		MaxTokens:       1024,
	})
	if err != nil {
		return RelationProjectionPackage{}, fmt.Errorf("relation extraction call failed: %w", err)
	}
	if e.governance != nil && tenantID != "" {
		usedModel := strings.TrimSpace(response.Model)
		if usedModel == "" {
			usedModel = strings.TrimSpace(e.chatter.Name())
		}
		promptTokens := response.PromptTokens
		completionTokens := response.CompletionTokens
		if promptTokens == 0 && completionTokens == 0 {
			promptTokens = token.Estimate(relationQuery)
			for _, item := range evidence {
				promptTokens += token.Estimate(item.HeadingPath) + token.Estimate(item.Text)
			}
			completionTokens = token.Estimate(response.Text)
		}
		if recordErr := e.governance.RecordUsage(context.WithoutCancel(ctx), modelregistry.UsageRecordInput{
			TenantID:         tenantID,
			KnowledgeBaseID:  pkg.KnowledgeBaseID,
			Operation:        "relation_extraction",
			Model:            usedModel,
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			RequestID:        reqID,
			ActorID:          "system",
		}); recordErr != nil {
			slog.Warn("relation_extraction_usage_record_failed", "tenant_id", tenantID, "knowledge_base_id", pkg.KnowledgeBaseID, "model", usedModel, "error", recordErr)
		} else if usedModel != "" {
			usageRecorded = true
		}
	}
	parsed, ok := parseRelationJSON(response.Text)
	if !ok {
		if strings.TrimSpace(response.Text) == "" || e.chatter.Name() == "local-extractive" {
			return RelationProjectionPackage{}, nil
		}
		// Never silently drop malformed non-empty LLM output: returning a
		// retryable error avoids poisoning projection_generation_cache with
		// an empty extraction result.
		return RelationProjectionPackage{}, fmt.Errorf("relation extraction returned invalid JSON (len=%d)", len(response.Text))
	}
	parsed.TenantID = pkg.TenantID
	parsed.KnowledgeBaseID = pkg.KnowledgeBaseID
	parsed.ACLVersion = pkg.ACLVersion
	allowed := make(map[string]bool, len(chunks))
	for _, chunk := range chunks {
		allowed[chunk.ID] = true
	}
	for index := range parsed.Entities {
		parsed.Entities[index].SourceChunkIDs = resolveSourceIDs(parsed.Entities[index].SourceChunkIDs, byIndex, allowed)
		if len(parsed.Entities[index].SourceChunkIDs) == 0 {
			parsed.Entities[index].SourceChunkIDs = chunksMentioning(chunks, parsed.Entities[index].Name)
		}
	}
	for index := range parsed.Relations {
		parsed.Relations[index].SourceChunkIDs = resolveSourceIDs(parsed.Relations[index].SourceChunkIDs, byIndex, allowed)
		if len(parsed.Relations[index].SourceChunkIDs) == 0 {
			parsed.Relations[index].SourceChunkIDs = chunksMentioning(chunks, parsed.Relations[index].SubjectKey, parsed.Relations[index].ObjectKey)
		}
	}
	return parsed, nil
}

// resolveSourceIDs accepts real chunk ids and the 1-based evidence block ids the
// model commonly returns ("1", "2"), translating the latter through byIndex.
// Unknown references are dropped; an empty result triggers the text fallback.
func resolveSourceIDs(ids []string, byIndex map[int]string, allowed map[string]bool) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(ids))
	result := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.Trim(strings.TrimSpace(raw), "\"'")
		if id == "" {
			continue
		}
		if !allowed[id] {
			index, err := strconv.Atoi(id)
			if err != nil {
				continue
			}
			chunkID, ok := byIndex[index]
			if !ok {
				continue
			}
			id = chunkID
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		result = append(result, id)
	}
	return result
}

var (
	triplePattern = regexp.MustCompile(`\[\[\s*([^\[\]|]+?)\s*\|\s*([^\[\]|]+?)\s*\|\s*([^\[\]|]+?)\s*(?:\|\s*([^\[\]]*?)\s*)?\]\]`)
)

// deterministicExtraction reads explicit [[subject|predicate|object]] triples
// and optional fourth-field aliases ("Acme;ACME Inc"). It is intentionally
// literal: no entity is invented from prose, so every relation can cite the
// chunk it came from.
func DeterministicExtraction(chunks []evidence.Chunk) RelationProjectionPackage {
	result := RelationProjectionPackage{SchemaVersion: SchemaRelationProjection}
	for _, chunk := range chunks {
		for _, match := range triplePattern.FindAllStringSubmatch(chunk.Content, -1) {
			subject := strings.TrimSpace(match[1])
			predicate := strings.TrimSpace(match[2])
			object := strings.TrimSpace(match[3])
			if subject == "" || predicate == "" || object == "" || strings.EqualFold(subject, "alias") {
				continue
			}
			var aliases []string
			if len(match) > 4 && strings.TrimSpace(match[4]) != "" {
				for _, alias := range strings.Split(match[4], ";") {
					if alias = strings.TrimSpace(alias); alias != "" {
						aliases = append(aliases, alias)
					}
				}
			}
			result.Entities = append(result.Entities,
				ExtractedEntity{Name: subject, Aliases: aliases, SourceChunkIDs: []string{chunk.ID}},
				ExtractedEntity{Name: object, SourceChunkIDs: []string{chunk.ID}},
			)
			result.Relations = append(result.Relations, ExtractedRelation{
				SubjectKey: subject, Predicate: predicate, ObjectKey: object,
				Confidence: 1, SourceChunkIDs: []string{chunk.ID},
			})
		}
	}
	return result
}

func parseRelationJSON(text string) (RelationProjectionPackage, bool) {
	text = strings.TrimSpace(text)
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return RelationProjectionPackage{}, false
	}
	var parsed RelationProjectionPackage
	if err := json.Unmarshal([]byte(text[start:end+1]), &parsed); err != nil {
		return RelationProjectionPackage{}, false
	}
	return parsed, true
}

// chunksMentioning returns chunk IDs whose text contains ALL provided names
// (case-insensitive). Requiring every name prevents relation provenance
// fabrication when subject and object appear only in unrelated chunks.
func chunksMentioning(chunks []evidence.Chunk, names ...string) []string {
	if len(names) == 0 {
		return nil
	}
	terms := make([]string, 0, len(names))
	for _, name := range names {
		term := strings.ToLower(strings.TrimSpace(name))
		if term == "" {
			return nil
		}
		terms = append(terms, term)
	}
	var ids []string
	for _, chunk := range chunks {
		lowered := strings.ToLower(chunk.Content)
		matchedAll := true
		for _, term := range terms {
			if !strings.Contains(lowered, term) {
				matchedAll = false
				break
			}
		}
		if matchedAll {
			ids = append(ids, chunk.ID)
		}
	}
	return ids
}

type entityAccumulator struct {
	name       string
	display    string
	entityType string
	aliases    map[string]string // normalized -> original
	aliasRules map[string]string
	sources    map[string]bool
	properties map[string]string
}

type entityUnionSet struct {
	entities map[string]*entityAccumulator
	parent   map[string]string
}

func newEntityUnionSet() *entityUnionSet {
	return &entityUnionSet{
		entities: map[string]*entityAccumulator{},
		parent:   map[string]string{},
	}
}

func (u *entityUnionSet) find(value string) string {
	root, ok := u.parent[value]
	if !ok || root == value {
		return value
	}
	resolved := u.find(root)
	u.parent[value] = resolved
	return resolved
}

func (u *entityUnionSet) union(left, right string) {
	leftRoot, rightRoot := u.find(left), u.find(right)
	if leftRoot == rightRoot {
		return
	}
	if leftRoot < rightRoot {
		u.parent[rightRoot] = leftRoot
	} else {
		u.parent[leftRoot] = rightRoot
	}
}

func (u *entityUnionSet) ensure(name string, explicit bool) *entityAccumulator {
	key := NormalizeEntityKey(name)
	if key == "" {
		return nil
	}
	if _, ok := u.parent[key]; !ok {
		u.parent[key] = key
	}
	accumulator, ok := u.entities[key]
	if !ok {
		accumulator = &entityAccumulator{
			name:       strings.TrimSpace(name),
			aliases:    map[string]string{},
			aliasRules: map[string]string{},
			sources:    map[string]bool{},
			properties: map[string]string{},
		}
		u.entities[key] = accumulator
	}
	if explicit && accumulator.display == "" {
		accumulator.display = strings.TrimSpace(name)
	}
	return accumulator
}

// MergeExtraction normalizes entity names, merges aliases and duplicates, then
// rewrites relations to canonical keys. The rules are deterministic and each
// alias row records why it belongs to an entity.
func MergeExtraction(raw RelationProjectionPackage) RelationProjectionPackage {
	set := collectEntityUnionSet(raw)
	result := RelationProjectionPackage{
		SchemaVersion:   SchemaRelationProjection,
		TenantID:        raw.TenantID,
		KnowledgeBaseID: raw.KnowledgeBaseID,
		ACLVersion:      raw.ACLVersion,
		Entities:        buildMergedEntities(set),
		Relations:       mergeExtractedRelations(raw.Relations, set),
	}
	return result
}

func collectEntityUnionSet(raw RelationProjectionPackage) *entityUnionSet {
	set := newEntityUnionSet()
	for _, entity := range raw.Entities {
		name := strings.TrimSpace(entity.Name)
		if name == "" {
			name = strings.TrimSpace(entity.Key)
		}
		accumulator := set.ensure(name, true)
		if accumulator == nil {
			continue
		}
		if accumulator.entityType == "" {
			accumulator.entityType = strings.TrimSpace(entity.Type)
		}
		mergeStringDefaults(accumulator.properties, entity.Properties)
		for _, source := range entity.SourceChunkIDs {
			accumulator.sources[source] = true
		}
		for _, alias := range entity.Aliases {
			normalized := NormalizeEntityKey(alias)
			if normalized == "" {
				continue
			}
			accumulator.aliases[normalized] = strings.TrimSpace(alias)
			accumulator.aliasRules[normalized] = "declared_alias"
			set.ensure(alias, false)
			set.union(NormalizeEntityKey(name), normalized)
		}
	}
	// A relation endpoint is an entity even when the model omitted the entity
	// list. This keeps the graph closed, while sources still gate visibility.
	for _, relation := range raw.Relations {
		set.ensure(relation.SubjectKey, true)
		set.ensure(relation.ObjectKey, true)
	}
	return set
}

func buildMergedEntities(set *entityUnionSet) []ExtractedEntity {
	components := map[string][]string{}
	for key := range set.entities {
		root := set.find(key)
		components[root] = append(components[root], key)
	}
	entities := make([]ExtractedEntity, 0, len(components))
	for root, members := range components {
		entities = append(entities, mergeEntityComponent(root, members, set.entities))
	}
	sort.SliceStable(entities, func(i, j int) bool { return entities[i].Key < entities[j].Key })
	return entities
}

func mergeEntityComponent(root string, members []string, all map[string]*entityAccumulator) ExtractedEntity {
	sort.Strings(members)
	display := ""
	aliases := map[string]string{}
	aliasRules := map[string]string{}
	entityType := ""
	properties := map[string]string{}
	sources := map[string]bool{}
	for _, member := range members {
		accumulator := all[member]
		if accumulator.display != "" && (display == "" || strings.ToLower(accumulator.display) < strings.ToLower(display)) {
			display = accumulator.display
		}
		if entityType == "" {
			entityType = accumulator.entityType
		}
		mergeStringDefaults(properties, accumulator.properties)
		for source := range accumulator.sources {
			sources[source] = true
		}
		if member != root {
			// A key that was already recorded as a declared alias keeps that
			// rule; the structural merge must not downgrade its audit reason.
			if _, declared := aliasRules[member]; !declared {
				aliases[member] = accumulator.name
				aliasRules[member] = "normalized_merge"
			}
		}
		for normalized, alias := range accumulator.aliases {
			if normalized == root {
				continue
			}
			aliases[normalized] = alias
			rule := accumulator.aliasRules[normalized]
			if rule == "" {
				rule = "declared_alias"
			}
			aliasRules[normalized] = rule
		}
	}
	if display == "" {
		display = root
	}
	aliasValues := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		aliasValues = append(aliasValues, alias)
	}
	sort.Strings(aliasValues)
	return ExtractedEntity{
		Key: root, Name: display, Type: entityType, Aliases: aliasValues,
		AliasRules: aliasRules, Properties: properties, SourceChunkIDs: mapKeys(sources),
	}
}

func mergeExtractedRelations(rawRelations []ExtractedRelation, set *entityUnionSet) []ExtractedRelation {
	relations := map[string]ExtractedRelation{}
	for _, relation := range rawRelations {
		subject := set.find(NormalizeEntityKey(relation.SubjectKey))
		object := set.find(NormalizeEntityKey(relation.ObjectKey))
		predicate := strings.TrimSpace(relation.Predicate)
		if subject == "" || object == "" || predicate == "" {
			continue
		}
		key := subject + "\x00" + strings.ToLower(predicate) + "\x00" + object
		merged, exists := relations[key]
		if !exists {
			merged = ExtractedRelation{
				SubjectKey: subject, Predicate: predicate, ObjectKey: object,
				Properties: map[string]string{}, Confidence: relation.Confidence,
			}
		}
		if merged.Confidence == 0 || (relation.Confidence > 0 && relation.Confidence < merged.Confidence) {
			merged.Confidence = relation.Confidence
		}
		if merged.Confidence == 0 {
			merged.Confidence = 1
		}
		mergeStringDefaults(merged.Properties, relation.Properties)
		merged.SourceChunkIDs = appendUniqueStrings(merged.SourceChunkIDs, relation.SourceChunkIDs)
		relations[key] = merged
	}
	result := make([]ExtractedRelation, 0, len(relations))
	for _, relation := range relations {
		if len(relation.SourceChunkIDs) > 0 {
			result = append(result, relation)
		}
	}
	sort.SliceStable(result, func(i, j int) bool {
		left, right := result[i], result[j]
		if left.SubjectKey != right.SubjectKey {
			return left.SubjectKey < right.SubjectKey
		}
		if left.Predicate != right.Predicate {
			return left.Predicate < right.Predicate
		}
		return left.ObjectKey < right.ObjectKey
	})
	return result
}

func mergeStringDefaults(dst, src map[string]string) {
	for key, value := range src {
		if _, exists := dst[key]; !exists {
			dst[key] = value
		}
	}
}

func appendUniqueStrings(existing, additions []string) []string {
	seen := make(map[string]bool, len(existing))
	for _, item := range existing {
		seen[item] = true
	}
	for _, item := range additions {
		if item != "" && !seen[item] {
			existing = append(existing, item)
			seen[item] = true
		}
	}
	return existing
}

func NormalizeEntityKey(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var builder strings.Builder
	space := false
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			builder.WriteRune(r)
			space = false
			continue
		}
		if unicode.IsSpace(r) || r == '-' || r == '_' || r == '.' {
			if builder.Len() > 0 && !space {
				builder.WriteRune(' ')
				space = true
			}
		}
	}
	return strings.TrimSpace(builder.String())
}

func mapKeys(values map[string]bool) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func evidenceChunks(pkg evidence.Package) []evidence.Chunk {
	chunks := make([]evidence.Chunk, 0, len(pkg.Chunks))
	for _, chunk := range pkg.Chunks {
		if chunk.ParentID == "" || strings.TrimSpace(chunk.Content) == "" {
			continue
		}
		chunks = append(chunks, chunk)
	}
	sort.SliceStable(chunks, func(i, j int) bool {
		if chunks[i].Ordinal != chunks[j].Ordinal {
			return chunks[i].Ordinal < chunks[j].Ordinal
		}
		return chunks[i].ID < chunks[j].ID
	})
	return chunks
}

func newRelationBudgetRequestID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err == nil {
		return "relation:" + hex.EncodeToString(buf)
	}
	return fmt.Sprintf("relation:%d", time.Now().UTC().UnixNano())
}
