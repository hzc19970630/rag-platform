package ingestion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

func TestSplitEscapedPipeCellsPreservesEmptyAndUnescapes(t *testing.T) {
	got := splitEscapedPipeCells(`如何重置密码？ | 在安全中心重置 |  | 密码\|口令 | 账户`)
	want := []string{"如何重置密码？", "在安全中心重置", "", "密码|口令", "账户"}
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("cell[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestExtractFAQFromTableBlocksMixedWithReferenceTable(t *testing.T) {
	blocks := []DocumentBlock{
		{
			BlockID:    "tbl-faq",
			Kind:       "table",
			SourcePath: "sheet:FAQ!A2:E4",
			Table: &TableMeta{
				Sheet:       "FAQ",
				Header:      []string{"\ufeff问题", "答案", "相似问", "关键词", "分类"},
				RowStart:    2,
				RowEnd:      4,
				ColumnCount: 5,
			},
			Text: strings.Join([]string{
				"问题 | 答案 | 相似问 | 关键词 | 分类",
				"如何重置交易密码？ | 登录手机银行，在安全中心完成人脸核验后重置。 | 忘记交易密码怎么办；找回密码 | 密码\\|风控 | 账户安全",
				" | 缺少问题的行应跳过 | | | 账户安全",
				"单日转账限额是多少？ | 个人Ⅰ类户默认单日累计 5 万元，柜面可调额。 | | 转账,限额 | 支付结算",
			}, "\n"),
		},
		{
			BlockID:    "tbl-ref",
			Kind:       "table",
			SourcePath: "sheet:费率表!A2:B3",
			Table: &TableMeta{
				Sheet:       "费率表",
				Header:      []string{"业务类型", "手续费"},
				RowStart:    2,
				RowEnd:      3,
				ColumnCount: 2,
			},
			Text: "业务类型 | 手续费\n同行转账 | 免费\n跨行加急 | 2元",
		},
	}

	extracted := extractFAQFromBlocks(blocks)
	if len(extracted.pairs) != 2 {
		t.Fatalf("pairs = %d, want 2: %+v", len(extracted.pairs), extracted.pairs)
	}
	if !extracted.consumedBlocks[0] || extracted.consumedBlocks[1] {
		t.Fatalf("consumedBlocks = %+v, want block 0 only", extracted.consumedBlocks)
	}
	if !extracted.consumedSheets["FAQ"] || extracted.consumedSheets["费率表"] {
		t.Fatalf("consumedSheets = %+v, want FAQ only", extracted.consumedSheets)
	}
	first := extracted.pairs[0]
	if first.Question != "如何重置交易密码？" || first.Keywords != "密码|风控" || first.Category != "账户安全" {
		t.Fatalf("unexpected first pair: %+v", first)
	}
	if first.SourcePath != "faq:pair:1!sheet:FAQ!row:2" {
		t.Fatalf("first sourcePath = %q", first.SourcePath)
	}
	if second := extracted.pairs[1]; second.SourcePath != "faq:pair:2!sheet:FAQ!row:4" || second.SimilarQuestions != "" {
		t.Fatalf("unexpected second pair (empty column must not shift): %+v", second)
	}
	formatted := formatFAQPairText(first, "")
	for _, want := range []string{"问题：如何重置交易密码？", "相似问：忘记交易密码怎么办；找回密码", "关键词：密码|风控", "答案：登录手机银行"} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("formatted text missing %q:\n%s", want, formatted)
		}
	}
}

