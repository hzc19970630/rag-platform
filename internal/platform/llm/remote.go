package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/netprobe"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
)

// RemoteChatter calls an OpenAI-compatible /chat/completions endpoint, which
// covers hosted providers and self-hosted gateways without provider SDKs.
type RemoteChatter struct {
	baseURL        string
	apiKey         string
	model          string
	maxTokens      int
	temperature    *float64
	healthURL      string
	supportsTools  bool
	supportsVision bool
	visionModels   map[string]struct{}
	client         *http.Client
	streamClient   *http.Client
	guard          *resilience.Guard
}

type RemoteChatterOptions struct {
	BaseURL   string
	APIKey    string
	Model     string
	MaxTokens int
	// Temperature optionally overrides the default deterministic 0 temperature.
	Temperature *float64
	Timeout     time.Duration
	// HealthURL overrides the liveness endpoint. Empty uses /models, which is
	// part of the OpenAI-compatible surface this adapter targets.
	HealthURL string
	// Guard is optional; nil creates a default breaker/bulkhead/retry budget.
	Guard *resilience.Guard
	// SupportsTools declares the model can accept function schemas. Nil means
	// true for OpenAI-compatible endpoints; a model entry may opt out.
	SupportsTools *bool
	// SupportsVision declares the model accepts image parts. Nil means false:
	// OCR must never assume an endpoint renders images.
	SupportsVision *bool
	// VisionModels lists additional model names served by this endpoint that
	// accept image parts (for example OCR_VISION_MODEL sharing CHAT_BASE_URL)
	// without declaring vision support on the default text chat model.
	VisionModels []string
	// HTTPClient optionally supplies an egress-guarded HTTP client. Nil uses
	// egress.DefaultGuard() when configured, otherwise a plain http.Client.
	HTTPClient *http.Client
}

func NewRemoteChatter(opts RemoteChatterOptions) (*RemoteChatter, error) {
	if strings.TrimSpace(opts.BaseURL) == "" {
		return nil, fmt.Errorf("chat base url is required")
	}
	if strings.TrimSpace(opts.Model) == "" {
		return nil, fmt.Errorf("chat model is required")
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 60 * time.Second
	}
	if opts.MaxTokens <= 0 {
		opts.MaxTokens = 1024
	}
	baseURL := strings.TrimRight(opts.BaseURL, "/")
	healthURL := strings.TrimSpace(opts.HealthURL)
	if healthURL == "" {
		healthURL = baseURL + "/models"
	}
	guard := opts.Guard
	if guard == nil {
		guard = resilience.New(resilience.DefaultConfig())
	}
	supportsTools := true
	if opts.SupportsTools != nil {
		supportsTools = *opts.SupportsTools
	}
	supportsVision := false
	if opts.SupportsVision != nil {
		supportsVision = *opts.SupportsVision
	}
	var visionModels map[string]struct{}
	for _, vm := range opts.VisionModels {
		if trimmed := strings.TrimSpace(vm); trimmed != "" {
			if visionModels == nil {
				visionModels = make(map[string]struct{}, len(opts.VisionModels))
			}
			visionModels[trimmed] = struct{}{}
		}
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		if guard := egress.DefaultGuard(); guard != nil {
			httpClient = guard.HTTPClient(opts.Timeout)
		} else {
			httpClient = &http.Client{Timeout: opts.Timeout}
		}
	}
	var temp *float64
	if opts.Temperature != nil && !math.IsNaN(*opts.Temperature) && !math.IsInf(*opts.Temperature, 0) {
		v := *opts.Temperature
		temp = &v
	}
	streamClient := buildStreamingHTTPClient(httpClient, opts.Timeout)
	return &RemoteChatter{
		baseURL:        baseURL,
		apiKey:         opts.APIKey,
		model:          opts.Model,
		maxTokens:      opts.MaxTokens,
		temperature:    temp,
		healthURL:      healthURL,
		supportsTools:  supportsTools,
		supportsVision: supportsVision,
		visionModels:   visionModels,
		client:         httpClient,
		streamClient:   streamClient,
		guard:          guard,
	}, nil
}

