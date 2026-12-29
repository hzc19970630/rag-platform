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