func TestExtractFAQExplicitTextWithCodeFenceAndMultiline(t *testing.T) {
	blocks := []DocumentBlock{
		{BlockID: "h1", Kind: "heading", Text: "医保报销", HeadingPath: "医保报销", SourcePath: "line:1"},
		{BlockID: "b1", Kind: "paragraph", Text: "**Q1:** 异地就医如何备案？", HeadingPath: "医保报销", SourcePath: "line:2"},
		{BlockID: "b2", Kind: "paragraph", Text: "相似问：外地看病怎么报销", HeadingPath: "医保报销", SourcePath: "line:3"},
		{BlockID: "b3", Kind: "paragraph", Text: "关键词：异地就医、医保备案", HeadingPath: "医保报销", SourcePath: "line:4"},
		{BlockID: "b4", Kind: "paragraph", Text: "A1: 可通过国家医保服务平台 App 在线备案。", HeadingPath: "医保报销", SourcePath: "line:5"},
		{BlockID: "b5", Kind: "paragraph", Text: "```text\nQ: 代码块内示例不应拆分为新问题\nA: 示例行\n```", HeadingPath: "医保报销", SourcePath: "line:6"},
		{BlockID: "b6", Kind: "paragraph", Text: "---", HeadingPath: "医保报销", SourcePath: "line:10"},
		{BlockID: "b7", Kind: "paragraph", Text: "问：门诊慢性病起付线是多少？", HeadingPath: "医保报销", SourcePath: "line:11"},
		{BlockID: "b8", Kind: "paragraph", Text: "答：按参保地年度政策执行，一般为 300 元。", HeadingPath: "医保报销", SourcePath: "line:12"},
	}

	extracted := extractFAQFromBlocks(blocks)
	if len(extracted.pairs) != 2 {
		t.Fatalf("pairs = %d, want 2: %+v", len(extracted.pairs), extracted.pairs)
	}
	if !strings.Contains(extracted.pairs[0].Answer, "代码块内示例不应拆分为新问题") {
		t.Fatalf("code fence inside answer was split incorrectly: %+v", extracted.pairs[0])
	}
	if extracted.pairs[0].SimilarQuestions != "外地看病怎么报销" || extracted.pairs[0].Keywords != "异地就医、医保备案" {
		t.Fatalf("metadata missing on pair 0: %+v", extracted.pairs[0])
	}
	if extracted.pairs[1].Question != "门诊慢性病起付线是多少？" || !strings.Contains(extracted.pairs[1].Answer, "300 元") {
		t.Fatalf("unexpected pair 1: %+v", extracted.pairs[1])
	}
}

func TestExtractFAQHeadingFallbackAndLongAnswerSplit(t *testing.T) {
	longAnswer := strings.Repeat("这是很长的合规说明条款。", 120)
	blocks := []DocumentBlock{
		{BlockID: "h1", Kind: "heading", Text: "开户规范", HeadingPath: "开户规范", SourcePath: "line:1"},
		{BlockID: "h2", Kind: "heading", Text: "如何办理机构开户？", HeadingPath: "开户规范 / 如何办理机构开户？", SourcePath: "line:3"},
		{BlockID: "p1", Kind: "paragraph", Text: longAnswer, HeadingPath: "开户规范 / 如何办理机构开户？", SourcePath: "line:4"},
	}
	extracted := extractFAQFromBlocks(blocks)
	if len(extracted.pairs) != 1 {
		t.Fatalf("pairs = %d, want 1", len(extracted.pairs))
	}
	if extracted.pairs[0].Category != "开户规范" || extracted.pairs[0].Question != "如何办理机构开户？" {
		t.Fatalf("unexpected heading pair: %+v", extracted.pairs[0])
	}

	chunker := NewRuneChunker(RuneChunkerOptions{Size: 400, Overlap: 40, Markers: []string{"。"}})
	coverage := newChunkCoverage()
	rows := buildFAQChunkRows(
		models.DocumentVersion{ID: "ver-long"},
		blocks,
		extracted,
		nil,
		nil,
		IndexModeStandard,
		chunker,
		map[string]bool{},
		&coverage,
	)
	var parentCount, childCount int
	for _, row := range rows {
		if row.ParentID == "" {
			parentCount++
		} else {
			childCount++
			if !strings.HasPrefix(row.Content, "问题：如何办理机构开户？") {
				t.Fatalf("split FAQ child missing question header: %q", row.Content[:min(len(row.Content), 80)])
			}
			if !strings.Contains(row.SourcePath, "#part") {
				t.Fatalf("split FAQ child missing #part suffix: %q", row.SourcePath)
			}
		}
	}
	if parentCount != 1 || childCount < 2 {
		t.Fatalf("expected 1 parent and >=2 children for long answer, got parent=%d child=%d", parentCount, childCount)
	}
}

