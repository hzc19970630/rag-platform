package rerank

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/netprobe"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
)

const (
	ProtocolAuto      = "auto"
	ProtocolStandard  = "standard"
	ProtocolCohereV2  = "cohere_v2"
	ProtocolCohereV1  = "cohere_v1"
	ProtocolTEI       = "tei"
	ProtocolDashScope = "dashscope"
)

// RemoteReranker calls a remote rerank endpoint across standard OpenAI/Jina/
// SiliconFlow/vLLM/Xinference, Cohere v1/v2, HuggingFace TEI, and Alibaba
// DashScope wire dialects. The retrieval layer depends only on ports.Reranker,
// so swapping adapters or protocols is a configuration change, not a code change.
//
// The adapter only annotates scores: the fused score stays on the candidate
// because the citation layer reports it, and rerank_score carries the model's
// own relevance so rerank_threshold is comparable across adapters.
type RemoteReranker struct {
	baseURL         string
	endpointURL     string
	protocol        string
	latchedProtocol atomic.Value
	apiKey          string
	model           string
	healthURL       string
	client          *http.Client
	guard           *resilience.Guard
}

type RemoteRerankerOptions struct {
	BaseURL string
	APIKey  string
	Model   string
	// Protocol selects the wire dialect: ""/"auto" (default), "standard",
	// "cohere_v2", "cohere_v1", "tei", or "dashscope".
	Protocol string
	Timeout  time.Duration
	// HealthURL overrides the liveness endpoint. Empty derives /health safely
	// from BaseURL without double-appending onto /rerank or DashScope paths.
	HealthURL string
	// Guard is optional; nil creates a default breaker/bulkhead/retry budget.
	Guard      *resilience.Guard
	HTTPClient *http.Client
}

func normalizeRerankProtocol(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ProtocolAuto:
		return ProtocolAuto, nil
	case ProtocolStandard:
		return ProtocolStandard, nil
	case ProtocolCohereV2:
		return ProtocolCohereV2, nil
	case ProtocolCohereV1:
		return ProtocolCohereV1, nil
	case ProtocolTEI:
		return ProtocolTEI, nil
	case ProtocolDashScope:
		return ProtocolDashScope, nil
	default:
		return "", fmt.Errorf("unsupported rerank protocol %q", raw)
	}
}

func detectRerankProtocol(baseURL, configured string) string {
	if configured != ProtocolAuto {
		return configured
	}
	parsed, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil {
		return ProtocolAuto
	}
	host := strings.ToLower(parsed.Host)
	path := strings.ToLower(strings.TrimRight(parsed.Path, "/"))
	switch {
	case strings.Contains(path, "/compatible-api/"):
		return ProtocolStandard
	case strings.Contains(host, "dashscope") || strings.Contains(path, "/services/rerank/text-rerank"):
		return ProtocolDashScope
	case strings.HasSuffix(path, "/v2/rerank") || (strings.Contains(host, "cohere.") && strings.HasSuffix(path, "/v2")):
		return ProtocolCohereV2
	case strings.Contains(host, "cohere.") && (strings.HasSuffix(path, "/v1") || strings.HasSuffix(path, "/v1/rerank")):
		return ProtocolCohereV1
	default:
		return ProtocolAuto
	}
}

func resolveRerankEndpoint(baseURL, protocol string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	parsed, err := url.Parse(trimmed)
	path := ""
	if err == nil {
		path = strings.ToLower(strings.TrimRight(parsed.Path, "/"))
	}
	if protocol == ProtocolDashScope {
		switch {
		case strings.HasSuffix(path, "/text-rerank/text-rerank") || strings.HasSuffix(path, "/rerank") || strings.HasSuffix(path, "/reranks"):
			return trimmed
		case strings.HasSuffix(path, "/services/rerank/text-rerank"):
			return trimmed + "/text-rerank"
		case strings.Contains(path, "/compatible-mode") && err == nil && parsed.Scheme != "" && parsed.Host != "":
			return parsed.Scheme + "://" + parsed.Host + "/api/v1/services/rerank/text-rerank/text-rerank"
		case strings.HasSuffix(path, "/services/rerank"):
			return trimmed + "/text-rerank/text-rerank"
		case strings.HasSuffix(path, "/api/v1") || strings.HasSuffix(path, "/v1"):
			return trimmed + "/services/rerank/text-rerank/text-rerank"
		case path == "":
			return trimmed + "/api/v1/services/rerank/text-rerank/text-rerank"
		default:
			return trimmed + "/services/rerank/text-rerank/text-rerank"
		}
	}
	if strings.HasSuffix(path, "/rerank") || strings.HasSuffix(path, "/reranks") {
		return trimmed
	}
	return trimmed + "/rerank"
}

