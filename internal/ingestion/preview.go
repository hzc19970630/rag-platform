package ingestion

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

const (
	// SchemaDocumentPreview, SchemaChunkPage and SchemaDocumentPage are read-only
	// 展示 schemas. They only project NormalizedDocument/EvidencePackage data and
	// never write back.
	SchemaDocumentPreview = "DocumentPreviewV1"
	SchemaChunkPage       = "ChunkPageV1"
	SchemaDocumentPage    = "DocumentPageV1"

	defaultPageLimit = 50
	maxPageLimit     = 200

	// maxTagFilters bounds how many labels can narrow one list or search.
	maxTagFilters = 20
	// maxBatchDocuments caps one batch request across the workspace UI.
	maxBatchDocuments = 100
)

// DocumentPreview is DocumentPreviewV1: the parsed structure of the current
// version. It is only produced when the version is EVIDENCE_READY, so a partial
// parse is never shown as content.
type DocumentPreview struct {
	SchemaVersion   string         `json:"schemaVersion"`
	DocumentID      string         `json:"documentId"`
	VersionID       string         `json:"versionId"`
	KnowledgeBaseID string         `json:"knowledgeBaseId"`
	Filename        string         `json:"filename"`
	MimeType        string         `json:"mimeType"`
	Status          string         `json:"status"`
	Title           string         `json:"title"`
	Language        string         `json:"language"`
	ParserVersion   string         `json:"parserVersion"`
	Blocks          []PreviewBlock `json:"blocks"`
	Visibility      string         `json:"visibility"`
	Truncated       bool           `json:"truncated"`
	TotalRows       int64          `json:"totalRows"`
	IndexedRows     int64          `json:"indexedRows"`
	TotalSheets     int            `json:"totalSheets"`
	IndexedSheets   int            `json:"indexedSheets"`
}

// PreviewBlock is one structured text block with its source position.
type PreviewBlock struct {
	BlockID     string `json:"blockId"`
	Kind        string `json:"kind"`
	Text        string `json:"text"`
	HeadingPath string `json:"headingPath"`
	PageNumber  int    `json:"pageNumber"`
	SourcePath  string `json:"sourcePath"`
	StartOffset int    `json:"startOffset"`
	EndOffset   int    `json:"endOffset"`
}

// ChunkPage is ChunkPageV1: the retrievable child chunks of the current version
// with cursor pagination. Parent chunks are excluded because their text is the
// aggregation of their own children, so listing both would repeat the document
// text; a parent stays reachable through ChunkDetail by id.
type ChunkPage struct {
	SchemaVersion string      `json:"schemaVersion"`
	DocumentID    string      `json:"documentId"`
	VersionID     string      `json:"versionId"`
	Status        string      `json:"status"`
	Items         []ChunkView `json:"items"`
	NextCursor    int         `json:"nextCursor"`
	HasMore       bool        `json:"hasMore"`
}

// ChunkView is one chunk as shown in the document detail page and in citation
// expansion.
type ChunkView struct {
	ChunkID           string `json:"chunkId"`
	DocumentID        string `json:"documentId"`
	DocumentVersionID string `json:"documentVersionId"`
	KnowledgeBaseID   string `json:"knowledgeBaseId"`
	ParentID          string `json:"parentId,omitempty"`
	Ordinal           int    `json:"ordinal"`
	Content           string `json:"content"`
	ContentHash       string `json:"contentHash"`
	HeadingPath       string `json:"headingPath"`
	PageNumber        int    `json:"pageNumber"`
	SourcePath        string `json:"sourcePath"`
	StartOffset       int    `json:"startOffset"`
	EndOffset         int    `json:"endOffset"`
	Status            string `json:"status"`
	CurrentRevision   int    `json:"currentRevision"`
	ChunkRevision     int    `json:"chunkRevision"`
	Editable          bool   `json:"editable"`
}

