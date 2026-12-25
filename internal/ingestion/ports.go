package ingestion

import (
	"context"
	"io"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"gorm.io/gorm"
)

type ObjectStore interface {
	Put(ctx context.Context, key string, content []byte, contentType string) error
	Get(ctx context.Context, key string) ([]byte, error)
	// Stat reports an object's size without buffering it. Preview uses this to
	// fail before response headers are written and to set Content-Length.
	Stat(ctx context.Context, key string) (int64, error)
	// Open streams an object without buffering it. Callers that decode JSON
	// documents use this so a large object is not read whole into memory.
	Open(ctx context.Context, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
	// DeletePrefix removes every object under one prefix. Purge uses it for the
	// columnar copy; an empty prefix is rejected so a bug cannot wipe a bucket.
	DeletePrefix(ctx context.Context, prefix string) error
}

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

type DocumentReader interface {
	Parse(ctx context.Context, source SourceObject, content []byte) (ParseResult, error)
}

// StreamingDocumentReader receives the source as a stream instead of a whole
// byte slice. The unary DocumentReader stays for tests and compatibility.
type StreamingDocumentReader interface {
	ParseStream(ctx context.Context, source SourceObject, content io.Reader, sizeBytes, chunkBytes int64) (ParseResult, error)
}

// BlockStreamingDocumentReader returns blocks in bounded events instead of one
// large response, which removes the single-message cap for big tables.
type BlockStreamingDocumentReader interface {
	ParseBlocksStream(ctx context.Context, source SourceObject, content io.Reader, sizeBytes, chunkBytes int64) (ParseResult, error)
}

// RowStreamingDocumentReader is the B39 variant: the parser also emits full
// sheet rows so they can be copied to the columnar store without entering the
// normalized document. onRows runs inline; returning an error aborts parsing.
type RowStreamingDocumentReader interface {
	ParseBlocksStreamRows(ctx context.Context, source SourceObject, content io.Reader, sizeBytes, chunkBytes int64, onRows func(TableRowBatch) error) (ParseResult, error)
}

// OCRStreamingDocumentReader is the B7a variant: pages without a text layer are
// rendered and handed to onOCR while blocks and rows stream as before. A nil
// onOCR keeps the reader from rendering any page. onOCR runs inline; returning
// an error aborts parsing.
type OCRStreamingDocumentReader interface {
	ParseBlocksStreamOCR(ctx context.Context, source SourceObject, content io.Reader, sizeBytes, chunkBytes int64, onRows func(TableRowBatch) error, onOCR func(OCRPage) error) (ParseResult, error)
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

// Embedder is the shared model port. Callers validate Dimension against stored
// rows so a model or dimension change fails loudly instead of writing vectors
// that cannot be searched.
type Embedder = embedding.Embedder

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

// TxEmbeddingWriter is an optional extension of EvidenceIndexWriter for
// adapters backed by the primary SQL database so chunk revisions can update
// vectors inside the caller's locking transaction without cross-connection locks.
type TxEmbeddingWriter interface {
	WriteChunkEmbeddingsTx(tx *gorm.DB, model string, records []EmbeddingRecord) error
}

type TaskPublisher interface {
	Publish(ctx context.Context, task Task) error
	// RemoveArchived drops the queue's terminal record of a task after an
	// operator has resolved its dead letter, so archived depth only reflects
	// failures that still need attention.
	RemoveArchived(ctx context.Context, task Task) error
}