func resolveRerankHealthURL(baseURL, explicitHealthURL string) string {
	if trimmed := strings.TrimSpace(explicitHealthURL); trimmed != "" {
		return trimmed
	}
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	lower := strings.ToLower(trimmed)
	if idx := strings.Index(lower, "/services/rerank/text-rerank"); idx >= 0 {
		trimmed = strings.TrimRight(trimmed[:idx], "/")
	} else if strings.HasSuffix(lower, "/reranks") {
		trimmed = strings.TrimRight(trimmed[:len(trimmed)-len("/reranks")], "/")
	} else if strings.HasSuffix(lower, "/rerank") {
		trimmed = strings.TrimRight(trimmed[:len(trimmed)-len("/rerank")], "/")
	}
	return trimmed + "/health"
}

func NewRemoteReranker(options RemoteRerankerOptions) (*RemoteReranker, error) {
	if strings.TrimSpace(options.BaseURL) == "" {
		return nil, fmt.Errorf("rerank base URL is required")
	}
	if strings.TrimSpace(options.Model) == "" {
		return nil, fmt.Errorf("rerank model is required")
	}
	configuredProtocol, err := normalizeRerankProtocol(options.Protocol)
	if err != nil {
		return nil, err
	}
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	baseURL := strings.TrimRight(strings.TrimSpace(options.BaseURL), "/")
	protocol := detectRerankProtocol(baseURL, configuredProtocol)
	endpointURL := resolveRerankEndpoint(baseURL, protocol)
	healthURL := resolveRerankHealthURL(baseURL, options.HealthURL)
	httpClient := options.HTTPClient
	if httpClient == nil {
		if guard := egress.DefaultGuard(); guard != nil {
			httpClient = guard.HTTPClient(timeout)
		} else {
			httpClient = &http.Client{Timeout: timeout}
		}
	}
	guard := options.Guard
	if guard == nil {
		guard = resilience.New(resilience.DefaultConfig())
	}
	return &RemoteReranker{
		baseURL:     baseURL,
		endpointURL: endpointURL,
		protocol:    protocol,
		apiKey:      strings.TrimSpace(options.APIKey),
		model:       options.Model,
		healthURL:   healthURL,
		client:      httpClient,
		guard:       guard,
	}, nil
}

// Name is the configured model, matching the chat and embedding adapters so the
// model catalog registers names a knowledge-base binding can actually select.
func (r *RemoteReranker) Name() string { return r.model }

// Probe reports provider reachability for the model catalog.
func (r *RemoteReranker) Probe(ctx context.Context) error {
	return netprobe.Check(ctx, r.healthURL, r.apiKey)
}

// CloseIdleConnections releases idle HTTP connections held by the reranker client.
func (r *RemoteReranker) CloseIdleConnections() {
	if r != nil && r.client != nil {
		r.client.CloseIdleConnections()
	}
}

// Close implements io.Closer by releasing idle HTTP connections.
func (r *RemoteReranker) Close() error {
	r.CloseIdleConnections()
	return nil
}

type rerankRequest struct {
	Model           string   `json:"model"`
	Query           string   `json:"query"`
	Documents       []string `json:"documents"`
	ReturnDocuments bool     `json:"return_documents"`
}

type cohereV2RerankRequest struct {
	Model     string   `json:"model"`
	Query     string   `json:"query"`
	Documents []string `json:"documents"`
}

type teiRerankRequest struct {
	Query    string   `json:"query"`
	Texts    []string `json:"texts"`
	Truncate bool     `json:"truncate"`
}

type dashScopeRerankRequest struct {
	Model      string                    `json:"model"`
	Input      dashScopeRerankInput      `json:"input"`
	Parameters dashScopeRerankParameters `json:"parameters"`
}

type dashScopeRerankInput struct {
	Query     string   `json:"query"`
	Documents []string `json:"documents"`
}

type dashScopeRerankParameters struct {
	ReturnDocuments bool `json:"return_documents"`
	TopN            int  `json:"top_n,omitempty"`
}

type rerankResultItem struct {
	Index          *int     `json:"index"`
	RelevanceScore *float64 `json:"relevance_score"`
	Score          *float64 `json:"score"`
}

