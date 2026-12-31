package docreader

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	docreaderv1 "github.com/hzc19970630/rag-platform/contracts/proto/docreader/v1"
	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"google.golang.org/grpc"
)

type earlyRejectServer struct {
	docreaderv1.UnimplementedDocumentReaderServer
}

func (earlyRejectServer) RenderPage(stream docreaderv1.DocumentReader_RenderPageServer) error {
	header, err := stream.Recv()
	if err != nil {
		return err
	}
	var payload bytes.Buffer
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		payload.Write(chunk.Content)
	}
	if header.TargetPage > 3 {
		return stream.SendAndClose(&docreaderv1.RenderPageResponse{
			ErrorCode: "page_out_of_range", ErrorMessage: "page_out_of_range",
		})
	}
	page := &docreaderv1.OcrPage{
		PageNumber: header.TargetPage, MimeType: "image/jpeg", Content: []byte("jpeg-bytes"),
		Width: 800, Height: 600, Reason: header.RenderPurpose, VisionMode: "ocr",
	}
	return stream.SendAndClose(&docreaderv1.RenderPageResponse{
		TotalPages: 3, Page: page, Pages: []*docreaderv1.OcrPage{page},
	})
}

func (earlyRejectServer) RecognizePage(_ context.Context, req *docreaderv1.RecognizePageRequest) (*docreaderv1.RecognizePageResponse, error) {
	if req.Engine == "timeout" {
		return &docreaderv1.RecognizePageResponse{ErrorCode: "ocr_timeout", ErrorMessage: "timed out"}, nil
	}
	if req.Engine == "broken" {
		return &docreaderv1.RecognizePageResponse{ErrorCode: "offline_ocr_unavailable", ErrorMessage: "missing binary"}, nil
	}
	return &docreaderv1.RecognizePageResponse{
		Text:      "离线识别结果 2026",
		Engine:    "tesseract",
		ElapsedMs: 32,
	}, nil
}

func TestRecognizePageRoundTripAndErrors(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := grpc.NewServer()
	docreaderv1.RegisterDocumentReaderServer(server, earlyRejectServer{})
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()

	client, err := New(listener.Addr().String())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := client.RecognizePage(ctx, ports.OCRPage{MimeType: "image/png", Content: []byte("png")}, "auto", "chi_sim+eng")
	if err != nil {
		t.Fatalf("RecognizePage: %v", err)
	}
	if res.Text != "离线识别结果 2026" || res.Engine != "tesseract" || res.ElapsedMS != 32 {
		t.Fatalf("unexpected offline ocr result: %+v", res)
	}
	if _, err := client.RecognizePage(ctx, ports.OCRPage{Content: []byte("png")}, "timeout", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on ocr_timeout, got %v", err)
	}
	if _, err := client.RecognizePage(ctx, ports.OCRPage{Content: []byte("png")}, "broken", ""); err == nil {
		t.Fatal("expected error on offline_ocr_unavailable")
	}
}

func TestRenderPageRoundTripAndErrorCode(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := grpc.NewServer()
	docreaderv1.RegisterDocumentReaderServer(server, earlyRejectServer{})
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()

	client, err := New(listener.Addr().String())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	src := ports.SourceObject{
		Envelope: evidence.Envelope{DocumentVersionID: "ver-1"},
		Filename: "scan.pdf",
		MimeType: "application/pdf",
	}
	rendered, err := client.RenderPage(ctx, src, bytes.NewReader([]byte("pdf")), 3, 64, 2, "ocr")
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	if rendered.TotalPages != 3 || len(rendered.Pages) != 1 || rendered.Pages[0].PageNumber != 2 || rendered.Pages[0].Reason != "ocr" {
		t.Fatalf("unexpected render result: %+v", rendered)
	}

	_, err = client.RenderPage(ctx, src, bytes.NewReader([]byte("pdf")), 3, 64, 9, "preview")
	var renderErr ports.PageRenderError
	if !errors.As(err, &renderErr) || renderErr.Code != "page_out_of_range" {
		t.Fatalf("expected PageRenderError(page_out_of_range), got %v", err)
	}
}

// ParseDocumentBlocks stops reading after the metadata frame so a large upload
// fails mid-send, mirroring docreader rejecting file_too_large.
func (earlyRejectServer) ParseDocumentBlocks(stream docreaderv1.DocumentReader_ParseDocumentBlocksServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	return stream.Send(&docreaderv1.ParseDocumentEvent{Summary: &docreaderv1.ParseDocumentResponse{
		SchemaVersion: "NormalizedDocumentV1",
		ErrorCode:     "file_too_large",
		ErrorMessage:  "file exceeds maximum size",
	}})
}

