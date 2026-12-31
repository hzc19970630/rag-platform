package docreader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	docreaderv1 "github.com/hzc19970630/rag-platform/contracts/proto/docreader/v1"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
	"google.golang.org/grpc"
)

type trackingLocalServer struct {
	docreaderv1.UnimplementedDocumentReaderServer
	parseCalls       atomic.Int32
	streamCalls      atomic.Int32
	blockStreamCalls atomic.Int32
	renderCalls      atomic.Int32
	ocrCalls         atomic.Int32
	lastPayload      []byte
}

func (s *trackingLocalServer) ParseDocument(_ context.Context, req *docreaderv1.ParseDocumentRequest) (*docreaderv1.ParseDocumentResponse, error) {
	s.parseCalls.Add(1)
	s.lastPayload = append([]byte(nil), req.Content...)
	return &docreaderv1.ParseDocumentResponse{
		SchemaVersion:     "NormalizedDocumentV1",
		DocumentVersionId: req.DocumentVersionId,
		MimeType:          req.MimeType,
		Title:             req.Filename,
		ParserVersion:     "local:docreader-grpc",
		Blocks: []*docreaderv1.DocumentBlock{
			{BlockId: "local-1", Kind: "paragraph", Text: "local parsed: " + req.Filename, PageNumber: 1, SourcePath: req.Filename},
		},
	}, nil
}

func (s *trackingLocalServer) ParseDocumentStream(stream docreaderv1.DocumentReader_ParseDocumentStreamServer) error {
	s.streamCalls.Add(1)
	header, err := stream.Recv()
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		buf.Write(chunk.Content)
	}
	s.lastPayload = buf.Bytes()
	return stream.SendAndClose(&docreaderv1.ParseDocumentResponse{
		SchemaVersion:     "NormalizedDocumentV1",
		DocumentVersionId: header.DocumentVersionId,
		Title:             header.Filename,
		ParserVersion:     "local:docreader-stream",
		Blocks: []*docreaderv1.DocumentBlock{
			{BlockId: "local-stream-1", Kind: "paragraph", Text: "local stream: " + buf.String(), PageNumber: 1, SourcePath: header.Filename},
		},
	})
}

func (s *trackingLocalServer) ParseDocumentBlocks(stream docreaderv1.DocumentReader_ParseDocumentBlocksServer) error {
	s.blockStreamCalls.Add(1)
	header, err := stream.Recv()
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		buf.Write(chunk.Content)
	}
	s.lastPayload = buf.Bytes()
	if err := stream.Send(&docreaderv1.ParseDocumentEvent{
		Blocks: []*docreaderv1.DocumentBlock{
			{BlockId: "local-blk-1", Kind: "paragraph", Text: "local block stream: " + buf.String(), PageNumber: 1, SourcePath: header.Filename},
		},
	}); err != nil {
		return err
	}
	return stream.Send(&docreaderv1.ParseDocumentEvent{
		Summary: &docreaderv1.ParseDocumentResponse{
			SchemaVersion:     "NormalizedDocumentV1",
			DocumentVersionId: header.DocumentVersionId,
			Title:             header.Filename,
			ParserVersion:     "local:docreader-blocks",
		},
	})
}

func (s *trackingLocalServer) RenderPage(stream docreaderv1.DocumentReader_RenderPageServer) error {
	s.renderCalls.Add(1)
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
	page := &docreaderv1.OcrPage{
		PageNumber: header.TargetPage, MimeType: "image/png", Content: []byte("rendered-png"),
		Width: 1024, Height: 768, Reason: header.RenderPurpose,
	}
	return stream.SendAndClose(&docreaderv1.RenderPageResponse{
		TotalPages: 5, Page: page, Pages: []*docreaderv1.OcrPage{page},
	})
}

func (s *trackingLocalServer) RecognizePage(_ context.Context, _ *docreaderv1.RecognizePageRequest) (*docreaderv1.RecognizePageResponse, error) {
	s.ocrCalls.Add(1)
	return &docreaderv1.RecognizePageResponse{
		Text: "offline-ocr-result", Engine: "tesseract", ElapsedMs: 18,
	}, nil
}