type rerankEnvelope struct {
	Results []rerankResultItem `json:"results"`
	Data    []rerankResultItem `json:"data"`
	Output  *struct {
		Results []rerankResultItem `json:"results"`
	} `json:"output"`
	Usage *struct {
		PromptTokens int `json:"prompt_tokens"`
		InputTokens  int `json:"input_tokens"`
		TotalTokens  int `json:"total_tokens"`
	} `json:"usage"`
	Meta *struct {
		Tokens *struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"tokens"`
	} `json:"meta"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (r *RemoteReranker) activeProtocol() string {
	if r.protocol != ProtocolAuto {
		return r.protocol
	}
	if latched, ok := r.latchedProtocol.Load().(string); ok && latched != "" {
		return latched
	}
	return ProtocolStandard
}

func encodeRerankPayload(protocol, model, query string, docs []string) ([]byte, error) {
	switch protocol {
	case ProtocolCohereV2:
		return json.Marshal(cohereV2RerankRequest{
			Model:     model,
			Query:     query,
			Documents: docs,
		})
	case ProtocolTEI:
		return json.Marshal(teiRerankRequest{
			Query:    query,
			Texts:    docs,
			Truncate: true,
		})
	case ProtocolDashScope:
		return json.Marshal(dashScopeRerankRequest{
			Model: model,
			Input: dashScopeRerankInput{
				Query:     query,
				Documents: docs,
			},
			Parameters: dashScopeRerankParameters{
				ReturnDocuments: false,
				TopN:            len(docs),
			},
		})
	default: // standard, cohere_v1
		return json.Marshal(rerankRequest{
			Model:           model,
			Query:           query,
			Documents:       docs,
			ReturnDocuments: false,
		})
	}
}

func isTEIMissingTexts422(body []byte) bool {
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "texts") &&
		(strings.Contains(lower, "missing field") || strings.Contains(lower, "field required"))
}

func decodeRerankResponse(body []byte) ([]rerankResultItem, int, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, 0, fmt.Errorf("decode rerank response: empty body")
	}
	if trimmed[0] == '[' {
		var items []rerankResultItem
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, 0, fmt.Errorf("decode rerank response: %w", err)
		}
		return items, 0, nil
	}
	var env rerankEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, 0, fmt.Errorf("decode rerank response: %w", err)
	}
	var items []rerankResultItem
	switch {
	case len(env.Results) > 0:
		items = env.Results
	case env.Output != nil && len(env.Output.Results) > 0:
		items = env.Output.Results
	case len(env.Data) > 0:
		items = env.Data
	}
	if len(items) == 0 {
		if env.Error != nil && strings.TrimSpace(env.Error.Message) != "" {
			return nil, 0, fmt.Errorf("rerank provider error: %s", strings.TrimSpace(env.Error.Message))
		}
		if strings.TrimSpace(env.Code) != "" && strings.TrimSpace(env.Message) != "" {
			return nil, 0, fmt.Errorf("rerank provider error (%s): %s", strings.TrimSpace(env.Code), strings.TrimSpace(env.Message))
		}
	}
	tokens := 0
	if env.Usage != nil {
		switch {
		case env.Usage.PromptTokens > 0:
			tokens = env.Usage.PromptTokens
		case env.Usage.InputTokens > 0:
			tokens = env.Usage.InputTokens
		case env.Usage.TotalTokens > 0:
			tokens = env.Usage.TotalTokens
		}
	}
	if tokens <= 0 && env.Meta != nil && env.Meta.Tokens != nil {
		if sum := env.Meta.Tokens.InputTokens + env.Meta.Tokens.OutputTokens; sum > 0 {
			tokens = sum
		}
	}
	return items, tokens, nil
}

func (r *RemoteReranker) Rerank(ctx context.Context, query string, candidates []ports.Candidate) ([]ports.Candidate, error) {
	return r.RerankWithModel(ctx, r.model, query, candidates)
}

// RerankWithModel reranks with the resolved knowledge-base model. An empty
// model falls back to the adapter's configured default.
func (r *RemoteReranker) RerankWithModel(ctx context.Context, model, query string, candidates []ports.Candidate) ([]ports.Candidate, error) {
	scored, _, err := r.RerankWithUsage(ctx, model, query, candidates)
	return scored, err
}