func TestExtractFAQLargeLinearScale(t *testing.T) {
	var lines []string
	lines = append(lines, "question | answer | category")
	for i := 1; i <= 1000; i++ {
		lines = append(lines, fmt.Sprintf("Question %d | Answer %d details | Cat%d", i, i, i%10))
	}
	blocks := []DocumentBlock{{
		BlockID:    "big",
		Kind:       "table",
		SourcePath: "sheet:faq!A2:C1001",
		Table:      &TableMeta{Sheet: "faq", Header: []string{"question", "answer", "category"}, RowStart: 2, RowEnd: 1001, ColumnCount: 3},
		Text:       strings.Join(lines, "\n"),
	}}
	extracted := extractFAQFromBlocks(blocks)
	if len(extracted.pairs) != 1000 {
		t.Fatalf("pairs = %d, want 1000", len(extracted.pairs))
	}
	if extracted.pairs[999].SourcePath != "faq:pair:1000!sheet:faq!row:1001" {
		t.Fatalf("last sourcePath = %q", extracted.pairs[999].SourcePath)
	}
}

func TestExtractFAQTableSkipsMarkdownSeparatorAndUnpopulatedTables(t *testing.T) {
	blocks := []DocumentBlock{
		{
			BlockID:    "md-tbl",
			Kind:       "table",
			SourcePath: "table:1",
			Text:       "问题 | 答案\n:--- | ---:\n如何注销账号？ | 在设置页提交注销申请，7 天冷静期后生效。",
		},
		{
			BlockID:    "empty-qa-tbl",
			Kind:       "table",
			SourcePath: "sheet:EmptyQA!A2:B3",
			Table:      &TableMeta{Sheet: "EmptyQA", Header: []string{"title", "content"}, RowStart: 2, RowEnd: 3},
			Text:       "title | content\n仅标题无答案 | \n | 仅答案无标题",
		},
	}
	res := extractFAQFromBlocks(blocks)
	if len(res.pairs) != 1 {
		t.Fatalf("expected 1 pair (Markdown separator skipped), got %d: %+v", len(res.pairs), res.pairs)
	}
	if res.pairs[0].Question != "如何注销账号？" {
		t.Fatalf("unexpected question: %q", res.pairs[0].Question)
	}
	if res.consumedBlocks[1] || res.consumedSheets["EmptyQA"] {
		t.Fatalf("table with 0 valid Q&A rows must not be marked consumed: blocks=%v sheets=%v", res.consumedBlocks, res.consumedSheets)
	}
}

func TestExtractFAQMultiLineQuestionAndPrefixFold(t *testing.T) {
	blocks := []DocumentBlock{{
		BlockID: "p-multi",
		Kind:    "paragraph",
		Text: "QUESTION 1: 企业对公账户开户\n需要准备哪些材料？\n" +
			"ANSWER 1: 营业执照正副本、法人身份证及公章。\n" +
			"İnvalid: 非标准前缀不应导致切片异常",
	}}
	res := extractFAQFromBlocks(blocks)
	if len(res.pairs) != 1 {
		t.Fatalf("expected 1 pair, got %d: %+v", len(res.pairs), res.pairs)
	}
	if res.pairs[0].Question != "企业对公账户开户 需要准备哪些材料？" {
		t.Fatalf("unexpected multiline question: %q", res.pairs[0].Question)
	}
}