func startLocalTestDocreader(t *testing.T) (*Client, *trackingLocalServer) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	tracker := &trackingLocalServer{}
	docreaderv1.RegisterDocumentReaderServer(srv, tracker)
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(srv.Stop)

	client, err := New(listener.Addr().String())
	if err != nil {
		t.Fatalf("new docreader client: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, tracker
}

func TestExternalParserMinerUContentListAndMarkdownFallback(t *testing.T) {
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/file_parse" {
			http.Error(w, "bad path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		if r.Header.Get("X-MinerU-Key") != "mineru-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		file, header, err := r.FormFile("files")
		if err != nil {
			http.Error(w, "missing files part", http.StatusBadRequest)
			return
		}
		_ = file.Close()
		if header.Filename != "annual_report.pdf" {
			http.Error(w, "unexpected filename: "+header.Filename, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if mode.Load() == 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": map[string]any{
					"annual_report": map[string]any{
						"content_list": []map[string]any{
							{"type": "title", "text": "2026 Annual Report", "text_level": 1, "page_idx": 0, "bbox": []float64{10, 20, 400, 60}, "score": 0.99},
							{"type": "text", "text": "Revenue grew 28% year-over-year.", "page_idx": 0, "bbox": []float64{10, 80, 400, 120}, "confidence": 0.96},
							{"type": "table", "table_caption": []string{"Table 1: Quarterly Revenue"}, "table_body": "<table><tr><th>Quarter</th><th>Amount</th></tr><tr><td>Q1</td><td>$12M</td></tr></table>", "page_idx": 1, "bbox": []float64{20, 50, 500, 250}},
							{"type": "equation", "text": "$$R = \\sum_{i=1}^{4} q_i$$", "page_idx": 1, "bbox": []float64{30, 280, 300, 320}},
							{"type": "image", "img_caption": []string{"Figure 1: Revenue Trend"}, "page_idx": 2, "bbox": []float64{40, 40, 480, 300}},
							{"type": "image", "page_idx": 2},
							{"type": "discarded", "text": "Confidential Page Footer", "page_idx": 2},
						},
					},
				},
			})
			return
		}
		// Markdown fallback mode when content_list is absent.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"md_content": "# Fallback Title\n\n## Details Section\n\nFirst paragraph.\n\n| ColA | ColB |\n| --- | --- |\n| 1 | 2 |\n\n$$a^2 + b^2 = c^2$$",
		})
	}))
	defer srv.Close()

	local, tracker := startLocalTestDocreader(t)
	ext, err := NewExternalParserClient(ExternalParserOptions{
		Provider:        ProviderMinerU,
		Endpoint:        srv.URL,
		APIKey:          "mineru-secret",
		AuthHeader:      "X-MinerU-Key",
		FallbackToLocal: false,
	})
	if err != nil {
		t.Fatalf("NewExternalParserClient: %v", err)
	}
	router := NewParserRouter(local, ext)
	defer router.Close()

	src := ports.SourceObject{
		Envelope: evidence.Envelope{DocumentVersionID: "ver-mineru"},
		Filename: "annual_report.pdf",
		MimeType: "application/pdf",
	}
	res, err := router.Parse(context.Background(), src, []byte("%PDF-1.7 mock"))
	if err != nil {
		t.Fatalf("Parse mineru: %v", err)
	}
	if tracker.parseCalls.Load() != 0 {
		t.Fatalf("expected 0 local calls, got %d", tracker.parseCalls.Load())
	}
	if res.ParserVersion != "external:mineru" || res.Title != "2026 Annual Report" || res.SkippedImages != 1 {
		t.Fatalf("unexpected mineru result metadata: %+v", res)
	}
	if len(res.Blocks) != 5 {
		t.Fatalf("expected 5 blocks, got %d: %+v", len(res.Blocks), res.Blocks)
	}
	if res.Blocks[0].Kind != "heading" || res.Blocks[0].PageNumber != 1 || !strings.Contains(res.Blocks[0].SourcePath, "bbox=10.00,20.00,400.00,60.00") || !strings.Contains(res.Blocks[0].SourcePath, "conf=0.9900") {
		t.Fatalf("unexpected heading block: %+v", res.Blocks[0])
	}
	if res.Blocks[1].Kind != "paragraph" || res.Blocks[1].HeadingPath != "2026 Annual Report" || res.Blocks[1].PageNumber != 1 {
		t.Fatalf("unexpected paragraph block: %+v", res.Blocks[1])
	}
	if res.Blocks[2].Kind != "table" || res.Blocks[2].PageNumber != 2 || res.Blocks[2].Table == nil || len(res.Blocks[2].Table.Header) != 2 || !strings.Contains(res.Blocks[2].Text, "| Quarter | Amount |") {
		t.Fatalf("unexpected table block: %+v", res.Blocks[2])
	}
	if res.Blocks[3].Kind != "formula" || res.Blocks[3].PageNumber != 2 {
		t.Fatalf("unexpected formula block: %+v", res.Blocks[3])
	}
	if res.Blocks[4].Kind != "image" || res.Blocks[4].PageNumber != 3 || !strings.Contains(res.Blocks[4].Text, "Figure 1") {
		t.Fatalf("unexpected image block: %+v", res.Blocks[4])
	}

	// Verify Markdown fallback path preserves first heading as Title.
	mode.Store(1)
	mdRes, err := router.Parse(context.Background(), src, []byte("%PDF-1.7 mock"))
	if err != nil {
		t.Fatalf("Parse mineru md fallback: %v", err)
	}
	if mdRes.Title != "Fallback Title" {
		t.Fatalf("expected first heading as Title, got %q", mdRes.Title)
	}
	if len(mdRes.Blocks) != 5 || mdRes.Blocks[0].Kind != "heading" || mdRes.Blocks[1].Kind != "heading" || mdRes.Blocks[3].Kind != "table" || mdRes.Blocks[4].Kind != "formula" {
		t.Fatalf("unexpected md fallback blocks: %+v", mdRes.Blocks)
	}
}