type temperatureContextKey struct{}

// WithTemperature attaches an optional per-request sampling temperature override
// onto ctx for RemoteChatter calls. Values that are NaN or Inf are ignored.
func WithTemperature(ctx context.Context, temperature float64) context.Context {
	if ctx == nil || math.IsNaN(temperature) || math.IsInf(temperature, 0) {
		return ctx
	}
	return context.WithValue(ctx, temperatureContextKey{}, temperature)
}

func temperatureFromContext(ctx context.Context) (float64, bool) {
	if ctx == nil {
		return 0, false
	}
	v, ok := ctx.Value(temperatureContextKey{}).(float64)
	if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// buildStreamingHTTPClient creates a dedicated streaming client with Timeout=0
// so long SSE generations are governed by the caller's request context rather
// than a fixed whole-request http.Client.Timeout, while ResponseHeaderTimeout
// still bounds stalled providers that never send response headers.
func buildStreamingHTTPClient(base *http.Client, headerTimeout time.Duration) *http.Client {
	client := &http.Client{
		Timeout:       0,
		CheckRedirect: base.CheckRedirect,
		Jar:           base.Jar,
	}
	switch tr := base.Transport.(type) {
	case nil:
		if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
			cloned := dt.Clone()
			cloned.ResponseHeaderTimeout = headerTimeout
			client.Transport = cloned
		} else {
			client.Transport = &http.Transport{ResponseHeaderTimeout: headerTimeout}
		}
	case *http.Transport:
		cloned := tr.Clone()
		if headerTimeout > 0 && (cloned.ResponseHeaderTimeout == 0 || cloned.ResponseHeaderTimeout > headerTimeout) {
			cloned.ResponseHeaderTimeout = headerTimeout
		}
		client.Transport = cloned
	default:
		client.Transport = &headerTimeoutRoundTripper{
			base:          tr,
			headerTimeout: headerTimeout,
		}
	}
	return client
}

type headerTimeoutRoundTripper struct {
	base          http.RoundTripper
	headerTimeout time.Duration
}

type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

func (rt *headerTimeoutRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt.headerTimeout <= 0 {
		return rt.base.RoundTrip(req)
	}
	reqCtx, cancel := context.WithCancel(req.Context())
	var state atomic.Int32 // 0=pending, 1=headers received, 2=header timeout
	timer := time.AfterFunc(rt.headerTimeout, func() {
		if state.CompareAndSwap(0, 2) {
			cancel()
		}
	})
	resp, err := rt.base.RoundTrip(req.WithContext(reqCtx))
	timer.Stop()
	if !state.CompareAndSwap(0, 1) {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		cancel()
		return nil, fmt.Errorf("awaiting response headers: %w", context.DeadlineExceeded)
	}
	if err != nil {
		cancel()
		return nil, err
	}
	if resp != nil && resp.Body != nil {
		resp.Body = &cancelOnCloseBody{ReadCloser: resp.Body, cancel: cancel}
	} else {
		cancel()
	}
	return resp, nil
}

func (c *RemoteChatter) Name() string { return c.model }

// SupportsTools reports whether this model accepts function schemas.
func (c *RemoteChatter) SupportsTools() bool { return c.supportsTools }

// SupportsToolCalls implements the per-model resolver for routing adapters.
func (c *RemoteChatter) SupportsToolCalls(context.Context, string) bool { return c.supportsTools }

// SupportsVision reports whether this model accepts image parts.
func (c *RemoteChatter) SupportsVision() bool { return c.supportsVision }

// SupportsVisionModel implements the per-model resolver for routing adapters.
func (c *RemoteChatter) SupportsVisionModel(_ context.Context, modelName string) bool {
	if c.supportsVision {
		return true
	}
	name := strings.TrimSpace(modelName)
	if name == "" {
		name = c.model
	}
	_, ok := c.visionModels[name]
	return ok
}

// Probe reports provider reachability for the model catalog. The catalog caches
// the result, so this runs at most once per health TTL.
func (c *RemoteChatter) Probe(ctx context.Context) error {
	return netprobe.Check(ctx, c.healthURL, c.apiKey)
}

