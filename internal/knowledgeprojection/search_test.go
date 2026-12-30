package knowledgeprojection

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"gorm.io/gorm"
)

type mockKnowledgeKeywordSearcher struct {
	hits   []KnowledgeHit
	err    error
	calls  int
	tenant string
	kbID   string
	query  string
	limit  int
}

func (m *mockKnowledgeKeywordSearcher) SearchKnowledgeKeyword(_ context.Context, tenantID, knowledgeBaseID, query string, limit int) ([]KnowledgeHit, error) {
	m.calls++
	m.tenant = tenantID
	m.kbID = knowledgeBaseID
	m.query = query
	m.limit = limit
	if m.err != nil {
		return nil, m.err
	}
	return append([]KnowledgeHit(nil), m.hits...), nil
}

func TestSearchUsesPluggableKeywordSearcherWithoutParadeDBSQL(t *testing.T) {
	service, db := newWikiSecurityFixture(t)
	if err := db.AutoMigrate(&models.EvidencePackage{}, &models.ProjectionRun{}); err != nil {
		t.Fatalf("migrate join tables: %v", err)
	}
	ctx := context.Background()
	now := time.Now().UTC()

	// Enable wiki strategy and publish wp1.
	if err := db.Model(&models.KnowledgeBase{}).Where("id = ?", "kb1").
		Update("indexing_strategy", `{"vector_enabled":true,"keyword_enabled":true,"wiki_enabled":true}`).Error; err != nil {
		t.Fatalf("enable wiki: %v", err)
	}
	if err := db.Model(&models.WikiPage{}).Where("id = ?", "wp1").
		Updates(map[string]any{"status": PagePublished, "published_version_id": "wv1"}).Error; err != nil {
		t.Fatalf("publish wp1: %v", err)
	}

	// Seed a second published page backed by a restricted chunk to verify ACL
	// filtering still applies to hits returned by the pluggable keyword searcher.
	if err := db.Create(&models.Document{
		ID: "d2", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "secret.md",
		Status: ingestion.StatusEvidenceReady, LatestVersionID: "dv2", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed doc d2: %v", err)
	}
	if err := db.Create(&models.DocumentVersion{
		ID: "dv2", DocumentID: "d2", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1,
		Status: ingestion.StatusEvidenceReady, ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed ver dv2: %v", err)
	}
	if err := db.Create(&models.Chunk{
		ID: "c2", TenantID: "t1", KnowledgeBaseID: "kb1", DocumentVersionID: "dv2", Ordinal: 0,
		Content: "restricted", Status: ingestion.StatusEvidenceReady, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed chunk c2: %v", err)
	}
	publishedV2 := "wv2"
	if err := db.Create(&models.WikiPage{
		ID: "wp2", TenantID: "t1", KnowledgeBaseID: "kb1", PageType: "document", Slug: "secret",
		Title: "Secret Page", Status: PagePublished, PublishedVersionID: &publishedV2, ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed page wp2: %v", err)
	}
	if err := db.Create(&models.WikiPageVersion{
		ID: "wv2", WikiPageID: "wp2", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1,
		Content: "restricted wiki", ReviewStatus: ReviewApproved, ACLVersion: 1, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed version wv2: %v", err)
	}
	if err := db.Create(&models.WikiPageSource{
		TenantID: "t1", KnowledgeBaseID: "kb1", WikiPageVersionID: "wv2",
		DocumentID: "d2", DocumentVersionID: "dv2", ChunkID: "c2", SourcePath: "secret.md",
	}).Error; err != nil {
		t.Fatalf("seed source wv2: %v", err)
	}

	// Guard against any ParadeDB BM25 SQL leaking when keywordSearcher is wired.
	paradeSQLCount := 0
	const cbName = "test:forbid_paradedb_sql"
	if err := db.Callback().Raw().Before("gorm:raw").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		sqlText := tx.Statement.SQL.String()
		if strings.Contains(sqlText, "@@@") || strings.Contains(sqlText, "pdb.score") {
			paradeSQLCount++
		}
	}); err != nil {
		t.Fatalf("register raw callback: %v", err)
	}
	defer func() { _ = db.Callback().Raw().Remove(cbName) }()

	mock := &mockKnowledgeKeywordSearcher{
		hits: []KnowledgeHit{
			{PageID: "wp1", VersionID: "wv1", KnowledgeBaseID: "kb1", Title: "Page", Content: "content", Score: 9.5},
			{PageID: "wp2", VersionID: "wv2", KnowledgeBaseID: "kb1", Title: "Secret Page", Content: "restricted wiki", Score: 8.0},
		},
	}
	service.authz = fakeAuthorizer{deniedChunks: map[string]bool{"c2": true}}
	service.SetKeywordSearcher(mock)

	principal := authz.Principal{SubjectID: "u1", TenantID: "t1"}
	result, err := service.Search(ctx, principal, SearchOptions{
		KnowledgeBaseID: "kb1",
		Query:           "  hybrid   wiki query  ",
		Limit:           5,
	})
	if err != nil {
		t.Fatalf("Search with pluggable keyword searcher failed: %v", err)
	}
	if paradeSQLCount != 0 {
		t.Fatalf("expected 0 ParadeDB SQL executions, got %d", paradeSQLCount)
	}
	if mock.calls != 1 || mock.tenant != "t1" || mock.kbID != "kb1" || mock.query != "hybrid wiki query" || mock.limit != 5 {
		t.Fatalf("unexpected keyword searcher invocation: %+v", mock)
	}
	if len(result.Items) != 1 || result.Items[0].PageID != "wp1" {
		t.Fatalf("expected only authorized page wp1, got %+v", result.Items)
	}
	wantScore := retrieval.RRFScore(retrieval.DefaultParams().RRFK, 1)
	if result.Items[0].Score != wantScore {
		t.Fatalf("wp1 RRF score = %v, want %v", result.Items[0].Score, wantScore)
	}
	if len(result.Items[0].Sources) != 1 || result.Items[0].Sources[0].ChunkID != "c1" {
		t.Fatalf("expected source chunk c1 attached, got %+v", result.Items[0].Sources)
	}
}

func TestSearchPropagatesPluggableKeywordSearcherErrorWhenAllChannelsFail(t *testing.T) {
	service, db := newWikiSecurityFixture(t)
	if err := db.Model(&models.KnowledgeBase{}).Where("id = ?", "kb1").
		Update("indexing_strategy", `{"wiki_enabled":true}`).Error; err != nil {
		t.Fatalf("enable wiki: %v", err)
	}
	boom := errors.New("external keyword backend unavailable")
	service.SetKeywordSearcher(&mockKnowledgeKeywordSearcher{err: boom})

	_, err := service.Search(context.Background(), authz.Principal{SubjectID: "u1", TenantID: "t1"}, SearchOptions{
		KnowledgeBaseID: "kb1",
		Query:           "outage",
		Limit:           5,
	})
	if err == nil || !strings.Contains(err.Error(), boom.Error()) {
		t.Fatalf("expected combined recall error containing %q, got %v", boom.Error(), err)
	}
}
