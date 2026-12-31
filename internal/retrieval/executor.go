package retrieval

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
)

const (
	FusionRRF = "rrf"
)

// RecallChannel is one independently executable recall path. A channel owns its
// own query shaping (top-k, threshold, embedding) so adding a channel does not
// change the executor or the retrieval service.
type RecallChannel interface {
	Name() string
	Recall(ctx context.Context, request RecallRequest, params Params) ([]Hit, error)
}

// FusionStrategy merges per-channel hit lists into one ranked candidate list.
// Channels are keyed by RecallChannel.Name so an unregistered channel still
// contributes provenance without a switch in the executor.
type FusionStrategy interface {
	Name() string
	Fuse(channels map[string][]Hit, params Params) []Candidate
}

// WeightedFusionStrategy is optionally implemented by fusion strategies that
// adapt channel weights using the executed QueryPlan (such as QueryProfile and
// ChannelWeights). Existing FusionStrategy implementations remain compatible.
type WeightedFusionStrategy interface {
	FuseWithPlan(channels map[string][]Hit, params Params, plan QueryPlan) []Candidate
}

// PlanExecutor runs the channels and fusion named by a QueryPlan. A single
// failing channel is dropped while the others may still ground the answer;
// every attempted channel failing fails the query.
type PlanExecutor struct {
	channels              map[string]RecallChannel
	fusions               map[string]FusionStrategy
	metrics               metrics.Recorder
	mu                    sync.RWMutex
	channelTimeouts       map[string]time.Duration
	defaultChannelTimeout time.Duration
}

// SetMetrics attaches an optional metrics recorder for degraded recall channel
// observability. Passing nil disables metric emission.
func (e *PlanExecutor) SetMetrics(recorder metrics.Recorder) {
	e.metrics = recorder
}

// SetChannelTimeout configures an optional soft timeout for a specific recall
// channel (such as "wiki" or "relation"). When a slow channel exceeds its soft
// timeout while the parent request context is still active, it degrades
// gracefully instead of aborting succeeded channels. Zero or negative disables.
func (e *PlanExecutor) SetChannelTimeout(channel string, timeout time.Duration) {
	name := strings.ToLower(strings.TrimSpace(channel))
	if name == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.channelTimeouts == nil {
		e.channelTimeouts = make(map[string]time.Duration)
	}
	if timeout <= 0 {
		delete(e.channelTimeouts, name)
		return
	}
	e.channelTimeouts[name] = timeout
}

// SetDefaultChannelTimeout configures an optional default soft timeout for any
// recall channel without a channel-specific override. Zero or negative disables.
func (e *PlanExecutor) SetDefaultChannelTimeout(timeout time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if timeout <= 0 {
		e.defaultChannelTimeout = 0
		return
	}
	e.defaultChannelTimeout = timeout
}

func (e *PlanExecutor) channelTimeoutFor(channel string) time.Duration {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if t, ok := e.channelTimeouts[strings.ToLower(channel)]; ok && t > 0 {
		return t
	}
	return e.defaultChannelTimeout
}

func NewPlanExecutor(channels []RecallChannel, fusions []FusionStrategy) *PlanExecutor {
	executor := &PlanExecutor{channels: map[string]RecallChannel{}, fusions: map[string]FusionStrategy{}}
	for _, channel := range channels {
		executor.RegisterChannel(channel)
	}
	for _, fusion := range fusions {
		executor.RegisterFusion(fusion)
	}
	if _, ok := executor.fusions[FusionRRF]; !ok {
		executor.RegisterFusion(RRFusion{})
	}
	return executor
}

func (e *PlanExecutor) RegisterChannel(channel RecallChannel) {
	if channel == nil {
		return
	}
	e.channels[strings.ToLower(channel.Name())] = channel
}

func (e *PlanExecutor) RegisterFusion(fusion FusionStrategy) {
	if fusion == nil {
		return
	}
	e.fusions[strings.ToLower(fusion.Name())] = fusion
}

type channelFailure struct {
	channel string
	err     error
}

