package wiki

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/contracts/projectioncache"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/token"
	"github.com/hzc19970630/rag-platform/internal/prompts"
)

const (
	maxSectionsPerPage = 6
	maxChunksPerBlock  = 3
	maxOverviewBlocks  = 8

	PageTypeDocument = "document"
	PageTypeOverview = "overview"
)

// BudgetGovernance enforces tenant/KB model budgets and records token usage
// for wiki generation LLM calls.
type BudgetGovernance interface {
	CheckBudget(ctx context.Context, tenantID, knowledgeBaseID, operation, requestID, actorID string) (modelregistry.BudgetCheckResult, error)
	RecordUsage(ctx context.Context, input modelregistry.UsageRecordInput) error
	ReleaseBudgetReservation(ctx context.Context, tenantID, knowledgeBaseID, requestID string)
}

type Generator struct {
	chatter       Chatter
	template      string
	promptVersion string
	cache         projectioncache.Cache
	governance    BudgetGovernance
}

// GenerateStats reports package-level cache effectiveness for one run.
type GenerateStats struct {
	Generated int
	Reused    int
}

// SetCache enables per-package generation caching. A nil cache keeps the
// previous full-generation behavior.
func (g *Generator) SetCache(cache projectioncache.Cache) { g.cache = cache }

// SetGovernance attaches optional model budget enforcement and usage metering
// for wiki generation calls.
func (g *Generator) SetGovernance(gov BudgetGovernance) {
	if g != nil {
		g.governance = gov
	}
}

type GeneratedPage struct {
	PageType   string
	Slug       string
	Title      string
	DocumentID string
	Blocks     []models.WikiBlock
	Sources    []models.WikiPageSource
	SourceHash string
}

func NewGenerator(chatter Chatter, registry *prompts.Registry) (*Generator, error) {
	if chatter == nil {
		return nil, fmt.Errorf("wiki generation requires a chat adapter")
	}
	if registry == nil {
		return nil, fmt.Errorf("wiki generation requires prompt templates")
	}
	template, ok := registry.Raw(prompts.WikiGeneration)
	if !ok || strings.TrimSpace(template) == "" {
		return nil, fmt.Errorf("prompt template %q is required for wiki generation", prompts.WikiGeneration)
	}
	digest := sha256.Sum256([]byte(template))
	return &Generator{chatter: chatter, template: template, promptVersion: prompts.WikiGeneration + "/" + hex.EncodeToString(digest[:])[:12]}, nil
}

func (g *Generator) PromptVersion() string { return g.promptVersion }

// Model names the chat adapter that produced the page content.
func (g *Generator) Model() string { return g.chatter.Name() }

// WithPromptVersion returns a copy carrying another prompt version. It lets a
// caller evaluate a template change without rebuilding the chat adapter.
func (g *Generator) WithPromptVersion(version string) *Generator {
	clone := *g
	clone.promptVersion = version
	return &clone
}

// Generate builds document pages and one knowledge-base overview page. Every
// page block names the concrete EvidencePackage chunks it came from; the
// overview is the multi-source page that may span several documents.
//
// When a cache is wired, each package's document page and overview block are
// reused until the package digest, ACL, model or prompt version changes. Cache
// failures are logged and treated as misses: they never fail the projection.
func (g *Generator) Generate(ctx context.Context, kbTitle string, packages []evidence.Package) ([]GeneratedPage, GenerateStats, error) {
	stats := GenerateStats{}
	if len(packages) == 0 {
		return nil, stats, nil
	}
	sort.SliceStable(packages, func(i, j int) bool {
		return packages[i].DocumentID < packages[j].DocumentID
	})
	var pages []GeneratedPage
	var overview []models.WikiBlock
	overviewSeen := map[string]bool{}
	for index, pkg := range packages {
		chunks := evidenceChunks(pkg)
		if len(chunks) == 0 {
			continue
		}
		title := documentTitle(pkg, chunks)
		generated := false
		docPage, hit, err := g.documentPageCached(ctx, pkg, title, chunks)
		if err != nil {
			return nil, stats, err
		}
		if !hit {
			generated = true
		}
		pages = append(pages, docPage)
		if index < maxOverviewBlocks {
			block, blockHit, err := g.overviewBlockCached(ctx, pkg, title, chunks)
			if err != nil {
				return nil, stats, err
			}
			if !blockHit {
				generated = true
			}
			key := strings.Join(block.SourceChunkIDs, ",")
			if !overviewSeen[key] {
				overviewSeen[key] = true
				overview = append(overview, block)
			}
		}
		if generated {
			stats.Generated++
		} else {
			stats.Reused++
		}
	}
	if len(overview) > 0 {
		overviewTitle := strings.TrimSpace(kbTitle)
		if overviewTitle == "" {
			overviewTitle = "Knowledge base"
		}
		page := GeneratedPage{PageType: PageTypeOverview, Slug: "overview", Title: overviewTitle, Blocks: overview}
		page.Sources = sourcesFromBlocks(overview, packages)
		page.SourceHash = g.PageHash(page, packages)
		pages = append(pages, page)
	}
	return pages, stats, nil
}