// CloseIdleConnections releases idle HTTP connections held by both the regular
// and streaming HTTP clients.
func (c *RemoteChatter) CloseIdleConnections() {
	if c == nil {
		return
	}
	if c.client != nil {
		c.client.CloseIdleConnections()
	}
	if c.streamClient != nil && c.streamClient != c.client {
		c.streamClient.CloseIdleConnections()
	}
}

// Close implements io.Closer by releasing idle HTTP connections.
func (c *RemoteChatter) Close() error {
	c.CloseIdleConnections()
	return nil
}

type chatToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type chatTool struct {
	Type     string           `json:"type"`
	Function chatToolFunction `json:"function"`
}

type chatToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatToolCall struct {
	ID       string               `json:"id"`
	Type     string               `json:"type"`
	Function chatToolCallFunction `json:"function"`
}

type chatMessage struct {
	Role             string                `json:"role"`
	Content          string                `json:"content,omitempty"`
	ReasoningContent string                `json:"reasoning_content,omitempty"`
	ToolCalls        []chatToolCall        `json:"tool_calls,omitempty"`
	ToolCallID       string                `json:"tool_call_id,omitempty"`
	Name             string                `json:"name,omitempty"`
	FunctionCall     *chatToolCallFunction `json:"function_call,omitempty"`
}

// chatRequestMessage is the outbound shape: Content is a plain string, or a
// list of content parts when images are attached.
type chatRequestMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content,omitempty"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Name       string         `json:"name,omitempty"`
}

type chatContentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *chatImageURL `json:"image_url,omitempty"`
}

type chatImageURL struct {
	URL string `json:"url"`
}

type chatStreamOptions struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

type chatRequest struct {
	Model               string               `json:"model"`
	Messages            []chatRequestMessage `json:"messages"`
	Tools               []chatTool           `json:"tools,omitempty"`
	ToolChoice          string               `json:"tool_choice,omitempty"`
	MaxTokens           int                  `json:"max_tokens,omitempty"`
	MaxCompletionTokens int                  `json:"max_completion_tokens,omitempty"`
	Temperature         *float64             `json:"temperature,omitempty"`
	Stream              bool                 `json:"stream,omitempty"`
	StreamOptions       *chatStreamOptions   `json:"stream_options,omitempty"`
}

