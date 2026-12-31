package ingestion

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

const (
	AuditActionOCRPageRetried = "ocr_page_retried"
	AuditResourceDocument     = "document"
)

// OCRPageImage carries one rendered page image streamed back by DocReader.
type OCRPageImage struct {
	Content  []byte
	MimeType string
	Width    int
	Height   int
	Filename string
}

// OCRReviewPage combines B7a page coverage, cached vision text, and current
// indexed child chunks so reviewers can inspect and edit or retry page-by-page.
type OCRReviewPage struct {
	Page       int         `json:"page"`
	Source     string      `json:"source"`
	Reason     string      `json:"reason,omitempty"`
	Model      string      `json:"model,omitempty"`
	Renderable bool        `json:"renderable"`
	OCRText    string      `json:"ocrText"`
	OCRModel   string      `json:"ocrModel,omitempty"`
	Chunks     []ChunkView `json:"chunks"`
}

// DocumentOCRReview is the full page-by-page OCR review payload for a document.
type DocumentOCRReview struct {
	DocumentID        string          `json:"documentId"`
	DocumentVersionID string          `json:"documentVersionId"`
	Filename          string          `json:"filename"`
	MimeType          string          `json:"mimeType"`
	VersionStatus     string          `json:"versionStatus"`
	Renderable        bool            `json:"renderable"`
	TotalPages        int             `json:"totalPages"`
	ActiveVisionModel string          `json:"activeVisionModel,omitempty"`
	Pages             []OCRReviewPage `json:"pages"`
}

// OCRPageRetryResult summarizes a forced single-page OCR retry and the
// queued immutable Reparse triggered afterward.
type OCRPageRetryResult struct {
	DocumentID        string `json:"documentId"`
	DocumentVersionID string `json:"documentVersionId"`
	PipelineID        string `json:"pipelineId"`
	Page              int    `json:"page"`
	Model             string `json:"model"`
	OCRText           string `json:"ocrText"`
	VersionStatus     string `json:"versionStatus"`
}