func (e *PlanExecutor) Execute(ctx context.Context, plan QueryPlan, params Params, request RecallRequest) ([]Candidate, error) {
	selected := plan.recallChannels()
	hits := map[string][]Hit{}
	var (
		wait      sync.WaitGroup
		mu        sync.Mutex
		errs      []error
		failures  []channelFailure
		attempted int
	)
	// A request transaction pins one driver connection, and that connection
	// cannot execute two statements at once. Channels run one after another in
	// that mode; without it they stay parallel.
	serialized := tenantdb.RequestTxActive(ctx)
	run := func(channel RecallChannel) {
		channelCtx := ctx
		var cancel context.CancelFunc
		timeout := e.channelTimeoutFor(channel.Name())
		if timeout > 0 {
			channelCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		var (
			result []Hit
			err    error
		)
		if timeout > 0 && !serialized {
			type recallOutcome struct {
				hits []Hit
				err  error
			}
			done := make(chan recallOutcome, 1)
			go func() {
				defer func() {
					if recovered := recover(); recovered != nil {
						done <- recallOutcome{err: fmt.Errorf("panic: %v", recovered)}
					}
				}()
				h, callErr := channel.Recall(channelCtx, request, params)
				done <- recallOutcome{hits: h, err: callErr}
			}()
			select {
			case out := <-done:
				result, err = out.hits, out.err
			case <-channelCtx.Done():
				err = channelCtx.Err()
			}
		} else {
			func() {
				defer func() {
					if recovered := recover(); recovered != nil {
						err = fmt.Errorf("panic: %v", recovered)
					}
				}()
				result, err = channel.Recall(channelCtx, request, params)
			}()
		}
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", channel.Name(), err))
			failures = append(failures, channelFailure{channel: channel.Name(), err: err})
			return
		}
		hits[channel.Name()] = result
	}
	for _, name := range selected {
		channel, ok := e.channels[strings.ToLower(name)]
		if !ok {
			// A plan may enable a channel this deployment has not configured;
			// the remaining channels still serve the query, as before.
			continue
		}
		attempted++
		if serialized {
			run(channel)
			continue
		}
		wait.Add(1)
		go func(channel RecallChannel) {
			defer wait.Done()
			run(channel)
		}(channel)
	}
	wait.Wait()

	if attempted == 0 {
		return nil, fmt.Errorf("no retrieval channel is enabled for this knowledge base")
	}
	if ctx.Err() != nil {
		if len(errs) > 0 {
			return nil, fmt.Errorf("retrieval canceled: %w", errors.Join(append(errs, ctx.Err())...))
		}
		return nil, ctx.Err()
	}
	if len(errs) == attempted {
		return nil, fmt.Errorf("all retrieval channels failed: %w", errors.Join(errs...))
	}
	for _, failure := range failures {
		slog.Warn("retrieval_channel_degraded",
			"channel", failure.channel,
			"tenant_id", request.TenantID,
			"error", failure.err,
		)
		if e.metrics != nil {
			e.metrics.Inc("retrieval_channel_errors_total", metrics.Labels("channel", failure.channel))
		}
	}
	fusion, ok := e.fusions[strings.ToLower(defaultString(plan.Fusion, FusionRRF))]
	if !ok {
		return nil, fmt.Errorf("unsupported fusion strategy %q", plan.Fusion)
	}
	if weighted, ok := fusion.(WeightedFusionStrategy); ok {
		return weighted.FuseWithPlan(hits, params, plan), nil
	}
	return fusion.Fuse(hits, params), nil
}

// RRFRankedItem is one item merged across ranked recall lists with its
// deterministic deduplication key and combined RRF score.
type RRFRankedItem[T any] struct {
	Key   string
	Item  T
	Score float64
}

// RRFScore returns the reciprocal rank fusion contribution for a 1-based rank.
func RRFScore(rrfK, rank int) float64 {
	if rrfK < 0 {
		rrfK = 0
	}
	if rank < 1 {
		rank = 1
	}
	return 1.0 / float64(rrfK+rank)
}

// FuseRankedLists combines ordered recall lists via Reciprocal Rank Fusion,
// deduplicating by key(item) and sorting descending by combined RRF score with
// deterministic ascending key tie-breaking.
func FuseRankedLists[T any](lists [][]T, rrfK int, key func(T) string) []RRFRankedItem[T] {
	if len(lists) == 0 || key == nil {
		return []RRFRankedItem[T]{}
	}
	byKey := make(map[string]*RRFRankedItem[T])
	for _, list := range lists {
		if len(list) == 0 {
			continue
		}
		seenInList := make(map[string]struct{}, len(list))
		for index, item := range list {
			k := key(item)
			if _, dup := seenInList[k]; dup {
				continue
			}
			seenInList[k] = struct{}{}
			entry, exists := byKey[k]
			if !exists {
				entry = &RRFRankedItem[T]{Key: k, Item: item}
				byKey[k] = entry
			}
			entry.Score += RRFScore(rrfK, index+1)
		}
	}
	result := make([]RRFRankedItem[T], 0, len(byKey))
	for _, entry := range byKey {
		result = append(result, *entry)
	}
	sort.SliceStable(result, func(i, j int) bool {
		if result[i].Score != result[j].Score {
			return result[i].Score > result[j].Score
		}
		return result[i].Key < result[j].Key
	})
	return result
}

