package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	contract "github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
)

const (
	openaiChatCompletionsFullPath = "/v1/chat/completions"
	defaultOpenAIRequestTimeout   = 5 * time.Minute
)

type openAIChatMessageWire struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type openAIChatCompletionRequestWire struct {
	Model       string                     `json:"model"`
	Messages    []openAIChatMessageWire    `json:"messages"`
	Stream      bool                       `json:"stream"`
	User        string                     `json:"user"`
	Temperature *float64                   `json:"temperature"`
	MaxTokens   *int                       `json:"max_tokens"`
	RAGOptions  *contract.OpenAIRAGOptions `json:"rag_options"`
}

// RegisterOpenAIRoutes mounts OpenAI-compatible GET /v1/models and
// POST /v1/chat/completions behind the standard authentication, rate-limit,
// tenant-RLS, DLP, citation-validation, and audit boundaries.
func RegisterOpenAIRoutes(protected *gin.RouterGroup, cfg config.Config, deps OpenAIDeps, logger *slog.Logger) {
	protected.GET("/models", func(c *gin.Context) {
		if deps.KnowledgeBase == nil {
			writeOpenAIError(c, apperror.ErrNotFound)
			return
		}
		principal := accessContext(c).Principal
		rows, err := deps.KnowledgeBase.List(c.Request.Context(), principal)
		if err != nil {
			writeOpenAIError(c, err)
			return
		}
		data := make([]contract.OpenAIModel, 0, len(rows))
		for _, row := range rows {
			data = append(data, contract.OpenAIModel{
				ID:                   "kb:" + row.ID,
				Object:               "model",
				Created:              row.CreatedAt.UTC().Unix(),
				OwnedBy:              row.TenantID,
				RAGKnowledgeBaseID:   row.ID,
				RAGKnowledgeBaseName: row.Name,
			})
		}
		c.JSON(http.StatusOK, contract.OpenAIModelList{
			Object: "list",
			Data:   data,
		})
	})

	protected.POST("/chat/completions", func(c *gin.Context) {
		if deps.Conversation == nil {
			writeOpenAIError(c, apperror.ErrNotFound)
			return
		}
		var req openAIChatCompletionRequestWire
		if err := c.ShouldBindJSON(&req); err != nil {
			var maxBytes *http.MaxBytesError
			if errors.As(err, &maxBytes) {
				writeOpenAIError(c, err)
				return
			}
			writeOpenAIInvalidRequest(c, "invalid JSON payload", "body")
			return
		}

		kbID, sessionID, responseModel := resolveOpenAITarget(req)
		if sessionID == "" && kbID == "" {
			writeOpenAIInvalidRequest(c, "model (e.g. kb:<knowledge_base_id>) or rag_options.knowledge_base_id is required", "model")
			return
		}
		if req.Temperature != nil {
			t := *req.Temperature
			if math.IsNaN(t) || math.IsInf(t, 0) || t < 0 || t > 2 {
				writeOpenAIInvalidRequest(c, "temperature must be between 0 and 2", "temperature")
				return
			}
		}
		if req.MaxTokens != nil && *req.MaxTokens <= 0 {
			writeOpenAIInvalidRequest(c, "max_tokens must be positive", "max_tokens")
			return
		}
		query, extraSystem, extraHistory, ok := parseOpenAIMessages(req.Messages)
		if !ok {
			writeOpenAIInvalidRequest(c, "messages must contain at least one non-empty user message", "messages")
			return
		}

		askCtx := c.Request.Context()
		var cancelAsk context.CancelFunc
		if _, hasDeadline := askCtx.Deadline(); !hasDeadline {
			timeout := defaultOpenAIRequestTimeout
			if cfg.Chat.TimeoutSec > 0 {
				candidate := time.Duration(cfg.Chat.TimeoutSec) * time.Second * 3
				if candidate > timeout {
					timeout = candidate
				}
			}
			askCtx, cancelAsk = context.WithTimeout(askCtx, timeout)
			defer cancelAsk()
		}

		principal := accessContext(c).Principal
		createdSession := false
		if sessionID == "" {
			// Pass an empty title here so raw unscreened prompts are never persisted
			// to conversations.title before Query DLP runs inside Conversation.Ask.
			// touchConversation populates the title from the screened query on finish.
			conv, err := deps.Conversation.CreateConversation(askCtx, principal, conversation.CreateConversationInput{
				KnowledgeBaseID: kbID,
				Title:           "",
			})
			if err != nil {
				writeOpenAIError(c, err)
				return
			}
			sessionID = conv.ID
			createdSession = true
		}

		persistSession := !createdSession || req.RAGOptions == nil || req.RAGOptions.PersistSession == nil || *req.RAGOptions.PersistSession
		cleanupSession := func() {
			if !createdSession {
				return
			}
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 5*time.Second)
			defer cancel()
			_ = deps.Conversation.DeleteConversation(cleanCtx, principal, sessionID)
		}

		askInput := conversation.AskInput{
			ConversationID:         sessionID,
			Query:                  query,
			RequestID:              requestIDFor(c),
			ExtraHistory:           extraHistory,
			ExtraSystemInstruction: extraSystem,
			Temperature:            req.Temperature,
			MaxTokens:              req.MaxTokens,
		}
		includeCitations := true
		if req.RAGOptions != nil {
			askInput.TagIDs = append([]string(nil), req.RAGOptions.TagIDs...)
			askInput.SessionOverride = req.RAGOptions.SessionOverride
			if req.RAGOptions.IncludeCitations != nil {
				includeCitations = *req.RAGOptions.IncludeCitations
			}
		}

		responseSessionID := sessionID
		if !persistSession {
			responseSessionID = ""
		}

		created := time.Now().UTC().Unix()
		if !req.Stream {
			result, err := deps.Conversation.Ask(askCtx, principal, askInput, nil)
			if err != nil {
				cleanupSession()
				writeOpenAIError(c, err)
				return
			}
			if !persistSession {
				cleanupSession()
			}
			if spec, isErr := classifyAnswerFailure(result.Status, result.ErrorCode); isErr {
				writeOpenAIErrorSpec(c, spec, nil)
				return
			}
			resp := buildOpenAICompletionResponse(result, created, responseModel, responseSessionID, includeCitations)
			if logger != nil {
				logger.Info("openai_completion_finished", "request_id", result.RequestID, "status", result.Status, "citations", len(result.Citations), "stream", false)
			}
			c.JSON(http.StatusOK, resp)
			return
		}

		defer enterAnswerTail(deps.Metrics)()
		stream := newOpenAISSEStream(c, created, responseModel)
		defer stream.close()
		if askInput.RequestID != "" {
			stream.setRequestID(askInput.RequestID)
		}
		// Buffer provisional deltas in memory (up to maxBufferedDeltaBytes) until
		// citation validation, mid-flight ACL re-checks, and output DLP succeed.
		// OpenAI SSE clients have no revocation frame, so unvalidated text must
		// never hit the wire. Start the SSE stream + heartbeat pings once
		// pre-flight auth and query DLP pass (at EventStatus) so proxies stay alive.
		const maxBufferedDeltaBytes = 1 << 20
		var (
			bufferedDeltas []string
			bufferedBytes  int
			bufferOverflow bool
		)
		emit := func(event conversation.Event) error {
			if event.RequestID != "" {
				stream.setRequestID(event.RequestID)
			}
			switch event.Type {
			case conversation.EventStatus:
				return stream.ensureStarted()
			case conversation.EventDelta:
				chunk, _ := event.Data["delta"].(string)
				if chunk != "" && !bufferOverflow {
					if bufferedBytes+len(chunk) > maxBufferedDeltaBytes {
						bufferOverflow = true
						bufferedDeltas = nil
					} else {
						bufferedDeltas = append(bufferedDeltas, chunk)
						bufferedBytes += len(chunk)
					}
				}
				return nil
			default:
				return nil
			}
		}

		shouldCleanup := !persistSession
		defer func() {
			if shouldCleanup {
				cleanupSession()
			}
		}()

		result, err := deps.Conversation.Ask(askCtx, principal, askInput, emit)
		if err != nil {
			shouldCleanup = true
			if !stream.isStarted() {
				writeOpenAIError(c, err)
				return
			}
			_ = stream.emitError(err)
			return
		}

		if result.RequestID != "" {
			stream.setRequestID(result.RequestID)
		}
		if spec, isErr := classifyAnswerFailure(result.Status, result.ErrorCode); isErr {
			if !stream.isStarted() {
				writeOpenAIErrorSpec(c, spec, nil)
				return
			}
			_ = stream.emitErrorSpec(spec, nil)
			return
		}
		if err := stream.ensureStarted(); err != nil {
			return
		}
		if result.Status == conversation.AnswerCompleted && !bufferOverflow && len(bufferedDeltas) > 0 && deltasMatchContent(bufferedDeltas, bufferedBytes, result.Content) {
			for _, chunk := range bufferedDeltas {
				if err := stream.emitDelta(chunk); err != nil {
					return
				}
			}
		} else if result.Content != "" {
			if err := stream.emitDelta(result.Content); err != nil {
				return
			}
		}
		_ = stream.finish(result, responseSessionID, includeCitations)
		if logger != nil {
			logger.Info("openai_completion_finished", "request_id", result.RequestID, "status", result.Status, "citations", len(result.Citations), "stream", true)
		}
	})
}