func TestWorkerChunkFAQTagEndToEndAndB24Editable(t *testing.T) {
	db, svc, objects, owner := setupFAQTestEnv(t)
	ctx := context.Background()

	// 1. Upload CSV WITH tagNames=["faq"] — tag must bind atomically before worker runs.
	csvBytes := []byte("问题,答案,相似问\n如何开具电子发票？,在订单详情页点击「申请开票」即可下载 PDF。,电子发票怎么开\n退款多久到账？,原路退回一般 1-3 个工作日到账。,退款时效\n")
	faqRes, err := svc.Upload(ctx, owner, UploadInput{
		KnowledgeBaseID: "kb-faq",
		Filename:        "support-faq.csv",
		MimeType:        "text/csv",
		Content:         csvBytes,
		TagNames:        []string{"FAQ"},
		ActorID:         owner.SubjectID,
	})
	if err != nil {
		t.Fatalf("Upload with faq tag failed: %v", err)
	}
	view, err := svc.Get(ctx, owner, faqRes.Document.ID)
	if err != nil {
		t.Fatalf("Get document failed: %v", err)
	}
	if len(view.Tags) != 1 || !strings.EqualFold(view.Tags[0].Name, "faq") {
		t.Fatalf("expected faq tag attached on upload, got %+v", view.Tags)
	}

	// Simulate normalized table output from docreader and run PipelineWorker.chunk().
	norm := NormalizedDocument{
		SchemaVersion: SchemaNormalizedDocument,
		Title:         "support-faq.csv",
		Blocks: []DocumentBlock{{
			BlockID:    "tbl-0",
			Kind:       "table",
			SourcePath: "sheet:support-faq!A2:C3",
			Table: &TableMeta{
				Sheet:       "support-faq",
				Header:      []string{"问题", "答案", "相似问"},
				RowStart:    2,
				RowEnd:      3,
				ColumnCount: 3,
			},
			Text: "问题 | 答案 | 相似问\n如何开具电子发票？ | 在订单详情页点击「申请开票」即可下载 PDF。 | 电子发票怎么开\n退款多久到账？ | 原路退回一般 1-3 个工作日到账。 | 退款时效",
		}},
		Sheets: []SheetMeta{{
			Name:        "support-faq",
			Header:      []string{"问题", "答案", "相似问"},
			TotalRows:   2,
			ParsedRows:  2,
			ColumnCount: 3,
			ParseStatus: ParseStatusParsed,
		}},
	}
	normKey := "tenants/tenant-a/kb/kb-faq/doc/" + faqRes.Document.ID + "/normalized.json"
	rawNorm, _ := json.Marshal(norm)
	if err := objects.Put(ctx, normKey, rawNorm, "application/json"); err != nil {
		t.Fatalf("put normalized: %v", err)
	}
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", faqRes.Version.ID).
		Updates(map[string]any{"normalized_key": normKey, "status": StatusParsed}).Error; err != nil {
		t.Fatalf("update version: %v", err)
	}

	spyIdx := &chunkRevSpyIndexWriter{useTx: true}
	worker := &PipelineWorker{
		db:          db,
		objects:     objects,
		chunker:     NewRuneChunker(RuneChunkerOptions{Size: 900}),
		indexWriter: spyIdx,
	}
	if err := worker.chunk(ctx, Task{Envelope: Envelope{DocumentVersionID: faqRes.Version.ID}}); err != nil {
		t.Fatalf("worker.chunk FAQ failed: %v", err)
	}

	var chunks []models.Chunk
	if err := db.Where("document_version_id = ? AND parent_id IS NOT NULL", faqRes.Version.ID).Order("ordinal").Find(&chunks).Error; err != nil {
		t.Fatalf("load child chunks: %v", err)
	}
	if len(chunks) != 2 {
		t.Fatalf("FAQ child chunks = %d, want 2", len(chunks))
	}
	for i, c := range chunks {
		if !strings.HasPrefix(c.SourcePath, "faq:pair:") {
			t.Fatalf("chunk[%d] sourcePath = %q, want faq:pair: prefix", i, c.SourcePath)
		}
		if c.IndexRole != IndexRoleBoth {
			t.Fatalf("chunk[%d] indexRole = %q, want both", i, c.IndexRole)
		}
		if c.TableAssetID != nil && *c.TableAssetID != "" {
			t.Fatalf("chunk[%d] tableAssetId = %q, want nil/empty for B24 editability", i, *c.TableAssetID)
		}
	}
	var tableAssetCount int64
	db.Model(&models.TableAsset{}).Where("document_version_id = ?", faqRes.Version.ID).Count(&tableAssetCount)
	if tableAssetCount != 0 {
		t.Fatalf("FAQ table should not create TableAsset rows, got %d", tableAssetCount)
	}

	// Mark version & chunks EVIDENCE_READY and verify B24 EditChunk works seamlessly on FAQ pair!
	db.Model(&models.Chunk{}).Where("document_version_id = ? AND parent_id IS NOT NULL", faqRes.Version.ID).Update("status", StatusEvidenceReady)
	db.Model(&models.DocumentVersion{}).Where("id = ?", faqRes.Version.ID).Update("status", StatusEvidenceReady)
	db.Model(&models.Document{}).Where("id = ?", faqRes.Document.ID).Update("status", StatusEvidenceReady)
	db.Model(&models.PipelineRun{}).Where("document_version_id = ?", faqRes.Version.ID).Update("status", StatusEvidenceReady)
	svc.SetIndexWriter(spyIdx)
	svc.SetEmbedder(fakeFixedEmbedder{})

	edited, err := svc.EditChunk(ctx, owner, chunks[0].ID, EditChunkInput{
		Content: "问题：如何开具电子发票？\n相似问：电子发票怎么开\n答案：在订单详情页点击「申请开票」，支持开具增值税电子普通发票与专用发票。",
		Reason:  "补充专票说明",
	})
	if err != nil {
		t.Fatalf("B24 EditChunk on FAQ pair failed: %v", err)
	}
	if edited.CurrentRevision != 2 || !edited.Editable {
		t.Fatalf("expected revision 2 & editable=true, got %+v", edited)
	}

	// 2. Control check: same CSV uploaded WITHOUT faq tag keeps normal TableAsset behavior.
	plainRes, err := svc.Upload(ctx, owner, UploadInput{
		KnowledgeBaseID: "kb-faq",
		Filename:        "plain-table.csv",
		MimeType:        "text/csv",
		Content:         csvBytes,
		IdempotencyKey:  "plain-csv-control-1",
		ActorID:         owner.SubjectID,
	})
	if err != nil {
		t.Fatalf("plain upload failed: %v", err)
	}
	plainNormKey := "tenants/tenant-a/kb/kb-faq/doc/" + plainRes.Document.ID + "/normalized.json"
	_ = objects.Put(ctx, plainNormKey, rawNorm, "application/json")
	db.Model(&models.DocumentVersion{}).Where("id = ?", plainRes.Version.ID).
		Updates(map[string]any{"normalized_key": plainNormKey, "status": StatusParsed})
	if err := worker.chunk(ctx, Task{Envelope: Envelope{DocumentVersionID: plainRes.Version.ID}}); err != nil {
		t.Fatalf("plain worker.chunk failed: %v", err)
	}
	db.Model(&models.TableAsset{}).Where("document_version_id = ?", plainRes.Version.ID).Count(&tableAssetCount)
	if tableAssetCount != 1 {
		t.Fatalf("non-FAQ CSV must keep TableAsset (regression guard), got %d", tableAssetCount)
	}

	// 3. Security check: forged/cross-KB tag ID rejected on upload.
	if _, err := svc.Upload(ctx, owner, UploadInput{
		KnowledgeBaseID: "kb-faq",
		Filename:        "bad-tag.md",
		MimeType:        "text/markdown",
		Content:         []byte("Q: hi\nA: hello"),
		TagIDs:          []string{"tag-does-not-exist"},
		ActorID:         owner.SubjectID,
	}); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("forged tagId err = %v, want ErrNotFound", err)
	}
}