// GetOCRReview returns per-page coverage, cached OCR transcripts, and current
// editable chunks for visual page-by-page inspection.
func (s *Service) GetOCRReview(ctx context.Context, principal authz.Principal, documentID string) (DocumentOCRReview, error) {
	document, version, err := s.authorizedCurrentVersion(ctx, principal, documentID)
	if err != nil {
		return DocumentOCRReview{}, err
	}

	format := ocrReviewFormat(document.Filename, document.MimeType)
	docRenderable := format != "" && version.Status != StatusCancelled && version.SourceObjectKey != ""

	var activeVisionModel string
	if retryer, ok := s.ocr.(OCRRetryTranscriber); ok {
		activeVisionModel = strings.TrimSpace(retryer.ResolveVisionModel(ctx, principal.TenantID))
	}

	coverage := parsePageCoverage(version.PageCoverage)
	var cachedRows []models.OcrCache
	if strings.TrimSpace(version.ContentHash) != "" {
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
			Where("content_hash = ? AND page > 0", version.ContentHash).
			Order("updated_at DESC").Find(&cachedRows).Error; err != nil {
			return DocumentOCRReview{}, fmt.Errorf("load ocr cache for review: %w", err)
		}
	}

	var chunkRows []models.Chunk
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("document_version_id = ? AND status = ?", version.ID, StatusEvidenceReady).
		Order("ordinal ASC, id ASC").Find(&chunkRows).Error; err != nil {
		return DocumentOCRReview{}, fmt.Errorf("load chunks for ocr review: %w", err)
	}

	byPage := map[int]*OCRReviewPage{}
	maxPage := 0
	ensurePage := func(page int) *OCRReviewPage {
		if page > maxPage {
			maxPage = page
		}
		item, ok := byPage[page]
		if !ok {
			item = &OCRReviewPage{Page: page, Chunks: []ChunkView{}}
			byPage[page] = item
		}
		return item
	}

	for _, entry := range coverage {
		if entry.Page <= 0 {
			continue
		}
		item := ensurePage(entry.Page)
		if shouldReplaceCoverageSource(item.Source, entry.Source) {
			item.Source = entry.Source
			item.Reason = entry.Reason
			item.Model = entry.Model
		}
	}

	cacheByPage := selectBestOCRCacheByPage(cachedRows, activeVisionModel)
	for page, cached := range cacheByPage {
		item := ensurePage(page)
		item.OCRText = cached.Text
		item.OCRModel = cached.Model
		if item.Source == "" {
			item.Source = CoverageSourceOCR
			item.Model = cached.Model
		}
	}

	ocrChunkFallback := map[int][]string{}
	for _, chunk := range chunkRows {
		if chunk.PageNumber <= 0 {
			continue
		}
		item := ensurePage(chunk.PageNumber)
		item.Chunks = append(item.Chunks, chunkView(chunk, document.ID))
		if strings.HasPrefix(chunk.SourcePath, "ocr:") && strings.TrimSpace(chunk.Content) != "" {
			ocrChunkFallback[chunk.PageNumber] = append(ocrChunkFallback[chunk.PageNumber], strings.TrimSpace(chunk.Content))
		}
	}
	for page, texts := range ocrChunkFallback {
		if item, ok := byPage[page]; ok && item.OCRText == "" && item.Source == CoverageSourceOCR {
			item.OCRText = strings.Join(texts, "\n\n")
		}
	}

	// Failed/unparsed PDFs and images still deserve page-level inspection and retry
	// even before page_coverage was persisted on the version row.
	if docRenderable && len(byPage) == 0 {
		switch format {
		case "image":
			item := ensurePage(1)
			item.Source = CoverageSourceMediaSkipped
			item.Reason = defaultSkipReasonForVersion(version)
		case "pdf":
			if total := s.probePDFTotalPages(ctx, document, version); total > 0 {
				skipReason := defaultSkipReasonForVersion(version)
				for p := 1; p <= total; p++ {
					item := ensurePage(p)
					item.Source = CoverageSourceMediaSkipped
					item.Reason = skipReason
				}
			}
		}
	}

	pages := make([]OCRReviewPage, 0, maxPage)
	for p := 1; p <= maxPage; p++ {
		item, exists := byPage[p]
		if !exists {
			item = &OCRReviewPage{Page: p, Source: CoverageSourceText, Chunks: []ChunkView{}}
		}
		if item.Source == "" {
			item.Source = CoverageSourceText
		}
		item.Renderable = pageRenderableForFormat(format, docRenderable, p, item.Source)
		pages = append(pages, *item)
	}

	return DocumentOCRReview{
		DocumentID:        document.ID,
		DocumentVersionID: version.ID,
		Filename:          document.Filename,
		MimeType:          document.MimeType,
		VersionStatus:     version.Status,
		Renderable:        docRenderable,
		TotalPages:        maxPage,
		ActiveVisionModel: activeVisionModel,
		Pages:             pages,
	}, nil
}

// RenderDocumentPage streams the original file to DocReader and returns a JPEG
// preview image of the requested 1-based page.
func (s *Service) RenderDocumentPage(ctx context.Context, principal authz.Principal, documentID string, pageNumber int) (OCRPageImage, error) {
	if pageNumber <= 0 {
		return OCRPageImage{}, apperror.Invalidf("page must be a positive integer")
	}
	if s.pageRenderer == nil {
		return OCRPageImage{}, fmt.Errorf("page renderer is not configured")
	}
	document, version, err := s.authorizedCurrentVersion(ctx, principal, documentID)
	if err != nil {
		return OCRPageImage{}, err
	}
	if version.Status == StatusCancelled || version.SourceObjectKey == "" {
		return OCRPageImage{}, apperror.ErrNotReady
	}
	if ocrReviewFormat(document.Filename, document.MimeType) == "" {
		return OCRPageImage{}, apperror.Invalidf("page_not_renderable: this file format does not support page previews")
	}

	rendered, err := s.renderVersionPage(ctx, document, version, pageNumber, "preview")
	if err != nil {
		return OCRPageImage{}, err
	}
	if len(rendered.Pages) == 0 {
		return OCRPageImage{}, apperror.Invalidf("page %d has no visual image to preview", pageNumber)
	}
	asset := rendered.Pages[0]
	return OCRPageImage{
		Content:  asset.Content,
		MimeType: asset.MimeType,
		Width:    asset.Width,
		Height:   asset.Height,
		Filename: fmt.Sprintf("%s-page-%d.jpg", document.Filename, pageNumber),
	}, nil
}