func resolveOpenAITarget(req openAIChatCompletionRequestWire) (kbID, sessionID, responseModel string) {
	rawModel := strings.TrimSpace(req.Model)
	if req.RAGOptions != nil {
		kbID = strings.TrimSpace(req.RAGOptions.KnowledgeBaseID)
		sessionID = strings.TrimSpace(req.RAGOptions.SessionID)
	}
	if kbID == "" && rawModel != "" {
		if strings.HasPrefix(rawModel, "kb:") {
			kbID = strings.TrimSpace(strings.TrimPrefix(rawModel, "kb:"))
		} else {
			kbID = rawModel
		}
	}
	responseModel = rawModel
	if responseModel == "" && kbID != "" {
		responseModel = "kb:" + kbID
	}
	return kbID, sessionID, responseModel
}

func parseOpenAIMessages(messages []openAIChatMessageWire) (query string, extraSystem string, extraHistory []model.Turn, ok bool) {
	lastUserIdx := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if !strings.EqualFold(strings.TrimSpace(messages[i].Role), "user") {
			continue
		}
		text := extractOpenAIMessageText(messages[i].Content)
		if strings.TrimSpace(text) != "" {
			lastUserIdx = i
			query = text
			break
		}
	}
	if lastUserIdx < 0 {
		return "", "", nil, false
	}
	var systemParts []string
	for i, msg := range messages {
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		text := extractOpenAIMessageText(msg.Content)
		if strings.TrimSpace(text) == "" {
			continue
		}
		switch role {
		case "system", "developer":
			systemParts = append(systemParts, text)
		case "user", "assistant":
			if i < lastUserIdx {
				extraHistory = append(extraHistory, model.Turn{Role: role, Content: text})
			}
		}
	}
	return query, strings.Join(systemParts, "\n\n"), extraHistory, true
}

