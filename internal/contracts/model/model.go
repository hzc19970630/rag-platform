// Package model holds the provider-neutral generation contract shared by the
// domain packages. Request/response shapes and the Chatter port live here so
// every consumer and adapter agrees on one definition.
package model

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// Chatter is the generation port shared by conversation, projection, wiki and
// relation. Adapters implement it structurally; adding a method changes one
// interface instead of four copies.
type Chatter interface {
	Complete(ctx context.Context, request ChatRequest) (ChatResponse, error)
	Name() string
}

// StreamingChatter is an opt-in extension of Chatter for adapters that deliver
// incremental text tokens while generating. Callers detect support via type
// assertion and fall back to Complete when an adapter does not stream.
type StreamingChatter interface {
	Chatter
	StreamComplete(ctx context.Context, request ChatRequest, onDelta func(string) error) (ChatResponse, error)
}

// EvidenceItem is one authorized chunk presented to the model. Index is the
// short citation id the model must use when referring to it.
type EvidenceItem struct {
	Index       int
	ChunkID     string
	HeadingPath string
	Text        string
}

// Capability names one routable model role. Providers may serve more than one.
type Capability string

const (
	CapabilityChat      Capability = "chat"
	CapabilityEmbedding Capability = "embedding"
	CapabilityRerank    Capability = "rerank"
)

// EmbeddingBinding is the vector space a knowledge base is pinned to. The
// dimension belongs to the binding because a model name alone does not prove
// that two deployments produce comparable vectors.
type EmbeddingBinding struct {
	Model     string
	Dimension int
}

// ModelRef identifies the model and version a binding resolves to. The version
// is recorded in audit entries so an in-place model upgrade is distinguishable
// from a routing change.
type ModelRef struct {
	Model    string
	Provider string
	Version  string
}

// ToolSpec describes one callable tool. InputSchema is a JSON Schema object
// restricted to the subset ValidateToolSpecs accepts; adapters translate it to
// their provider's function schema without changing its meaning.
type ToolSpec struct {
	Name        string
	Description string
	InputSchema map[string]any
	ReadOnly    bool
}

// ToolCall is one function call requested by the model. Arguments is the raw
// JSON object produced by the provider.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// ToolResult is one tool output fed back to the model. IsError marks a tool
// failure the model may recover from; it is not a transport error.
type ToolResult struct {
	CallID  string
	Name    string
	Content string
	IsError bool
}

// Turn is one prior conversation message. History is untrusted context: the
// remote adapter sends it as chat messages, never as instructions. ToolCalls
// is set on an assistant turn; ToolCallID/Name identify a tool-result turn.
type Turn struct {
	Role       string
	Content    string
	ToolCalls  []ToolCall
	ToolCallID string
	Name       string
}

// ChatRequest is the generation input. ContextTemplate is injected from
// configuration, so no prompt wording lives in Go code.
type ChatRequest struct {
	SystemInstruction string
	ContextTemplate   string
	Query             string
	Evidence          []EvidenceItem
	History           []Turn
	Tools             []ToolSpec
	// ToolChoice is "auto", "none" or "required"; empty lets the adapter
	// choose (normally auto when Tools is non-empty).
	ToolChoice string
	MaxTokens  int
	// Temperature optionally overrides the adapter's default sampling
	// temperature for this call. Nil keeps the adapter default.
	Temperature *float64
	// Model overrides the adapter's configured model for this call. It is set
	// from the knowledge-base binding; empty keeps the deployment default.
	Model string
	// Images attach to the current user turn. Only vision-capable models accept
	// them; other adapters return ErrVisionUnsupported. Vision OCR sends one
	// rendered page per request.
	Images []ImagePart
}

// ImagePart is one image attached to the user turn. Adapters base64-encode it
// into the provider's image field.
type ImagePart struct {
	MimeType string
	Content  []byte
}

