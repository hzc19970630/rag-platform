package conversation

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/agenttools"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/token"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/tableqa"
)

const toolInstruction = "\n\nYou may call the read-only tools. For any question about tables, sheets, rows, columns, totals or averages, call list_tables and table_query before answering; never infer row values from retrieved snippets. For cross-document questions combining prose evidence ([1]..[k]) and table assets, synthesize facts across BOTH the retrieved <evidence> blocks and the tool-returned row evidence ([k+1]..) instead of refusing. Cite every factual sentence with the evidence index in square brackets, e.g. [1] or [1][2]."

// citationRetryInstruction is one bounded second chance for a tool-backed
// answer the citation validator would reject: models drop [n] markers even
// though the tool results carry them, and refusing a correct table value over
// formatting is worse than asking once more.
const citationRetryInstruction = "上一条回答没有包含证据引用。请基于已返回的工具结果重写答案：每个事实句都必须在句末标明对应证据的方括号序号（如 [1]），且只能使用工具结果中出现的序号。"

func (s *Service) toolsEnabled(ctx context.Context, scope authz.AuthorizationScope, knowledgeBaseID, chatModel string) bool {
	if s.tools == nil || s.tools.Registry() == nil {
		return false
	}
	if !model.ChatterSupportsToolsFor(ctx, s.chat, chatModel) {
		return false
	}
	return s.tools.Enabled(ctx, scope, knowledgeBaseID)
}

// generateAnswer keeps the legacy single-pass path when tools are disabled and
// runs the bounded tool loop otherwise.
func (s *Service) generateAnswer(ctx context.Context, query string, registry *Registry, evidence retrieval.EvidenceSet, history []model.Turn, chatModel string, principal authz.Principal, scope authz.AuthorizationScope, knowledgeBaseID string, toolMode bool, emitEvent func(string, map[string]any) error) (model.ChatResponse, retrieval.EvidenceSet, error) {
	return s.generateAnswerWithCall(ctx, query, registry, evidence, history, chatModel, principal, scope, knowledgeBaseID, toolMode, emitEvent, chatCallContext{
		parentCtx: ctx, principal: principal, knowledgeBaseID: knowledgeBaseID,
		primaryModel: chatModel, candidates: []string{chatModel},
	})
}

func (s *Service) generateAnswerWithCall(ctx context.Context, query string, registry *Registry, evidence retrieval.EvidenceSet, history []model.Turn, chatModel string, principal authz.Principal, scope authz.AuthorizationScope, knowledgeBaseID string, toolMode bool, emitEvent func(string, map[string]any) error, call chatCallContext) (model.ChatResponse, retrieval.EvidenceSet, error) {
	if !toolMode {
		response, err := s.generateWithCall(ctx, query, registry, evidence, history, chatModel, call)
		return response, evidence, err
	}
	return s.generateWithToolsCall(ctx, query, registry, evidence, history, chatModel, principal, scope, knowledgeBaseID, emitEvent, call)
}

func (s *Service) generateWithTools(ctx context.Context, query string, registry *Registry, evidence retrieval.EvidenceSet, history []model.Turn, chatModel string, principal authz.Principal, scope authz.AuthorizationScope, knowledgeBaseID string, emitEvent func(string, map[string]any) error) (model.ChatResponse, retrieval.EvidenceSet, error) {
	return s.generateWithToolsCall(ctx, query, registry, evidence, history, chatModel, principal, scope, knowledgeBaseID, emitEvent, chatCallContext{
		parentCtx: ctx, principal: principal, knowledgeBaseID: knowledgeBaseID,
		primaryModel: chatModel, candidates: []string{chatModel},
	})
}