func openAIFinishReason(result conversation.AnswerResult) string {
	if result.Status == conversation.AnswerRefused || result.ErrorCode == apperror.CodeDLPBlocked {
		return "content_filter"
	}
	return "stop"
}

func extractOpenAIMessageText(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var plain string
	if err := json.Unmarshal(raw, &plain); err == nil {
		return strings.TrimSpace(plain)
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var collected []string
		for _, part := range parts {
			if (part.Type == "" || part.Type == "text") && strings.TrimSpace(part.Text) != "" {
				collected = append(collected, strings.TrimSpace(part.Text))
			}
		}
		return strings.Join(collected, "\n")
	}
	return ""
}

func buildOpenAICompletionResponse(result conversation.AnswerResult, created int64, responseModel, sessionID string, includeCitations bool) contract.OpenAIChatCompletionResponse {
	resp := contract.OpenAIChatCompletionResponse{
		ID:      "chatcmpl-" + result.RequestID,
		Object:  "chat.completion",
		Created: created,
		Model:   responseModel,
		Choices: []contract.OpenAIChatChoice{
			{
				Index: 0,
				Message: contract.OpenAIChatMessage{
					Role:    "assistant",
					Content: result.Content,
				},
				FinishReason: openAIFinishReason(result),
			},
		},
		Usage: contract.OpenAIUsage{
			PromptTokens:     result.PromptTokens,
			CompletionTokens: result.CompletionTokens,
			TotalTokens:      result.PromptTokens + result.CompletionTokens,
		},
		RAGStatus:    result.Status,
		RAGRequestID: result.RequestID,
		RAGSessionID: sessionID,
	}
	if includeCitations && len(result.Citations) > 0 {
		resp.RAGCitations = views.Citations(result.Citations)
	}
	return resp
}

type openAISSEStream struct {
	c            *gin.Context
	mu           sync.Mutex
	flusher      http.Flusher
	completionID string
	created      int64
	model        string
	started      bool
	pingInterval time.Duration
	done         chan struct{}
	stopOnce     sync.Once
	wg           sync.WaitGroup
}