func (g *Generator) documentPageCached(ctx context.Context, pkg evidence.Package, title string, chunks []evidence.Chunk) (GeneratedPage, bool, error) {
	slug := "document-" + pkg.DocumentID
	key := g.cacheKey(pkg, PageTypeDocument, slug, title)
	if payload, ok := g.cached(ctx, key); ok {
		var page GeneratedPage
		if err := json.Unmarshal(payload, &page); err == nil {
			return page, true, nil
		}
		slog.Warn("wiki_cache_decode_failed", "package_id", pkg.ID, "page_type", PageTypeDocument)
	}
	page, err := g.documentPage(ctx, pkg, title, chunks)
	if err != nil {
		return GeneratedPage{}, false, err
	}
	g.store(ctx, key, page)
	return page, false, nil
}

func (g *Generator) overviewBlockCached(ctx context.Context, pkg evidence.Package, title string, chunks []evidence.Chunk) (models.WikiBlock, bool, error) {
	key := g.cacheKey(pkg, "overview-block", "overview-"+pkg.DocumentID, title)
	if payload, ok := g.cached(ctx, key); ok {
		var block models.WikiBlock
		if err := json.Unmarshal(payload, &block); err == nil {
			return block, true, nil
		}
		slog.Warn("wiki_cache_decode_failed", "package_id", pkg.ID, "page_type", "overview-block")
	}
	block, err := g.overviewBlock(ctx, pkg, title, chunks)
	if err != nil {
		return models.WikiBlock{}, false, err
	}
	g.store(ctx, key, block)
	return block, false, nil
}

func (g *Generator) cacheKey(pkg evidence.Package, pageType, slug, title string) projectioncache.Key {
	digest := sha256.New()
	for _, part := range []string{
		pageType, slug, title, pkg.ID, projectioncache.PackageDigest(pkg),
		g.chatter.Name(), g.promptVersion, fmt.Sprint(pkg.ACLVersion),
	} {
		digest.Write([]byte(part))
		digest.Write([]byte{0})
	}
	return projectioncache.Key{
		TenantID: pkg.TenantID, KnowledgeBaseID: pkg.KnowledgeBaseID,
		ProjectionType: "wiki", Artifact: pageType, PackageID: pkg.ID,
		InputHash:     hex.EncodeToString(digest.Sum(nil)),
		PromptVersion: g.promptVersion, Model: g.chatter.Name(), ACLVersion: pkg.ACLVersion,
	}
}

func (g *Generator) cached(ctx context.Context, key projectioncache.Key) ([]byte, bool) {
	if g.cache == nil {
		return nil, false
	}
	payload, ok, err := g.cache.Get(ctx, key)
	if err != nil {
		slog.Warn("wiki_cache_get_failed", "package_id", key.PackageID, "error", err)
		return nil, false
	}
	return payload, ok
}

func (g *Generator) store(ctx context.Context, key projectioncache.Key, value any) {
	if g.cache == nil {
		return
	}
	payload, err := json.Marshal(value)
	if err != nil {
		slog.Warn("wiki_cache_encode_failed", "package_id", key.PackageID, "error", err)
		return
	}
	if err := g.cache.Put(ctx, key, payload); err != nil {
		slog.Warn("wiki_cache_put_failed", "package_id", key.PackageID, "error", err)
	}
}

func (g *Generator) documentPage(ctx context.Context, pkg evidence.Package, title string, chunks []evidence.Chunk) (GeneratedPage, error) {
	sections := groupByHeading(chunks)
	if len(sections) > maxSectionsPerPage {
		sections = sections[:maxSectionsPerPage]
	}
	page := GeneratedPage{PageType: PageTypeDocument, Slug: "document-" + pkg.DocumentID, Title: title, DocumentID: pkg.DocumentID}
	for _, section := range sections {
		block, err := g.block(ctx, pkg, title, section.heading, section.chunks)
		if err != nil {
			return GeneratedPage{}, err
		}
		if block.Content == "" {
			continue
		}
		page.Blocks = append(page.Blocks, block)
	}
	page.Sources = sourcesFromBlocks(page.Blocks, []evidence.Package{pkg})
	page.SourceHash = g.PageHash(page, []evidence.Package{pkg})
	return page, nil
}

