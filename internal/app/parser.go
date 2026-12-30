package app

import (
	"fmt"
	"io"
	"time"

	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/docreader"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
)

// DocumentReader is the composed document parser, page renderer, and offline
// OCR port exposed on Application. Both the local sandboxed *docreader.Client
// and *docreader.ParserRouter satisfy this interface so callers such as
// cmd/worker remain unchanged regardless of EXTERNAL_PARSER_PROVIDER.
type DocumentReader interface {
	ingestion.DocumentReader
	ingestion.StreamingDocumentReader
	ingestion.BlockStreamingDocumentReader
	ingestion.RowStreamingDocumentReader
	ingestion.OCRStreamingDocumentReader
	ingestion.PageRenderer
	ingestion.OfflineOCRRecognizer
	io.Closer
}

var (
	_ DocumentReader = (*docreader.Client)(nil)
	_ DocumentReader = (*docreader.ParserRouter)(nil)
)

// buildDocumentReader returns local unchanged when EXTERNAL_PARSER_PROVIDER is
// "none", or wraps local in a docreader.ParserRouter backed by an egress-guarded
// ExternalParserClient when an external heavy layout parser is configured.
func buildDocumentReader(cfg config.Config, local *docreader.Client, guard *egress.Guard) (DocumentReader, error) {
	if !cfg.ExternalParser.Enabled() {
		if local == nil {
			return nil, nil
		}
		return local, nil
	}
	extClient, err := docreader.NewExternalParserClient(docreader.ExternalParserOptions{
		Provider:         cfg.ExternalParser.NormalizedProvider(),
		Endpoint:         cfg.ExternalParser.Endpoint,
		APIKey:           cfg.ExternalParser.APIKey,
		AuthHeader:       cfg.ExternalParser.AuthHeader,
		Extensions:       append([]string(nil), cfg.ExternalParser.Extensions...),
		Timeout:          time.Duration(cfg.ExternalParser.TimeoutSec) * time.Second,
		MaxResponseBytes: cfg.ExternalParser.MaxResponseMB * 1024 * 1024,
		MaxFileBytes:     cfg.MaxFileBytes,
		FallbackToLocal:  cfg.ExternalParser.FallbackToLocal,
		EgressGuard:      guard,
	})
	if err != nil {
		return nil, fmt.Errorf("initialize external layout parser (%s): %w", cfg.ExternalParser.Provider, err)
	}
	return docreader.NewParserRouter(local, extClient), nil
}