func newOpenAISSEStream(c *gin.Context, created int64, model string) *openAISSEStream {
	flusher, _ := c.Writer.(http.Flusher)
	return &openAISSEStream{
		c:            c,
		flusher:      flusher,
		created:      created,
		model:        model,
		pingInterval: defaultSSEPingInterval,
	}
}

func (s *openAISSEStream) isStarted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started
}

func (s *openAISSEStream) setRequestID(requestID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.completionID == "" && strings.TrimSpace(requestID) != "" {
		s.completionID = "chatcmpl-" + strings.TrimSpace(requestID)
	}
}

func (s *openAISSEStream) idLocked() string {
	if s.completionID != "" {
		return s.completionID
	}
	return fmt.Sprintf("chatcmpl-%d", s.created)
}

func (s *openAISSEStream) ensureStarted() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return nil
	}
	s.started = true
	s.c.Header("Content-Type", "text/event-stream")
	s.c.Header("Cache-Control", "no-cache")
	s.c.Header("Connection", "keep-alive")
	s.c.Header("X-Accel-Buffering", "no")
	s.c.Status(http.StatusOK)
	s.done = make(chan struct{})
	if s.flusher != nil {
		interval := s.pingInterval
		if interval <= 0 {
			interval = defaultSSEPingInterval
		}
		s.wg.Add(1)
		go s.heartbeat(interval)
	}
	return s.writeChunkLocked(contract.OpenAIChatCompletionChunk{
		ID:      s.idLocked(),
		Object:  "chat.completion.chunk",
		Created: s.created,
		Model:   s.model,
		Choices: []contract.OpenAIChatChunkChoice{
			{
				Index: 0,
				Delta: contract.OpenAIChatDelta{Role: "assistant"},
			},
		},
	})
}

