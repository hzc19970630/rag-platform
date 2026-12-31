package ingestion

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/netprobe"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
	"golang.org/x/time/rate"
)

// LocalEmbedder provides a deterministic, offline embedding adapter for local
// development and acceptance runs. It keeps the pipeline testable without
// pretending that a production model is configured. It is not a semantic
// model: the dimension is configurable only so the contract stays honest.
type LocalEmbedder struct {
	dimension int
}

func NewLocalEmbedder(dimension int) LocalEmbedder {
	if dimension <= 0 {
		dimension = 3
	}
	return LocalEmbedder{dimension: dimension}
}

func (e LocalEmbedder) Dimension() int { return e.dimension }

func (e LocalEmbedder) Name() string { return "local-deterministic" }

func (e LocalEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	result := make([][]float32, 0, len(texts))
	for _, text := range texts {
		values := make([]float32, e.dimension)
		for i := range values {
			// Re-hash per component so any configured dimension yields distinct
			// values instead of cycling through eight hash bytes.
			hash := sha256.Sum256([]byte(fmt.Sprintf("%s#%d", text, i)))
			raw := binary.BigEndian.Uint32(hash[0:4])
			values[i] = float32(raw)/float32(math.MaxUint32)*2 - 1
		}
		result = append(result, values)
	}
	return result, nil
}

// RemoteEmbedder calls an OpenAI-compatible /embeddings endpoint. It covers
// most hosted providers and self-hosted gateways (vLLM, one-api style proxies)
// without provider-specific SDKs.
type RemoteEmbedder struct {
	baseURL        string
	apiKey         string
	model          string
	dimension      int
	batchSize      int
	healthURL      string
	client         *http.Client
	guard          *resilience.Guard
	maxBatchTokens int
	charsPerToken  int
	limiter        *rate.Limiter
	retryAfterMax  time.Duration
}

type RemoteEmbedderOptions struct {
	BaseURL   string
	APIKey    string
	Model     string
	Dimension int
	BatchSize int
	Timeout   time.Duration
	// HealthURL overrides the liveness endpoint. Empty uses /models, which is
	// part of the OpenAI-compatible surface this adapter targets.
	HealthURL string
	// BatchMaxTokens caps one request by estimated tokens. Zero keeps only the
	// fixed BatchSize cap.
	BatchMaxTokens int
	// TPMBudget paces requests to this many tokens per minute. Zero disables.
	TPMBudget int64
	// CharsPerToken estimates tokens from rune count for batching and pacing.
	CharsPerToken int
	// RetryAfterMax caps a provider Retry-After pause. Zero uses 60s.
	RetryAfterMax time.Duration
	// Guard is optional; nil creates a breaker and tenant bulkhead. The batch
	// retry policy stays inside this adapter, so the guard does not retry again.
	Guard      *resilience.Guard
	HTTPClient *http.Client
}

func NewRemoteEmbedder(opts RemoteEmbedderOptions) (*RemoteEmbedder, error) {
	if strings.TrimSpace(opts.BaseURL) == "" {
		return nil, fmt.Errorf("embedding base url is required")
	}
	if strings.TrimSpace(opts.Model) == "" {
		return nil, fmt.Errorf("embedding model is required")
	}
	if opts.Dimension <= 0 {
		return nil, fmt.Errorf("embedding dimension must be positive")
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 32
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 60 * time.Second
	}
	if opts.CharsPerToken <= 0 {
		opts.CharsPerToken = 2
	}
	if opts.RetryAfterMax <= 0 {
		opts.RetryAfterMax = 60 * time.Second
	}
	baseURL := strings.TrimRight(opts.BaseURL, "/")
	healthURL := strings.TrimSpace(opts.HealthURL)
	if healthURL == "" {
		healthURL = baseURL + "/models"
	}
	guard := opts.Guard
	if guard == nil {
		cfg := resilience.DefaultConfig()
		cfg.MaxAttempts = 1
		guard = resilience.New(cfg)
	}
	var limiter *rate.Limiter
	if opts.TPMBudget > 0 {
		limiter = rate.NewLimiter(rate.Limit(float64(opts.TPMBudget)/60), int(opts.TPMBudget))
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: opts.Timeout}
	}
	return &RemoteEmbedder{
		baseURL: baseURL, apiKey: opts.APIKey, model: opts.Model,
		dimension: opts.Dimension, batchSize: opts.BatchSize,
		healthURL: healthURL, client: httpClient, guard: guard,
		maxBatchTokens: opts.BatchMaxTokens, charsPerToken: opts.CharsPerToken,
		limiter: limiter, retryAfterMax: opts.RetryAfterMax,
	}, nil
}