// RetryDocumentPageOCR forces a fresh vision transcription for one page,
// overwrites its ocr_cache entry, records an audit event, and queues a Reparse
// so all remaining cached pages stay instant while this page updates everywhere.
func (s *Service) RetryDocumentPageOCR(ctx context.Context, principal authz.Principal, documentID string, pageNumber int) (OCRPageRetryResult, error) {
	if err := requireSessionPrincipal(principal); err != nil {
		return OCRPageRetryResult{}, err
	}
	if pageNumber <= 0 {
		return OCRPageRetryResult{}, apperror.Invalidf("page must be a positive integer")
	}
	if s.pageRenderer == nil {
		return OCRPageRetryResult{}, fmt.Errorf("page renderer is not configured")
	}
	retryer, ok := s.ocr.(OCRRetryTranscriber)
	if !ok {
		return OCRPageRetryResult{}, apperror.Invalidf("vision_unavailable: vision OCR service is not configured")
	}

	document, err := s.loadActiveDocument(ctx, principal, documentID, "write")
	if err != nil {
		return OCRPageRetryResult{}, err
	}
	if err := s.ensureNotUnderLegalHold(ctx, document, principal.SubjectID, "retry_page_ocr", principal.RequestID, principal.IPAddress, principal.UserAgent, "api"); err != nil {
		return OCRPageRetryResult{}, err
	}
	if document.LatestVersionID == "" {
		return OCRPageRetryResult{}, apperror.ErrNotReady
	}
	var version models.DocumentVersion
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		First(&version, "id = ?", document.LatestVersionID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return OCRPageRetryResult{}, apperror.ErrNotReady
		}
		return OCRPageRetryResult{}, fmt.Errorf("load document version: %w", err)
	}
	if version.SourceObjectKey == "" || strings.TrimSpace(version.ContentHash) == "" {
		return OCRPageRetryResult{}, apperror.ErrNotReady
	}
	if err := ensureDocumentIdleForMutation(ctx, s.db, principal.TenantID, document.ID, document.KnowledgeBaseID, version.ID); err != nil {
		return OCRPageRetryResult{}, err
	}
	if ocrReviewFormat(document.Filename, document.MimeType) == "" {
		return OCRPageRetryResult{}, apperror.Invalidf("page_not_renderable: this file format does not support OCR review")
	}
	if activeModel := strings.TrimSpace(retryer.ResolveVisionModel(ctx, principal.TenantID)); activeModel == "" {
		hasKBChain := false
		if checkerKB, ok := s.ocr.(interface {
			EnabledForKB(context.Context, string, string) bool
		}); ok {
			hasKBChain = checkerKB.EnabledForKB(ctx, principal.TenantID, document.KnowledgeBaseID)
		}
		if !hasKBChain {
			return OCRPageRetryResult{}, apperror.Invalidf("vision_unavailable: no active vision model is configured")
		}
	}

	rendered, err := s.renderVersionPage(ctx, document, version, pageNumber, "ocr")
	if err != nil {
		return OCRPageRetryResult{}, err
	}
	if len(rendered.Pages) == 0 {
		return OCRPageRetryResult{}, apperror.Invalidf("page_has_no_ocr_target: page %d uses native text extraction; edit its chunks directly instead", pageNumber)
	}

	parts := make([]string, 0, len(rendered.Pages))
	var usedModel string
	for _, targetPage := range rendered.Pages {
		if targetPage.KnowledgeBaseID == "" {
			targetPage.KnowledgeBaseID = document.KnowledgeBaseID
		}
		transcript, retryErr := retryer.RetryPage(ctx, principal.TenantID, version.ContentHash, targetPage)
		if retryErr != nil {
			return OCRPageRetryResult{}, retryErr
		}
		if usedModel == "" && transcript.Model != "" {
			usedModel = transcript.Model
		}
		if strings.TrimSpace(transcript.Text) != "" {
			parts = append(parts, strings.TrimSpace(transcript.Text))
		}
	}
	combinedText := strings.Join(parts, "\n\n")

	upload, err := s.Reparse(ctx, principal, document.ID)
	if err != nil {
		return OCRPageRetryResult{}, err
	}

	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		return tx.Create(&models.AuditLog{
			TenantID:     principal.TenantID,
			ActorID:      principal.SubjectID,
			Action:       AuditActionOCRPageRetried,
			ResourceType: AuditResourceDocument,
			ResourceID:   document.ID,
			Allowed:      true,
			Reason:       fmt.Sprintf("page=%d model=%s", pageNumber, usedModel),
			RequestID:    principal.RequestID,
			IPAddress:    principal.IPAddress,
			UserAgent:    principal.UserAgent,
		}).Error
	}); err != nil {
		return OCRPageRetryResult{}, fmt.Errorf("record ocr retry audit: %w", err)
	}

	return OCRPageRetryResult{
		DocumentID:        document.ID,
		DocumentVersionID: upload.Version.ID,
		PipelineID:        upload.Pipeline.ID,
		Page:              pageNumber,
		Model:             usedModel,
		OCRText:           combinedText,
		VersionStatus:     upload.Version.Status,
	}, nil
}