// DocumentVersionSummary is the version projection DocumentPageV1 exposes. Unlike
// the document status view it deliberately omits the object storage keys: a list
// response must not hand out source or normalized object addresses.
type DocumentVersionSummary struct {
	ID           string `json:"id"`
	Version      int    `json:"version"`
	SizeBytes    int64  `json:"sizeBytes"`
	Status       string `json:"status"`
	ErrorCode    string `json:"errorCode"`
	ErrorMessage string `json:"errorMessage"`
}

// DocumentSummary is one row of DocumentPageV1. It carries the current version
// because the list has to show the pipeline state from the version: on failure
// the aggregate documents.status stays at STORED.
type DocumentSummary struct {
	Document     models.Document        `json:"document"`
	Version      DocumentVersionSummary `json:"version"`
	ContentReady bool                   `json:"contentReady"`
	Previewable  bool                   `json:"previewable"`
	Tags         []TagRef               `json:"tags"`
}

// TagRef is the label shown on a document. Tags only narrow lists and
// retrieval; they never grant access.
type TagRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// DocumentFilter narrows a document page. FolderID is empty for the whole
// knowledge base, "root" for documents outside any folder, or a folder id whose
// subtree is included. TagIDs use AND semantics.
type DocumentFilter struct {
	FolderID string
	TagIDs   []string
}

// DocumentPage is DocumentPageV1: the documents of one knowledge base, newest
// first, with cursor pagination.
type DocumentPage struct {
	SchemaVersion   string            `json:"schemaVersion"`
	KnowledgeBaseID string            `json:"knowledgeBaseId"`
	Items           []DocumentSummary `json:"items"`
	NextCursor      string            `json:"nextCursor"`
	HasMore         bool              `json:"hasMore"`
}

// SourceDocument is the controlled original-file stream. The object key is
// never returned to the client; the API proxies the bytes. The caller owns Body
// and must close it.
type SourceDocument struct {
	Filename string
	MimeType string
	Size     int64
	Body     io.ReadCloser
}

// DocumentStatusView describes a document whose content is not yet available, so
// the UI can show progress instead of an empty page.
type DocumentStatusView struct {
	Document     models.Document        `json:"document"`
	Version      models.DocumentVersion `json:"version"`
	Pipeline     models.PipelineRun     `json:"pipeline"`
	Stages       []models.StageRun      `json:"stages"`
	ContentReady bool                   `json:"contentReady"`
	Previewable  bool                   `json:"previewable"`
	Tags         []TagRef               `json:"tags,omitempty"`
}

// Preview returns DocumentPreviewV1 for the current version.
func (s *Service) Preview(ctx context.Context, principal authz.Principal, documentID string) (DocumentPreview, error) {
	document, version, err := s.authorizedCurrentVersion(ctx, principal, documentID)
	if err != nil {
		return DocumentPreview{}, err
	}
	if version.Status != StatusEvidenceReady {
		return DocumentPreview{}, apperror.ErrNotReady
	}
	if version.NormalizedKey == "" {
		return DocumentPreview{}, apperror.ErrNotReady
	}
	normalized, err := readNormalizedDocument(ctx, s.objects, version.NormalizedKey)
	if err != nil {
		return DocumentPreview{}, err
	}
	blocks := make([]PreviewBlock, 0, len(normalized.Blocks))
	for _, block := range normalized.Blocks {
		blocks = append(blocks, PreviewBlock{
			BlockID: block.BlockID, Kind: block.Kind, Text: block.Text, HeadingPath: block.HeadingPath,
			PageNumber: block.PageNumber, SourcePath: block.SourcePath, StartOffset: block.StartOffset, EndOffset: block.EndOffset,
		})
	}
	return DocumentPreview{
		SchemaVersion: SchemaDocumentPreview, DocumentID: document.ID, VersionID: version.ID,
		KnowledgeBaseID: document.KnowledgeBaseID, Filename: document.Filename, MimeType: document.MimeType,
		Status: version.Status, Title: normalized.Title, Language: normalized.Language,
		ParserVersion: normalized.ParserVersion, Blocks: blocks, Visibility: "authorized",
		Truncated: normalized.Truncated, TotalRows: normalized.TotalRows, IndexedRows: normalized.IndexedRows,
		TotalSheets: normalized.TotalSheets, IndexedSheets: normalized.IndexedSheets,
	}, nil
}

