package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	contract "github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
)

const openaiChatCompletionsFullPath = "/v1/chat/completions"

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
func RegisterOpenAIRoutes(protected *gin.RouterGroup, _ config.Config, deps OpenAIDeps, logger *slog.Logger) {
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
		query, ok := extractLastOpenAIUserMessage(req.Messages)
		if !ok {
			writeOpenAIInvalidRequest(c, "messages must contain at least one non-empty user message", "messages")
			return
		}

		principal := accessContext(c).Principal
		if sessionID == "" {
			// Pass an empty title here so raw unscreened prompts are never persisted
			// to conversations.title before Query DLP runs inside Conversation.Ask.
			// touchConversation populates the title from the screened query on finish.
			conv, err := deps.Conversation.CreateConversation(c.Request.Context(), principal, conversation.CreateConversationInput{
				KnowledgeBaseID: kbID,
				Title:           "",
			})
			if err != nil {
				writeOpenAIError(c, err)
				return
			}
			sessionID = conv.ID
		}

		askInput := conversation.AskInput{
			ConversationID: sessionID,
			Query:          query,
			RequestID:      requestIDFor(c),
		}
		includeCitations := true
		if req.RAGOptions != nil {
			askInput.TagIDs = append([]string(nil), req.RAGOptions.TagIDs...)
			askInput.SessionOverride = req.RAGOptions.SessionOverride
			if req.RAGOptions.IncludeCitations != nil {
				includeCitations = *req.RAGOptions.IncludeCitations
			}
		}

		created := time.Now().UTC().Unix()
		if !req.Stream {
			result, err := deps.Conversation.Ask(c.Request.Context(), principal, askInput, nil)
			if err != nil {
				writeOpenAIError(c, err)
				return
			}
			resp := buildOpenAICompletionResponse(result, created, responseModel, sessionID, includeCitations)
			if logger != nil {
				logger.Info("openai_completion_finished", "request_id", result.RequestID, "status", result.Status, "citations", len(result.Citations), "stream", false)
			}
			c.JSON(http.StatusOK, resp)
			return
		}

		stream := newOpenAISSEStream(c, created, responseModel)
		if askInput.RequestID != "" {
			stream.setRequestID(askInput.RequestID)
		}
		streamedDeltas := false
		emit := func(event conversation.Event) error {
			if event.RequestID != "" {
				stream.setRequestID(event.RequestID)
			}
			if event.Type != conversation.EventDelta {
				return nil
			}
			chunk, _ := event.Data["delta"].(string)
			if chunk == "" {
				return nil
			}
			if err := stream.ensureStarted(); err != nil {
				return err
			}
			streamedDeltas = true
			return stream.emitDelta(chunk)
		}

		result, err := deps.Conversation.Ask(c.Request.Context(), principal, askInput, emit)
		if err != nil {
			if !stream.started {
				writeOpenAIError(c, err)
				return
			}
			spec := classifyDomainError(err)
			msg := spec.message
			if msg == "" {
				msg = "request failed"
			}
			_ = stream.emitDelta("\n\n" + msg)
			_ = stream.finish(conversation.AnswerResult{
				RequestID: askInput.RequestID,
				Status:    conversation.AnswerFailed,
			}, sessionID, includeCitations)
			return
		}

		if result.RequestID != "" {
			stream.setRequestID(result.RequestID)
		}
		if err := stream.ensureStarted(); err != nil {
			return
		}
		if !streamedDeltas && result.Content != "" {
			if err := stream.emitDelta(result.Content); err != nil {
				return
			}
		} else if streamedDeltas && result.Status != conversation.AnswerCompleted && result.Content != "" {
			// When provisional deltas were emitted before citation validation
			// or output DLP rejected the turn, append the authoritative refusal.
			if err := stream.emitDelta("\n\n" + result.Content); err != nil {
				return
			}
		}
		_ = stream.finish(result, sessionID, includeCitations)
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

func extractLastOpenAIUserMessage(messages []openAIChatMessageWire) (string, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		if !strings.EqualFold(strings.TrimSpace(messages[i].Role), "user") {
			continue
		}
		text := extractOpenAIMessageText(messages[i].Content)
		if strings.TrimSpace(text) != "" {
			return text, true
		}
	}
	return "", false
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
				FinishReason: "stop",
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
	flusher      http.Flusher
	completionID string
	created      int64
	model        string
	started      bool
}

func newOpenAISSEStream(c *gin.Context, created int64, model string) *openAISSEStream {
	flusher, _ := c.Writer.(http.Flusher)
	return &openAISSEStream{
		c:       c,
		flusher: flusher,
		created: created,
		model:   model,
	}
}

func (s *openAISSEStream) setRequestID(requestID string) {
	if s.completionID == "" && strings.TrimSpace(requestID) != "" {
		s.completionID = "chatcmpl-" + strings.TrimSpace(requestID)
	}
}

func (s *openAISSEStream) id() string {
	if s.completionID != "" {
		return s.completionID
	}
	return fmt.Sprintf("chatcmpl-%d", s.created)
}

func (s *openAISSEStream) ensureStarted() error {
	if s.started {
		return nil
	}
	s.started = true
	s.c.Header("Content-Type", "text/event-stream")
	s.c.Header("Cache-Control", "no-cache")
	s.c.Header("Connection", "keep-alive")
	s.c.Header("X-Accel-Buffering", "no")
	s.c.Status(http.StatusOK)
	return s.writeChunk(contract.OpenAIChatCompletionChunk{
		ID:      s.id(),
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

func (s *openAISSEStream) emitDelta(content string) error {
	return s.writeChunk(contract.OpenAIChatCompletionChunk{
		ID:      s.id(),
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
	stop := "stop"
	chunk := contract.OpenAIChatCompletionChunk{
		ID:      s.id(),
		Object:  "chat.completion.chunk",
		Created: s.created,
		Model:   s.model,
		Choices: []contract.OpenAIChatChunkChoice{
			{
				Index:        0,
				Delta:        contract.OpenAIChatDelta{},
				FinishReason: &stop,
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
	if err := s.writeChunk(chunk); err != nil {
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

func (s *openAISSEStream) writeChunk(chunk contract.OpenAIChatCompletionChunk) error {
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

func writeOpenAIError(c *gin.Context, err error) {
	spec := classifyDomainError(err)
	if spec.code == apperror.CodeRateLimited && c.Writer.Header().Get("Retry-After") == "" {
		c.Header("Retry-After", "60")
	}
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
	case http.StatusGatewayTimeout:
		errType = "timeout_error"
	}
	c.Set(errorCodeCtxKey, spec.code)
	c.AbortWithStatusJSON(spec.status, contract.OpenAIErrorResponse{
		Error: contract.OpenAIErrorDetail{
			Message: message,
			Type:    errType,
			Code:    spec.code,
		},
	})
}