// RerankWithUsage reranks candidates and returns optional provider-reported
// token usage (0 when the upstream provider omits usage metadata).
func (r *RemoteReranker) RerankWithUsage(ctx context.Context, model, query string, candidates []ports.Candidate) ([]ports.Candidate, int, error) {
	if len(candidates) == 0 {
		return candidates, 0, nil
	}
	if strings.TrimSpace(model) == "" {
		model = r.model
	}
	documents := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		documents = append(documents, rerankDocumentText(candidate))
	}

	const maxRerankResponseBytes = 1 << 20
	postOnce := func(attemptCtx context.Context, proto string) (int, []byte, error) {
		payload, err := encodeRerankPayload(proto, model, query, documents)
		if err != nil {
			return 0, nil, fmt.Errorf("encode rerank request: %w", err)
		}
		request, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, r.endpointURL, bytes.NewReader(payload))
		if err != nil {
			return 0, nil, fmt.Errorf("build rerank request: %w", err)
		}
		request.Header.Set("Content-Type", "application/json")
		if r.apiKey != "" {
			request.Header.Set("Authorization", "Bearer "+r.apiKey)
		}
		response, err := r.client.Do(request)
		if err != nil {
			if attemptCtx.Err() != nil {
				return 0, nil, attemptCtx.Err()
			}
			if errors.Is(err, apperror.ErrEgressDenied) {
				return 0, nil, err
			}
			return 0, nil, resilience.Retryable(fmt.Errorf("rerank request: %w", err))
		}
		defer response.Body.Close()
		body, err := io.ReadAll(io.LimitReader(response.Body, maxRerankResponseBytes+1))
		if err != nil {
			if attemptCtx.Err() != nil {
				return 0, nil, attemptCtx.Err()
			}
			return 0, nil, resilience.Retryable(fmt.Errorf("read rerank response: %w", err))
		}
		if len(body) > maxRerankResponseBytes {
			return 0, nil, fmt.Errorf("rerank response exceeded %d byte limit", maxRerankResponseBytes)
		}
		return response.StatusCode, body, nil
	}

	var (
		parsedItems []rerankResultItem
		usedTokens  int
	)
	if err := r.guard.Do(ctx, func(attemptCtx context.Context) error {
		proto := r.activeProtocol()
		statusCode, body, err := postOnce(attemptCtx, proto)
		if err != nil {
			return err
		}
		// Auto-detect HuggingFace TEI behind an opaque URL: TEI rejects
		// `documents` with HTTP 422 mentioning missing field `texts`. Retry
		// once in TEI format and only latch ProtocolTEI after the retry
		// returns 200 OK and decodes cleanly.
		retriedTEI := false
		if statusCode == http.StatusUnprocessableEntity && r.protocol == ProtocolAuto && proto != ProtocolTEI && isTEIMissingTexts422(body) {
			retriedTEI = true
			statusCode, body, err = postOnce(attemptCtx, ProtocolTEI)
			if err != nil {
				return err
			}
		}
		if statusCode != http.StatusOK {
			return resilience.ProviderStatusError(statusCode, strings.TrimSpace(string(body)))
		}
		items, tokens, err := decodeRerankResponse(body)
		if err != nil {
			return err
		}
		if retriedTEI {
			r.latchedProtocol.Store(ProtocolTEI)
		}
		parsedItems = items
		usedTokens = tokens
		return nil
	}); err != nil {
		return nil, 0, err
	}

	scored := make([]ports.Candidate, len(candidates))
	copy(scored, candidates)
	annotated := 0
	for _, result := range parsedItems {
		if result.Index == nil {
			return nil, 0, fmt.Errorf("rerank endpoint omitted candidate index")
		}
		idx := *result.Index
		// An index outside the candidate set would mean the provider answered a
		// different request; refusing it keeps the score attached to the text it
		// was computed for.
		if idx < 0 || idx >= len(scored) {
			return nil, 0, fmt.Errorf("rerank endpoint returned index %d for %d candidates", idx, len(scored))
		}
		var score float64
		switch {
		case result.RelevanceScore != nil:
			score = *result.RelevanceScore
		case result.Score != nil:
			score = *result.Score
		default:
			return nil, 0, fmt.Errorf("rerank endpoint omitted score for index %d", idx)
		}
		if math.IsNaN(score) || math.IsInf(score, 0) {
			return nil, 0, fmt.Errorf("rerank endpoint returned non-finite score for index %d", idx)
		}
		value := score
		scored[idx].RerankScore = &value
		if !contains(scored[idx].Channels, ports.ChannelReranked) {
			channels := make([]string, len(scored[idx].Channels)+1)
			copy(channels, scored[idx].Channels)
			channels[len(channels)-1] = ports.ChannelReranked
			scored[idx].Channels = channels
		}
		annotated++
	}
	if annotated == 0 {
		return nil, 0, fmt.Errorf("rerank endpoint returned no results for %d candidates", len(scored))
	}

	ports.SortCandidates(scored)
	return scored, usedTokens, nil
}

func rerankDocumentText(candidate ports.Candidate) string {
	heading := strings.TrimSpace(candidate.HeadingPath)
	if heading == "" {
		return candidate.Content
	}
	if strings.TrimSpace(candidate.Content) == "" {
		return heading
	}
	return heading + "\n" + candidate.Content
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