// RRFusion is the default reciprocal rank fusion: BM25 and cosine scores are
// not comparable, so results are merged by rank with the damping constant from
// the resolved retrieval parameters. Optional ChannelWeights scale per-channel
// contributions; when empty, all channels default to 1.0 (or adaptive weights
// derived from QueryPlan.QueryProfile in FuseWithPlan).
type RRFusion struct {
	ChannelWeights map[string]float64
}

func (RRFusion) Name() string { return FusionRRF }

func (r RRFusion) Fuse(channels map[string][]Hit, params Params) []Candidate {
	return r.fuseWeighted(channels, params, r.ChannelWeights)
}

func (r RRFusion) FuseWithPlan(channels map[string][]Hit, params Params, plan QueryPlan) []Candidate {
	weights := r.ChannelWeights
	if len(weights) == 0 {
		switch {
		case len(plan.ChannelWeights) > 0:
			weights = plan.ChannelWeights
		case plan.QueryProfile != "" && plan.QueryProfile != QueryProfileBalanced:
			weights = AdaptiveWeights(plan.QueryProfile)
		}
	}
	return r.fuseWeighted(channels, params, weights)
}

func (RRFusion) fuseWeighted(channels map[string][]Hit, params Params, weights map[string]float64) []Candidate {
	names := make([]string, 0, len(channels))
	for name := range channels {
		names = append(names, name)
	}
	sort.Strings(names)
	byID := map[string]*Candidate{}
	for _, channel := range names {
		mergeHits(byID, channels[channel], channel, params.RRFK, channelWeight(weights, channel))
	}
	result := make([]Candidate, 0, len(byID))
	for _, candidate := range byID {
		if candidate.VectorRank > 0 && candidate.KeywordRank > 0 {
			extras := make([]string, 0, len(candidate.Channels))
			for _, ch := range candidate.Channels {
				if ch != ChannelVector && ch != ChannelKeyword {
					extras = append(extras, ch)
				}
			}
			candidate.Channels = append([]string{ChannelBoth}, extras...)
		}
		result = append(result, *candidate)
	}
	SortCandidates(result)
	return result
}

func channelWeight(weights map[string]float64, channel string) float64 {
	if len(weights) == 0 {
		return 1.0
	}
	if w, ok := weights[channel]; ok && w > 0 {
		return w
	}
	if w, ok := weights[strings.ToLower(channel)]; ok && w > 0 {
		return w
	}
	return 1.0
}

func hitFusionKey(hit Hit) string {
	if hit.FusionKey != "" {
		return hit.FusionKey
	}
	return hit.ChunkID
}

func mergeHits(byID map[string]*Candidate, hits []Hit, channel string, rrfK int, weight float64) {
	if weight <= 0 {
		weight = 1.0
	}
	seenInChannel := make(map[string]struct{}, len(hits))
	for index, hit := range hits {
		key := hitFusionKey(hit)
		if key == "" {
			continue
		}
		if _, dup := seenInChannel[key]; dup {
			continue
		}
		seenInChannel[key] = struct{}{}
		rank := hit.Rank
		if rank <= 0 {
			rank = index + 1
		}
		candidate, exists := byID[key]
		if !exists {
			candidate = &Candidate{
				ChunkID:           hit.ChunkID,
				FusionKey:         hit.FusionKey,
				SourceChunkIDs:    appendUniqueStrings(nil, hit.SourceChunkIDs),
				ChunkRevision:     hit.ChunkRevision,
				DocumentID:        hit.DocumentID,
				DocumentVersionID: hit.DocumentVersionID,
				KnowledgeBaseID:   hit.KnowledgeBaseID,
				ParentID:          hit.ParentID,
				Ordinal:           hit.Ordinal,
				Content:           hit.Content,
				ContentHash:       hit.ContentHash,
				HeadingPath:       hit.HeadingPath,
				PageNumber:        hit.PageNumber,
				SourcePath:        hit.SourcePath,
			}
			byID[key] = candidate
		} else if len(hit.SourceChunkIDs) > 0 {
			candidate.SourceChunkIDs = appendUniqueStrings(candidate.SourceChunkIDs, hit.SourceChunkIDs)
		}
		candidate.Score += weight * RRFScore(rrfK, rank)
		switch channel {
		case ChannelVector:
			candidate.VectorRank = rank
			candidate.VectorScore = hit.Score
		case ChannelKeyword:
			candidate.KeywordRank = rank
			candidate.KeywordScore = hit.Score
		}
		if !contains(candidate.Channels, channel) {
			candidate.Channels = append(candidate.Channels, channel)
		}
	}
}