func (s *Service) renderVersionPage(ctx context.Context, document models.Document, version models.DocumentVersion, pageNumber int, purpose string) (PageRenderResult, error) {
	size, err := s.objects.Stat(ctx, version.SourceObjectKey)
	if err != nil {
		return PageRenderResult{}, err
	}
	// Release any active request transaction before streaming bytes from S3
	// through DocReader so Postgres connections never stall on external RPCs.
	if err := tenantdb.CommitRequestTx(ctx); err != nil {
		return PageRenderResult{}, err
	}
	body, err := s.objects.Open(ctx, version.SourceObjectKey)
	if err != nil {
		return PageRenderResult{}, err
	}
	defer body.Close()

	src := SourceObject{
		SchemaVersion: SchemaSourceObject,
		Envelope: evidence.Envelope{
			TenantID:          version.TenantID,
			KnowledgeBaseID:   version.KnowledgeBaseID,
			DocumentID:        document.ID,
			DocumentVersionID: version.ID,
			ContentHash:       version.ContentHash,
		},
		ObjectKey: version.SourceObjectKey,
		Filename:  document.Filename,
		MimeType:  document.MimeType,
		SizeBytes: size,
	}
	res, err := s.pageRenderer.RenderPage(ctx, src, body, size, 0, pageNumber, purpose)
	if err != nil {
		return PageRenderResult{}, mapPageRenderError(err, pageNumber)
	}
	return res, nil
}

func (s *Service) probePDFTotalPages(ctx context.Context, document models.Document, version models.DocumentVersion) int {
	if s.pageRenderer == nil {
		return 0
	}
	res, err := s.renderVersionPage(ctx, document, version, 1, "preview")
	if err != nil {
		return 0
	}
	return res.TotalPages
}

func ensureDocumentIdleForMutation(ctx context.Context, db *gorm.DB, tenantID, documentID, knowledgeBaseID, _ string) error {
	var activeCount int64
	if err := tenantdb.MustScoped(db.WithContext(ctx), tenantID).Model(&models.PipelineRun{}).
		Where("document_id = ? AND status NOT IN ?", documentID, terminalPipelineStatuses).
		Count(&activeCount).Error; err != nil {
		return fmt.Errorf("check active pipeline: %w", err)
	}
	if activeCount > 0 {
		return fmt.Errorf("%w: document is currently processing", apperror.ErrConflict)
	}
	var migrating int64
	if err := tenantdb.MustScoped(db.WithContext(ctx), tenantID).Table("embedding_migrations").
		Where("knowledge_base_id = ? AND status IN ?", knowledgeBaseID,
			[]string{"pending", "building_index", "reembedding", "verifying", "ready", "cutover"}).
		Count(&migrating).Error; err != nil {
		return fmt.Errorf("check embedding migration: %w", err)
	}
	if migrating > 0 {
		return fmt.Errorf("%w: embedding migration is active for this knowledge base", apperror.ErrConflict)
	}
	return nil
}