func (g *Generator) overviewBlock(ctx context.Context, pkg evidence.Package, title string, chunks []evidence.Chunk) (models.WikiBlock, error) {
	if len(chunks) > maxChunksPerBlock {
		chunks = chunks[:maxChunksPerBlock]
	}
	return g.block(ctx, pkg, title, title, chunks)
}

type evidenceSection struct {
	heading string
	chunks  []evidence.Chunk
}

func groupByHeading(chunks []evidence.Chunk) []evidenceSection {
	var sections []evidenceSection
	index := map[string]int{}
	for _, chunk := range chunks {
		heading := strings.TrimSpace(chunk.HeadingPath)
		key := heading
		position, ok := index[key]
		if !ok {
			position = len(sections)
			index[key] = position
			sections = append(sections, evidenceSection{heading: heading})
		}
		sections[position].chunks = append(sections[position].chunks, chunk)
	}
	return sections
}

func (g *Generator) block(ctx context.Context, pkg evidence.Package, pageTitle, heading string, chunks []evidence.Chunk) (models.WikiBlock, error) {
	selected := chunks
	if len(selected) > maxChunksPerBlock {
		selected = selected[:maxChunksPerBlock]
	}
	evidence := make([]model.EvidenceItem, 0, len(selected))
	ids := make([]string, 0, len(selected))
	queryParts := []string{strings.TrimSpace(pageTitle)}
	if trimmedHeading := strings.TrimSpace(heading); trimmedHeading != "" && trimmedHeading != strings.TrimSpace(pageTitle) {
		queryParts = append(queryParts, trimmedHeading)
	}
	for index, chunk := range selected {
		evidence = append(evidence, model.EvidenceItem{Index: index + 1, ChunkID: chunk.ID, HeadingPath: chunk.HeadingPath, Text: chunk.Content})
		ids = append(ids, chunk.ID)
	}
	query := strings.TrimSpace(strings.Join(queryParts, " "))
	var (
		budgetReserved bool
		usageRecorded  bool
		reqID          string
	)
	tenantID := strings.TrimSpace(pkg.TenantID)
	if g.governance != nil && tenantID != "" {
		reqID = newWikiBudgetRequestID()
		checkRes, budgetErr := g.governance.CheckBudget(ctx, tenantID, pkg.KnowledgeBaseID, "wiki_generation", reqID, "system")
		if budgetErr != nil {
			return models.WikiBlock{}, fmt.Errorf("wiki generation budget check: %w", budgetErr)
		}
		if strings.TrimSpace(checkRes.ReservationID) != "" {
			reqID = checkRes.ReservationID
		}
		budgetReserved = true
		defer func() {
			if budgetReserved && !usageRecorded {
				g.governance.ReleaseBudgetReservation(context.WithoutCancel(ctx), tenantID, pkg.KnowledgeBaseID, reqID)
			}
		}()
	}
	response, err := g.chatter.Complete(ctx, model.ChatRequest{
		ContextTemplate: g.template,
		Query:           query,
		Evidence:        evidence,
		MaxTokens:       512,
	})
	if err != nil {
		return models.WikiBlock{}, fmt.Errorf("wiki generation call failed: %w", err)
	}
	if g.governance != nil && tenantID != "" {
		usedModel := strings.TrimSpace(response.Model)
		if usedModel == "" {
			usedModel = strings.TrimSpace(g.chatter.Name())
		}
		promptTokens := response.PromptTokens
		completionTokens := response.CompletionTokens
		if promptTokens == 0 && completionTokens == 0 {
			promptTokens = token.Estimate(query)
			for _, item := range evidence {
				promptTokens += token.Estimate(item.HeadingPath) + token.Estimate(item.Text)
			}
			completionTokens = token.Estimate(response.Text)
		}
		if recordErr := g.governance.RecordUsage(context.WithoutCancel(ctx), modelregistry.UsageRecordInput{
			TenantID:         tenantID,
			KnowledgeBaseID:  pkg.KnowledgeBaseID,
			Operation:        "wiki_generation",
			Model:            usedModel,
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			RequestID:        reqID,
			ActorID:          "system",
		}); recordErr != nil {
			slog.Warn("wiki_generation_usage_record_failed", "tenant_id", tenantID, "knowledge_base_id", pkg.KnowledgeBaseID, "model", usedModel, "error", recordErr)
		} else if usedModel != "" {
			usageRecorded = true
		}
	}
	content := strings.TrimSpace(response.Text)
	if content == "" {
		// Local/extractive adapters legitimately return nothing when no evidence
		// sentence matches. The page block must still be grounded, so fall back to
		// the leading evidence text instead of emitting an unsourced paragraph.
		content = fallbackContent(selected)
	}
	if content == "" {
		return models.WikiBlock{}, nil
	}
	return models.WikiBlock{HeadingPath: heading, Content: content, SourceChunkIDs: ids}, nil
}