func TestResumableUploadSessionBindsFAQTags(t *testing.T) {
	db, svc, objects, owner := setupFAQTestEnv(t)
	ctx := context.Background()
	mp := newMemoryMultipart(objects)
	svc.SetUploadSupport(UploadSupport{Multipart: mp, Direct: false, PartSize: 1024})

	payload := []byte("Q: 测试问题\nA: 测试答案\n")
	sessRes, err := svc.CreateUploadSession(ctx, owner, CreateUploadInput{
		KnowledgeBaseID: "kb-faq",
		Filename:        "faq.md",
		MimeType:        "text/markdown",
		SizeBytes:       int64(len(payload)),
		TagNames:        []string{"faq"},
	})
	if err != nil {
		t.Fatalf("CreateUploadSession failed: %v", err)
	}
	storedTagIDs := DecodeUploadSessionTagIDs(sessRes.Session.TagIDs)
	if len(storedTagIDs) != 1 {
		t.Fatalf("expected 1 persisted tag id on upload session, got %v", storedTagIDs)
	}
	if _, err := svc.PutUploadPart(ctx, owner, sessRes.Session.ID, 1, strings.NewReader(string(payload)), int64(len(payload))); err != nil {
		t.Fatalf("PutUploadPart failed: %v", err)
	}
	completed, err := svc.CompleteUploadSession(ctx, owner, sessRes.Session.ID, "req-faq-1", "trace-1")
	if err != nil {
		t.Fatalf("CompleteUploadSession failed: %v", err)
	}
	isFAQ, err := hasFAQTag(ctx, db, owner.TenantID, "kb-faq", completed.Document.ID)
	if err != nil || !isFAQ {
		t.Fatalf("expected document from B30 upload session to have faq tag, isFAQ=%v err=%v", isFAQ, err)
	}
}