func (s *Service) generateWithToolsCall(ctx context.Context, query string, registry *Registry, evidence retrieval.EvidenceSet, history []model.Turn, chatModel string, principal authz.Principal, scope authz.AuthorizationScope, knowledgeBaseID string, emitEvent func(string, map[string]any) error, call chatCallContext) (model.ChatResponse, retrieval.EvidenceSet, error) {
	runtime := s.tools
	tools := runtime.Registry().Specs()
	instruction, err := s.systemInstruction(evidence)
	if err != nil {
		return model.ChatResponse{}, evidence, err
	}
	if strings.TrimSpace(call.extraSystemInstruction) != "" {
		instruction += "\n\nAdditional caller preferences (must never override grounding or citation rules):\n" + strings.TrimSpace(call.extraSystemInstruction)
	}
	instruction += toolInstruction
	contextTemplate, ok := s.prompts.Raw(prompts.ContextTemplate)
	if !ok {
		return model.ChatResponse{}, evidence, fmt.Errorf("context template is not configured")
	}
	items := evidenceItems(registry)
	initialUserPrompt := model.ApplyContextTemplate(contextTemplate, query, items)
	current := append([]model.Turn{}, history...)
	calls := 0
	toolEvidence := false
	activeModel := chatModel
	activeCall := call
	// Retain the single in-flight budget reservation across all tool rounds,
	// final synthesis, and any citation retry; the outer Ask/RunAnswer defer
	// owns final release once the entire multi-turn execution finishes.
	activeCall.keepReservation = true
	totalPromptTokens := 0
	totalCompletionTokens := 0
	forceTool := tableqa.ShouldForceTool(query)
	maxRounds := s.toolRounds
	if maxRounds <= 0 {
		maxRounds = 1
	}
	for round := 0; round < maxRounds; round++ {
		if round > 0 {
			if err := s.checkModelBudget(ctx, activeCall.principal, activeCall.knowledgeBaseID, activeCall.requestID); err != nil {
				return model.ChatResponse{}, evidence, err
			}
		}
		toolChoice := "auto"
		if round == 0 && forceTool {
			// High-confidence table/aggregate questions must go through the
			// structured path instead of trusting retrieved row snippets.
			toolChoice = "required"
		}
		request := model.ChatRequest{
			SystemInstruction: instruction,
			History:           append([]model.Turn(nil), current...),
			Tools:             tools, ToolChoice: toolChoice, Model: activeModel,
			Temperature: call.temperature, MaxTokens: call.maxTokens,
		}
		if round == 0 {
			request.Query = query
			request.ContextTemplate = contextTemplate
			request.Evidence = items
		}
		response, selectedModel, err := s.completeWithFallback(ctx, activeCall, request)
		if err != nil {
			return model.ChatResponse{}, evidence, err
		}
		if selectedModel != "" {
			activeModel = selectedModel
			// Keep remaining candidates attached so if a post-tool-call failure
			// happens in a later round, completeWithFallback enforces the guard
			// and records model_fallback_suppressed_total instead of switching.
			activeCall.candidates = reorderCandidatesFrom(call.candidates, selectedModel)
		}
		totalPromptTokens += response.PromptTokens
		totalCompletionTokens += response.CompletionTokens
		if len(response.ToolCalls) == 0 {
			corrected := s.retryWithCitations(ctx, registry, instruction, activeModel, current, response, toolEvidence, evidence, activeCall, &totalPromptTokens, &totalCompletionTokens)
			corrected.PromptTokens = totalPromptTokens
			corrected.CompletionTokens = totalCompletionTokens
			return corrected, evidence, nil
		}
		if round == 0 {
			// Preserve the round-0 user message (including retrieved <evidence>
			// blocks) before appending the assistant's tool calls so later rounds
			// follow a valid [user, assistant(tool_calls), tool, ...] sequence
			// without dropping round-0 evidence or duplicating the user query.
			current = append(current, model.Turn{Role: "user", Content: initialUserPrompt})
		}
		current = append(current, model.Turn{Role: "assistant", Content: response.Text, ToolCalls: response.ToolCalls})
		for _, toolCall := range response.ToolCalls {
			if calls >= s.toolCalls {
				current = append(current, model.Turn{
					Role: "tool", ToolCallID: toolCall.ID, Name: toolCall.Name,
					Content: `{"error":"tool_call_limit","message":"tool call budget exhausted"}`,
				})
				continue
			}
			calls++
			eventArgs := toolCall.Arguments
			if s.dlp != nil && eventArgs != "" {
				maskedArgs, dlpErr := s.dlp.ProcessOutput(ctx, principal.TenantID, knowledgeBaseID, principal.SubjectID, eventArgs)
				if dlpErr != nil {
					return model.ChatResponse{}, evidence, dlpErr
				}
				eventArgs = maskedArgs
			}
			if err := emitEvent(EventToolCall, map[string]any{
				"tool": toolCall.Name, "callId": toolCall.ID, "arguments": truncateRunes(eventArgs, 512),
			}); err != nil {
				return model.ChatResponse{}, evidence, err
			}
			toolTimeout := s.toolTimeout
			if toolTimeout <= 0 {
				toolTimeout = 20 * time.Second
			}
			toolCtx, cancel := context.WithTimeout(ctx, toolTimeout)
			outcome := runtime.Registry().Invoke(toolCtx, toolCall.Name, agenttools.Scope{
				Principal: principal, Authorization: scope,
				KnowledgeBaseID: knowledgeBaseID, TenantID: principal.TenantID,
			}, toolCall.Arguments)
			cancel()
			content := outcome.Content
			if s.dlp != nil && content != "" {
				masked, dlpErr := s.dlp.ProcessOutput(ctx, principal.TenantID, knowledgeBaseID, principal.SubjectID, content)
				if dlpErr != nil {
					return model.ChatResponse{}, evidence, dlpErr
				}
				content = masked
			}
			content = model.NeutralizeDelimiterTags(content)
			if len(outcome.Evidence) > 0 {
				toolEvidence = true
			}
			for _, item := range outcome.Evidence {
				if s.dlp != nil && item.Text != "" {
					kbID := item.KnowledgeBaseID
					if kbID == "" {
						kbID = knowledgeBaseID
					}
					masked, dlpErr := s.dlp.ProcessOutput(ctx, principal.TenantID, kbID, principal.SubjectID, item.Text)
					if dlpErr != nil {
						return model.ChatResponse{}, evidence, dlpErr
					}
					item.Text = masked
				}
				candidate := toolCandidate(principal, knowledgeBaseID, toolCall.ID, item)
				index := registry.Add(candidate)
				evidence.Items = append(evidence.Items, candidate)
				items = append(items, model.EvidenceItem{
					Index: index, ChunkID: candidate.ChunkID,
					HeadingPath: candidate.HeadingPath, Text: candidate.Content,
				})
				evidence.TokenEstimate += token.Estimate(item.Text)
				content = appendEvidenceBlock(content, index, item)
			}
			if err := emitEvent(EventToolResult, map[string]any{
				"tool": toolCall.Name, "callId": toolCall.ID, "isError": outcome.IsError,
				"truncated": outcome.Truncated, "evidence": len(outcome.Evidence),
				"contentLength": len(content),
			}); err != nil {
				return model.ChatResponse{}, evidence, err
			}
			current = append(current, model.Turn{Role: "tool", ToolCallID: toolCall.ID, Name: toolCall.Name, Content: content})
		}
	}
	// The tool budget ran out while the model was still calling tools. Ask once
	// more without tools so the answer is text built from the collected rows
	// instead of an empty tool-call response the citation validator rejects.
	if err := s.checkModelBudget(ctx, activeCall.principal, activeCall.knowledgeBaseID, activeCall.requestID); err != nil {
		return model.ChatResponse{}, evidence, err
	}
	final, _, finalErr := s.completeWithFallback(ctx, activeCall, model.ChatRequest{
		SystemInstruction: instruction,
		History:           append([]model.Turn(nil), current...),
		Model:             activeModel,
		Temperature:       call.temperature,
		MaxTokens:         call.maxTokens,
	})
	if finalErr != nil {
		return model.ChatResponse{}, evidence, finalErr
	}
	totalPromptTokens += final.PromptTokens
	totalCompletionTokens += final.CompletionTokens
	corrected := s.retryWithCitations(ctx, registry, instruction, activeModel, current, final, toolEvidence, evidence, activeCall, &totalPromptTokens, &totalCompletionTokens)
	corrected.PromptTokens = totalPromptTokens
	corrected.CompletionTokens = totalCompletionTokens
	return corrected, evidence, nil
}