func mapPageRenderError(err error, pageNumber int) error {
	var renderErr PageRenderError
	if !errors.As(err, &renderErr) {
		return err
	}
	switch renderErr.Code {
	case "page_out_of_range":
		return apperror.Invalidf("page %d is out of range", pageNumber)
	case "page_not_renderable":
		return apperror.Invalidf("page_not_renderable: page %d has no visual image", pageNumber)
	case "page_too_large":
		return apperror.Invalidf("page_too_large: page %d exceeds the image size limit", pageNumber)
	default:
		return apperror.Invalidf("%s", renderErr.Error())
	}
}

func coveragePriority(source string) int {
	switch source {
	case CoverageSourceMediaSkipped:
		return 4
	case CoverageSourceOCR:
		return 3
	case CoverageSourceChart:
		return 2
	case CoverageSourceText:
		return 1
	default:
		return 0
	}
}

func shouldReplaceCoverageSource(current, candidate string) bool {
	return coveragePriority(candidate) >= coveragePriority(current)
}

func selectBestOCRCacheByPage(rows []models.OcrCache, activeVisionModel string) map[int]models.OcrCache {
	best := make(map[int]models.OcrCache)
	scoreOf := func(row models.OcrCache) int {
		score := 0
		if activeVisionModel != "" && (row.Model == activeVisionModel || offlineEquivalent(row.Model, activeVisionModel)) {
			score += 2
		}
		if row.PromptVersion == OCRPromptVersion || row.PromptVersion == visionLayoutVersion || row.PromptVersion == visionDescVersion || row.PromptVersion == offlineOCRPromptVersion {
			score++
		}
		return score
	}
	for _, row := range rows {
		if row.Page <= 0 {
			continue
		}
		existing, ok := best[row.Page]
		if !ok || scoreOf(row) > scoreOf(existing) || (scoreOf(row) == scoreOf(existing) && row.UpdatedAt.After(existing.UpdatedAt)) {
			best[row.Page] = row
		}
	}
	return best
}

func ocrReviewFormat(filename, mimeType string) string {
	lowerName := strings.ToLower(strings.TrimSpace(filename))
	lowerMime := strings.ToLower(strings.TrimSpace(mimeType))
	switch {
	case strings.HasSuffix(lowerName, ".pdf") || lowerMime == "application/pdf":
		return "pdf"
	case strings.HasSuffix(lowerName, ".pptx") || lowerMime == "application/vnd.openxmlformats-officedocument.presentationml.presentation" ||
		strings.HasSuffix(lowerName, ".dps") || lowerMime == "application/ksdps":
		return "pptx"
	case strings.HasSuffix(lowerName, ".png") || strings.HasSuffix(lowerName, ".jpg") || strings.HasSuffix(lowerName, ".jpeg") || strings.HasSuffix(lowerName, ".webp") || strings.HasSuffix(lowerName, ".bmp") ||
		lowerMime == "image/png" || lowerMime == "image/jpeg" || lowerMime == "image/webp" || lowerMime == "image/bmp" || lowerMime == "image/x-ms-bmp":
		return "image"
	default:
		return ""
	}
}

func pageRenderableForFormat(format string, docRenderable bool, page int, source string) bool {
	if !docRenderable {
		return false
	}
	switch format {
	case "pdf":
		return true
	case "image":
		return page == 1
	case "pptx":
		return source == CoverageSourceOCR || source == CoverageSourceMediaSkipped
	default:
		return false
	}
}

func defaultSkipReasonForVersion(version models.DocumentVersion) string {
	switch strings.TrimSpace(version.ErrorCode) {
	case "ocr_unavailable", "vision_unavailable":
		return OCRSkipVisionUnavailable
	case "ocr_timeout":
		return OCRSkipTimeout
	case "":
		return OCRSkipNotRequested
	default:
		return version.ErrorCode
	}
}
