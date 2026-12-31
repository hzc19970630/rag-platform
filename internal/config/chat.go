package config

import (
	"fmt"
	"net/url"
	"strings"
)

// ChatConfig describes the generation model. Like the embedding model it is
// configuration, not code, and it uses the same local/remote split: the local
// adapter is a deterministic, offline stand-in for development and acceptance.
type ChatConfig struct {
	Source     string
	BaseURL    string
	APIKey     string
	Model      string
	TimeoutSec int
	MaxTokens  int
	// HealthURL is the provider liveness endpoint used by the model catalog.
	// Empty derives it from BaseURL (/models); a non-empty value must be a URL.
	HealthURL string
	// Models lists additional routable chat models as name[@version]. The
	// deployment default (LLM_CHAT_MODEL) is always registered. Empty keeps a
	// single-model deployment.
	Models []string
	// HistoryTurns is how many completed user/assistant turns are replayed to
	// the model. Zero disables multi-turn context.
	HistoryTurns int
	// HistoryTokenLimit bounds the replayed history independently of the
	// evidence context budget.
	HistoryTokenLimit int
	// QueryRewriteEnabled enables the retrieval-side follow-up rewriter. It is a
	// separate model call only when history exists and the chat adapter is real.
	QueryRewriteEnabled bool
	// QueryRewriteTimeoutSec bounds one rewrite call.
	QueryRewriteTimeoutSec int
	// ToolsEnabled is the deployment-level kill switch for the built-in tool
	// layer. A knowledge base still needs table assets (or tableQaEnabled=on).
	ToolsEnabled bool
	// ToolMaxRounds bounds model/tool alternations; ToolMaxCalls bounds the
	// number of tool invocations in one answer.
	ToolMaxRounds int
	ToolMaxCalls  int
	// ToolTimeoutSec bounds one tool invocation.
	ToolTimeoutSec int
	// OCRVisionModel names the catalog chat model used to transcribe rendered
	// pages. Empty disables VLM OCR unless offline CPU OCR is enabled (B42).
	OCRVisionModel string
	// OCROfflineMode controls the B42 pluggable pure-intranet CPU OCR engine:
	// off (default, preserve historical VLM-only semantics), fallback (use
	// offline CPU OCR when no VLM is configured or VLM fails/hits budget cap),
	// or only (force offline CPU OCR without calling any external VLM).
	OCROfflineMode string
	// OCROfflineEngine selects the offline OCR backend: auto | tesseract | rapidocr.
	OCROfflineEngine string
	// OCROfflineLanguages supplies language packs for offline OCR (e.g. chi_sim+eng).
	OCROfflineLanguages string
	// OCRPageTimeoutSec bounds one page transcription.
	OCRPageTimeoutSec int
	// OCRDocumentTimeoutSec bounds all transcriptions of one document.
	OCRDocumentTimeoutSec int
}

// AnswerConfig controls the async answer path: the API enqueues a job and tails
// the persisted stream events instead of generating inside the HTTP request.
type AnswerConfig struct {
	// AsyncEnabled routes POST /sessions/:id/messages through the worker queue.
	// False keeps the synchronous path as the rollback switch.
	AsyncEnabled bool
	// TailTimeoutSec bounds how long one HTTP request tails a job before it
	// gives up and relies on replay after reconnect.
	TailTimeoutSec int
	// PollIntervalMS is the replay polling interval for an open tail.
	PollIntervalMS int
	// LeaseSeconds is how long a claimed job is reserved before the maintenance
	// sweep treats the worker as lost.
	LeaseSeconds int
}

func (c AnswerConfig) Validate() error {
	if !c.AsyncEnabled {
		return nil
	}
	if c.TailTimeoutSec <= 0 {
		return fmt.Errorf("ANSWER_TAIL_TIMEOUT_SECONDS must be a positive integer")
	}
	if c.PollIntervalMS <= 0 {
		return fmt.Errorf("ANSWER_ASYNC_POLL_INTERVAL_MS must be a positive integer")
	}
	if c.LeaseSeconds <= 0 {
		return fmt.Errorf("ANSWER_ASYNC_LEASE_SECONDS must be a positive integer")
	}
	return nil
}