// Chunks returns ChunkPageV1 for the current version.
func (s *Service) Chunks(ctx context.Context, principal authz.Principal, documentID string, cursor, limit int) (ChunkPage, error) {
	document, version, err := s.authorizedCurrentVersion(ctx, principal, documentID)
	if err != nil {
		return ChunkPage{}, err
	}
	if version.Status != StatusEvidenceReady {
		return ChunkPage{}, apperror.ErrNotReady
	}
	limit = clampPageLimit(limit)
	var rows []models.Chunk
	// Child chunks are the retrievable units and carry a globally unique ordinal,
	// so cursor pagination over them neither repeats nor skips. Parent chunks sit
	// in a separate ordinal space and their text is the aggregation of their
	// children, so including them would both duplicate the document text and
	// break the cursor.
	query := s.db.WithContext(ctx).Where("document_version_id = ? AND tenant_id = ? AND knowledge_base_id = ? AND parent_id IS NOT NULL AND status = ?",
		version.ID, principal.TenantID, document.KnowledgeBaseID, StatusEvidenceReady)
	if cursor > 0 {
		query = query.Where("ordinal >= ?", cursor)
	}
	if err := query.Order("ordinal, id").Limit(limit + 1).Find(&rows).Error; err != nil {
		return ChunkPage{}, fmt.Errorf("list chunks: %w", err)
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	items := make([]ChunkView, 0, len(rows))
	// Cursor is the ordinal to resume at; zero is also the first child's
	// ordinal, so the next page must start one past the last returned row.
	nextCursor := cursor
	for _, row := range rows {
		items = append(items, chunkView(row, document.ID))
		nextCursor = row.Ordinal + 1
	}
	return ChunkPage{SchemaVersion: SchemaChunkPage, DocumentID: document.ID, VersionID: version.ID, Status: version.Status, Items: items, NextCursor: nextCursor, HasMore: hasMore}, nil
}

// ListDocuments returns DocumentPageV1 for one knowledge base. Soft-deleted
// documents are excluded: Delete only flips documents.status to CANCELLED and
// leaves the row (and its versions) in place.
func (s *Service) ListDocuments(ctx context.Context, principal authz.Principal, knowledgeBaseID string, filter DocumentFilter, cursor string, limit int) (DocumentPage, error) {
	scope, _, err := s.authorizedKnowledgeBaseScope(ctx, principal, knowledgeBaseID, "read")
	if err != nil {
		return DocumentPage{}, err
	}
	if len(filter.TagIDs) > maxTagFilters || len(filter.TagIDs) > 0 {
		if err := s.validateTagIDs(ctx, principal.TenantID, knowledgeBaseID, filter.TagIDs); err != nil {
			return DocumentPage{}, err
		}
	}
	limit = clampPageLimit(limit)
	query := s.db.WithContext(ctx).Where("tenant_id = ? AND knowledge_base_id = ? AND status <> ? AND deleted_at IS NULL",
		principal.TenantID, knowledgeBaseID, StatusCancelled)
	switch {
	case filter.FolderID == "root":
		if _, err := s.authorizedFolder(ctx, principal, knowledgeBaseID, "", "read"); err != nil {
			return DocumentPage{}, err
		}
		query = query.Where("folder_id IS NULL")
	case filter.FolderID != "":
		folder, err := s.loadFolder(ctx, principal.TenantID, knowledgeBaseID, filter.FolderID)
		if err != nil {
			return DocumentPage{}, err
		}
		if !scope.SourceACLOnlyKBs[knowledgeBaseID] {
			if _, err := s.authorizedFolder(ctx, principal, knowledgeBaseID, folder.ID, "read"); err != nil {
				return DocumentPage{}, err
			}
		}
		query = query.Where("folder_id IN (SELECT id FROM folders WHERE tenant_id = ? AND knowledge_base_id = ? AND path LIKE ?)",
			principal.TenantID, knowledgeBaseID, folder.Path+"%")
		if accessSQL, accessArgs, denyAll := scope.SingleKBDocumentAccessSQL("documents", knowledgeBaseID); denyAll {
			return DocumentPage{SchemaVersion: SchemaDocumentPage, KnowledgeBaseID: knowledgeBaseID, Items: []DocumentSummary{}}, nil
		} else if accessSQL != "" {
			query = query.Where(accessSQL, accessArgs...)
		}
	default:
		if accessSQL, accessArgs, denyAll := scope.SingleKBDocumentAccessSQL("documents", knowledgeBaseID); denyAll {
			return DocumentPage{SchemaVersion: SchemaDocumentPage, KnowledgeBaseID: knowledgeBaseID, Items: []DocumentSummary{}}, nil
		} else if accessSQL != "" {
			query = query.Where(accessSQL, accessArgs...)
		}
	}
	for _, tagID := range filter.TagIDs {
		query = query.Where("EXISTS (SELECT 1 FROM document_tags dt WHERE dt.document_id = documents.id AND dt.tenant_id = ? AND dt.tag_id = ?)",
			principal.TenantID, tagID)
	}
	if cursor != "" {
		before, err := decodeDocumentCursor(cursor)
		if err != nil {
			return DocumentPage{}, err
		}
		// Keyset comparison over the pair, written out instead of as a row
		// constructor so PostgreSQL can infer the placeholder types.
		query = query.Where("created_at < ? OR (created_at = ? AND id < ?)", before.CreatedAt, before.CreatedAt, before.ID)
	}
	var rows []models.Document
	if err := query.Order("created_at DESC, id DESC").Limit(limit + 1).Find(&rows).Error; err != nil {
		return DocumentPage{}, fmt.Errorf("list documents: %w", err)
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	versions, err := s.latestVersions(ctx, rows)
	if err != nil {
		return DocumentPage{}, err
	}
	tags, err := s.documentTags(ctx, principal.TenantID, knowledgeBaseID, rows)
	if err != nil {
		return DocumentPage{}, err
	}
	page := DocumentPage{
		SchemaVersion: SchemaDocumentPage, KnowledgeBaseID: knowledgeBaseID,
		Items: make([]DocumentSummary, 0, len(rows)), HasMore: hasMore,
	}
	for _, row := range rows {
		version := versions[row.LatestVersionID]
		page.Items = append(page.Items, DocumentSummary{
			Document: row,
			Version: DocumentVersionSummary{
				ID: version.ID, Version: version.Version, SizeBytes: version.SizeBytes,
				Status: version.Status, ErrorCode: version.ErrorCode, ErrorMessage: version.ErrorMessage,
			},
			ContentReady: version.Status == StatusEvidenceReady,
			Previewable:  version.Status != StatusCancelled && version.SourceObjectKey != "",
			Tags:         tags[row.ID],
		})
	}
	if hasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		page.NextCursor = encodeDocumentCursor(last.CreatedAt, last.ID)
	}
	return page, nil
}

// latestVersions loads the current versions of one page of documents in a single
// query instead of one query per row.
func (s *Service) latestVersions(ctx context.Context, documents []models.Document) (map[string]models.DocumentVersion, error) {
	ids := make([]string, 0, len(documents))
	for _, document := range documents {
		if document.LatestVersionID != "" {
			ids = append(ids, document.LatestVersionID)
		}
	}
	versions := make(map[string]models.DocumentVersion, len(ids))
	if len(ids) == 0 {
		return versions, nil
	}
	var rows []models.DocumentVersion
	if err := s.db.WithContext(ctx).Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("load document versions: %w", err)
	}
	for _, row := range rows {
		versions[row.ID] = row
	}
	return versions, nil
}