func TestParseBlocksStreamSurfacesEarlyRejection(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := grpc.NewServer()
	docreaderv1.RegisterDocumentReaderServer(server, earlyRejectServer{})
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()

	client, err := New(listener.Addr().String())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	content := make([]byte, 32<<20)
	result, err := client.ParseBlocksStream(ctx, ports.SourceObject{
		Envelope: evidence.Envelope{DocumentVersionID: "ver-1"},
		Filename: "big.xlsx",
		MimeType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	}, bytes.NewReader(content), int64(len(content)), 2<<20)
	if err != nil {
		t.Fatalf("ParseBlocksStream returned %v, want parser result", err)
	}
	if result.ErrorCode != "file_too_large" {
		t.Fatalf("ErrorCode = %q, want file_too_large", result.ErrorCode)
	}
}

type tableAndOCRStreamServer struct {
	docreaderv1.UnimplementedDocumentReaderServer
}

func (tableAndOCRStreamServer) ParseDocumentBlocks(stream docreaderv1.DocumentReader_ParseDocumentBlocksServer) error {
	header, err := stream.Recv()
	if err != nil {
		return err
	}
	for {
		_, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if err := stream.Send(&docreaderv1.ParseDocumentEvent{
		TableRows: []*docreaderv1.TableRowBatch{
			{
				Sheet: "Sheet1", Header: []string{"col1"}, RowStart: 1, ParsedRows: 1, SheetDone: true,
				Rows: []*docreaderv1.TableRow{{Cells: []string{"val1"}}},
			},
		},
		OcrPages: []*docreaderv1.OcrPage{
			{PageNumber: 1, MimeType: "image/png", Content: []byte("img"), Reason: "scanned"},
		},
		Blocks: []*docreaderv1.DocumentBlock{
			{BlockId: "b1", Kind: "paragraph", Text: "hello"},
		},
	}); err != nil {
		return err
	}
	return stream.Send(&docreaderv1.ParseDocumentEvent{
		Summary: &docreaderv1.ParseDocumentResponse{
			SchemaVersion:     "NormalizedDocumentV1",
			DocumentVersionId: header.DocumentVersionId,
			Title:             "test.xlsx",
		},
	})
}

func TestParseBlocksStreamNilOnRowsAndCallbacks(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := grpc.NewServer()
	docreaderv1.RegisterDocumentReaderServer(server, tableAndOCRStreamServer{})
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()

	client, err := New(listener.Addr().String())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	src := ports.SourceObject{
		Envelope: evidence.Envelope{DocumentVersionID: "ver-rows"},
		Filename: "test.xlsx",
		MimeType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	}

	// Nil onRows + nil onOCR via ParseBlocksStream must NOT panic when TableRows arrive.
	res, err := client.ParseBlocksStream(ctx, src, bytes.NewReader([]byte("xlsx")), 4, 64)
	if err != nil {
		t.Fatalf("ParseBlocksStream with table rows: %v", err)
	}
	if len(res.Blocks) != 1 || res.Blocks[0].BlockID != "b1" {
		t.Fatalf("unexpected blocks: %+v", res.Blocks)
	}

	// Explicit nil onRows in ParseBlocksStreamRows must NOT panic.
	if _, err := client.ParseBlocksStreamRows(ctx, src, bytes.NewReader([]byte("xlsx")), 4, 64, nil); err != nil {
		t.Fatalf("ParseBlocksStreamRows(nil): %v", err)
	}

	// Both callbacks invoked when provided.
	var gotRows, gotOCR int
	res, err = client.ParseBlocksStreamOCR(ctx, src, bytes.NewReader([]byte("xlsx")), 4, 64,
		func(batch ports.TableRowBatch) error {
			gotRows += len(batch.Rows)
			return nil
		},
		func(page ports.OCRPage) error {
			gotOCR++
			return nil
		},
	)
	if err != nil {
		t.Fatalf("ParseBlocksStreamOCR: %v", err)
	}
	if gotRows != 1 || gotOCR != 1 || len(res.Blocks) != 1 {
		t.Fatalf("callbacks: rows=%d ocr=%d blocks=%d", gotRows, gotOCR, len(res.Blocks))
	}
}

func TestNormalizeTargetForK8sRoundRobin(t *testing.T) {
	cases := map[string]string{
		"docreader-headless:50051":                 "dns:///docreader-headless:50051",
		"127.0.0.1:50051":                          "dns:///127.0.0.1:50051",
		"[::1]:50051":                              "dns:///[::1]:50051",
		"  docreader.rag.svc.cluster.local:50051 ": "dns:///docreader.rag.svc.cluster.local:50051",
		"dns:///docreader:50051":                   "dns:///docreader:50051",
		"dns:docreader:50051":                      "dns:docreader:50051",
		"passthrough:///docreader:50051":           "passthrough:///docreader:50051",
		"unix:///tmp/docreader.sock":               "unix:///tmp/docreader.sock",
		"unix:/tmp/docreader.sock":                 "unix:/tmp/docreader.sock",
		"ipv4:10.0.0.1:50051,10.0.0.2:50051":       "ipv4:10.0.0.1:50051,10.0.0.2:50051",
		"":                                         "",
	}
	for input, want := range cases {
		if got := normalizeTarget(input); got != want {
			t.Fatalf("normalizeTarget(%q) = %q, want %q", input, got, want)
		}
	}
}
