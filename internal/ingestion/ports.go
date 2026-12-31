package ingestion

import (
	"context"
	"io"

	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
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

// ReaderObjectStore is an optional extension of ObjectStore that accepts a
// streaming io.Reader so large single-shot uploads do not need to buffer the
// entire file in memory.
type ReaderObjectStore interface {
	PutReader(ctx context.Context, key string, body io.Reader, sizeBytes int64, contentType string) error
}

// MultipartPart is one uploaded part of an incomplete object.
type MultipartPart = ports.MultipartPart

// MultipartStore is the resumable-upload port. Both transports share it:
// direct uploads presign a URL, proxy uploads stream the part through the API.
type MultipartStore = ports.MultipartStore

type DocumentReader = ports.DocumentReader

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
type OCRStreamingDocumentReader = ports.OCRStreamingDocumentReader

// PageRenderResult returns the rendered asset(s) and total page count for a
// single-page render request (human preview or single-page OCR retry).
type PageRenderResult = ports.PageRenderResult

// PageRenderError surfaces structured docreader failure codes (e.g.
// page_out_of_range, page_not_renderable) to the ingestion domain.
type PageRenderError = ports.PageRenderError

// PageRenderer renders one 1-based page from a streamed source document.
// purpose is "preview" (human inspection) or "ocr" (vision retry payload).
type PageRenderer = ports.PageRenderer

// TableMaterializer writes full table rows to the columnar copy (tablehouse).
// WriteBatch returns the sheet result once the batch closes a sheet.
type TableMaterializer = ports.TableMaterializer

// Embedder is the shared model port. Callers validate Dimension against stored
// rows so a model or dimension change fails loudly instead of writing vectors
// that cannot be searched.
type Embedder = embedding.Embedder

// EmbeddingRecord is one chunk vector produced by the embed stage. The writer
// owns persistence so a vector-store adapter can replace PostgreSQL without
// changing the pipeline.
type EmbeddingRecord = ports.EmbeddingRecord

// ChunkDocument is one searchable document as written by the chunk stage.
// Chunk rows themselves remain owned by the Evidence Store; this record is the
// hand-off to a keyword or hybrid index adapter.
type ChunkDocument = ports.ChunkDocument

// EvidenceIndexWriter is the write side of the Evidence Index. The PostgreSQL
// adapter stores vectors on the chunk row and lets BM25 follow the row write;
// an external adapter can index the same records in a search engine.
type EvidenceIndexWriter = ports.EvidenceIndexWriter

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