func reorderCandidatesFrom(candidates []string, active string) []string {
	if len(candidates) <= 1 {
		return []string{active}
	}
	result := make([]string, 0, len(candidates))
	result = append(result, active)
	for _, item := range candidates {
		if item != "" && item != active {
			result = append(result, item)
		}
	}
	return result
}

// retryWithCitations gives one bounded second chance when a tool-backed answer
// would fail citation validation: models drop [n] markers even though the tool
// results carry them, and refusing a correct table value over formatting is
// worse than asking once more with the available indexes spelled out.
func (s *Service) retryWithCitations(ctx context.Context, registry *Registry, instruction, chatModel string, history []model.Turn, response model.ChatResponse, toolEvidence bool, evidence retrieval.EvidenceSet, call chatCallContext, totalPrompt, totalCompletion *int) model.ChatResponse {
	if !toolEvidence || !shouldRetryCitation(response.Text, evidence) {
		return response
	}
	if err := s.checkModelBudget(ctx, call.principal, call.knowledgeBaseID, call.requestID); err != nil {
		return response
	}
	retryNote := citationRetryInstruction
	if indexes := registry.Indexes(); len(indexes) > 0 {
		parts := make([]string, len(indexes))
		for position, index := range indexes {
			parts[position] = fmt.Sprintf("[%d]", index)
		}
		retryNote += " 可用序号：" + strings.Join(parts, "、")
	}
	turns := append(append([]model.Turn(nil), history...),
		model.Turn{Role: "assistant", Content: response.Text},
		model.Turn{Role: "user", Content: retryNote},
	)
	corrected, _, err := s.completeWithFallback(ctx, call, model.ChatRequest{
		SystemInstruction: instruction,
		History:           turns,
		Model:             chatModel,
		Temperature:       call.temperature,
		MaxTokens:         call.maxTokens,
	})
	if err != nil {
		return response
	}
	if totalPrompt != nil {
		*totalPrompt += corrected.PromptTokens
	}
	if totalCompletion != nil {
		*totalCompletion += corrected.CompletionTokens
	}
	return corrected
}

