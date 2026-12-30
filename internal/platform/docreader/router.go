package docreader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
)

// Compile-time assertions confirming ParserRouter preserves every port
// implemented by *Client.
var (
	_ ports.DocumentReader       = (*ParserRouter)(nil)
	_ ports.OCRStreamingReader   = (*ParserRouter)(nil)
	_ ports.PageRenderer         = (*ParserRouter)(nil)
	_ ports.OfflineOCRRecognizer = (*ParserRouter)(nil)
)

// ParserRouter routes matching document extensions (e.g. PDF, images) to an
// optional external heavy layout parser (MinerU, Docling, PaddleOCR-VL /
// generic_layout) while delegating non-matching formats (.docx, .xlsx, .wps,
// .md, etc.), RenderPage, and RecognizePage directly to the sandboxed local
// docreader gRPC Client. When FallbackToLocal is enabled on the external
// client, external errors or open circuit breakers fall back transparently to
// local docreader.
type ParserRouter struct {
	local           *Client
	external        *ExternalParserClient
	fallbackToLocal bool
}

// NewParserRouter constructs a ParserRouter combining the local docreader
// client with an optional external layout parser client.
func NewParserRouter(local *Client, external *ExternalParserClient) *ParserRouter {
	fallback := true
	if external != nil {
		fallback = external.FallbackToLocal()
	}
	return &ParserRouter{
		local:           local,
		external:        external,
		fallbackToLocal: fallback,
	}
}

