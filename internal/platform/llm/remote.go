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
	"net/http"
	"strings"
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
	healthURL      string
	supportsTools  bool
	supportsVision bool
	client         *http.Client
	guard          *resilience.Guard
}

type RemoteChatterOptions struct {
	BaseURL   string
	APIKey    string
	Model     string
	MaxTokens int
	Timeout   time.Duration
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
	httpClient := opts.HTTPClient
	if httpClient == nil {
		if guard := egress.DefaultGuard(); guard != nil {
			httpClient = guard.HTTPClient(opts.Timeout)
		} else {
			httpClient = &http.Client{Timeout: opts.Timeout}
		}
	}
	return &RemoteChatter{
		baseURL:        baseURL,
		apiKey:         opts.APIKey,
		model:          opts.Model,
		maxTokens:      opts.MaxTokens,
		healthURL:      healthURL,
		supportsTools:  supportsTools,
		supportsVision: supportsVision,
		client:         httpClient,
		guard:          guard,
	}, nil
}

func (c *RemoteChatter) Name() string { return c.model }

// SupportsTools reports whether this model accepts function schemas.
func (c *RemoteChatter) SupportsTools() bool { return c.supportsTools }

// SupportsToolCalls implements the per-model resolver for routing adapters.
func (c *RemoteChatter) SupportsToolCalls(context.Context, string) bool { return c.supportsTools }

// SupportsVision reports whether this model accepts image parts.
func (c *RemoteChatter) SupportsVision() bool { return c.supportsVision }

// SupportsVisionModel implements the per-model resolver for routing adapters.
func (c *RemoteChatter) SupportsVisionModel(context.Context, string) bool { return c.supportsVision }

// Probe reports provider reachability for the model catalog. The catalog caches
// the result, so this runs at most once per health TTL.
func (c *RemoteChatter) Probe(ctx context.Context) error {
	return netprobe.Check(ctx, c.healthURL, c.apiKey)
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
	Role         string                `json:"role"`
	Content      string                `json:"content,omitempty"`
	ToolCalls    []chatToolCall        `json:"tool_calls,omitempty"`
	ToolCallID   string                `json:"tool_call_id,omitempty"`
	Name         string                `json:"name,omitempty"`
	FunctionCall *chatToolCallFunction `json:"function_call,omitempty"`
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
	Model         string               `json:"model"`
	Messages      []chatRequestMessage `json:"messages"`
	Tools         []chatTool           `json:"tools,omitempty"`
	ToolChoice    string               `json:"tool_choice,omitempty"`
	MaxTokens     int                  `json:"max_tokens,omitempty"`
	Temperature   float64              `json:"temperature"`
	Stream        bool                 `json:"stream,omitempty"`
	StreamOptions *chatStreamOptions   `json:"stream_options,omitempty"`
}

type chatStreamChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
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
	if len(request.Images) > 0 && !c.supportsVision {
		return model.ChatResponse{}, fmt.Errorf("%w: model %s", model.ErrVisionUnsupported, modelName)
	}
	body, err := c.marshalChatRequest(request, modelName, maxTokens, false)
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
	if len(request.Images) > 0 && !c.supportsVision {
		return model.ChatResponse{}, fmt.Errorf("%w: model %s", model.ErrVisionUnsupported, modelName)
	}
	body, err := c.marshalChatRequest(request, modelName, maxTokens, true)
	if err != nil {
		return model.ChatResponse{}, err
	}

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
			span.SetAttributes(
				attribute.Int("gen_ai.usage.input_tokens", decoded.PromptTokens),
				attribute.Int("gen_ai.usage.output_tokens", decoded.CompletionTokens),
				attribute.String("gen_ai.response.model", decoded.Model),
			)
			return nil
		}

		var textBuilder strings.Builder
		responseModel := modelName
		promptTokens := 0
		completionTokens := 0
		emittedAny := false
		sawStreamEvent := false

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
				if delta := chunk.Choices[0].Delta.Content; delta != "" {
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

		response = model.ChatResponse{
			Text:             textBuilder.String(),
			Model:            responseModel,
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
		}
		span.SetAttributes(
			attribute.Int("gen_ai.usage.input_tokens", promptTokens),
			attribute.Int("gen_ai.usage.output_tokens", completionTokens),
			attribute.String("gen_ai.response.model", responseModel),
		)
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

func (c *RemoteChatter) marshalChatRequest(request model.ChatRequest, modelName string, maxTokens int, stream bool) ([]byte, error) {
	messages := make([]chatRequestMessage, 0, len(request.History)+2)
	system := chatRequestMessage{Role: "system"}
	if strings.TrimSpace(request.SystemInstruction) != "" {
		system.Content = request.SystemInstruction
	}
	messages = append(messages, system)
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
	reqPayload := chatRequest{
		Model:       modelName,
		Messages:    messages,
		Tools:       tools,
		ToolChoice:  toolChoice,
		MaxTokens:   maxTokens,
		Temperature: 0,
	}
	if stream {
		reqPayload.Stream = true
		reqPayload.StreamOptions = &chatStreamOptions{IncludeUsage: true}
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