func (e *RemoteEmbedder) Dimension() int { return e.dimension }

func (e *RemoteEmbedder) Name() string { return e.model }

func parseRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if delay := time.Until(when); delay > 0 {
			return delay
		}
	}
	return 0
}

// Probe reports provider reachability for the model catalog.
func (e *RemoteEmbedder) Probe(ctx context.Context) error {
	return netprobe.Check(ctx, e.healthURL, e.apiKey)
}

// CloseIdleConnections releases idle HTTP connections held by the embedder client.
func (e *RemoteEmbedder) CloseIdleConnections() {
	if e != nil && e.client != nil {
		e.client.CloseIdleConnections()
	}
}

// Close implements io.Closer by releasing idle HTTP connections.
func (e *RemoteEmbedder) Close() error {
	e.CloseIdleConnections()
	return nil
}

type embeddingRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embeddingResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Usage *struct {
		PromptTokens int `json:"prompt_tokens"`
		TotalTokens  int `json:"total_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (e *RemoteEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	vectors, _, err := e.EmbedWithUsage(ctx, texts)
	return vectors, err
}

// EmbedWithUsage produces embeddings and reports the total prompt tokens billed
// across all batches, using the provider's `usage` object when present and
// falling back to estimateTextTokens otherwise.
func (e *RemoteEmbedder) EmbedWithUsage(ctx context.Context, texts []string) ([][]float32, int, error) {
	result := make([][]float32, 0, len(texts))
	totalTokens := 0
	for start := 0; start < len(texts); {
		end := start
		tokens := 0
		for end < len(texts) && end-start < e.batchSize {
			cost := e.estimateTextTokens(texts[end])
			if end > start && e.maxBatchTokens > 0 && tokens+cost > e.maxBatchTokens {
				break
			}
			tokens += cost
			end++
		}
		if tokens == 0 {
			tokens = 1
		}
		if e.limiter != nil {
			if err := e.limiter.WaitN(ctx, tokens); err != nil {
				return nil, totalTokens, err
			}
		}
		var (
			batch       [][]float32
			batchTokens int
		)
		if err := e.guard.Do(ctx, func(attemptCtx context.Context) error {
			var err error
			batch, batchTokens, err = e.embedBatchWithRetry(attemptCtx, texts[start:end])
			return err
		}); err != nil {
			return nil, totalTokens, err
		}
		result = append(result, batch...)
		totalTokens += batchTokens
		start = end
	}
	return result, totalTokens, nil
}

func (e *RemoteEmbedder) estimateTextTokens(text string) int {
	chars := len([]rune(text))
	if chars <= 0 {
		return 1
	}
	return (chars + e.charsPerToken - 1) / e.charsPerToken
}

const embedMaxAttempts = 3

const embedRetryMaxDelay = 2 * time.Second

// embedRetryBaseDelay is a variable so tests can shorten the backoff without
// sleeping through the production schedule.
var embedRetryBaseDelay = 250 * time.Millisecond

// embeddingTransportError marks a failure to reach the provider, which is worth
// retrying. Deterministic failures (bad status, malformed body, dimension
// mismatch) are left unmarked and fail after one attempt.
type embeddingTransportError struct {
	err error
}

func (e *embeddingTransportError) Error() string { return "call embedding provider: " + e.err.Error() }

func (e *embeddingTransportError) Unwrap() error { return e.err }

// embedStatusError carries the provider status so retries can distinguish a
// transient 429/5xx from a deterministic 4xx.
type embedStatusError struct {
	Status     int
	Body       string
	RetryAfter time.Duration
}

func (e *embedStatusError) Error() string {
	return fmt.Sprintf("embedding provider returned %d: %s", e.Status, e.Body)
}

func (e *RemoteEmbedder) embedBatchWithRetry(ctx context.Context, batch []string) ([][]float32, int, error) {
	var lastErr error
	for attempt := 1; attempt <= embedMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		vectors, tokens, err := e.embedBatch(ctx, batch)
		if err == nil {
			return vectors, tokens, nil
		}
		lastErr = err
		if attempt == embedMaxAttempts || !retryableEmbedError(err) {
			break
		}
		delay := embedRetryBaseDelay << (attempt - 1)
		if delay > embedRetryMaxDelay {
			delay = embedRetryMaxDelay
		}
		var status *embedStatusError
		if errors.As(lastErr, &status) && status.RetryAfter > delay {
			delay = status.RetryAfter
			if e.retryAfterMax > 0 && delay > e.retryAfterMax {
				delay = e.retryAfterMax
			}
		}
		slog.Warn("embedding_batch_retry", "attempt", attempt, "delay_ms", delay.Milliseconds(), "error", err)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, 0, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, 0, lastErr
}

func retryableEmbedError(err error) bool {
	var transport *embeddingTransportError
	if errors.As(err, &transport) {
		return true
	}
	var status *embedStatusError
	if errors.As(err, &status) {
		return status.Status == http.StatusTooManyRequests || status.Status >= 500
	}
	return false
}

func (e *RemoteEmbedder) embedBatch(ctx context.Context, batch []string) ([][]float32, int, error) {
	body, err := json.Marshal(embeddingRequest{Model: e.model, Input: batch})
	if err != nil {
		return nil, 0, fmt.Errorf("marshal embedding request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, e.baseURL+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, 0, fmt.Errorf("build embedding request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	if e.apiKey != "" {
		request.Header.Set("Authorization", "Bearer "+e.apiKey)
	}

	response, err := e.client.Do(request)
	if err != nil {
		return nil, 0, &embeddingTransportError{err: err}
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 32<<20))
	if err != nil {
		return nil, 0, fmt.Errorf("read embedding response: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		retryAfter := parseRetryAfter(response.Header.Get("Retry-After"))
		return nil, 0, &embedStatusError{Status: response.StatusCode, Body: strings.TrimSpace(string(raw)), RetryAfter: retryAfter}
	}

	var decoded embeddingResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, 0, fmt.Errorf("decode embedding response: %w", err)
	}
	if decoded.Error != nil && decoded.Error.Message != "" {
		return nil, 0, fmt.Errorf("embedding provider error: %s", decoded.Error.Message)
	}
	if len(decoded.Data) != len(batch) {
		return nil, 0, fmt.Errorf("embedding provider returned %d vectors for %d inputs", len(decoded.Data), len(batch))
	}

	vectors := make([][]float32, len(batch))
	for _, item := range decoded.Data {
		if item.Index < 0 || item.Index >= len(vectors) {
			return nil, 0, fmt.Errorf("embedding provider returned out-of-range index %d", item.Index)
		}
		if len(item.Embedding) != e.dimension {
			return nil, 0, fmt.Errorf("embedding dimension mismatch: configured %d, provider returned %d", e.dimension, len(item.Embedding))
		}
		vectors[item.Index] = item.Embedding
	}
	usedTokens := 0
	if decoded.Usage != nil {
		if decoded.Usage.PromptTokens > 0 {
			usedTokens = decoded.Usage.PromptTokens
		} else if decoded.Usage.TotalTokens > 0 {
			usedTokens = decoded.Usage.TotalTokens
		}
	}
	if usedTokens <= 0 {
		for _, text := range batch {
			usedTokens += e.estimateTextTokens(text)
		}
	}
	return vectors, usedTokens, nil
}