func (r *ParserRouter) Close() error {
	var firstErr error
	if r.external != nil {
		if err := r.external.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if r.local != nil {
		if err := r.local.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (r *ParserRouter) shouldRouteExternal(source ports.SourceObject) bool {
	return r != nil && r.external != nil && r.external.Enabled() && r.external.Supports(source.Filename, source.MimeType)
}

func (r *ParserRouter) Parse(ctx context.Context, source ports.SourceObject, content []byte) (ports.ParseResult, error) {
	if !r.shouldRouteExternal(source) {
		if r.local == nil {
			return ports.ParseResult{}, fmt.Errorf("local docreader client is not configured")
		}
		return r.local.Parse(ctx, source, content)
	}
	extCtx, cancel := r.externalContext(ctx)
	res, err := r.external.Parse(extCtx, source, content)
	cancel()
	if err == nil {
		enrichExternalTableSheets(&res)
		return res, nil
	}
	if !r.canFallback(ctx, err) {
		return ports.ParseResult{}, err
	}
	slog.Warn("external_layout_parser_fallback",
		"provider", r.external.Provider(),
		"filename", source.Filename,
		"document_version_id", source.DocumentVersionID,
		"error", err,
	)
	return r.local.Parse(ctx, source, content)
}

func (r *ParserRouter) ParseStream(ctx context.Context, source ports.SourceObject, content io.Reader, sizeBytes, chunkBytes int64) (ports.ParseResult, error) {
	return r.routeStream(ctx, source, content, sizeBytes, nil, func(body io.Reader, sz int64) (ports.ParseResult, error) {
		return r.local.ParseStream(ctx, source, body, sz, chunkBytes)
	})
}

func (r *ParserRouter) ParseBlocksStream(ctx context.Context, source ports.SourceObject, content io.Reader, sizeBytes, chunkBytes int64) (ports.ParseResult, error) {
	return r.routeStream(ctx, source, content, sizeBytes, nil, func(body io.Reader, sz int64) (ports.ParseResult, error) {
		return r.local.ParseBlocksStream(ctx, source, body, sz, chunkBytes)
	})
}

func (r *ParserRouter) ParseBlocksStreamRows(ctx context.Context, source ports.SourceObject, content io.Reader, sizeBytes, chunkBytes int64, onRows func(ports.TableRowBatch) error) (ports.ParseResult, error) {
	return r.routeStream(ctx, source, content, sizeBytes, onRows, func(body io.Reader, sz int64) (ports.ParseResult, error) {
		return r.local.ParseBlocksStreamRows(ctx, source, body, sz, chunkBytes, onRows)
	})
}

func (r *ParserRouter) ParseBlocksStreamOCR(ctx context.Context, source ports.SourceObject, content io.Reader, sizeBytes, chunkBytes int64, onRows func(ports.TableRowBatch) error, onOCR func(ports.OCRPage) error) (ports.ParseResult, error) {
	return r.routeStream(ctx, source, content, sizeBytes, onRows, func(body io.Reader, sz int64) (ports.ParseResult, error) {
		return r.local.ParseBlocksStreamOCR(ctx, source, body, sz, chunkBytes, onRows, onOCR)
	})
}

// RenderPage always delegates to the local sandboxed docreader gRPC service.
func (r *ParserRouter) RenderPage(ctx context.Context, source ports.SourceObject, content io.Reader, sizeBytes, chunkBytes int64, targetPage int, purpose string) (ports.PageRenderResult, error) {
	if r.local == nil {
		return ports.PageRenderResult{}, fmt.Errorf("local docreader client is not configured")
	}
	return r.local.RenderPage(ctx, source, content, sizeBytes, chunkBytes, targetPage, purpose)
}

// RecognizePage always delegates to the local sandboxed offline CPU OCR engine.
func (r *ParserRouter) RecognizePage(ctx context.Context, page ports.OCRPage, engine, languages string) (ports.OfflineOCRResult, error) {
	if r.local == nil {
		return ports.OfflineOCRResult{}, fmt.Errorf("local docreader client is not configured")
	}
	return r.local.RecognizePage(ctx, page, engine, languages)
}

// externalContext derives an independent bounded sub-timeout for the external
// layout parser so a hanging external service times out while the caller's
// parent context still has budget left for local docreader fallback.
func (r *ParserRouter) externalContext(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := r.external.Timeout()
	if r.fallbackToLocal && r.local != nil {
		if deadline, hasDeadline := ctx.Deadline(); hasDeadline {
			if remaining := time.Until(deadline); remaining > 0 {
				half := remaining / 2
				if half > 0 && (budget <= 0 || half < budget) {
					budget = half
				}
			}
		}
	}
	if budget > 0 {
		return context.WithTimeout(ctx, budget)
	}
	return ctx, func() {}
}

func (r *ParserRouter) canFallback(ctx context.Context, err error) bool {
	if !r.fallbackToLocal || r.local == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	return true
}

func (r *ParserRouter) routeStream(ctx context.Context, source ports.SourceObject, content io.Reader, sizeBytes int64, onRows func(ports.TableRowBatch) error, callLocal func(io.Reader, int64) (ports.ParseResult, error)) (ports.ParseResult, error) {
	if !r.shouldRouteExternal(source) {
		if r.local == nil {
			return ports.ParseResult{}, fmt.Errorf("local docreader client is not configured")
		}
		return callLocal(content, sizeBytes)
	}
	if content == nil {
		return ports.ParseResult{}, fmt.Errorf("read source for external layout parser: nil content reader")
	}

	maxFile := r.external.MaxFileBytes()
	if sizeBytes > 0 && sizeBytes > maxFile {
		limitErr := fmt.Errorf("external layout parser input size %d exceeds max file limit of %d bytes", sizeBytes, maxFile)
		if !r.canFallback(ctx, limitErr) {
			return ports.ParseResult{}, limitErr
		}
		slog.Warn("external_layout_parser_fallback_oversized_input",
			"provider", r.external.Provider(),
			"filename", source.Filename,
			"size_bytes", sizeBytes,
			"max_file_bytes", maxFile,
		)
		return callLocal(content, sizeBytes)
	}

	readCap := maxFile
	if sizeBytes > 0 && sizeBytes < readCap {
		readCap = sizeBytes
	}
	payload, err := io.ReadAll(io.LimitReader(content, readCap+1))
	if err != nil {
		return ports.ParseResult{}, fmt.Errorf("read source for external layout parser: %w", err)
	}
	if sizeBytes > 0 && int64(len(payload)) > sizeBytes {
		return ports.ParseResult{}, fmt.Errorf("docreader stream exceeds declared size")
	}
	if int64(len(payload)) > maxFile {
		limitErr := fmt.Errorf("external layout parser input exceeds max file limit of %d bytes", maxFile)
		if !r.canFallback(ctx, limitErr) {
			return ports.ParseResult{}, limitErr
		}
		slog.Warn("external_layout_parser_fallback_oversized_stream",
			"provider", r.external.Provider(),
			"filename", source.Filename,
			"max_file_bytes", maxFile,
		)
		return callLocal(io.MultiReader(bytes.NewReader(payload), content), sizeBytes)
	}

	extCtx, cancel := r.externalContext(ctx)
	res, err := r.external.Parse(extCtx, source, payload)
	cancel()
	if err == nil {
		batches := enrichExternalTableSheets(&res)
		if onRows != nil {
			for _, batch := range batches {
				if rowErr := onRows(batch); rowErr != nil {
					return ports.ParseResult{}, rowErr
				}
			}
		}
		return res, nil
	}
	if !r.canFallback(ctx, err) {
		return ports.ParseResult{}, err
	}
	slog.Warn("external_layout_parser_fallback",
		"provider", r.external.Provider(),
		"filename", source.Filename,
		"document_version_id", source.DocumentVersionID,
		"error", err,
	)
	return callLocal(bytes.NewReader(payload), int64(len(payload)))
}