func (c ChatConfig) Validate(appEnv string) error {
	if err := validateModelList("CHAT_MODELS", c.Models); err != nil {
		return err
	}
	if c.HistoryTurns < 0 {
		return fmt.Errorf("CHAT_HISTORY_TURNS must be zero or positive")
	}
	if c.HistoryTokenLimit < 0 {
		return fmt.Errorf("CHAT_HISTORY_TOKEN_LIMIT must be zero or positive")
	}
	if c.QueryRewriteTimeoutSec < 0 {
		return fmt.Errorf("CHAT_QUERY_REWRITE_TIMEOUT_SECONDS must be zero or positive")
	}
	if c.OCRPageTimeoutSec < 0 {
		return fmt.Errorf("OCR_PAGE_TIMEOUT_SECONDS must be zero or positive")
	}
	if c.OCRDocumentTimeoutSec < 0 {
		return fmt.Errorf("OCR_DOCUMENT_TIMEOUT_SECONDS must be zero or positive")
	}
	offlineMode := strings.ToLower(strings.TrimSpace(c.OCROfflineMode))
	switch offlineMode {
	case "", "off", "fallback", "only":
	default:
		return fmt.Errorf("OCR_OFFLINE_MODE must be off, fallback, or only, got %q", c.OCROfflineMode)
	}
	offlineEngine := strings.ToLower(strings.TrimSpace(c.OCROfflineEngine))
	switch offlineEngine {
	case "", "auto", "tesseract", "rapidocr":
	default:
		return fmt.Errorf("OCR_OFFLINE_ENGINE must be auto, tesseract, or rapidocr, got %q", c.OCROfflineEngine)
	}
	if langs := strings.TrimSpace(c.OCROfflineLanguages); langs != "" {
		if len(langs) > 64 {
			return fmt.Errorf("OCR_OFFLINE_LANGUAGES must be at most 64 characters")
		}
		for _, r := range langs {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '+') {
				return fmt.Errorf("OCR_OFFLINE_LANGUAGES contains invalid character %q", r)
			}
		}
	}
	if strings.TrimSpace(c.OCRVisionModel) != "" && c.Source == "local" {
		return fmt.Errorf("OCR_VISION_MODEL requires CHAT_SOURCE=remote")
	}
	switch c.Source {
	case "local":
		// Offline deterministic adapter, development and acceptance only.
		if appEnv == "production" {
			return fmt.Errorf("CHAT_SOURCE=local is a development adapter and must not run in production")
		}
	case "remote":
		if strings.TrimSpace(c.BaseURL) == "" {
			return fmt.Errorf("CHAT_BASE_URL is required when CHAT_SOURCE=remote")
		}
		if strings.TrimSpace(c.Model) == "" {
			return fmt.Errorf("LLM_CHAT_MODEL is required when CHAT_SOURCE=remote")
		}
		parsed, err := url.Parse(c.BaseURL)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return fmt.Errorf("CHAT_BASE_URL must be a valid base URL")
		}
		if strings.TrimSpace(c.HealthURL) != "" {
			health, err := url.Parse(c.HealthURL)
			if err != nil || health.Scheme == "" || health.Host == "" {
				return fmt.Errorf("CHAT_HEALTH_URL must be a valid URL")
			}
		}
	default:
		return fmt.Errorf("CHAT_SOURCE must be local or remote, got %q", c.Source)
	}
	return nil
}

// RerankConfig describes the reranking adapter. Rerank is a configurable
// capability, not a mandatory dependency, so the default source is none
// (pass-through): turning rerank on has to be an explicit, evaluated decision.
// lexical keeps the offline deterministic reranker reachable for evaluation;
// remote calls an OpenAI-compatible /rerank endpoint.
type RerankConfig struct {
	Source  string
	BaseURL string
	APIKey  string
	Model   string
	// Protocol selects the remote rerank wire dialect: ""/"auto", "standard",
	// "cohere_v2", "cohere_v1", "tei", or "dashscope" (env: RERANK_PROTOCOL).
	Protocol   string
	TimeoutSec int
	// HealthURL is the provider liveness endpoint used by the model catalog.
	// Empty derives it from BaseURL (/health); a non-empty value must be a URL.
	HealthURL string
	// Models lists additional routable rerank models as name[@version].
	Models []string
}

func (r RerankConfig) Validate() error {
	if err := validateModelList("RERANK_MODELS", r.Models); err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(r.Protocol)) {
	case "", "auto", "standard", "cohere_v2", "cohere_v1", "tei", "dashscope":
	default:
		return fmt.Errorf("RERANK_PROTOCOL must be auto, standard, cohere_v2, cohere_v1, tei or dashscope, got %q", r.Protocol)
	}
	switch r.Source {
	case "none", "lexical":
		// Offline adapters: pass-through and overlap scoring. No endpoint needed.
	case "remote":
		if strings.TrimSpace(r.BaseURL) == "" {
			return fmt.Errorf("RERANK_BASE_URL is required when RERANK_SOURCE=remote")
		}
		if strings.TrimSpace(r.Model) == "" {
			return fmt.Errorf("LLM_RERANK_MODEL is required when RERANK_SOURCE=remote")
		}
		parsed, err := url.Parse(r.BaseURL)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return fmt.Errorf("RERANK_BASE_URL must be a valid base URL")
		}
		if strings.TrimSpace(r.HealthURL) != "" {
			health, err := url.Parse(r.HealthURL)
			if err != nil || health.Scheme == "" || health.Host == "" {
				return fmt.Errorf("RERANK_HEALTH_URL must be a valid URL")
			}
		}
	default:
		return fmt.Errorf("RERANK_SOURCE must be none, lexical or remote, got %q", r.Source)
	}
	return nil
}
