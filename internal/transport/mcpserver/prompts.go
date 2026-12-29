package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func registerPrompts(server *mcp.Server, backend Backend, registry *prompts.Registry) {
	if registry == nil {
		return
	}
	server.AddPrompt(&mcp.Prompt{
		Name:        "grounded_answer",
		Title:       "Grounded Answer",
		Description: "Render evidence-first retrieval, citation and explicit refusal instructions for answering a question.",
		Arguments: []*mcp.PromptArgument{
			{
				Name:        "knowledgeBaseId",
				Title:       "Knowledge Base ID",
				Description: "Target knowledge base id (may be omitted for single-knowledge-base keys or when RAG_DEFAULT_KNOWLEDGE_BASE_ID is set).",
				Required:    false,
			},
			{
				Name:        "question",
				Title:       "Question",
				Description: "User question to answer strictly from retrieved evidence.",
				Required:    true,
			},
		},
	}, func(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		ctx = WithTelemetry(ctx, mcptools.TelemetryPromptGroundedAnswer, req.ClientInfo())
		args := map[string]string{}
		if req.Params != nil && req.Params.Arguments != nil {
			args = req.Params.Arguments
		}
		question := strings.TrimSpace(args["question"])
		if question == "" {
			return nil, fmt.Errorf("question argument is required")
		}
		kbID, err := resolveKnowledgeBaseID(ctx, backend, args["knowledgeBaseId"])
		if err != nil {
			return nil, err
		}
		rendered, err := registry.Render(prompts.MCPGroundedAnswer, map[string]string{
			"knowledgeBaseTarget": kbID,
			"question":            question,
		})
		if err != nil {
			return nil, err
		}
		return &mcp.GetPromptResult{
			Description: "Grounded search, citation and refusal instructions.",
			Messages: []*mcp.PromptMessage{{
				Role:    "user",
				Content: &mcp.TextContent{Text: rendered},
			}},
		}, nil
	})

	server.AddPrompt(&mcp.Prompt{
		Name:        "evidence_review",
		Title:       "Evidence Review",
		Description: "Render instructions to audit whether a candidate answer is supported by its cited evidence.",
		Arguments: []*mcp.PromptArgument{
			{
				Name:        "question",
				Title:       "Question",
				Description: "Original question being evaluated.",
				Required:    true,
			},
			{
				Name:        "answer",
				Title:       "Answer",
				Description: "Candidate answer text whose factual claims should be verified.",
				Required:    true,
			},
			{
				Name:        "citations",
				Title:       "Citations",
				Description: "Cited chunk IDs or source evidence quotes supplied with the answer.",
				Required:    true,
			},
		},
	}, func(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		ctx = WithTelemetry(ctx, mcptools.TelemetryPromptEvidenceReview, req.ClientInfo())
		args := map[string]string{}
		if req.Params != nil && req.Params.Arguments != nil {
			args = req.Params.Arguments
		}
		question := strings.TrimSpace(args["question"])
		answer := strings.TrimSpace(args["answer"])
		citations := strings.TrimSpace(args["citations"])
		if question == "" || answer == "" || citations == "" {
			return nil, fmt.Errorf("question, answer, and citations arguments are required")
		}
		rendered, err := registry.Render(prompts.MCPEvidenceReview, map[string]string{
			"question":  question,
			"answer":    answer,
			"citations": citations,
		})
		if err != nil {
			return nil, err
		}
		return &mcp.GetPromptResult{
			Description: "Evidence support audit prompt for checking answer citations.",
			Messages: []*mcp.PromptMessage{{
				Role:    "user",
				Content: &mcp.TextContent{Text: rendered},
			}},
		}, nil
	})
}
