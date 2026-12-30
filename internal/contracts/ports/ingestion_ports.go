package ports

import (
	"context"
	"io"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/status"
)

const (
	SchemaSourceObject = "SourceObjectV1"
	StatusEmbedded     = status.Embedded
	StatusCancelled    = status.Cancelled

	MaterializeStatusReady   = "ready"
	MaterializeStatusPartial = "partial"
	MaterializeStatusFailed  = "failed"

	StorageModeFull     = "full"
	StorageModeSampled  = "sampled"
	StorageModeMetadata = "metadata"

	ParseStatusParsed    = "parsed"
	ParseStatusTruncated = "truncated"
	ParseStatusSampled   = "sampled"
	ParseStatusMetadata  = "metadata"
	ParseStatusSkipped   = "skipped"
	ParseStatusFailed    = "failed"
)

// MultipartPart is one uploaded part of an incomplete object.
type MultipartPart struct {
	Number int
	Size   int64
	ETag   string
}

// MultipartStore is the resumable-upload port. Both transports share it:
// direct uploads presign a URL, proxy uploads stream the part through the API.
type MultipartStore interface {
	// NewMultipart starts an upload and returns the storage upload id.
	NewMultipart(ctx context.Context, key, contentType string) (string, error)
	// PutPart streams one part; the caller already validated its size.
	PutPart(ctx context.Context, key, uploadID string, part int, body io.Reader, size int64) (MultipartPart, error)
	// PresignPart returns a browser-reachable PUT URL for one part.
	PresignPart(ctx context.Context, key, uploadID string, part int, ttl time.Duration) (string, error)
	// ListParts returns every stored part, following pagination.
	ListParts(ctx context.Context, key, uploadID string) ([]MultipartPart, error)
	// CompleteMultipart concatenates the parts and returns the object size.
	CompleteMultipart(ctx context.Context, key, uploadID string, parts []MultipartPart) (int64, error)
	AbortMultipart(ctx context.Context, key, uploadID string) error
}

// SourceObject describes a raw uploaded file handed to a document parser.
type SourceObject struct {
	SchemaVersion string `json:"schema_version"`
	evidence.Envelope
	ObjectKey string `json:"object_key"`
	Filename  string `json:"filename"`
	MimeType  string `json:"mime_type"`
	SizeBytes int64  `json:"size_bytes"`
}

// TableRowBatch is one bounded slice of full sheet rows produced by docreader.
type TableRowBatch struct {
	Sheet       string
	Header      []string
	ColumnTypes []string
	RowStart    int64
	Rows        [][]string
	ParsedRows  int64
	SheetDone   bool
	Truncated   bool
	ContentHash string
}

// TableMaterializeTarget identifies the Parquet copy location.
type TableMaterializeTarget struct {
	TenantID        string
	KnowledgeBaseID string
	DocumentID      string
	VersionID       string
}