type chatStreamDelta struct {
	Content          string `json:"content"`
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

type chatStreamChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta        chatStreamDelta `json:"delta"`
		FinishReason string          `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// isReasoningModel reports whether modelName identifies an OpenAI reasoning
// series model (o1, o1-*, o3, o3-*, o4-mini*, gpt-5*) that requires
// max_completion_tokens and rejects non-default temperature parameters.
// Optional provider prefixes (e.g. "openai/o3-mini") and version suffixes
// (e.g. "gpt-5@2025-08-07") are stripped before matching.
func isReasoningModel(modelName string) bool {
	name := strings.ToLower(strings.TrimSpace(modelName))
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	if idx := strings.Index(name, "@"); idx >= 0 {
		name = name[:idx]
	}
	name = strings.TrimSpace(name)
	switch {
	case name == "o1" || strings.HasPrefix(name, "o1-"):
		return true
	case name == "o3" || strings.HasPrefix(name, "o3-"):
		return true
	case strings.HasPrefix(name, "o4-mini"):
		return true
	case strings.HasPrefix(name, "gpt-5"):
		return true
	default:
		return false
	}
}

type chatResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message      chatMessage `json:"message"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c *RemoteChatter) Complete(ctx context.Context, request model.ChatRequest) (response model.ChatResponse, err error) {
	maxTokens := request.MaxTokens
	if maxTokens <= 0 {
		maxTokens = c.maxTokens
	}
	modelName := strings.TrimSpace(request.Model)
	if modelName == "" {
		modelName = c.model
	}
	ctx, span := observability.StartSpan(ctx, "llm.chat",
		attribute.String("gen_ai.operation.name", "chat"),
		attribute.String("gen_ai.request.model", modelName),
		attribute.Int("gen_ai.request.max_tokens", maxTokens),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	if len(request.Tools) > 0 && !c.supportsTools {
		return model.ChatResponse{}, fmt.Errorf("%w: model %s", model.ErrToolsUnsupported, modelName)
	}
	if len(request.Images) > 0 && !c.SupportsVisionModel(ctx, modelName) {
		return model.ChatResponse{}, fmt.Errorf("%w: model %s", model.ErrVisionUnsupported, modelName)
	}
	body, err := c.marshalChatRequest(ctx, request, modelName, maxTokens, false, false)
	if err != nil {
		return model.ChatResponse{}, err
	}
	if err := c.guard.Do(ctx, func(attemptCtx context.Context) error {
		httpRequest, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("build chat request: %w", err)
		}
		httpRequest.Header.Set("Content-Type", "application/json")
		if c.apiKey != "" {
			httpRequest.Header.Set("Authorization", "Bearer "+c.apiKey)
		}
		httpResponse, err := c.client.Do(httpRequest)
		if err != nil {
			if attemptCtx.Err() != nil {
				return attemptCtx.Err()
			}
			if errors.Is(err, apperror.ErrEgressDenied) {
				return err
			}
			return resilience.Retryable(fmt.Errorf("call chat provider: %w", err))
		}
		defer httpResponse.Body.Close()
		const maxChatResponseBytes = 16 << 20
		raw, err := io.ReadAll(io.LimitReader(httpResponse.Body, maxChatResponseBytes+1))
		if err != nil {
			if attemptCtx.Err() != nil {
				return attemptCtx.Err()
			}
			return resilience.Retryable(fmt.Errorf("read chat response: %w", err))
		}
		if len(raw) > maxChatResponseBytes {
			return fmt.Errorf("chat response exceeded %d byte limit", maxChatResponseBytes)
		}
		if httpResponse.StatusCode < 200 || httpResponse.StatusCode >= 300 {
			return resilience.ProviderStatusError(httpResponse.StatusCode, strings.TrimSpace(string(raw)))
		}
		decoded, err := decodeChatJSON(raw, modelName)
		if err != nil {
			return err
		}
		response = decoded
		span.SetAttributes(
			attribute.Int("gen_ai.usage.input_tokens", decoded.PromptTokens),
			attribute.Int("gen_ai.usage.output_tokens", decoded.CompletionTokens),
			attribute.String("gen_ai.response.model", decoded.Model),
		)
		return nil
	}); err != nil {
		return model.ChatResponse{}, err
	}
	return response, nil
}