func TestExternalParserDoclingJSONAndMarkdownFallback(t *testing.T) {
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/convert/file" {
			http.Error(w, "bad path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer docling-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if mode.Load() == 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"document": map[string]any{
					"filename": "architecture.pdf",
					"json_content": map[string]any{
						"body": map[string]any{
							"children": []map[string]any{
								{"$ref": "#/texts/0"},
								{"$ref": "#/groups/0"},
								{"$ref": "#/tables/0"},
								{"$ref": "#/texts/2"},
								{"$ref": "#/pictures/0"},
							},
						},
						"groups": []map[string]any{
							{"self_ref": "#/groups/0", "label": "list", "children": []map[string]any{{"$ref": "#/texts/1"}}},
						},
						"texts": []map[string]any{
							{"self_ref": "#/texts/0", "label": "section_header", "level": 1, "text": "System Architecture", "prov": []map[string]any{{"page_no": 1, "bbox": map[string]any{"l": 12, "t": 24, "r": 420, "b": 58}}}},
							{"self_ref": "#/texts/1", "label": "list_item", "text": "Zero-trust gateway enforcement", "prov": []map[string]any{{"page_no": 1, "bbox": map[string]any{"l": 12, "t": 70, "r": 400, "b": 95}}}},
							{"self_ref": "#/texts/2", "label": "formula", "text": "P(A|B) = P(B|A)P(A)/P(B)", "prov": []map[string]any{{"page_no": 2}}},
							{"self_ref": "#/texts/3", "label": "caption", "text": "Diagram 1: Service Mesh", "prov": []map[string]any{{"page_no": 2}}},
						},
						"tables": []map[string]any{
							{
								"self_ref": "#/tables/0",
								"prov":     []map[string]any{{"page_no": 2, "bbox": map[string]any{"l": 20, "t": 100, "r": 500, "b": 260}}},
								"data": map[string]any{
									"num_rows": 2,
									"num_cols": 2,
									"grid": [][]map[string]any{
										{{"text": "Service"}, {"text": "SLA"}},
										{{"text": "Gateway"}, {"text": "99.99%"}},
									},
								},
							},
						},
						"pictures": []map[string]any{
							{"self_ref": "#/pictures/0", "captions": []map[string]any{{"$ref": "#/texts/3"}}, "prov": []map[string]any{{"page_no": 2}}},
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"document": map[string]any{
				"md_content": "## Docling MD Fallback\n\nFallback paragraph content.",
			},
		})
	}))
	defer srv.Close()

	local, _ := startLocalTestDocreader(t)
	ext, err := NewExternalParserClient(ExternalParserOptions{
		Provider:        ProviderDocling,
		Endpoint:        srv.URL,
		APIKey:          "docling-tok",
		FallbackToLocal: false,
	})
	if err != nil {
		t.Fatalf("NewExternalParserClient: %v", err)
	}
	router := NewParserRouter(local, ext)
	defer router.Close()

	src := ports.SourceObject{
		Envelope: evidence.Envelope{DocumentVersionID: "ver-docling"},
		Filename: "architecture.pdf",
		MimeType: "application/pdf",
	}
	res, err := router.Parse(context.Background(), src, []byte("%PDF-1.7"))
	if err != nil {
		t.Fatalf("Parse docling: %v", err)
	}
	if res.ParserVersion != "external:docling" || len(res.Blocks) != 5 {
		t.Fatalf("unexpected docling blocks (%d): %+v", len(res.Blocks), res.Blocks)
	}
	if res.Blocks[0].Kind != "heading" || res.Blocks[0].Text != "System Architecture" || !strings.Contains(res.Blocks[0].SourcePath, "bbox=12.00,24.00,420.00,58.00") {
		t.Fatalf("unexpected docling heading: %+v", res.Blocks[0])
	}
	if res.Blocks[1].Kind != "paragraph" || res.Blocks[1].HeadingPath != "System Architecture" {
		t.Fatalf("unexpected docling group item: %+v", res.Blocks[1])
	}
	if res.Blocks[2].Kind != "table" || res.Blocks[2].PageNumber != 2 || res.Blocks[2].Table == nil || !strings.Contains(res.Blocks[2].Text, "| Service | SLA |") {
		t.Fatalf("unexpected docling table: %+v", res.Blocks[2])
	}
	if res.Blocks[3].Kind != "formula" || res.Blocks[3].PageNumber != 2 {
		t.Fatalf("unexpected docling formula: %+v", res.Blocks[3])
	}
	if res.Blocks[4].Kind != "image" || res.Blocks[4].Text != "Diagram 1: Service Mesh" {
		t.Fatalf("unexpected docling picture block: %+v", res.Blocks[4])
	}

	mode.Store(1)
	mdRes, err := router.Parse(context.Background(), src, []byte("%PDF-1.7"))
	if err != nil {
		t.Fatalf("Parse docling md fallback: %v", err)
	}
	if len(mdRes.Blocks) != 2 || mdRes.Blocks[0].Kind != "heading" || mdRes.Blocks[1].Text != "Fallback paragraph content." {
		t.Fatalf("unexpected docling md fallback: %+v", mdRes.Blocks)
	}
}