// documentTags loads every tag for one page of documents in a single query.
func (s *Service) documentTags(ctx context.Context, tenantID, knowledgeBaseID string, documents []models.Document) (map[string][]TagRef, error) {
	ids := make([]string, 0, len(documents))
	for _, document := range documents {
		ids = append(ids, document.ID)
	}
	tags := make(map[string][]TagRef, len(ids))
	if len(ids) == 0 {
		return tags, nil
	}
	type row struct {
		DocumentID string
		ID         string
		Name       string
	}
	var rows []row
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return tx.Table("document_tags").
			Select("document_tags.document_id AS document_id, tags.id AS id, tags.name AS name").
			Joins("JOIN tags ON tags.id = document_tags.tag_id AND tags.tenant_id = document_tags.tenant_id").
			Where("document_tags.tenant_id = ? AND document_tags.knowledge_base_id = ? AND document_tags.document_id IN ?", tenantID, knowledgeBaseID, ids).
			Order("tags.name").
			Find(&rows).Error
	})
	if err != nil {
		return nil, fmt.Errorf("load document tags: %w", err)
	}
	for _, item := range rows {
		tags[item.DocumentID] = append(tags[item.DocumentID], TagRef{ID: item.ID, Name: item.Name})
	}
	return tags, nil
}

// clampPageLimit applies the paging bounds shared by ChunkPageV1 and
// DocumentPageV1: out-of-range values fall back to the default page size.
func clampPageLimit(limit int) int {
	if limit <= 0 || limit > maxPageLimit {
		return defaultPageLimit
	}
	return limit
}