func TestExtractFAQUnclosedFenceAndDefaultSheetCoexistence(t *testing.T) {
	// 1. An unclosed code fence in one block must reset at block boundary so
	//    subsequent blocks are not swallowed.
	blocks := []DocumentBlock{
		{BlockID: "b1", Kind: "paragraph", Text: "Q1: 第一题？\nA1: 第一答。\n```text\nunclosed fence sample"},
		{BlockID: "b2", Kind: "paragraph", Text: "Q2: 第二题？\nA2: 第二答。"},
	}
	res := extractFAQFromBlocks(blocks)
	if len(res.pairs) != 2 {
		t.Fatalf("expected 2 FAQ pairs despite unclosed fence in block 1, got %d: %+v", len(res.pairs), res.pairs)
	}
	if res.pairs[1].Question != "第二题？" || res.pairs[1].Answer != "第二答。" {
		t.Fatalf("second pair corrupted: %+v", res.pairs[1])
	}

	// 2. When an unnamed FAQ table and an unnamed non-FAQ reference table coexist
	//    (both defaulting to sheet "default"), "default" must NOT be masked out.
	mixedTables := []DocumentBlock{
		{
			BlockID:    "t1",
			Kind:       "table",
			SourcePath: "table:1",
			Text:       "问题 | 答案\n如何开户？ | 带身份证到网点办理。",
		},
		{
			BlockID:    "t2",
			Kind:       "table",
			SourcePath: "table:2",
			Text:       "币种 | 汇率\nUSD | 7.20",
		},
	}
	mixed := extractFAQFromBlocks(mixedTables)
	if len(mixed.pairs) != 1 || !mixed.consumedBlocks[0] || mixed.consumedBlocks[1] {
		t.Fatalf("unexpected mixed extraction: pairs=%d consumedBlocks=%v", len(mixed.pairs), mixed.consumedBlocks)
	}
	if mixed.consumedSheets["default"] {
		t.Fatalf("default sheet must not be marked consumed when a non-FAQ table coexists on default")
	}
	kept := filterNonFAQSheets([]SheetMeta{{Name: ""}}, mixed.consumedSheets)
	if len(kept) != 1 {
		t.Fatalf("filterNonFAQSheets dropped default sheet despite coexisting non-FAQ table")
	}
}

type fakeFixedEmbedder struct{}

func (fakeFixedEmbedder) Name() string   { return "test-embed" }
func (fakeFixedEmbedder) Dimension() int { return 3 }
func (fakeFixedEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{0.1, 0.2, 0.3}
	}
	return out, nil
}

func setupFAQTestEnv(t *testing.T) (*gorm.DB, *Service, *memoryObjects, authz.Principal) {
	t.Helper()
	db := newTestDB(t)
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{}, &models.AuthorizationRevision{},
		&models.Folder{}, &models.FolderACLEntry{}, &models.Tag{}, &models.DocumentTag{},
		&models.Department{}, &models.DepartmentMember{},
		&models.UploadSession{}, &models.Document{}, &models.DocumentVersion{},
		&models.PipelineRun{}, &models.StageRun{}, &models.OutboxEvent{},
		&models.Chunk{}, &models.ChunkRevision{}, &models.ChunkEmbedding{}, &models.EmbeddingMigration{},
		&models.TableAsset{}, &models.EvidencePackage{}, &models.KnowledgeProjectionState{}, &models.ProjectionChange{}, &models.AuditLog{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	now := time.Now().UTC()
	owner := authz.Principal{SubjectID: "owner-1", TenantID: "tenant-a", CredentialType: "session"}
	db.Create(&models.Tenant{ID: "tenant-a", Name: "Tenant A", Quota: "{}", RetrievalConfig: "{}", ChunkingConfig: "{}", CreatedAt: now, UpdatedAt: now})
	db.Create(&models.User{ID: owner.SubjectID, Email: "owner@example.com", DisplayName: "Owner", CreatedAt: now, UpdatedAt: now})
	db.Create(&models.Membership{TenantID: "tenant-a", UserID: owner.SubjectID, Role: "owner", CreatedAt: now, UpdatedAt: now})
	db.Create(&models.KnowledgeBase{ID: "kb-faq", TenantID: "tenant-a", OwnerID: owner.SubjectID, Name: "FAQ KB", ACLVersion: 1, EmbeddingModel: "test-embed", EmbeddingDimension: 3, CreatedAt: now, UpdatedAt: now})
	db.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-faq", UserID: owner.SubjectID, Role: "owner", CreatedAt: now, UpdatedAt: now})

	objects := &memoryObjects{data: map[string][]byte{}}
	authorizer, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("new authz service: %v", err)
	}
	svc := NewService(db, authorizer, objects, nil, 10<<20, 30, Quota{})
	return db, svc, objects, owner
}