func TestExternalParserGenericLayoutAndExtensionRouting(t *testing.T) {
	var extHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		extHits.Add(1)
		if r.URL.Path != "/v1/ocr/layout" {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"title":         "Invoice Scan",
			"language":      "zh",
			"parserVersion": "paddleocr-vl-1.2",
			"blocks": []map[string]any{
				{"kind": "heading", "text": "增值税发票", "page": 1, "bbox": []float64{10, 10, 300, 40}, "confidence": 0.985},
				{"kind": "table", "page": 1, "headingPath": "增值税发票 > 明细", "tableHtml": "<table><tr><th>品名</th><th>金额</th></tr><tr><td>云服务</td><td>8800.00</td></tr></table>", "confidence": 0.95},
				{"kind": "formula", "page": 1, "latex": "\\text{Total} = 8800 \\times 1.06", "confidence": 0.93},
			},
		})
	}))
	defer srv.Close()

	local, tracker := startLocalTestDocreader(t)
	ext, err := NewExternalParserClient(ExternalParserOptions{
		Provider:        ProviderGenericLayout,
		Endpoint:        srv.URL + "/v1/ocr/layout",
		FallbackToLocal: true,
	})
	if err != nil {
		t.Fatalf("NewExternalParserClient: %v", err)
	}
	router := NewParserRouter(local, ext)
	defer router.Close()

	ctx := context.Background()

	// Matching extension (.png) routes to external parser via ParseBlocksStreamOCR.
	imgSrc := ports.SourceObject{
		Envelope: evidence.Envelope{DocumentVersionID: "ver-img"},
		Filename: "invoice.PNG",
		MimeType: "image/png",
	}
	imgRes, err := router.ParseBlocksStreamOCR(ctx, imgSrc, bytes.NewReader([]byte("png-bytes")), 9, 64, nil, nil)
	if err != nil {
		t.Fatalf("ParseBlocksStreamOCR png: %v", err)
	}
	if extHits.Load() != 1 || tracker.blockStreamCalls.Load() != 0 {
		t.Fatalf("expected external=1 local=0, got external=%d local=%d", extHits.Load(), tracker.blockStreamCalls.Load())
	}
	if imgRes.ParserVersion != "external:paddleocr-vl-1.2" || len(imgRes.Blocks) != 3 {
		t.Fatalf("unexpected generic_layout result: %+v", imgRes)
	}
	if imgRes.Blocks[1].Kind != "table" || imgRes.Blocks[1].HeadingPath != "增值税发票 > 明细" || !strings.Contains(imgRes.Blocks[1].Text, "| 品名 | 金额 |") {
		t.Fatalf("unexpected generic_layout table: %+v", imgRes.Blocks[1])
	}
	if imgRes.Blocks[2].Kind != "formula" || imgRes.Blocks[2].Text != "\\text{Total} = 8800 \\times 1.06" {
		t.Fatalf("unexpected generic_layout formula: %+v", imgRes.Blocks[2])
	}

	// Non-matching extensions (.docx, .xlsx, .wps, .md) delegate directly to local gRPC.
	for _, fname := range []string{"contract.docx", "ledger.xlsx", "memo.wps", "readme.md"} {
		src := ports.SourceObject{Envelope: evidence.Envelope{DocumentVersionID: "ver-" + fname}, Filename: fname}
		res, err := router.ParseBlocksStream(ctx, src, bytes.NewReader([]byte("body-"+fname)), int64(len("body-"+fname)), 64)
		if err != nil {
			t.Fatalf("ParseBlocksStream %s: %v", fname, err)
		}
		if res.ParserVersion != "local:docreader-blocks" {
			t.Fatalf("expected local parser for %s, got %q", fname, res.ParserVersion)
		}
	}
	if extHits.Load() != 1 || tracker.blockStreamCalls.Load() != 4 {
		t.Fatalf("expected external=1 local=4, got external=%d local=%d", extHits.Load(), tracker.blockStreamCalls.Load())
	}

	// RenderPage and RecognizePage ALWAYS delegate to local even for .pdf / .png.
	rendered, err := router.RenderPage(ctx, imgSrc, bytes.NewReader([]byte("png")), 3, 64, 1, "preview")
	if err != nil || rendered.TotalPages != 5 || tracker.renderCalls.Load() != 1 {
		t.Fatalf("RenderPage delegation failed: res=%+v err=%v calls=%d", rendered, err, tracker.renderCalls.Load())
	}
	ocrRes, err := router.RecognizePage(ctx, ports.OCRPage{MimeType: "image/png", Content: []byte("png")}, "auto", "eng")
	if err != nil || ocrRes.Text != "offline-ocr-result" || tracker.ocrCalls.Load() != 1 {
		t.Fatalf("RecognizePage delegation failed: res=%+v err=%v calls=%d", ocrRes, err, tracker.ocrCalls.Load())
	}
}

func TestParserRouterCircuitBreakerFallbackAndFailClosed(t *testing.T) {
	var extHits atomic.Int32
	brokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		extHits.Add(1)
		http.Error(w, "upstream parser crashed", http.StatusInternalServerError)
	}))
	defer brokenSrv.Close()

	local, tracker := startLocalTestDocreader(t)
	pdfSrc := ports.SourceObject{
		Envelope: evidence.Envelope{DocumentVersionID: "ver-fallback"},
		Filename: "scan.pdf",
		MimeType: "application/pdf",
	}
	ctx := context.Background()

	// Case 1: FallbackToLocal=true with circuit breaker threshold=1.
	guard := resilience.New(resilience.Config{
		FailureThreshold: 1,
		Cooldown:         time.Minute,
		MaxAttempts:      1,
		BaseBackoff:      time.Millisecond,
	})
	extFallback, err := NewExternalParserClient(ExternalParserOptions{
		Provider:        ProviderMinerU,
		Endpoint:        brokenSrv.URL,
		FallbackToLocal: true,
		Guard:           guard,
	})
	if err != nil {
		t.Fatalf("NewExternalParserClient: %v", err)
	}
	routerFallback := NewParserRouter(local, extFallback)

	// Call 1: hits external -> 500 -> trips breaker -> falls back to local with full stream payload preserved.
	res1, err := routerFallback.ParseStream(ctx, pdfSrc, bytes.NewReader([]byte("pdf-payload-1")), 13, 64)
	if err != nil {
		t.Fatalf("ParseStream fallback 1 failed: %v", err)
	}
	if res1.ParserVersion != "local:docreader-stream" || !strings.Contains(res1.Blocks[0].Text, "pdf-payload-1") {
		t.Fatalf("unexpected fallback 1 result: %+v", res1)
	}
	if extHits.Load() != 1 || tracker.streamCalls.Load() != 1 {
		t.Fatalf("after call 1: extHits=%d localStream=%d", extHits.Load(), tracker.streamCalls.Load())
	}

	// Call 2: breaker is OPEN -> 0 new external hits -> immediate fallback to local!
	res2, err := routerFallback.ParseBlocksStream(ctx, pdfSrc, bytes.NewReader([]byte("pdf-payload-2")), 13, 64)
	if err != nil {
		t.Fatalf("ParseBlocksStream fallback 2 failed: %v", err)
	}
	if res2.ParserVersion != "local:docreader-blocks" || !strings.Contains(res2.Blocks[0].Text, "pdf-payload-2") {
		t.Fatalf("unexpected fallback 2 result: %+v", res2)
	}
	if extHits.Load() != 1 || tracker.blockStreamCalls.Load() != 1 {
		t.Fatalf("expected circuit-open skip external (extHits=1), got extHits=%d localBlocks=%d", extHits.Load(), tracker.blockStreamCalls.Load())
	}

	// Case 2: FallbackToLocal=false fails closed without touching local gRPC.
	guardStrict := resilience.New(resilience.Config{
		FailureThreshold: 1,
		Cooldown:         time.Minute,
		MaxAttempts:      1,
		BaseBackoff:      time.Millisecond,
	})
	extStrict, err := NewExternalParserClient(ExternalParserOptions{
		Provider:        ProviderMinerU,
		Endpoint:        brokenSrv.URL,
		FallbackToLocal: false,
		Guard:           guardStrict,
	})
	if err != nil {
		t.Fatalf("NewExternalParserClient strict: %v", err)
	}
	routerStrict := NewParserRouter(local, extStrict)
	beforeLocal := tracker.parseCalls.Load()
	if _, err := routerStrict.Parse(ctx, pdfSrc, []byte("pdf-strict")); err == nil {
		t.Fatal("expected error when FallbackToLocal=false and external returns 500")
	}
	if _, err := routerStrict.Parse(ctx, pdfSrc, []byte("pdf-strict")); !errors.Is(err, resilience.ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen on second strict call, got %v", err)
	}
	if tracker.parseCalls.Load() != beforeLocal {
		t.Fatalf("strict fail-closed must NOT invoke local docreader: before=%d after=%d", beforeLocal, tracker.parseCalls.Load())
	}
}

