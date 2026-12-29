package docreader

import (
	"context"
	"errors"
	"fmt"
	"io"

	docreaderv1 "github.com/hzc19970630/rag-platform/contracts/proto/docreader/v1"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type Client struct {
	connection *grpc.ClientConn
	reader     docreaderv1.DocumentReaderClient
}

func New(address string) (*Client, error) {
	connection, err := grpc.NewClient(address,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(128<<20),
			grpc.MaxCallSendMsgSize(8<<20),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("connect docreader: %w", err)
	}
	return &Client{connection: connection, reader: docreaderv1.NewDocumentReaderClient(connection)}, nil
}

func (c *Client) Close() error { return c.connection.Close() }

func (c *Client) Parse(ctx context.Context, source ports.SourceObject, content []byte) (ports.ParseResult, error) {
	response, err := c.reader.ParseDocument(ctx, &docreaderv1.ParseDocumentRequest{
		SchemaVersion:     ports.SchemaSourceObject,
		DocumentVersionId: source.DocumentVersionID,
		Filename:          source.Filename,
		MimeType:          source.MimeType,
		Content:           content,
	})
	if err != nil {
		return ports.ParseResult{}, fmt.Errorf("docreader parse: %w", err)
	}
	return resultFromResponse(response), nil
}

// ParseStream sends the source in bounded frames so neither side has to hold
// the whole file and a single gRPC message limit no longer caps file size.
func (c *Client) ParseStream(ctx context.Context, source ports.SourceObject, content io.Reader, sizeBytes, chunkBytes int64) (ports.ParseResult, error) {
	stream, err := c.reader.ParseDocumentStream(ctx)
	if err != nil {
		return ports.ParseResult{}, fmt.Errorf("docreader stream: %w", err)
	}
	earlyClosed, err := sendSourceChunks(stream, &docreaderv1.ParseDocumentChunk{
		SchemaVersion:     ports.SchemaSourceObject,
		DocumentVersionId: source.DocumentVersionID,
		Filename:          source.Filename,
		MimeType:          source.MimeType,
	}, content, sizeBytes, chunkBytes)
	if err != nil {
		if earlyClosed {
			if response, recvErr := stream.CloseAndRecv(); recvErr == nil && response != nil {
				return resultFromResponse(response), nil
			}
		}
		return ports.ParseResult{}, err
	}
	response, err := stream.CloseAndRecv()
	if err != nil {
		return ports.ParseResult{}, fmt.Errorf("docreader stream response: %w", err)
	}
	return resultFromResponse(response), nil
}

// RenderPage streams the source object and renders one 1-based page for human
// inspection ("preview") or single-page OCR retry ("ocr").
func (c *Client) RenderPage(ctx context.Context, source ports.SourceObject, content io.Reader, sizeBytes, chunkBytes int64, targetPage int, purpose string) (ports.PageRenderResult, error) {
	stream, err := c.reader.RenderPage(ctx)
	if err != nil {
		return ports.PageRenderResult{}, fmt.Errorf("docreader render page: %w", err)
	}
	earlyClosed, err := sendSourceChunks(stream, &docreaderv1.ParseDocumentChunk{
		SchemaVersion:     ports.SchemaSourceObject,
		DocumentVersionId: source.DocumentVersionID,
		Filename:          source.Filename,
		MimeType:          source.MimeType,
		TargetPage:        int32(targetPage),
		RenderPurpose:     purpose,
	}, content, sizeBytes, chunkBytes)
	if err != nil {
		if earlyClosed {
			if response, recvErr := stream.CloseAndRecv(); recvErr == nil && response != nil {
				return pageRenderFromResponse(response)
			}
		}
		return ports.PageRenderResult{}, err
	}
	response, err := stream.CloseAndRecv()
	if err != nil {
		return ports.PageRenderResult{}, fmt.Errorf("docreader render page response: %w", err)
	}
	return pageRenderFromResponse(response)
}

// RecognizePage invokes the sandboxed offline CPU OCR engine inside docreader
// without touching any external network or LLM provider (B42).
func (c *Client) RecognizePage(ctx context.Context, page ports.OCRPage, engine, languages string) (ports.OfflineOCRResult, error) {
	response, err := c.reader.RecognizePage(ctx, &docreaderv1.RecognizePageRequest{
		Content:   page.Content,
		MimeType:  page.MimeType,
		Engine:    engine,
		Languages: languages,
	})
	if err != nil {
		return ports.OfflineOCRResult{}, fmt.Errorf("docreader offline ocr: %w", err)
	}
	if response == nil {
		return ports.OfflineOCRResult{}, fmt.Errorf("docreader offline ocr returned empty response")
	}
	if response.ErrorCode != "" {
		if response.ErrorCode == "ocr_timeout" {
			return ports.OfflineOCRResult{}, fmt.Errorf("%w: %s", context.DeadlineExceeded, response.ErrorMessage)
		}
		return ports.OfflineOCRResult{}, fmt.Errorf("%s: %s", response.ErrorCode, response.ErrorMessage)
	}
	return ports.OfflineOCRResult{
		Text:      response.Text,
		Engine:    response.Engine,
		ElapsedMS: int(response.ElapsedMs),
	}, nil
}

func sendSourceChunks(stream interface {
	Send(*docreaderv1.ParseDocumentChunk) error
}, header *docreaderv1.ParseDocumentChunk, content io.Reader, sizeBytes, chunkBytes int64) (bool, error) {
	if chunkBytes <= 0 {
		chunkBytes = 2 << 20
	}
	if err := stream.Send(header); err != nil {
		return false, fmt.Errorf("docreader stream metadata: %w", err)
	}
	buffer := make([]byte, chunkBytes)
	var sent int64
	for {
		read, readErr := content.Read(buffer)
		if read > 0 {
			if sizeBytes > 0 && sent+int64(read) > sizeBytes {
				return false, fmt.Errorf("docreader stream exceeds declared size")
			}
			if err := stream.Send(&docreaderv1.ParseDocumentChunk{Content: buffer[:read]}); err != nil {
				return true, fmt.Errorf("docreader stream content: %w", err)
			}
			sent += int64(read)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return false, fmt.Errorf("read source for docreader: %w", readErr)
		}
	}
	return false, nil
}

func pageRenderFromResponse(response *docreaderv1.RenderPageResponse) (ports.PageRenderResult, error) {
	if response == nil {
		return ports.PageRenderResult{}, fmt.Errorf("docreader render page returned empty response")
	}
	if response.ErrorCode != "" {
		return ports.PageRenderResult{}, ports.PageRenderError{
			Code: response.ErrorCode, Message: response.ErrorMessage,
		}
	}
	out := ports.PageRenderResult{TotalPages: int(response.TotalPages)}
	for _, item := range response.Pages {
		out.Pages = append(out.Pages, ocrPageFromProto(item))
	}
	if len(out.Pages) == 0 && response.Page != nil {
		out.Pages = append(out.Pages, ocrPageFromProto(response.Page))
	}
	return out, nil
}

func resultFromResponse(response *docreaderv1.ParseDocumentResponse) ports.ParseResult {
	result := ports.ParseResult{
		SchemaVersion:     response.SchemaVersion,
		DocumentVersionID: response.DocumentVersionId,
		ContentHash:       response.ContentHash,
		MimeType:          response.MimeType,
		Title:             response.Title,
		Language:          response.Language,
		ParserVersion:     response.ParserVersion,
		ErrorCode:         response.ErrorCode,
		ErrorMessage:      response.ErrorMessage,
		StorageMode:       response.StorageMode,
		Truncated:         response.Truncated,
		TotalRows:         response.TotalRows,
		IndexedRows:       response.IndexedRows,
		TotalSheets:       int(response.TotalSheets),
		IndexedSheets:     int(response.IndexedSheets),
		SkippedImages:     int(response.SkippedImages),
		SkippedCharts:     int(response.SkippedCharts),
		SkippedNotes:      int(response.SkippedNotes),
	}
	for _, item := range response.Blocks {
		result.Blocks = append(result.Blocks, blockFromProto(item))
	}
	for _, item := range response.SkippedOcrPages {
		result.SkippedOCRPages = append(result.SkippedOCRPages, ports.OCRPageSkip{
			PageNumber: int(item.PageNumber), Reason: item.Reason,
		})
	}
	for _, item := range response.Sheets {
		result.Sheets = append(result.Sheets, ports.SheetMeta{
			Name: item.Name, Header: item.Header, DeclaredRows: item.DeclaredRows,
			TotalRows: item.TotalRows, ParsedRows: item.ParsedRows, ColumnCount: int(item.ColumnCount),
			HeaderRow: int(item.HeaderRow), ParseStatus: item.ParseStatus, Truncated: item.Truncated,
			SampleRows: item.SampleRows, SourcePath: item.SourcePath, StatsSource: item.StatsSource,
		})
	}
	return result
}

func blockFromProto(item *docreaderv1.DocumentBlock) ports.DocumentBlock {
	result := ports.DocumentBlock{
		BlockID: item.BlockId, Kind: item.Kind, Text: item.Text, HeadingPath: item.HeadingPath,
		PageNumber: int(item.PageNumber), SourcePath: item.SourcePath,
		StartOffset: int(item.StartOffset), EndOffset: int(item.EndOffset),
	}
	if item.Table != nil {
		result.Table = &ports.TableMeta{
			Sheet: item.Table.Sheet, Header: item.Table.Header,
			RowStart: int(item.Table.RowStart), RowEnd: int(item.Table.RowEnd),
			ColumnCount: int(item.Table.ColumnCount),
		}
	}
	return result
}

// ParseBlocksStream uses the bidi RPC: blocks arrive in bounded events and the
// final summary carries stats/errors. The whole normalized document still lives
// in memory on the worker, but no single gRPC message contains all blocks.
func (c *Client) ParseBlocksStream(ctx context.Context, source ports.SourceObject, content io.Reader, sizeBytes, chunkBytes int64) (ports.ParseResult, error) {
	if chunkBytes <= 0 {
		chunkBytes = 2 << 20
	}
	stream, err := c.reader.ParseDocumentBlocks(ctx)
	if err != nil {
		return ports.ParseResult{}, fmt.Errorf("docreader block stream: %w", err)
	}
	if err := stream.Send(&docreaderv1.ParseDocumentChunk{
		SchemaVersion:     ports.SchemaSourceObject,
		DocumentVersionId: source.DocumentVersionID,
		Filename:          source.Filename,
		MimeType:          source.MimeType,
	}); err != nil {
		return ports.ParseResult{}, fmt.Errorf("docreader block stream metadata: %w", err)
	}
	buffer := make([]byte, chunkBytes)
	var sent int64
	for {
		read, readErr := content.Read(buffer)
		if read > 0 {
			if sizeBytes > 0 && sent+int64(read) > sizeBytes {
				return ports.ParseResult{}, fmt.Errorf("docreader block stream exceeds declared size")
			}
			if err := stream.Send(&docreaderv1.ParseDocumentChunk{Content: buffer[:read]}); err != nil {
				// A server that rejects the upload early closes the receive
				// side before yielding its summary. Drain the events so the
				// caller sees the parser error code instead of a bare EOF.
				result, drainErr := drainBlockStream(stream)
				if drainErr == nil {
					return result, nil
				}
				if !errors.Is(drainErr, io.EOF) {
					return ports.ParseResult{}, fmt.Errorf("docreader block stream response: %w", drainErr)
				}
				return ports.ParseResult{}, fmt.Errorf("docreader block stream content: %w", err)
			}
			sent += int64(read)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return ports.ParseResult{}, fmt.Errorf("read source for docreader: %w", readErr)
		}
	}
	if err := stream.CloseSend(); err != nil {
		return ports.ParseResult{}, fmt.Errorf("docreader block stream close: %w", err)
	}
	blocks := make([]ports.DocumentBlock, 0, 4096)
	var summary *docreaderv1.ParseDocumentResponse
	for {
		event, recvErr := stream.Recv()
		if recvErr == io.EOF {
			break
		}
		if recvErr != nil {
			return ports.ParseResult{}, fmt.Errorf("docreader block stream response: %w", recvErr)
		}
		for _, item := range event.Blocks {
			blocks = append(blocks, blockFromProto(item))
		}
		if event.Summary != nil {
			summary = event.Summary
		}
	}
	if summary == nil {
		return ports.ParseResult{}, fmt.Errorf("docreader block stream returned no summary")
	}
	result := resultFromResponse(summary)
	result.Blocks = append(blocks, result.Blocks...)
	return result, nil
}

// ParseBlocksStreamRows forwards full-row batches to onRows as they arrive.
// The block events and summary are handled exactly like ParseBlocksStream.
func (c *Client) ParseBlocksStreamRows(ctx context.Context, source ports.SourceObject, content io.Reader, sizeBytes, chunkBytes int64, onRows func(ports.TableRowBatch) error) (ports.ParseResult, error) {
	return c.parseBlocksStream(ctx, source, content, sizeBytes, chunkBytes, onRows, nil)
}

// ParseBlocksStreamOCR additionally forwards rendered pages without a text
// layer. A nil onOCR asks the reader not to render any page.
func (c *Client) ParseBlocksStreamOCR(ctx context.Context, source ports.SourceObject, content io.Reader, sizeBytes, chunkBytes int64, onRows func(ports.TableRowBatch) error, onOCR func(ports.OCRPage) error) (ports.ParseResult, error) {
	return c.parseBlocksStream(ctx, source, content, sizeBytes, chunkBytes, onRows, onOCR)
}

func (c *Client) parseBlocksStream(ctx context.Context, source ports.SourceObject, content io.Reader, sizeBytes, chunkBytes int64, onRows func(ports.TableRowBatch) error, onOCR func(ports.OCRPage) error) (ports.ParseResult, error) {
	if chunkBytes <= 0 {
		chunkBytes = 2 << 20
	}
	stream, err := c.reader.ParseDocumentBlocks(ctx)
	if err != nil {
		return ports.ParseResult{}, fmt.Errorf("docreader block stream: %w", err)
	}
	if err := stream.Send(&docreaderv1.ParseDocumentChunk{
		SchemaVersion:     ports.SchemaSourceObject,
		DocumentVersionId: source.DocumentVersionID,
		Filename:          source.Filename,
		MimeType:          source.MimeType,
		WantOcr:           onOCR != nil,
	}); err != nil {
		return ports.ParseResult{}, fmt.Errorf("docreader block stream metadata: %w", err)
	}
	buffer := make([]byte, chunkBytes)
	var sent int64
	for {
		read, readErr := content.Read(buffer)
		if read > 0 {
			if sizeBytes > 0 && sent+int64(read) > sizeBytes {
				return ports.ParseResult{}, fmt.Errorf("docreader block stream exceeds declared size")
			}
			if err := stream.Send(&docreaderv1.ParseDocumentChunk{Content: buffer[:read]}); err != nil {
				result, drainErr := drainBlockStream(stream)
				if drainErr == nil {
					return result, nil
				}
				if !errors.Is(drainErr, io.EOF) {
					return ports.ParseResult{}, fmt.Errorf("docreader block stream response: %w", drainErr)
				}
				return ports.ParseResult{}, fmt.Errorf("docreader block stream content: %w", err)
			}
			sent += int64(read)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return ports.ParseResult{}, fmt.Errorf("read source for docreader: %w", readErr)
		}
	}
	if err := stream.CloseSend(); err != nil {
		return ports.ParseResult{}, fmt.Errorf("docreader block stream close: %w", err)
	}
	blocks := make([]ports.DocumentBlock, 0, 4096)
	var summary *docreaderv1.ParseDocumentResponse
	for {
		event, recvErr := stream.Recv()
		if recvErr == io.EOF {
			break
		}
		if recvErr != nil {
			return ports.ParseResult{}, fmt.Errorf("docreader block stream response: %w", recvErr)
		}
		for _, item := range event.TableRows {
			if err := onRows(rowBatchFromProto(item)); err != nil {
				return ports.ParseResult{}, err
			}
		}
		for _, item := range event.OcrPages {
			if onOCR == nil {
				continue
			}
			if err := onOCR(ocrPageFromProto(item)); err != nil {
				return ports.ParseResult{}, err
			}
		}
		for _, item := range event.Blocks {
			blocks = append(blocks, blockFromProto(item))
		}
		if event.Summary != nil {
			summary = event.Summary
		}
	}
	if summary == nil {
		return ports.ParseResult{}, fmt.Errorf("docreader block stream returned no summary")
	}
	result := resultFromResponse(summary)
	result.Blocks = append(blocks, result.Blocks...)
	return result, nil
}

func ocrPageFromProto(item *docreaderv1.OcrPage) ports.OCRPage {
	return ports.OCRPage{
		PageNumber: int(item.PageNumber), MimeType: item.MimeType, Content: item.Content,
		Width: int(item.Width), Height: int(item.Height), Reason: item.Reason,
		VisionMode: item.VisionMode, SourcePath: item.SourcePath, HeadingPath: item.HeadingPath,
	}
}

func rowBatchFromProto(item *docreaderv1.TableRowBatch) ports.TableRowBatch {
	batch := ports.TableRowBatch{
		Sheet: item.Sheet, Header: item.Header, ColumnTypes: item.ColumnTypes,
		RowStart: item.RowStart, ParsedRows: item.ParsedRows, SheetDone: item.SheetDone,
		Truncated: item.Truncated, ContentHash: item.ContentHash,
	}
	batch.Rows = make([][]string, 0, len(item.Rows))
	for _, row := range item.Rows {
		batch.Rows = append(batch.Rows, row.Cells)
	}
	return batch
}

// drainBlockStream collects events after the upload side closes early. The
// summary carries the parser error code; io.EOF means the server closed
// without one.
func drainBlockStream(stream docreaderv1.DocumentReader_ParseDocumentBlocksClient) (ports.ParseResult, error) {
	_ = stream.CloseSend()
	blocks := make([]ports.DocumentBlock, 0, 64)
	var summary *docreaderv1.ParseDocumentResponse
	for {
		event, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			if summary == nil {
				return ports.ParseResult{}, err
			}
			break
		}
		for _, item := range event.Blocks {
			blocks = append(blocks, blockFromProto(item))
		}
		if event.Summary != nil {
			summary = event.Summary
		}
	}
	if summary == nil {
		return ports.ParseResult{}, io.EOF
	}
	result := resultFromResponse(summary)
	result.Blocks = append(blocks, result.Blocks...)
	return result, nil
}
