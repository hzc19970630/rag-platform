package ingestion

import (
	"github.com/hzc19970630/rag-platform/contracts/tasks"
	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/status"
)

const (
	SchemaSourceObject       = ports.SchemaSourceObject
	SchemaNormalizedDocument = "NormalizedDocumentV1"
	SchemaEvidencePackage    = evidence.Schema
	SchemaTask               = tasks.SchemaIngestion

	TypeTask = tasks.TypeIngestion

	PipelineTypeEvidence = "evidence"

	StageParse     = "parse"
	StageNormalize = "normalize"
	StageChunk     = "chunk"
	StageEmbed     = "embed"
	StageIndex     = "index"

	StatusReceived      = status.Received
	StatusStored        = status.Stored
	StatusParsing       = status.Parsing
	StatusParsed        = status.Parsed
	StatusNormalizing   = status.Normalizing
	StatusNormalized    = status.Normalized
	StatusChunking      = status.Chunking
	StatusChunked       = status.Chunked
	StatusEmbedding     = status.Embedding
	StatusEmbedded      = ports.StatusEmbedded
	StatusIndexing      = status.Indexing
	StatusEvidenceReady = status.EvidenceReady
	StatusFailed        = status.Failed
	StatusCancelled     = ports.StatusCancelled
	StatusStale         = status.Stale
	StatusParent        = status.Parent

	StagePending    = status.Pending
	StageProcessing = status.Processing
	StageSucceeded  = status.Succeeded
	StageFailed     = status.Failed
	StageCancelled  = status.Cancelled
)

type Envelope = evidence.Envelope

type Task = tasks.Ingestion

type SourceObject = ports.SourceObject

type NormalizedDocument struct {
	SchemaVersion string `json:"schema_version"`
	Envelope
	Title         string          `json:"title"`
	Language      string          `json:"language"`
	ParserVersion string          `json:"parser_version"`
	Blocks        []DocumentBlock `json:"blocks"`
	Sheets        []SheetMeta     `json:"sheets,omitempty"`
	StorageMode   string          `json:"storage_mode,omitempty"`
	Truncated     bool            `json:"truncated,omitempty"`
	TotalRows     int64           `json:"total_rows,omitempty"`
	IndexedRows   int64           `json:"indexed_rows,omitempty"`
	TotalSheets   int             `json:"total_sheets,omitempty"`
	IndexedSheets int             `json:"indexed_sheets,omitempty"`
	SkippedImages int             `json:"skipped_images,omitempty"`
	SkippedCharts int             `json:"skipped_charts,omitempty"`
	SkippedNotes  int             `json:"skipped_notes,omitempty"`
	// Materialize records the Parquet copy written during parsing, keyed by
	// sheet name. The chunk stage applies it to table assets; it never enters
	// the block stream.
	Materialize map[string]TableMaterializeResult `json:"materialize,omitempty"`
}

// TableRowBatch is one bounded slice of full sheet rows produced by docreader.
type TableRowBatch = ports.TableRowBatch

// TableMaterializeTarget identifies the Parquet copy location.
type TableMaterializeTarget = ports.TableMaterializeTarget

// TableMaterializeResult is the materializer's outcome for one sheet.
type TableMaterializeResult = ports.TableMaterializeResult

const (
	MaterializeStatusReady   = ports.MaterializeStatusReady
	MaterializeStatusPartial = ports.MaterializeStatusPartial
	MaterializeStatusFailed  = ports.MaterializeStatusFailed
)

// TableSheetError is a per-sheet materializer rejection (invalid identifier,
// row valve). The worker records it and keeps the rest of the document.
type TableSheetError = ports.TableSheetError

// SheetMeta is the per-sheet catalog entry. It exists even when the sheet is
// only sampled or catalogued, so missing rows are visible instead of silently
// disappearing from coverage.
type SheetMeta = ports.SheetMeta

type TableMeta = ports.TableMeta

type DocumentBlock = ports.DocumentBlock

type Chunk = evidence.Chunk

type EvidencePackage = evidence.Package

type ParseResult = ports.ParseResult

// OCRPage is one rendered page or embedded media image. The worker calls
// the configured vision model; bytes never enter the block stream.
type OCRPage = ports.OCRPage

// OCRPageSkip is one page the reader refused to render for OCR.
type OCRPageSkip = ports.OCRPageSkip
