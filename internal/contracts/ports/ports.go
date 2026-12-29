// Package ports is the dependency-inversion exit for platform adapters.
//
// The domain packages still own the interfaces, but adapters must not import
// the whole ingestion/retrieval package just to name a port type. This package
// re-exports exactly the symbols adapters need; the dependency gate allows it
// and rejects direct adapter -> domain imports.
package ports

import (
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
)

type (
	RecallRequest    = retrieval.RecallRequest
	Hit              = retrieval.Hit
	Candidate        = retrieval.Candidate
	ExpansionOptions = retrieval.ExpansionOptions
	KeywordSearcher  = retrieval.KeywordSearcher
	VectorSearcher   = retrieval.VectorSearcher
	ChunkExpander    = retrieval.ChunkExpander
	Reranker         = retrieval.Reranker
	ModelReranker    = retrieval.ModelReranker

	DocumentReader       = ingestion.DocumentReader
	SourceObject         = ingestion.SourceObject
	ParseResult          = ingestion.ParseResult
	DocumentBlock        = ingestion.DocumentBlock
	TableMeta            = ingestion.TableMeta
	SheetMeta            = ingestion.SheetMeta
	OCRPage              = ingestion.OCRPage
	OCRPageSkip          = ingestion.OCRPageSkip
	OCRStreamingReader   = ingestion.OCRStreamingDocumentReader
	OfflineOCRResult     = ingestion.OfflineOCRResult
	OfflineOCRRecognizer = ingestion.OfflineOCRRecognizer
	PageRenderResult     = ingestion.PageRenderResult
	PageRenderError      = ingestion.PageRenderError
	PageRenderer         = ingestion.PageRenderer
	EvidenceIndexWriter  = ingestion.EvidenceIndexWriter
	EmbeddingRecord      = ingestion.EmbeddingRecord
	ChunkDocument        = ingestion.ChunkDocument
	MultipartPart        = ingestion.MultipartPart
	MultipartStore       = ingestion.MultipartStore

	TableMaterializer      = ingestion.TableMaterializer
	TableRowBatch          = ingestion.TableRowBatch
	TableMaterializeTarget = ingestion.TableMaterializeTarget
	TableMaterializeResult = ingestion.TableMaterializeResult
	TableSheetError        = ingestion.TableSheetError
	TableFilter            = ingestion.TableFilter
	TableRowView           = ingestion.TableRowView

	ColumnarTableQuery  = ingestion.ColumnarTableQuery
	ColumnarTableResult = ingestion.ColumnarTableResult
	ColumnarTableReader = ingestion.ColumnarTableReader

	TableSQLColumn    = ingestion.TableSQLColumn
	ColumnarSQLQuery  = ingestion.ColumnarSQLQuery
	ColumnarSQLResult = ingestion.ColumnarSQLResult
)

const (
	ChannelVector   = retrieval.ChannelVector
	ChannelKeyword  = retrieval.ChannelKeyword
	ChannelParent   = retrieval.ChannelParent
	ChannelNeighbor = retrieval.ChannelNeighbor
	ChannelReranked = retrieval.ChannelReranked

	SchemaSourceObject = ingestion.SchemaSourceObject
	StatusEmbedded     = ingestion.StatusEmbedded
	StatusCancelled    = ingestion.StatusCancelled

	MaterializeStatusReady   = ingestion.MaterializeStatusReady
	MaterializeStatusPartial = ingestion.MaterializeStatusPartial
	MaterializeStatusFailed  = ingestion.MaterializeStatusFailed
)

func SortCandidates(candidates []Candidate) {
	retrieval.SortCandidates(candidates)
}

var (
	FolderSQLFilter      = retrieval.FolderSQLFilter
	HasRestrictedFolders = retrieval.HasRestrictedFolders
)