func fallbackContent(chunks []evidence.Chunk) string {
	parts := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		text := strings.TrimSpace(chunk.Content)
		if text == "" {
			continue
		}
		parts = append(parts, truncateRunes(text, 320))
		if len(parts) == 2 {
			break
		}
	}
	return strings.Join(parts, " ")
}

func sourcesFromBlocks(blocks []models.WikiBlock, packages []evidence.Package) []models.WikiPageSource {
	allowed := map[string]models.WikiPageSource{}
	for _, pkg := range packages {
		for _, chunk := range pkg.Chunks {
			allowed[chunk.ID] = models.WikiPageSource{
				TenantID: pkg.TenantID, KnowledgeBaseID: pkg.KnowledgeBaseID,
				DocumentID: pkg.DocumentID, DocumentVersionID: pkg.DocumentVersionID,
				ChunkID: chunk.ID, SourcePath: chunk.SourcePath, HeadingPath: chunk.HeadingPath, PageNumber: chunk.PageNumber,
			}
		}
	}
	seen := map[string]bool{}
	var sources []models.WikiPageSource
	for _, block := range blocks {
		for _, id := range block.SourceChunkIDs {
			source, ok := allowed[id]
			if !ok || seen[id] {
				continue
			}
			seen[id] = true
			sources = append(sources, source)
		}
	}
	sort.SliceStable(sources, func(i, j int) bool { return sources[i].ChunkID < sources[j].ChunkID })
	return sources
}

func (g *Generator) PageHash(page GeneratedPage, packages []evidence.Package) string {
	digest := sha256.New()
	digest.Write([]byte(page.PageType))
	digest.Write([]byte{0})
	digest.Write([]byte(page.Slug))
	digest.Write([]byte{0})
	digest.Write([]byte(page.Title))
	digest.Write([]byte{0})
	// Model and prompt version are part of the page identity: changing either
	// must create a new version instead of silently keeping stale generated text.
	digest.Write([]byte(g.chatter.Name()))
	digest.Write([]byte{0})
	digest.Write([]byte(g.promptVersion))
	digest.Write([]byte{0})
	for _, pkg := range packages {
		digest.Write([]byte(pkg.ID))
		digest.Write([]byte{0})
		digest.Write([]byte(pkg.ContentHash))
		digest.Write([]byte{0})
		digest.Write([]byte(fmt.Sprint(pkg.ACLVersion)))
		digest.Write([]byte{0})
	}
	for _, block := range page.Blocks {
		digest.Write([]byte(block.HeadingPath))
		digest.Write([]byte{0})
		digest.Write([]byte(block.Content))
		digest.Write([]byte{0})
		for _, id := range block.SourceChunkIDs {
			digest.Write([]byte(id))
			digest.Write([]byte{0})
		}
	}
	return hex.EncodeToString(digest.Sum(nil))
}

func evidenceChunks(pkg evidence.Package) []evidence.Chunk {
	chunks := make([]evidence.Chunk, 0, len(pkg.Chunks))
	for _, chunk := range pkg.Chunks {
		// Parent blocks duplicate their children's text. Pages cite child chunks,
		// which are the unit the Evidence Index actually scored.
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

func documentTitle(pkg evidence.Package, chunks []evidence.Chunk) string {
	for _, chunk := range chunks {
		if name := strings.TrimSpace(path.Base(chunk.SourcePath)); name != "" && name != "." && name != "/" {
			return name
		}
	}
	if len(pkg.DocumentID) > 12 {
		return "Document " + pkg.DocumentID[:12]
	}
	return "Document " + pkg.DocumentID
}

var citationPattern = regexp.MustCompile(`\s*\[\d+\]\s*$`)

func truncateRunes(value string, limit int) string {
	value = strings.TrimSpace(citationPattern.ReplaceAllString(value, ""))
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return strings.TrimSpace(string(runes[:limit])) + "…"
}

func newWikiBudgetRequestID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err == nil {
		return "wiki:" + hex.EncodeToString(buf)
	}
	return fmt.Sprintf("wiki:%d", time.Now().UTC().UnixNano())
}