func TestExternalParserOversizedResponseAndEgressBlock(t *testing.T) {
	hugeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(bytes.Repeat([]byte("a"), 2048))
	}))
	defer hugeSrv.Close()

	local, tracker := startLocalTestDocreader(t)
	pdfSrc := ports.SourceObject{
		Envelope: evidence.Envelope{DocumentVersionID: "ver-huge"},
		Filename: "big.pdf",
		MimeType: "application/pdf",
	}

	// Oversized response rejected when MaxResponseBytes is exceeded.
	extSmallCap, err := NewExternalParserClient(ExternalParserOptions{
		Provider:         ProviderGenericLayout,
		Endpoint:         hugeSrv.URL,
		MaxResponseBytes: 512,
		FallbackToLocal:  false,
		Guard:            resilience.New(resilience.Config{MaxAttempts: 1, FailureThreshold: 5}),
	})
	if err != nil {
		t.Fatalf("NewExternalParserClient: %v", err)
	}
	router := NewParserRouter(local, extSmallCap)
	_, err = router.Parse(context.Background(), pdfSrc, []byte("%PDF"))
	if err == nil || !strings.Contains(err.Error(), "exceeds max limit") {
		t.Fatalf("expected oversized response error, got %v", err)
	}
	if tracker.parseCalls.Load() != 0 {
		t.Fatalf("expected 0 local calls on fail-closed oversized response, got %d", tracker.parseCalls.Load())
	}

	// Egress guard blocks private loopback endpoint when configured in enforce mode.
	policy, err := egress.NewPolicy(egress.Config{
		Mode:           egress.ModeEnforce,
		DenyPrivateIPs: true,
	})
	if err != nil {
		t.Fatalf("egress.NewPolicy: %v", err)
	}
	extGuarded, err := NewExternalParserClient(ExternalParserOptions{
		Provider:        ProviderGenericLayout,
		Endpoint:        hugeSrv.URL,
		FallbackToLocal: false,
		EgressGuard:     egress.NewGuard(policy, nil, nil),
		Guard:           resilience.New(resilience.Config{MaxAttempts: 1, FailureThreshold: 5}),
	})
	if err != nil {
		t.Fatalf("NewExternalParserClient guarded: %v", err)
	}
	if _, err := extGuarded.Parse(context.Background(), pdfSrc, []byte("%PDF")); !errors.Is(err, apperror.ErrEgressDenied) {
		t.Fatalf("expected ErrEgressDenied from egress guard, got %v", err)
	}

	// ProviderNone + DefaultExternalParserOptions delegates everything cleanly to local.
	defOpts := DefaultExternalParserOptions()
	if !defOpts.FallbackToLocal || defOpts.Timeout != 120*time.Second || defOpts.MaxResponseBytes != 32<<20 {
		t.Fatalf("unexpected DefaultExternalParserOptions: %+v", defOpts)
	}
	disabledExt, err := NewExternalParserClient(defOpts)
	if err != nil || disabledExt.Enabled() || !disabledExt.FallbackToLocal() {
		t.Fatalf("expected disabled external client with FallbackToLocal=true: ext=%+v err=%v", disabledExt, err)
	}
	noneRouter := NewParserRouter(local, disabledExt)
	localRes, err := noneRouter.Parse(context.Background(), pdfSrc, []byte("%PDF"))
	if err != nil || localRes.ParserVersion != "local:docreader-grpc" {
		t.Fatalf("expected ProviderNone router to use local docreader, got res=%+v err=%v", localRes, err)
	}
}