// recallChannels lets the plan decide which channels run. Plans written before
// the channel list existed fall back to the two evidence flags.
func (p QueryPlan) recallChannels() []string {
	if len(p.Channels) > 0 {
		return p.Channels
	}
	var channels []string
	if p.KeywordEnabled {
		channels = append(channels, ChannelKeyword)
	}
	if p.VectorEnabled {
		channels = append(channels, ChannelVector)
	}
	return channels
}

func defaultString(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func appendUniqueStrings(dst, src []string) []string {
	if len(src) == 0 {
		return dst
	}
	seen := make(map[string]struct{}, len(dst)+len(src))
	for _, item := range dst {
		seen[item] = struct{}{}
	}
	for _, item := range src {
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		dst = append(dst, item)
	}
	return dst
}

// KeywordChannel adapts a BM25 searcher to the recall channel contract.
type KeywordChannel struct {
	Searcher KeywordSearcher
}

func (c KeywordChannel) Name() string { return ChannelKeyword }

func (c KeywordChannel) Recall(ctx context.Context, request RecallRequest, params Params) ([]Hit, error) {
	request.TopK = params.KeywordTopK
	request.Threshold = params.KeywordThreshold
	return c.Searcher.SearchKeyword(ctx, request)
}

// maxEmbeddingSpaces bounds one query's vector fan-out. Every space costs one
// embedding call and one ANN scan; a larger mixed selection is almost always a
// mistake rather than a query that needs four-plus vector spaces.
const maxEmbeddingSpaces = 4

// VectorChannel adapts the vector index plus the per-knowledge-base embedding
// router. Targets are grouped by (model, dimension); each group is embedded and
// recalled separately, so vectors from two spaces are never compared.
type VectorChannel struct {
	Searcher VectorSearcher
	// Embedder is the deployment adapter. It serves targets when Resolver is
	// nil and is not used for a routed group.
	Embedder Embedder
	Resolver EmbeddingResolver
	// Metrics is optional; a nil recorder discards observations.
	Metrics metrics.Recorder
}

func (c VectorChannel) Name() string { return ChannelVector }

type vectorSpaceGroup struct {
	binding          EmbeddingBinding
	embedder         Embedder
	knowledgeBaseIDs []string
}

func (c VectorChannel) Recall(ctx context.Context, request RecallRequest, params Params) ([]Hit, error) {
	if params.EmbeddingTopK <= 0 || len(request.KnowledgeBaseIDs) == 0 {
		return nil, nil
	}
	groups, err := c.groups(ctx, request)
	if err != nil {
		return nil, err
	}
	if len(groups) <= 1 || tenantdb.RequestTxActive(ctx) {
		perSpace := make([][]Hit, 0, len(groups))
		for _, group := range groups {
			hits, err := c.recallSpace(ctx, request, params, group)
			if err != nil {
				return nil, err
			}
			perSpace = append(perSpace, hits)
		}
		return interleaveHits(perSpace, params.EmbeddingTopK), nil
	}
	perSpace := make([][]Hit, len(groups))
	spaceErrs := make([]error, len(groups))
	spaceCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	for idx, group := range groups {
		wg.Add(1)
		go func(position int, grp vectorSpaceGroup) {
			defer wg.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					spaceErrs[position] = fmt.Errorf("vector space recall panic: %v", recovered)
					cancel()
				}
			}()
			hits, callErr := c.recallSpace(spaceCtx, request, params, grp)
			if callErr != nil {
				spaceErrs[position] = callErr
				cancel()
				return
			}
			perSpace[position] = hits
		}(idx, group)
	}
	wg.Wait()
	for _, spaceErr := range spaceErrs {
		if spaceErr != nil {
			return nil, spaceErr
		}
	}
	return interleaveHits(perSpace, params.EmbeddingTopK), nil
}