func (s *openAISSEStream) heartbeat(interval time.Duration) {
	defer s.wg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
		}
		s.mu.Lock()
		select {
		case <-s.done:
			s.mu.Unlock()
			return
		default:
		}
		_, err := fmt.Fprint(s.c.Writer, ": ping\n\n")
		if err == nil {
			s.flusher.Flush()
		}
		s.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (s *openAISSEStream) close() {
	s.mu.Lock()
	if s.done != nil {
		s.stopOnce.Do(func() {
			close(s.done)
		})
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *openAISSEStream) emitDelta(content string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeChunkLocked(contract.OpenAIChatCompletionChunk{
		ID:      s.idLocked(),
		Object:  "chat.completion.chunk",
		Created: s.created,
		Model:   s.model,
		Choices: []contract.OpenAIChatChunkChoice{
			{
				Index: 0,
				Delta: contract.OpenAIChatDelta{Content: content},
			},
		},
	})
}

func (s *openAISSEStream) finish(result conversation.AnswerResult, sessionID string, includeCitations bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done != nil {
		s.stopOnce.Do(func() {
			close(s.done)
		})
	}
	reason := openAIFinishReason(result)
	chunk := contract.OpenAIChatCompletionChunk{
		ID:      s.idLocked(),
		Object:  "chat.completion.chunk",
		Created: s.created,
		Model:   s.model,
		Choices: []contract.OpenAIChatChunkChoice{
			{
				Index:        0,
				Delta:        contract.OpenAIChatDelta{},
				FinishReason: &reason,
			},
		},
		Usage: &contract.OpenAIUsage{
			PromptTokens:     result.PromptTokens,
			CompletionTokens: result.CompletionTokens,
			TotalTokens:      result.PromptTokens + result.CompletionTokens,
		},
		RAGStatus:    result.Status,
		RAGRequestID: result.RequestID,
		RAGSessionID: sessionID,
	}
	if includeCitations && len(result.Citations) > 0 {
		chunk.RAGCitations = views.Citations(result.Citations)
	}
	if err := s.writeChunkLocked(chunk); err != nil {
		return err
	}
	if _, err := fmt.Fprint(s.c.Writer, "data: [DONE]\n\n"); err != nil {
		return err
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return nil
}

func deltasMatchContent(deltas []string, totalBytes int, content string) bool {
	if totalBytes != len(content) {
		return false
	}
	offset := 0
	for _, chunk := range deltas {
		if !strings.HasPrefix(content[offset:], chunk) {
			return false
		}
		offset += len(chunk)
	}
	return offset == len(content)
}

func (s *openAISSEStream) emitError(err error) error {
	return s.emitErrorSpec(classifyDomainError(err), err)
}

func (s *openAISSEStream) emitErrorSpec(spec domainErrorSpec, err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		return nil
	}
	if s.done != nil {
		s.stopOnce.Do(func() {
			close(s.done)
		})
	}
	s.c.Set(errorCodeCtxKey, spec.code)
	payload, marshalErr := json.Marshal(buildOpenAIErrorResponseFromSpec(spec, err))
	if marshalErr != nil {
		return marshalErr
	}
	if _, writeErr := fmt.Fprintf(s.c.Writer, "data: %s\n\ndata: [DONE]\n\n", payload); writeErr != nil {
		return writeErr
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return nil
}

func (s *openAISSEStream) writeChunkLocked(chunk contract.OpenAIChatCompletionChunk) error {
	payload, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(s.c.Writer, "data: %s\n\n", payload); err != nil {
		return err
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return nil
}

func writeOpenAIInvalidRequest(c *gin.Context, message, param string) {
	c.Set(errorCodeCtxKey, apperror.CodeInvalidRequest)
	c.AbortWithStatusJSON(http.StatusBadRequest, contract.OpenAIErrorResponse{
		Error: contract.OpenAIErrorDetail{
			Message: message,
			Type:    "invalid_request_error",
			Param:   param,
			Code:    apperror.CodeInvalidRequest,
		},
	})
}

func buildOpenAIErrorResponseFromSpec(spec domainErrorSpec, err error) contract.OpenAIErrorResponse {
	message := spec.message
	if message == "" {
		switch {
		case spec.status >= http.StatusBadRequest && spec.status < http.StatusInternalServerError && err != nil:
			message = err.Error()
		case spec.status == http.StatusGatewayTimeout:
			message = "request timed out"
		default:
			message = "internal server error"
		}
	}
	errType := "server_error"
	switch spec.status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		errType = "invalid_request_error"
	case http.StatusUnauthorized:
		errType = "authentication_error"
	case http.StatusForbidden:
		errType = "permission_error"
	case http.StatusNotFound:
		errType = "not_found_error"
	case http.StatusConflict:
		errType = "conflict_error"
	case http.StatusTooManyRequests:
		errType = "rate_limit_error"
	case http.StatusRequestTimeout, 499:
		errType = "request_cancelled"
	case http.StatusGatewayTimeout:
		errType = "timeout_error"
	}
	return contract.OpenAIErrorResponse{
		Error: contract.OpenAIErrorDetail{
			Message: message,
			Type:    errType,
			Code:    spec.code,
		},
	}
}

// classifyAnswerFailure maps terminal non-refusal error statuses returned inside
// conversation.AnswerResult to sanitized HTTP error specs shared by OpenAI
// /v1/chat/completions and remote MCP ask. AnswerRefused stays a normal 200
// response (finish_reason=content_filter on OpenAI) and is never classified as
// an upstream failure.
func classifyAnswerFailure(status, errorCode string) (domainErrorSpec, bool) {
	switch status {
	case conversation.AnswerTimedOut:
		return domainErrorSpec{
			status:  http.StatusGatewayTimeout,
			code:    "gateway_timeout",
			message: "upstream model request timed out",
			matched: true,
		}, true
	case conversation.AnswerCancelled:
		return domainErrorSpec{
			status:  http.StatusRequestTimeout,
			code:    "request_cancelled",
			message: "request was cancelled",
			matched: true,
		}, true
	case conversation.AnswerFailed:
		switch errorCode {
		case conversation.CodeModelError:
			return domainErrorSpec{
				status:  http.StatusBadGateway,
				code:    "bad_gateway",
				message: "upstream model service failed to generate an answer",
				matched: true,
			}, true
		case apperror.CodeQuotaExceeded:
			return domainErrorSpec{
				status:  http.StatusTooManyRequests,
				code:    apperror.CodeQuotaExceeded,
				message: "model budget quota exceeded",
				matched: true,
			}, true
		default:
			return domainErrorSpec{
				status:  http.StatusInternalServerError,
				code:    apperror.CodeInternal,
				message: "failed to generate an answer",
				matched: true,
			}, true
		}
	default:
		return domainErrorSpec{}, false
	}
}

func writeOpenAIErrorSpec(c *gin.Context, spec domainErrorSpec, err error) {
	if spec.code == apperror.CodeRateLimited && c.Writer.Header().Get("Retry-After") == "" {
		c.Header("Retry-After", "60")
	}
	c.Set(errorCodeCtxKey, spec.code)
	c.AbortWithStatusJSON(spec.status, buildOpenAIErrorResponseFromSpec(spec, err))
}

func writeOpenAIError(c *gin.Context, err error) {
	writeOpenAIErrorSpec(c, classifyDomainError(err), err)
}