func TestExternalParserEdgeCasesUnicodeHTMLDoclingDepthAndNAT64(t *testing.T) {
	// 1. HTML table parser handles UTF-8 byte-length-changing characters (İ U+0130, K U+212A),
	//    <thead/<track tag boundary lookalikes, and unclosed HTML5 <td> tags without panicking.
	htmlTable := `<table><thead><track kind="subtitles"/><tr><th>City</th><th>Temp (K)</th></tr></thead><tbody><tr><td>İstanbul<td>298K &amp; rising</tr></tbody></table>`
	rows := parseHTMLTable(htmlTable)
	if len(rows) != 2 || len(rows[0]) != 2 || rows[0][0] != "City" || rows[0][1] != "Temp (K)" {
		t.Fatalf("unexpected header rows from Unicode HTML table: %#v", rows)
	}
	if len(rows[1]) != 2 || rows[1][0] != "İstanbul" || rows[1][1] != "298K & rising" {
		t.Fatalf("unexpected data rows from Unicode HTML table: %#v", rows)
	}

	// 2. Docling deeply nested groups (>64) are bounded safely and caption Orig fallback is preserved.
	groups := make([]map[string]any, 0, 90)
	for i := 0; i < 90; i++ {
		childRef := "#/texts/0"
		if i+1 < 90 {
			childRef = "#/groups/" + strconvItoa(i+1)
		}
		groups = append(groups, map[string]any{
			"self_ref": "#/groups/" + strconvItoa(i),
			"label":    "nested",
			"children": []map[string]any{{"$ref": childRef}},
		})
	}
	rawDocling, _ := json.Marshal(map[string]any{
		"status": "success",
		"document": map[string]any{
			"json_content": map[string]any{
				"body":   map[string]any{"children": []map[string]any{{"$ref": "#/groups/0"}, {"$ref": "#/pictures/0"}}},
				"groups": groups,
				"texts": []map[string]any{
					{"self_ref": "#/texts/0", "label": "paragraph", "text": "Deep leaf"},
					{"self_ref": "#/texts/cap", "label": "caption", "orig": "Orig Figure Caption"},
				},
				"pictures": []map[string]any{
					{"self_ref": "#/pictures/0", "captions": []map[string]any{{"$ref": "#/texts/cap"}}},
				},
			},
		},
	})
	parsed, err := parseDoclingResponse(rawDocling, ports.SourceObject{Filename: "deep.pdf"}, []byte("x"))
	if err != nil {
		t.Fatalf("parseDoclingResponse deep: %v", err)
	}
	foundOrigCap := false
	foundLeaf := false
	for _, b := range parsed.Blocks {
		if b.Kind == "image" && b.Text == "Orig Figure Caption" {
			foundOrigCap = true
		}
		if b.Text == "Deep leaf" {
			foundLeaf = true
		}
	}
	if !foundOrigCap || !foundLeaf {
		t.Fatalf("expected both Orig caption and fallback leaf block, got %+v", parsed.Blocks)
	}

	// 3. External parser's safe HTTP client blocks NAT64 (well-known & local-use 64:ff9b:1::/48),
	//    6to4 (2002::/16), Teredo (2001:0000::/32), link-local (fe80::/10), and IPv6 zone IDs.
	if !egress.IsCloudMetadataIP(netip.MustParseAddr("64:ff9b::169.254.169.254")) {
		t.Fatal("expected NAT64-wrapped 169.254.169.254 to be blocked as metadata IP")
	}
	if egress.IsCloudMetadataIP(netip.MustParseAddr("93.184.216.34")) {
		t.Fatal("public IP must not be classified as metadata IP")
	}
	prevDefaultGuard := egress.DefaultGuard()
	egress.SetDefaultGuard(nil)
	t.Cleanup(func() { egress.SetDefaultGuard(prevDefaultGuard) })
	for _, endpoint := range []string{
		"http://169.254.169.254",
		"http://[fe80::1]",
		"http://[64:ff9b::169.254.169.254]",
		"http://[64:ff9b:1::169.254.169.254]",
		"http://[2002:a9fe:a9fe::1]",
		"http://[2001:0000:4136:e378:8000:63bf:5601:5601]",
		"http://[2001:db8::1%25eth0]",
		"http://[fd00:ec2::254%25eth0]",
	} {
		extMeta, err := NewExternalParserClient(ExternalParserOptions{
			Provider:        ProviderGenericLayout,
			Endpoint:        endpoint,
			FallbackToLocal: false,
			Guard:           resilience.New(resilience.Config{MaxAttempts: 1, FailureThreshold: 5}),
		})
		if err != nil {
			t.Fatalf("NewExternalParserClient(%s): %v", endpoint, err)
		}
		if _, err := extMeta.Parse(context.Background(), ports.SourceObject{Filename: "doc.pdf", MimeType: "application/pdf"}, []byte("%PDF")); !errors.Is(err, apperror.ErrEgressDenied) {
			t.Fatalf("external_parser Parse(%s) = %v, want ErrEgressDenied", endpoint, err)
		}
	}

	// 4. Nil content reader returns clean error without panicking; canceled parent ctx does not fall back.
	local, tracker := startLocalTestDocreader(t)
	brokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer brokenSrv.Close()
	ext, err := NewExternalParserClient(ExternalParserOptions{
		Provider:        ProviderGenericLayout,
		Endpoint:        brokenSrv.URL,
		Extensions:      []string{"  ", ""}, // blank-only extensions fall back to defaults
		FallbackToLocal: true,
		Guard:           resilience.New(resilience.Config{MaxAttempts: 1, FailureThreshold: 5}),
	})
	if err != nil {
		t.Fatalf("NewExternalParserClient: %v", err)
	}
	if !ext.Supports("doc.pdf", "application/pdf") {
		t.Fatal("blank-only Extensions should fall back to default extensions")
	}
	router := NewParserRouter(local, ext)
	pdfSrc := ports.SourceObject{Filename: "doc.pdf", MimeType: "application/pdf"}
	if _, err := router.ParseStream(context.Background(), pdfSrc, nil, 0, 64); err == nil {
		t.Fatal("expected error for nil content reader")
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	beforeLocal := tracker.parseCalls.Load()
	if _, err := router.Parse(canceledCtx, pdfSrc, []byte("%PDF")); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if tracker.parseCalls.Load() != beforeLocal {
		t.Fatal("canceled context must not fall back to local docreader")
	}
}

func strconvItoa(v int) string {
	if v == 0 {
		return "0"
	}
	var digits []byte
	for v > 0 {
		digits = append([]byte{byte('0' + v%10)}, digits...)
		v /= 10
	}
	return string(digits)
}

func TestHeadingStackUsesSlashSeparator(t *testing.T) {
	var h headingStack
	h.push(1, "Chapter 1")
	h.push(2, "Section 1.1")
	if got := h.path(); got != "Chapter 1 / Section 1.1" {
		t.Fatalf("headingStack.path() = %q, want %q", got, "Chapter 1 / Section 1.1")
	}
	h.push(2, "Section 1.2")
	if got := h.path(); got != "Chapter 1 / Section 1.2" {
		t.Fatalf("headingStack.path() after sibling = %q, want %q", got, "Chapter 1 / Section 1.2")
	}
}

func TestParseHTMLTableExpandsColspanAndRowspan(t *testing.T) {
	raw := `<table>
		<tr><th rowspan="2">Region</th><th colspan="2">2026</th></tr>
		<tr><th>Q1</th><th>Q2</th></tr>
		<tr><td rowspan="2">North</td><td>100</td><td>200</td></tr>
		<tr><td>150</td><td>250</td></tr>
	</table>`
	rows := parseHTMLTable(raw)
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 4: %#v", len(rows), rows)
	}
	if len(rows[0]) != 3 || rows[0][0] != "Region" || rows[0][1] != "2026" || rows[0][2] != "" {
		t.Fatalf("row 0 = %#v", rows[0])
	}
	if len(rows[1]) != 3 || rows[1][0] != "Region" || rows[1][1] != "Q1" || rows[1][2] != "Q2" {
		t.Fatalf("row 1 = %#v (columns shifted!)", rows[1])
	}
	if len(rows[2]) != 3 || rows[2][0] != "North" || rows[2][1] != "100" || rows[2][2] != "200" {
		t.Fatalf("row 2 = %#v", rows[2])
	}
	if len(rows[3]) != 3 || rows[3][0] != "North" || rows[3][1] != "150" || rows[3][2] != "250" {
		t.Fatalf("row 3 = %#v (rowspan dropped!)", rows[3])
	}

	// Trailing rowspan in last column and huge colspan DoS guard.
	trailing := `<table><tr><td>A</td><td rowspan="2">B</td></tr><tr><td>C</td></tr></table>`
	tRows := parseHTMLTable(trailing)
	if len(tRows) != 2 || len(tRows[1]) != 2 || tRows[1][0] != "C" || tRows[1][1] != "B" {
		t.Fatalf("trailing rowspan rows = %#v", tRows)
	}
	huge := `<table><tr><td colspan="999999">Wide</td></tr></table>`
	hRows := parseHTMLTable(huge)
	if len(hRows) != 1 || len(hRows[0]) != maxHTMLCellSpan {
		t.Fatalf("huge colspan produced %d cols, want capped at %d", len(hRows[0]), maxHTMLCellSpan)
	}
}

