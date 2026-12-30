package config

import (
	"fmt"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/platform/docreader"
)

const (
	DefaultExternalParserProvider      = docreader.ProviderNone
	DefaultExternalParserTimeoutSec    = 120
	DefaultExternalParserMaxResponseMB = int64(32)
)

// DefaultExternalParserExtensions returns a fresh copy of the default file
// extensions routed to an external heavy layout parser.
func DefaultExternalParserExtensions() []string {
	return []string{".pdf", ".png", ".jpg", ".jpeg", ".webp", ".bmp"}
}

// ExternalParserConfig controls optional routing of matching documents to an
// external heavy layout parser (MinerU, Docling Serve, or a generic JSON layout
// service such as PaddleOCR-VL) fronted by docreader.ParserRouter (Pillar C).
type ExternalParserConfig struct {
	Provider        string
	Endpoint        string
	APIKey          string
	AuthHeader      string
	Extensions      []string
	TimeoutSec      int
	MaxResponseMB   int64
	FallbackToLocal bool
}

// NormalizedProvider returns the trimmed lowercase provider name, defaulting
// empty values to "none" for backward compatibility.
func (p ExternalParserConfig) NormalizedProvider() string {
	provider := strings.ToLower(strings.TrimSpace(p.Provider))
	if provider == "" {
		return DefaultExternalParserProvider
	}
	return provider
}

// Enabled reports whether an external layout parser provider is active.
func (p ExternalParserConfig) Enabled() bool {
	return p.NormalizedProvider() != docreader.ProviderNone
}

// Validate checks EXTERNAL_PARSER_PROVIDER and, when active, validates the
// endpoint URL, optional auth header name, timeout, and response size cap.
func (p ExternalParserConfig) Validate() error {
	provider := p.NormalizedProvider()
	switch provider {
	case docreader.ProviderNone:
		if p.TimeoutSec < 0 {
			return fmt.Errorf("EXTERNAL_PARSER_TIMEOUT_SECONDS must be a positive integer")
		}
		if p.MaxResponseMB < 0 {
			return fmt.Errorf("EXTERNAL_PARSER_MAX_RESPONSE_MB must be a positive integer")
		}
		return nil
	case docreader.ProviderMinerU, docreader.ProviderDocling, docreader.ProviderGenericLayout:
	default:
		return fmt.Errorf("EXTERNAL_PARSER_PROVIDER must be one of %s, %s, %s, %s, got %q",
			docreader.ProviderNone, docreader.ProviderMinerU, docreader.ProviderDocling, docreader.ProviderGenericLayout, p.Provider)
	}
	if strings.TrimSpace(p.Endpoint) == "" {
		return fmt.Errorf("EXTERNAL_PARSER_ENDPOINT is required when EXTERNAL_PARSER_PROVIDER=%s", provider)
	}
	if err := validateStrictHTTPURL("EXTERNAL_PARSER_ENDPOINT", p.Endpoint); err != nil {
		return err
	}
	if authHeader := strings.TrimSpace(p.AuthHeader); authHeader != "" {
		if err := validateExternalParserHeaderName(authHeader); err != nil {
			return err
		}
	}
	if p.TimeoutSec <= 0 {
		return fmt.Errorf("EXTERNAL_PARSER_TIMEOUT_SECONDS must be a positive integer when EXTERNAL_PARSER_PROVIDER=%s", provider)
	}
	if p.MaxResponseMB <= 0 {
		return fmt.Errorf("EXTERNAL_PARSER_MAX_RESPONSE_MB must be a positive integer when EXTERNAL_PARSER_PROVIDER=%s", provider)
	}
	return nil
}

func validateExternalParserHeaderName(name string) error {
	if name == "" || len(name) > 128 {
		return fmt.Errorf("EXTERNAL_PARSER_AUTH_HEADER must be 1-128 characters")
	}
	switch strings.ToLower(name) {
	case "host", "content-length", "transfer-encoding", "connection", "upgrade":
		return fmt.Errorf("EXTERNAL_PARSER_AUTH_HEADER %q is reserved", name)
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		if !isAlphaNum && ch != '-' && ch != '_' {
			return fmt.Errorf("EXTERNAL_PARSER_AUTH_HEADER %q contains invalid characters", name)
		}
	}
	return nil
}