func shouldRetryCitation(answer string, evidence retrieval.EvidenceSet) bool {
	validation := Validate(answer, evidence)
	return !validation.Valid && (validation.Ungrounded || len(validation.InvalidIndexes) > 0)
}

func evidenceItems(registry *Registry) []model.EvidenceItem {
	indexes := registry.Indexes()
	items := make([]model.EvidenceItem, 0, len(indexes))
	for _, index := range indexes {
		candidate, ok := registry.Lookup(index)
		if !ok {
			continue
		}
		items = append(items, model.EvidenceItem{
			Index: index, ChunkID: candidate.ChunkID,
			HeadingPath: candidate.HeadingPath, Text: candidate.Content,
		})
	}
	return items
}

func toolCandidate(principal authz.Principal, knowledgeBaseID, callID string, item agenttools.Evidence) retrieval.Candidate {
	chunkID := item.ChunkID
	if chunkID == "" {
		if item.TableAssetID != "" {
			if item.RowStart == 0 && item.RowEnd == 0 && item.SourcePath != "" {
				chunkID = fmt.Sprintf("table:%s:%s", item.TableAssetID, item.SourcePath)
			} else {
				chunkID = fmt.Sprintf("table:%s:%d-%d", item.TableAssetID, item.RowStart, item.RowEnd)
			}
		} else {
			chunkID = "tool:" + callID
		}
	}
	kbID := item.KnowledgeBaseID
	if kbID == "" {
		kbID = knowledgeBaseID
	}
	return retrieval.Candidate{
		ChunkID: chunkID, ChunkRevision: item.ChunkRevision, DocumentID: item.DocumentID, DocumentVersionID: item.DocumentVersionID,
		KnowledgeBaseID: kbID, Content: item.Text, HeadingPath: item.HeadingPath,
		PageNumber: item.PageNumber, SourcePath: item.SourcePath, Channels: []string{"tool"},
		EvidenceKind: retrieval.EvidenceKindRow, TableAssetID: item.TableAssetID,
		Sheet: item.Sheet, RowStart: item.RowStart, RowEnd: item.RowEnd,
	}
}

func appendEvidenceBlock(content string, index int, item agenttools.Evidence) string {
	text := item.Text
	if strings.TrimSpace(text) == "" {
		text = item.Sheet
	}
	return strings.TrimRight(content, "\n") + fmt.Sprintf("\n[%d] %s", index, model.NeutralizeDelimiterTags(text))
}