// documentCursor is the keyset position of DocumentPageV1.
type documentCursor struct {
	CreatedAt time.Time
	ID        string
}

func encodeDocumentCursor(createdAt time.Time, id string) string {
	return fmt.Sprintf("%d-%s", createdAt.UTC().UnixNano(), id)
}

func decodeDocumentCursor(raw string) (documentCursor, error) {
	separator := strings.IndexByte(raw, '-')
	if separator <= 0 || separator == len(raw)-1 {
		return documentCursor{}, apperror.Invalidf("cursor must be a valid document pagination cursor")
	}
	nanos, err := strconv.ParseInt(raw[:separator], 10, 64)
	if err != nil {
		return documentCursor{}, apperror.Invalidf("cursor must be a valid document pagination cursor")
	}
	return documentCursor{CreatedAt: time.Unix(0, nanos).UTC(), ID: raw[separator+1:]}, nil
}

// ChunkDetail resolves a single chunk by id. The chunk id alone is never
// enough: the owning document, version and knowledge base are reloaded and the
// knowledge base read permission is re-checked.
func (s *Service) ChunkDetail(ctx context.Context, principal authz.Principal, chunkID string) (ChunkView, error) {
	return s.ChunkDetailRevision(ctx, principal, chunkID, 0)
}

// SourceDocument streams the original file through the API. The caller must be
// able to read the knowledge base; the object storage key stays server side.
func (s *Service) SourceDocument(ctx context.Context, principal authz.Principal, documentID string) (SourceDocument, error) {
	document, version, err := s.authorizedCurrentVersion(ctx, principal, documentID)
	if err != nil {
		return SourceDocument{}, err
	}
	if version.SourceObjectKey == "" {
		return SourceDocument{}, apperror.ErrNotFound
	}
	size, err := s.objects.Stat(ctx, version.SourceObjectKey)
	if err != nil {
		return SourceDocument{}, err
	}
	body, err := s.objects.Open(ctx, version.SourceObjectKey)
	if err != nil {
		return SourceDocument{}, err
	}
	return SourceDocument{Filename: document.Filename, MimeType: document.MimeType, Size: size, Body: body}, nil
}