// ChatResponse is the model output plus the provenance recorded on the message.
// Text and ToolCalls are mutually exclusive in practice, but providers may
// return both; callers decide whether to run another tool round.
type ChatResponse struct {
	Text             string
	ReasoningText    string
	ToolCalls        []ToolCall
	Model            string
	PromptTokens     int
	CompletionTokens int
}

// delimiterTagPattern matches prompt-template structural delimiter tags such as
// <evidence>, </evidence>, <user_question>, </user_question>, <question>,
// <section>, and <task> (case-insensitively, including ASCII/Unicode whitespace,
// vertical tabs, zero-width format characters, or attributes) so untrusted
// document or tool content cannot break out of prompt containers.
var (
	delimiterTagPattern = regexp.MustCompile(`(?i)<[\s\x0b\p{Zs}\x{200B}\x{200C}\x{200D}\x{2060}\x{FEFF}]*/?[\s\x0b\p{Zs}\x{200B}\x{200C}\x{200D}\x{2060}\x{FEFF}]*(?:evidence|user_question|question|section|task)(?:(?:[\s\x0b\p{Zs}\x{200B}\x{200C}\x{200D}\x{2060}\x{FEFF}]|/)[^>]*)?>`)
	anyInnerTagPattern  = regexp.MustCompile(`<[^<>]*>`)
	zeroWidthStripper   = strings.NewReplacer(
		"\u200B", "",
		"\u200C", "",
		"\u200D", "",
		"\u2060", "",
		"\uFEFF", "",
	)
	angleBracketReplacer = strings.NewReplacer("<", "&lt;", ">", "&gt;")
)

// NeutralizeDelimiterTags escapes prompt-template structural delimiter tags
// (<evidence>, <user_question>, <question>, <section>, <task>, opening/closing/
// self-closing, case-insensitively with optional ASCII/Unicode whitespace,
// zero-width characters, or attributes) so untrusted document or tool output
// cannot break out of prompt containers.
func NeutralizeDelimiterTags(text string) string {
	return neutralizeDelimiterTags(text)
}

func neutralizeDelimiterTags(text string) string {
	if !strings.ContainsAny(text, "<>") {
		return text
	}
	hasZeroWidth := strings.ContainsAny(text, "\u200B\u200C\u200D\u2060\uFEFF")
	current := text
	for i := 0; i < 4; i++ {
		next := delimiterTagPattern.ReplaceAllStringFunc(current, angleBracketReplacer.Replace)
		if hasZeroWidth && strings.ContainsAny(next, "<>") {
			next = anyInnerTagPattern.ReplaceAllStringFunc(next, func(tag string) string {
				if delimiterTagPattern.MatchString(zeroWidthStripper.Replace(tag)) {
					return angleBracketReplacer.Replace(tag)
				}
				return tag
			})
		}
		if next == current {
			break
		}
		current = next
	}
	return current
}

// RenderContext formats the evidence block list for a model prompt. Each block
// is delimited so document text cannot be confused with instructions, and
// structural delimiter breakout tags inside rendered content are neutralized
// without mutating the underlying EvidenceItem.
func RenderContext(item EvidenceItem) string {
	heading := neutralizeDelimiterTags(strings.TrimSpace(item.HeadingPath))
	body := neutralizeDelimiterTags(item.Text)
	if heading == "" {
		return fmt.Sprintf("[%d] %s", item.Index, body)
	}
	return fmt.Sprintf("[%d] (%s) %s", item.Index, heading, body)
}

// ApplyContextTemplate fills the injected context template in a single pass so
// untrusted document evidence containing "{{query}}" (or a query containing
// "{{evidence}}") cannot undergo secondary template substitution.
func ApplyContextTemplate(template, query string, evidence []EvidenceItem) string {
	blocks := make([]string, 0, len(evidence))
	for _, item := range evidence {
		blocks = append(blocks, RenderContext(item))
	}
	return strings.NewReplacer(
		"{{evidence}}", strings.Join(blocks, "\n\n"),
		"{{query}}", neutralizeDelimiterTags(query),
	).Replace(template)
}