// TableMaterializeResult is the materializer's outcome for one sheet.
type TableMaterializeResult struct {
	Rows        int64      `json:"rows,omitempty"`
	Bytes       int64      `json:"bytes,omitempty"`
	Status      string     `json:"status,omitempty"`
	Error       string     `json:"error,omitempty"`
	URI         string     `json:"uri,omitempty"`
	ColumnTypes []string   `json:"column_types,omitempty"`
	ContentHash string     `json:"content_hash,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

// TableSheetError is a per-sheet materializer rejection (invalid identifier,
// row valve). The worker records it and keeps the rest of the document.
type TableSheetError struct {
	Status  int
	Message string
}

func (e *TableSheetError) Error() string { return e.Message }

// SheetMeta is the per-sheet catalog entry. It exists even when the sheet is
// only sampled or catalogued, so missing rows are visible instead of silently
// disappearing from coverage.
type SheetMeta struct {
	Name         string   `json:"name"`
	Header       []string `json:"header,omitempty"`
	DeclaredRows int64    `json:"declared_rows,omitempty"`
	TotalRows    int64    `json:"total_rows,omitempty"`
	ParsedRows   int64    `json:"parsed_rows,omitempty"`
	ColumnCount  int      `json:"column_count,omitempty"`
	HeaderRow    int      `json:"header_row,omitempty"`
	ParseStatus  string   `json:"parse_status,omitempty"`
	Truncated    bool     `json:"truncated,omitempty"`
	SampleRows   []string `json:"sample_rows,omitempty"`
	SourcePath   string   `json:"source_path,omitempty"`
	StatsSource  string   `json:"stats_source,omitempty"`
}

// StoredStorageMode preserves the parser tier even for a truncated sheet.
func (m SheetMeta) StoredStorageMode() string {
	if m.ParseStatus == ParseStatusMetadata {
		return StorageModeMetadata
	}
	if m.ParseStatus == ParseStatusSampled || m.ParseStatus == ParseStatusTruncated || m.ParseStatus == ParseStatusSkipped {
		return StorageModeSampled
	}
	return StorageModeFull
}

// TableMeta holds structured table provenance metadata on a DocumentBlock.
type TableMeta struct {
	Sheet       string   `json:"sheet,omitempty"`
	Header      []string `json:"header,omitempty"`
	RowStart    int      `json:"row_start,omitempty"`
	RowEnd      int      `json:"row_end,omitempty"`
	ColumnCount int      `json:"column_count,omitempty"`
}

// DocumentBlock is one parsed structural unit emitted by a document reader.
type DocumentBlock struct {
	BlockID     string     `json:"block_id"`
	Kind        string     `json:"kind"`
	Text        string     `json:"text"`
	HeadingPath string     `json:"heading_path"`
	PageNumber  int        `json:"page_number"`
	SourcePath  string     `json:"source_path"`
	StartOffset int        `json:"start_offset"`
	EndOffset   int        `json:"end_offset"`
	Table       *TableMeta `json:"table,omitempty"`
}

// ParseResult is the normalized output returned by a DocumentReader.
type ParseResult struct {
	SchemaVersion     string
	DocumentVersionID string
	ContentHash       string
	MimeType          string
	Title             string
	Language          string
	ParserVersion     string
	ErrorCode         string
	ErrorMessage      string
	Blocks            []DocumentBlock
	Sheets            []SheetMeta
	StorageMode       string
	Truncated         bool
	TotalRows         int64
	IndexedRows       int64
	TotalSheets       int
	IndexedSheets     int
	SkippedImages     int
	SkippedCharts     int
	SkippedNotes      int
	// SkippedOCRPages names pages the reader could not hand to the worker
	// (budget, renderer, unrequested OCR), with the reason per page.
	SkippedOCRPages []OCRPageSkip
}

// OCRPage is one rendered page or embedded media image. The worker calls
// the configured vision model; bytes never enter the block stream.
type OCRPage struct {
	KnowledgeBaseID string
	PageNumber      int
	MimeType        string
	Content         []byte
	Width           int
	Height          int
	Reason          string
	VisionMode      string
	SourcePath      string
	HeadingPath     string
}

// OCRPageSkip is one page the reader refused to render for OCR.
type OCRPageSkip struct {
	PageNumber int
	Reason     string
}

// DocumentReader parses a buffered source document into blocks and metadata.
type DocumentReader interface {
	Parse(ctx context.Context, source SourceObject, content []byte) (ParseResult, error)
}

// OCRStreamingDocumentReader streams parsed blocks, full sheet rows, and
// rendered OCR pages from a source stream. A nil onOCR keeps the reader from
// rendering any page. onRows and onOCR run inline; returning an error aborts
// parsing.
type OCRStreamingDocumentReader interface {
	ParseBlocksStreamOCR(ctx context.Context, source SourceObject, content io.Reader, sizeBytes, chunkBytes int64, onRows func(TableRowBatch) error, onOCR func(OCRPage) error) (ParseResult, error)
}

// OCRStreamingReader is a short alias preserved for platform adapter callers.
type OCRStreamingReader = OCRStreamingDocumentReader

// OfflineOCRResult holds one page's text recognized by a local CPU OCR engine.
type OfflineOCRResult struct {
	Text      string
	Engine    string
	ElapsedMS int
}

// OfflineOCRRecognizer runs a pluggable, non-network CPU OCR engine (typically
// inside the hardened docreader sandbox) as a pure-intranet OCR option or
// fallback when no external VLM is configured or reachable (B42).
type OfflineOCRRecognizer interface {
	RecognizePage(ctx context.Context, page OCRPage, engine, languages string) (OfflineOCRResult, error)
}

// PageRenderResult returns the rendered asset(s) and total page count for a
// single-page render request (human preview or single-page OCR retry).
type PageRenderResult struct {
	TotalPages int
	Pages      []OCRPage
}

// PageRenderError surfaces structured docreader failure codes (e.g.
// page_out_of_range, page_not_renderable) to the ingestion domain.
type PageRenderError struct {
	Code    string
	Message string
}

func (e PageRenderError) Error() string {
	if e.Message != "" && e.Message != e.Code {
		return e.Code + ": " + e.Message
	}
	return e.Code
}

// PageRenderer renders one 1-based page from a streamed source document.
// purpose is "preview" (human inspection) or "ocr" (vision retry payload).
type PageRenderer interface {
	RenderPage(ctx context.Context, source SourceObject, content io.Reader, sizeBytes, chunkBytes int64, targetPage int, purpose string) (PageRenderResult, error)
}

// TableMaterializer writes full table rows to the columnar copy (tablehouse).
// WriteBatch returns the sheet result once the batch closes a sheet.
type TableMaterializer interface {
	ClearVersion(ctx context.Context, target TableMaterializeTarget) error
	WriteBatch(ctx context.Context, target TableMaterializeTarget, batch TableRowBatch) (TableMaterializeResult, error)
}

// EmbeddingRecord is one chunk vector produced by the embed stage. The writer
// owns persistence so a vector-store adapter can replace PostgreSQL without
// changing the pipeline.
type EmbeddingRecord struct {
	ChunkID string
	Vector  []float32
}

// ChunkDocument is one searchable document as written by the chunk stage.
// Chunk rows themselves remain owned by the Evidence Store; this record is the
// hand-off to a keyword or hybrid index adapter.
type ChunkDocument struct {
	ID          string
	ParentID    string
	Ordinal     int
	Content     string
	ContentHash string
	HeadingPath string
	PageNumber  int
	SourcePath  string
	StartOffset int
	EndOffset   int
	Status      string
}

// EvidenceIndexWriter is the write side of the Evidence Index. The PostgreSQL
// adapter stores vectors on the chunk row and lets BM25 follow the row write;
// an external adapter can index the same records in a search engine.
type EvidenceIndexWriter interface {
	// IndexChunks mirrors chunk documents into the keyword/hybrid index. The
	// PostgreSQL adapter is a no-op because BM25 follows the chunk row.
	IndexChunks(ctx context.Context, versionID string, chunks []ChunkDocument) error
	// WriteEmbeddings persists chunk vectors. A non-empty versionID also marks
	// that DocumentVersion EMBEDDED; rebuild passes an empty versionID to update
	// vectors without changing the published status.
	WriteEmbeddings(ctx context.Context, versionID, model string, records []EmbeddingRecord) error
	// IndexVersion publishes a version whose chunks are embedded.
	IndexVersion(ctx context.Context, versionID string) error
	// DeleteVersion removes a version from the index. PostgreSQL is a no-op
	// because chunks live in the same table; external adapters must implement it.
	DeleteVersion(ctx context.Context, versionID string) error
}

// TableFilter describes one structured predicate over a materialized table sheet.
type TableFilter struct {
	Column string `json:"column"`
	Op     string `json:"op"`
	Value  string `json:"value"`
}

// TableRowView is one materialized table row keyed by column name.
type TableRowView struct {
	RowNumber int               `json:"rowNumber"`
	Cells     map[string]string `json:"cells"`
}

// ColumnarTableQuery is the server-built filter plan sent to tablehouse.
type ColumnarTableQuery struct {
	Filters []TableFilter `json:"filters,omitempty"`
	OrderBy string        `json:"orderBy,omitempty"`
	Desc    bool          `json:"desc,omitempty"`
	Limit   int           `json:"limit"`
}

// ColumnarTableResult is the backend's answer. TotalRows comes from the sheet
// manifest and is informational; the handler uses the asset metadata.
type ColumnarTableResult struct {
	Rows        []TableRowView
	MatchedRows int
	TotalRows   int
}

// TableSQLColumn describes one column returned by a read-only columnar SQL query.
type TableSQLColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// ColumnarSQLQuery carries a validated read-only SQL statement for tablehouse.
type ColumnarSQLQuery struct {
	SQL     string
	Params  []any
	Preview bool
	Limit   int
}

// ColumnarSQLResult holds tabular rows returned by a read-only columnar SQL query.
type ColumnarSQLResult struct {
	Columns      []TableSQLColumn
	Rows         [][]any
	RowCount     int
	ReturnedRows int
	Truncated    bool
	ElapsedMs    int64
}

// ColumnarTableReader executes filter plans and read-only SQL over the
// Parquet copy.
type ColumnarTableReader interface {
	QueryTable(ctx context.Context, target TableMaterializeTarget, sheet string, query ColumnarTableQuery) (ColumnarTableResult, error)
	RunTableSQL(ctx context.Context, target TableMaterializeTarget, sheet string, query ColumnarSQLQuery) (ColumnarSQLResult, error)
}