// Status returns the processing status plus the flags the detail page needs to
// decide between "show progress", "show content" and "show failure".
func (s *Service) Status(ctx context.Context, principal authz.Principal, documentID string) (DocumentStatusView, error) {
	document, version, err := s.authorizedCurrentVersion(ctx, principal, documentID)
	if err != nil {
		return DocumentStatusView{}, err
	}
	var pipeline models.PipelineRun
	if err := s.db.WithContext(ctx).Where("document_version_id = ?", version.ID).Order("created_at DESC").First(&pipeline).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return DocumentStatusView{}, fmt.Errorf("load pipeline: %w", err)
		}
	}
	var stages []models.StageRun
	if pipeline.ID != "" {
		if err := s.db.WithContext(ctx).Where("pipeline_run_id = ?", pipeline.ID).Order("id").Find(&stages).Error; err != nil {
			return DocumentStatusView{}, fmt.Errorf("load stages: %w", err)
		}
	}
	var docTags []TagRef
	if s.db.Migrator().HasTable(&models.Tag{}) && s.db.Migrator().HasTable(&models.DocumentTag{}) {
		tagMap, err := s.documentTags(ctx, principal.TenantID, document.KnowledgeBaseID, []models.Document{document})
		if err != nil {
			return DocumentStatusView{}, err
		}
		docTags = tagMap[document.ID]
	}
	return DocumentStatusView{
		Document: document, Version: version, Pipeline: pipeline, Stages: stages,
		ContentReady: version.Status == StatusEvidenceReady,
		Previewable:  version.Status != StatusCancelled && version.SourceObjectKey != "",
		Tags:         docTags,
	}, nil
}

// authorizedCurrentVersion resolves a document id to its current version and
// authorizes the knowledge base read. Client-supplied version ids are never
// trusted: M3 only serves the latest version.
func (s *Service) authorizedCurrentVersion(ctx context.Context, principal authz.Principal, documentID string) (models.Document, models.DocumentVersion, error) {
	if strings.TrimSpace(documentID) == "" {
		return models.Document{}, models.DocumentVersion{}, apperror.ErrNotFound
	}
	var document models.Document
	if err := s.db.WithContext(ctx).Where("tenant_id = ? AND id = ? AND deleted_at IS NULL", principal.TenantID, documentID).First(&document).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.Document{}, models.DocumentVersion{}, apperror.ErrNotFound
		}
		return models.Document{}, models.DocumentVersion{}, fmt.Errorf("load document: %w", err)
	}
	if _, err := s.authorizedDocument(ctx, principal, document, "read"); err != nil {
		return models.Document{}, models.DocumentVersion{}, err
	}
	if document.LatestVersionID == "" {
		return document, models.DocumentVersion{}, apperror.ErrNotReady
	}
	var version models.DocumentVersion
	if err := s.db.WithContext(ctx).First(&version, "id = ?", document.LatestVersionID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.Document{}, models.DocumentVersion{}, apperror.ErrNotReady
		}
		return models.Document{}, models.DocumentVersion{}, fmt.Errorf("load document version: %w", err)
	}
	return document, version, nil
}

func chunkView(chunk models.Chunk, documentID string) ChunkView {
	rev := effectiveChunkRevision(chunk.CurrentRevision)
	return ChunkView{
		ChunkID: chunk.ID, DocumentID: documentID, DocumentVersionID: chunk.DocumentVersionID,
		KnowledgeBaseID: chunk.KnowledgeBaseID, ParentID: chunk.ParentID, Ordinal: chunk.Ordinal,
		Content: chunk.Content, ContentHash: chunk.ContentHash, HeadingPath: chunk.HeadingPath,
		PageNumber: chunk.PageNumber, SourcePath: chunk.SourcePath, StartOffset: chunk.StartOffset,
		EndOffset: chunk.EndOffset, Status: chunk.Status,
		CurrentRevision: rev, ChunkRevision: rev, Editable: chunkEditable(chunk),
	}
}