func TestParseDoclingStatusErrorsAndMinerUMalformedContentList(t *testing.T) {
	// Docling failure status must return error even with HTTP 200 and non-nil document.
	doclingFail, _ := json.Marshal(map[string]any{
		"status":   "failure",
		"errors":   []any{"corrupt xref table"},
		"document": map[string]any{"md_content": ""},
	})
	if _, err := parseDoclingResponse(doclingFail, ports.SourceObject{Filename: "bad.pdf"}, []byte("x")); err == nil || !strings.Contains(err.Error(), "corrupt xref table") {
		t.Fatalf("docling failure status error = %v, want error containing corrupt xref table", err)
	}

	// MinerU malformed content_list must return decode error instead of silently swallowing it.
	mineruBad := []byte(`{"content_list": "not-valid-json", "md_content": ""}`)
	if _, err := parseMinerUResponse(mineruBad, ports.SourceObject{Filename: "bad.pdf"}, []byte("x")); err == nil || !strings.Contains(err.Error(), "decode mineru content_list") {
		t.Fatalf("mineru malformed content_list error = %v", err)
	}
}

func TestParserRouterSubTimeoutFallsBackToLocalWhenExternalHangs(t *testing.T) {
	unblock := make(chan struct{})
	hangingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	defer hangingSrv.Close()
	defer close(unblock)

	local, tracker := startLocalTestDocreader(t)
	ext, err := NewExternalParserClient(ExternalParserOptions{
		Provider:        ProviderMinerU,
		Endpoint:        hangingSrv.URL,
		Timeout:         120 * time.Second, // Much longer than caller ctx!
		FallbackToLocal: true,
		Guard:           resilience.New(resilience.Config{MaxAttempts: 1, FailureThreshold: 5}),
	})
	if err != nil {
		t.Fatalf("NewExternalParserClient: %v", err)
	}
	router := NewParserRouter(local, ext)
	defer router.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	src := ports.SourceObject{
		Envelope: evidence.Envelope{DocumentVersionID: "ver-hang"},
		Filename: "slow.pdf",
		MimeType: "application/pdf",
	}
	res, err := router.ParseBlocksStreamRows(ctx, src, bytes.NewReader([]byte("%PDF-1.7")), 8, 64, nil)
	if err != nil {
		t.Fatalf("expected sub-timeout fallback to local docreader, got error: %v", err)
	}
	if res.ParserVersion != "local:docreader-blocks" || tracker.blockStreamCalls.Load() != 1 {
		t.Fatalf("expected fallback to local block stream, got version=%q localCalls=%d", res.ParserVersion, tracker.blockStreamCalls.Load())
	}
}

func TestParserRouterEmitsTableRowBatchesAndSheetMetaForExternalTables(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content_list": []map[string]any{
				{"type": "title", "text": "Financial Summary", "text_level": 1, "page_idx": 0},
				{"type": "table", "table_body": "<table><tr><th>Item</th><th>Value</th></tr><tr><td>Revenue</td><td>100</td></tr><tr><td>Cost</td><td>40</td></tr></table>", "page_idx": 0},
			},
		})
	}))
	defer srv.Close()

	local, _ := startLocalTestDocreader(t)
	ext, err := NewExternalParserClient(ExternalParserOptions{
		Provider:        ProviderMinerU,
		Endpoint:        srv.URL,
		FallbackToLocal: false,
	})
	if err != nil {
		t.Fatalf("NewExternalParserClient: %v", err)
	}
	router := NewParserRouter(local, ext)
	defer router.Close()

	var batches []ports.TableRowBatch
	src := ports.SourceObject{
		Envelope: evidence.Envelope{DocumentVersionID: "ver-tbl"},
		Filename: "report.pdf",
		MimeType: "application/pdf",
	}
	res, err := router.ParseBlocksStreamRows(context.Background(), src, bytes.NewReader([]byte("%PDF")), 4, 64, func(batch ports.TableRowBatch) error {
		batches = append(batches, batch)
		return nil
	})
	if err != nil {
		t.Fatalf("ParseBlocksStreamRows: %v", err)
	}
	if len(batches) != 1 {
		t.Fatalf("expected 1 TableRowBatch emitted for Tablehouse, got %d", len(batches))
	}
	if batches[0].Sheet != "table_1" || !batches[0].SheetDone || batches[0].ParsedRows != 2 || len(batches[0].Rows) != 2 {
		t.Fatalf("unexpected emitted batch: %+v", batches[0])
	}
	if len(res.Sheets) != 1 || res.Sheets[0].Name != "table_1" || res.Sheets[0].TotalRows != 2 || res.TotalSheets != 1 {
		t.Fatalf("expected SheetMeta populated on ParseResult, got sheets=%+v totalSheets=%d", res.Sheets, res.TotalSheets)
	}
}