// StreamComplete executes a streaming OpenAI-compatible chat completion and
// delivers incremental content deltas to onDelta. When tools are requested, it
// delegates cleanly to Complete. If a provider responds with non-SSE JSON, it
// parses the response and delivers the text through onDelta without a second
// round-trip.
func (c *RemoteChatter) StreamComplete(ctx context.Context, request model.ChatRequest, onDelta func(string) error) (response model.ChatResponse, err error) {
	if len(request.Tools) > 0 {
		resp, completeErr := c.Complete(ctx, request)
		if completeErr != nil {
			return model.ChatResponse{}, completeErr
		}
		if onDelta != nil && resp.Text != "" && len(resp.ToolCalls) == 0 {
			if cbErr := onDelta(resp.Text); cbErr != nil {
				return model.ChatResponse{}, cbErr
			}
		}
		return resp, nil
	}

	maxTokens := request.MaxTokens
	if maxTokens <= 0 {
		maxTokens = c.maxTokens
	}
	modelName := strings.TrimSpace(request.Model)
	if modelName == "" {
		modelName = c.model
	}
	ctx, span := observability.StartSpan(ctx, "llm.chat.stream",
		attribute.String("gen_ai.operation.name", "chat"),
		attribute.String("gen_ai.request.model", modelName),
		attribute.Int("gen_ai.request.max_tokens", maxTokens),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	if len(request.Images) > 0 && !c.SupportsVisionModel(ctx, modelName) {
		return model.ChatResponse{}, fmt.Errorf("%w: model %s", model.ErrVisionUnsupported, modelName)
	}
	resp, streamErr := c.streamCompleteOnce(ctx, request, modelName, maxTokens, true, onDelta)
	if streamErr != nil && isUnsupportedStreamOptionsError(streamErr) {
		resp, streamErr = c.streamCompleteOnce(ctx, request, modelName, maxTokens, false, onDelta)
	}
	if streamErr != nil {
		return model.ChatResponse{}, streamErr
	}
	span.SetAttributes(
		attribute.Int("gen_ai.usage.input_tokens", resp.PromptTokens),
		attribute.Int("gen_ai.usage.output_tokens", resp.CompletionTokens),
		attribute.String("gen_ai.response.model", resp.Model),
	)
	return resp, nil
}

func (c *RemoteChatter) streamCompleteOnce(ctx context.Context, request model.ChatRequest, modelName string, maxTokens int, includeStreamOptions bool, onDelta func(string) error) (model.ChatResponse, error) {
	body, err := c.marshalChatRequest(ctx, request, modelName, maxTokens, true, includeStreamOptions)
	if err != nil {
		return model.ChatResponse{}, err
	}

	var response model.ChatResponse
	var callbackErr error
	if err := c.guard.Do(ctx, func(attemptCtx context.Context) error {
		httpRequest, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("build chat stream request: %w", err)
		}
		httpRequest.Header.Set("Content-Type", "application/json")
		httpRequest.Header.Set("Accept", "text/event-stream, application/json")
		if c.apiKey != "" {
			httpRequest.Header.Set("Authorization", "Bearer "+c.apiKey)
		}
		streamClient := c.streamClient
		if streamClient == nil {
			streamClient = c.client
		}
		httpResponse, err := streamClient.Do(httpRequest)
		if err != nil {
			if attemptCtx.Err() != nil {
				return attemptCtx.Err()
			}
			if errors.Is(err, apperror.ErrEgressDenied) {
				return err
			}
			return resilience.Retryable(fmt.Errorf("call chat provider: %w", err))
		}
		defer httpResponse.Body.Close()

		if httpResponse.StatusCode < 200 || httpResponse.StatusCode >= 300 {
			raw, _ := io.ReadAll(io.LimitReader(httpResponse.Body, 1<<20))
			return resilience.ProviderStatusError(httpResponse.StatusCode, strings.TrimSpace(string(raw)))
		}

		contentType := strings.ToLower(strings.TrimSpace(httpResponse.Header.Get("Content-Type")))
		if !strings.Contains(contentType, "text/event-stream") {
			const maxChatResponseBytes = 16 << 20
			raw, err := io.ReadAll(io.LimitReader(httpResponse.Body, maxChatResponseBytes+1))
			if err != nil {
				if attemptCtx.Err() != nil {
					return attemptCtx.Err()
				}
				return resilience.Retryable(fmt.Errorf("read chat response: %w", err))
			}
			if len(raw) > maxChatResponseBytes {
				return fmt.Errorf("chat response exceeded %d byte limit", maxChatResponseBytes)
			}
			decoded, err := decodeChatJSON(raw, modelName)
			if err != nil {
				return err
			}
			if onDelta != nil && decoded.Text != "" {
				if cbErr := onDelta(decoded.Text); cbErr != nil {
					callbackErr = cbErr
					return nil
				}
			}
			response = decoded
			return nil
		}

		var textBuilder strings.Builder
		var reasoningBuilder strings.Builder
		responseModel := modelName
		promptTokens := 0
		completionTokens := 0
		emittedAny := false
		sawStreamEvent := false
		sawDone := false
		sawFinishReason := false

		scanner := bufio.NewScanner(io.LimitReader(httpResponse.Body, 32<<20))
		scanner.Buffer(make([]byte, 64<<10), 4<<20)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, ":") {
				continue
			}
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "" {
				continue
			}
			if payload == "[DONE]" {
				sawStreamEvent = true
				sawDone = true
				break
			}
			var chunk chatStreamChunk
			if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
				return fmt.Errorf("decode chat stream chunk: %w", err)
			}
			if chunk.Error != nil && chunk.Error.Message != "" {
				return fmt.Errorf("chat provider error: %s", chunk.Error.Message)
			}
			if chunk.Model != "" {
				responseModel = chunk.Model
			}
			if chunk.Usage != nil {
				promptTokens = chunk.Usage.PromptTokens
				completionTokens = chunk.Usage.CompletionTokens
			}
			if len(chunk.Choices) > 0 {
				sawStreamEvent = true
				choice := chunk.Choices[0]
				if strings.TrimSpace(choice.FinishReason) != "" {
					sawFinishReason = true
				}
				if choice.Delta.ReasoningContent != "" {
					reasoningBuilder.WriteString(choice.Delta.ReasoningContent)
				}
				if delta := choice.Delta.Content; delta != "" {
					textBuilder.WriteString(delta)
					emittedAny = true
					if onDelta != nil {
						if cbErr := onDelta(delta); cbErr != nil {
							callbackErr = cbErr
							return nil
						}
					}
				}
			}
		}
		if scanErr := scanner.Err(); scanErr != nil {
			if attemptCtx.Err() != nil {
				return attemptCtx.Err()
			}
			if !emittedAny && !errors.Is(scanErr, bufio.ErrTooLong) {
				return resilience.Retryable(fmt.Errorf("read chat stream: %w", scanErr))
			}
			return fmt.Errorf("read chat stream: %w", scanErr)
		}
		if !sawStreamEvent {
			return resilience.Retryable(fmt.Errorf("chat provider returned empty stream"))
		}
		if !sawDone && !sawFinishReason {
			truncErr := fmt.Errorf("chat stream truncated before completion (unexpected EOF without finish_reason or [DONE])")
			if !emittedAny {
				return resilience.Retryable(truncErr)
			}
			return truncErr
		}

		response = model.ChatResponse{
			Text:             textBuilder.String(),
			ReasoningText:    reasoningBuilder.String(),
			Model:            responseModel,
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
		}
		return nil
	}); err != nil {
		if callbackErr != nil {
			return model.ChatResponse{}, callbackErr
		}
		return model.ChatResponse{}, err
	}
	if callbackErr != nil {
		return model.ChatResponse{}, callbackErr
	}
	return response, nil
}

