package httpapi

// OpenAI-compatible facade wire types for GET /v1/models and
// POST /v1/chat/completions.

type OpenAIErrorDetail struct {
	Message string `json:"message" oa:"required"`
	Type    string `json:"type" oa:"required"`
	Param   string `json:"param,omitempty"`
	Code    string `json:"code,omitempty"`
}

type OpenAIErrorResponse struct {
	Error OpenAIErrorDetail `json:"error" oa:"required"`
}

type OpenAIModel struct {
	ID                   string `json:"id" oa:"required"`
	Object               string `json:"object" oa:"required"`
	Created              int64  `json:"created" oa:"required"`
	OwnedBy              string `json:"owned_by" oa:"required"`
	RAGKnowledgeBaseID   string `json:"rag_knowledge_base_id,omitempty"`
	RAGKnowledgeBaseName string `json:"rag_knowledge_base_name,omitempty"`
}

type OpenAIModelList struct {
	Object string        `json:"object" oa:"required"`
	Data   []OpenAIModel `json:"data" oa:"required"`
}

type OpenAIChatMessage struct {
	Role    string `json:"role" oa:"required"`
	Content string `json:"content" oa:"required"`
}

type OpenAIRAGOptions struct {
	KnowledgeBaseID  string   `json:"knowledge_base_id,omitempty"`
	SessionID        string   `json:"session_id,omitempty"`
	TagIDs           []string `json:"tag_ids,omitempty"`
	IncludeCitations *bool    `json:"include_citations,omitempty"`
	SessionOverride  string   `json:"session_override,omitempty"`
	PersistSession   *bool    `json:"persist_session,omitempty"`
}

type OpenAIChatCompletionRequest struct {
	Model       string              `json:"model" oa:"required"`
	Messages    []OpenAIChatMessage `json:"messages" oa:"required"`
	Stream      bool                `json:"stream,omitempty"`
	User        string              `json:"user,omitempty"`
	Temperature *float64            `json:"temperature,omitempty"`
	MaxTokens   *int                `json:"max_tokens,omitempty"`
	RAGOptions  *OpenAIRAGOptions   `json:"rag_options,omitempty"`
}

type OpenAIUsage struct {
	PromptTokens     int `json:"prompt_tokens" oa:"required"`
	CompletionTokens int `json:"completion_tokens" oa:"required"`
	TotalTokens      int `json:"total_tokens" oa:"required"`
}

type OpenAIChatChoice struct {
	Index        int               `json:"index" oa:"required"`
	Message      OpenAIChatMessage `json:"message" oa:"required"`
	FinishReason string            `json:"finish_reason" oa:"required"`
}

type OpenAIChatCompletionResponse struct {
	ID           string             `json:"id" oa:"required"`
	Object       string             `json:"object" oa:"required"`
	Created      int64              `json:"created" oa:"required"`
	Model        string             `json:"model" oa:"required"`
	Choices      []OpenAIChatChoice `json:"choices" oa:"required"`
	Usage        OpenAIUsage        `json:"usage" oa:"required"`
	RAGStatus    string             `json:"rag_status,omitempty"`
	RAGRequestID string             `json:"rag_request_id,omitempty"`
	RAGSessionID string             `json:"rag_session_id,omitempty"`
	RAGCitations []Citation         `json:"rag_citations,omitempty"`
}

type OpenAIChatDelta struct {
	Role    string `json:"role,omitempty"`
	Content string `json:"content,omitempty"`
}

type OpenAIChatChunkChoice struct {
	Index        int             `json:"index" oa:"required"`
	Delta        OpenAIChatDelta `json:"delta" oa:"required"`
	FinishReason *string         `json:"finish_reason"`
}

type OpenAIChatCompletionChunk struct {
	ID           string                  `json:"id" oa:"required"`
	Object       string                  `json:"object" oa:"required"`
	Created      int64                   `json:"created" oa:"required"`
	Model        string                  `json:"model" oa:"required"`
	Choices      []OpenAIChatChunkChoice `json:"choices" oa:"required"`
	Usage        *OpenAIUsage            `json:"usage,omitempty"`
	RAGStatus    string                  `json:"rag_status,omitempty"`
	RAGRequestID string                  `json:"rag_request_id,omitempty"`
	RAGSessionID string                  `json:"rag_session_id,omitempty"`
	RAGCitations []Citation              `json:"rag_citations,omitempty"`
}