func TestParseMarkdownTableRowsEscapedPipesAndCaptionFootnoteSkipping(t *testing.T) {
	// 1. Escaped pipes (\|) inside Markdown cells must NOT shift columns in Tablehouse Parquet.
	md := strings.Join([]string{
		"Table 1 | Regional Revenue (USD | EUR)",
		"| Region | Formula | Amount |",
		"| --- | --- | --- |",
		`| North \| East | A \| B | $1,200 |`,
		`| South | C \|\| D | $800 |`,
		"Note: Figures exclude tax | unaudited",
	}, "\n")
	rows := parseMarkdownTableRows(md)
	if len(rows) != 3 {
		t.Fatalf("expected 3 rows (header + 2 data rows), got %d: %#v", len(rows), rows)
	}
	if rows[0][0] != "Region" || rows[0][1] != "Formula" || rows[0][2] != "Amount" {
		t.Fatalf("caption leaked into header: %#v", rows[0])
	}
	if len(rows[1]) != 3 || rows[1][0] != "North | East" || rows[1][1] != "A | B" || rows[1][2] != "$1,200" {
		t.Fatalf("escaped pipes shifted row 1: %#v", rows[1])
	}
	if len(rows[2]) != 3 || rows[2][0] != "South" || rows[2][1] != "C || D" || rows[2][2] != "$800" {
		t.Fatalf("escaped double pipes shifted row 2: %#v", rows[2])
	}

	// 2. End-to-end MinerU HTML table with literal '|' in cells + caption/footnote containing '|'
	//    round-trips cleanly into enrichExternalTableSheets without shifting columns or misreading caption as header.
	rawMinerU, _ := json.Marshal(map[string]any{
		"content_list": []map[string]any{
			{
				"type":           "table",
				"table_caption":  []string{"Table 2 | Summary | FY2026"},
				"table_body":     "<table><tr><th>Metric | Unit</th><th>Notes</th></tr><tr><td>Revenue | USD</td><td>Net | Q1</td></tr></table>",
				"table_footnote": []string{"Source: Finance | Internal"},
				"page_idx":       0,
			},
		},
	})
	parsed, err := parseMinerUResponse(rawMinerU, ports.SourceObject{Filename: "fin.pdf"}, []byte("pdf"))
	if err != nil {
		t.Fatalf("parseMinerUResponse: %v", err)
	}
	batches := enrichExternalTableSheets(&parsed)
	if len(batches) != 1 || len(parsed.Sheets) != 1 {
		t.Fatalf("expected 1 batch and 1 sheet, got batches=%d sheets=%d", len(batches), len(parsed.Sheets))
	}
	if len(batches[0].Header) != 2 || batches[0].Header[0] != "Metric | Unit" || batches[0].Header[1] != "Notes" {
		t.Fatalf("unexpected sheet header: %#v", batches[0].Header)
	}
	if len(batches[0].Rows) != 1 || len(batches[0].Rows[0]) != 2 || batches[0].Rows[0][0] != "Revenue | USD" || batches[0].Rows[0][1] != "Net | Q1" {
		t.Fatalf("unexpected sheet rows: %#v", batches[0].Rows)
	}

	// 3. Caption that is itself outer-pipe-framed before a real Markdown table is still skipped via separator anchoring.
	framedCaptionMD := "| Caption | Info |\n| Col1 | Col2 |\n| --- | --- |\n| v1 | v2 |"
	framedRows := parseMarkdownTableRows(framedCaptionMD)
	if len(framedRows) != 2 || framedRows[0][0] != "Col1" || framedRows[1][0] != "v1" {
		t.Fatalf("framed caption leaked into rows: %#v", framedRows)
	}
}

func TestTruncateTextPreservesValidUTF8Runes(t *testing.T) {
	cjk := "中文错误信息测试：解析失败"
	for limit := 1; limit <= len(cjk)+2; limit++ {
		out := truncateText(cjk, limit)
		if len(out) > limit {
			t.Fatalf("truncateText(limit=%d) len=%d > limit", limit, len(out))
		}
		if !utf8.ValidString(out) {
			t.Fatalf("truncateText(limit=%d) produced invalid UTF-8: %x", limit, []byte(out))
		}
	}
	if got := truncateText("中文测试", 5); got != "中" {
		t.Fatalf("truncateText(中文测试, 5) = %q, want %q", got, "中")
	}
	if got := truncateText("中文测试", 6); got != "中文" {
		t.Fatalf("truncateText(中文测试, 6) = %q, want %q", got, "中文")
	}
	if got := truncateText("😀🚀✅", 5); got != "😀" {
		t.Fatalf("truncateText(emoji, 5) = %q, want %q", got, "😀")
	}
	if got := truncateText("中文", 2); got != "" {
		t.Fatalf("truncateText(中文, 2) = %q, want empty string", got)
	}
}