func isUnsupportedStreamOptionsError(err error) bool {
	var statusErr *resilience.StatusError
	if !errors.As(err, &statusErr) {
		return false
	}
	if statusErr.StatusCode != http.StatusBadRequest && statusErr.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	msg := strings.ToLower(statusErr.Message)
	for _, needle := range []string{
		"stream_options",
		"include_usage",
		"unknown field",
		"unrecognized",
		"extra_forbidden",
		"additional properties",
		"unsupported field",
		"unsupported parameter",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func (c *RemoteChatter) marshalChatRequest(ctx context.Context, request model.ChatRequest, modelName string, maxTokens int, stream, includeStreamOptions bool) ([]byte, error) {
	messages := make([]chatRequestMessage, 0, len(request.History)+2)
	if strings.TrimSpace(request.SystemInstruction) != "" {
		messages = append(messages, chatRequestMessage{
			Role:    "system",
			Content: request.SystemInstruction,
		})
	}
	for _, turn := range request.History {
		messages = append(messages, turnRequestMessage(turn))
	}
	userText := model.ApplyContextTemplate(request.ContextTemplate, request.Query, request.Evidence)
	if strings.TrimSpace(userText) != "" || strings.TrimSpace(request.Query) != "" || len(request.Images) > 0 || len(request.History) == 0 {
		user := chatRequestMessage{Role: "user"}
		if len(request.Images) > 0 {
			parts := make([]chatContentPart, 0, len(request.Images)+1)
			if strings.TrimSpace(userText) != "" {
				parts = append(parts, chatContentPart{Type: "text", Text: userText})
			}
			for _, image := range request.Images {
				parts = append(parts, chatContentPart{
					Type:     "image_url",
					ImageURL: &chatImageURL{URL: "data:" + image.MimeType + ";base64," + base64.StdEncoding.EncodeToString(image.Content)},
				})
			}
			user.Content = parts
		} else {
			user.Content = userText
		}
		messages = append(messages, user)
	}
	tools := make([]chatTool, 0, len(request.Tools))
	for _, spec := range request.Tools {
		tools = append(tools, chatTool{
			Type: "function",
			Function: chatToolFunction{
				Name: spec.Name, Description: spec.Description, Parameters: spec.InputSchema,
			},
		})
	}
	toolChoice := request.ToolChoice
	if toolChoice == "" && len(tools) > 0 {
		toolChoice = "auto"
	}
	temperature := 0.0
	if c.temperature != nil {
		temperature = *c.temperature
	}
	if ctxTemp, ok := temperatureFromContext(ctx); ok {
		temperature = ctxTemp
	}
	if request.Temperature != nil && !math.IsNaN(*request.Temperature) && !math.IsInf(*request.Temperature, 0) {
		temperature = *request.Temperature
	}
	reqPayload := chatRequest{
		Model:      modelName,
		Messages:   messages,
		Tools:      tools,
		ToolChoice: toolChoice,
	}
	if isReasoningModel(modelName) {
		reqPayload.MaxCompletionTokens = maxTokens
		// OpenAI reasoning models reject explicit non-default temperature and
		// legacy max_tokens; leave Temperature nil so it is omitted from JSON.
	} else {
		reqPayload.MaxTokens = maxTokens
		temp := temperature
		reqPayload.Temperature = &temp
	}
	if stream {
		reqPayload.Stream = true
		if includeStreamOptions {
			reqPayload.StreamOptions = &chatStreamOptions{IncludeUsage: true}
		}
	}
	body, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, fmt.Errorf("marshal chat request: %w", err)
	}
	return body, nil
}

func decodeChatJSON(raw []byte, fallbackModel string) (model.ChatResponse, error) {
	var decoded chatResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return model.ChatResponse{}, fmt.Errorf("decode chat response: %w", err)
	}
	if decoded.Error != nil && decoded.Error.Message != "" {
		return model.ChatResponse{}, fmt.Errorf("chat provider error: %s", decoded.Error.Message)
	}
	if len(decoded.Choices) == 0 {
		return model.ChatResponse{}, fmt.Errorf("chat provider returned no choices")
	}
	responseModel := decoded.Model
	if responseModel == "" {
		responseModel = fallbackModel
	}
	choice := decoded.Choices[0]
	calls := make([]model.ToolCall, 0, len(choice.Message.ToolCalls)+1)
	for index, call := range choice.Message.ToolCalls {
		if call.Type != "" && call.Type != "function" {
			continue
		}
		id := call.ID
		if id == "" {
			id = fmt.Sprintf("call_%d", index)
		}
		calls = append(calls, model.ToolCall{ID: id, Name: call.Function.Name, Arguments: call.Function.Arguments})
	}
	if legacy := choice.Message.FunctionCall; legacy != nil && legacy.Name != "" {
		calls = append(calls, model.ToolCall{ID: "call_legacy", Name: legacy.Name, Arguments: legacy.Arguments})
	}
	return model.ChatResponse{
		Text:             choice.Message.Content,
		ReasoningText:    choice.Message.ReasoningContent,
		ToolCalls:        calls,
		Model:            responseModel,
		PromptTokens:     decoded.Usage.PromptTokens,
		CompletionTokens: decoded.Usage.CompletionTokens,
	}, nil
}

func turnRequestMessage(turn model.Turn) chatRequestMessage {
	message := chatRequestMessage{Role: turn.Role}
	if strings.TrimSpace(turn.Content) != "" {
		message.Content = turn.Content
	}
	if turn.Role == "tool" {
		message.ToolCallID = turn.ToolCallID
		message.Name = turn.Name
		return message
	}
	for _, call := range turn.ToolCalls {
		message.ToolCalls = append(message.ToolCalls, chatToolCall{
			ID: call.ID, Type: "function",
			Function: chatToolCallFunction{Name: call.Name, Arguments: call.Arguments},
		})
	}
	return message
}