func (c VectorChannel) groups(ctx context.Context, request RecallRequest) ([]vectorSpaceGroup, error) {
	if c.Resolver == nil {
		if c.Embedder == nil {
			return nil, fmt.Errorf("embedding adapter is not configured")
		}
		return []vectorSpaceGroup{{
			binding:          EmbeddingBinding{Model: c.Embedder.Name(), Dimension: c.Embedder.Dimension()},
			embedder:         c.Embedder,
			knowledgeBaseIDs: request.KnowledgeBaseIDs,
		}}, nil
	}
	groups := make([]vectorSpaceGroup, 0, len(request.KnowledgeBaseIDs))
	index := make(map[string]int, len(request.KnowledgeBaseIDs))
	for _, knowledgeBaseID := range request.KnowledgeBaseIDs {
		binding, embedder, err := c.Resolver.ResolveEmbedding(ctx, request.TenantID, knowledgeBaseID)
		if err != nil {
			return nil, fmt.Errorf("resolve embedding for knowledge base %s: %w", knowledgeBaseID, err)
		}
		key := fmt.Sprintf("%s\x00%d", binding.Model, binding.Dimension)
		position, exists := index[key]
		if !exists {
			index[key] = len(groups)
			groups = append(groups, vectorSpaceGroup{binding: binding, embedder: embedder})
			position = index[key]
		}
		groups[position].knowledgeBaseIDs = append(groups[position].knowledgeBaseIDs, knowledgeBaseID)
	}
	if len(groups) > maxEmbeddingSpaces {
		return nil, fmt.Errorf("query spans %d embedding spaces, the maximum is %d; query fewer knowledge bases or align their embedding models", len(groups), maxEmbeddingSpaces)
	}
	return groups, nil
}

func (c VectorChannel) recallSpace(ctx context.Context, request RecallRequest, params Params, group vectorSpaceGroup) ([]Hit, error) {
	vectors, err := group.embedder.Embed(ctx, []string{request.Query})
	if err != nil {
		if c.Metrics != nil {
			c.Metrics.Inc("model_errors_total", metrics.Labels("model", "embedding", "stage", "query"))
		}
		return nil, fmt.Errorf("embed query: %w", err)
	}
	if len(vectors) != 1 {
		return nil, fmt.Errorf("embed query returned %d vectors", len(vectors))
	}
	if len(vectors[0]) != group.binding.Dimension {
		return nil, fmt.Errorf("query vector dimension %d does not match the %s binding dimension %d", len(vectors[0]), group.binding.Model, group.binding.Dimension)
	}
	spaceRequest := request
	spaceRequest.KnowledgeBaseIDs = group.knowledgeBaseIDs
	spaceRequest.EmbeddingModel = group.binding.Model
	spaceRequest.TopK = params.EmbeddingTopK
	spaceRequest.Threshold = params.VectorThreshold
	spaceRequest.EFSearch = params.VectorEFSearch
	spaceRequest.Oversample = params.VectorOversample
	if (HasRestrictedFolders(group.knowledgeBaseIDs, request.Scope) || len(request.TagIDs) > 0) && spaceRequest.Oversample < 8 {
		spaceRequest.Oversample = 8
	}
	spaceRequest.IterativeScan = params.VectorIterativeScan
	return c.Searcher.SearchVector(ctx, spaceRequest, vectors[0])
}

// interleaveHits merges per-space results without comparing cosine scores
// across spaces: each round takes the next-best hit from every space, which
// preserves each space's internal ordering before RRF fusion.
func interleaveHits(spaces [][]Hit, limit int) []Hit {
	if limit <= 0 {
		return nil
	}
	merged := make([]Hit, 0, limit)
	for rank := 0; len(merged) < limit; rank++ {
		progressed := false
		for _, hits := range spaces {
			if rank >= len(hits) {
				continue
			}
			progressed = true
			hit := hits[rank]
			hit.Rank = len(merged) + 1
			hit.Channel = ChannelVector
			merged = append(merged, hit)
			if len(merged) == limit {
				break
			}
		}
		if !progressed {
			break
		}
	}
	return merged
}
