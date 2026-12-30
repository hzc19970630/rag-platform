package views

import (
	"testing"

	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/datasource"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgebase"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantquota"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/tenant"
)

// These mappers are pure projections; exercising their collection and input
// paths keeps wire-shape regressions visible without a live stack.
func TestCollectionAndInputMappers(t *testing.T) {
	config := httpapi.ConnectorConfig{ManifestURL: "https://example.com/m.json"}
	credential := httpapi.CredentialInput{Type: "bearer", Token: "token"}

	if items := Connectors([]datasource.ConnectorView{{ID: "conn-1"}}); len(items) != 1 || items[0].ID != "conn-1" {
		t.Fatalf("connectors = %+v", items)
	}
	if items := ConnectorRuns([]datasource.RunView{{ID: "run-1"}}); len(items) != 1 || items[0].ID != "run-1" {
		t.Fatalf("connector runs = %+v", items)
	}
	if input := CreateConnectorInput(httpapi.ConnectorCreateRequest{Name: "c", Config: config, Credential: &credential}); input.Config.ManifestURL != config.ManifestURL || input.Credential == nil {
		t.Fatalf("create connector input = %+v", input)
	}
	name := "c"
	update := UpdateConnectorInput(httpapi.ConnectorUpdateRequest{Name: &name, Config: &config, Credential: nil})
	if update.Config == nil || update.Config.ManifestURL != config.ManifestURL || update.Credential != nil {
		t.Fatalf("update connector input = %+v", update)
	}
	_ = ConnectorPermissions(datasource.PermissionMappingView{})
	skipUnsup := true
	fullCfg := httpapi.ConnectorConfig{
		TargetFolderID: "fld-1",
		S3: &httpapi.S3ConnectorConfig{
			Endpoint: "https://minio:9000", Region: "us-east-1", Bucket: "archive", Prefix: "docs/",
			UseTLS: true, ForcePathStyle: true, SkipUnsupportedFiles: &skipUnsup,
			IncludeExtensions: []string{".pdf"}, ExcludePrefixes: []string{"tmp/"},
		},
		EnterpriseDMS: &httpapi.EnterpriseDMSConfig{
			Preset: "weaver_oa", BaseURL: "https://oa.local", ListPath: "/api/docs",
			PaginationMode: "cursor", CursorParam: "cursor", PageParam: "page", OffsetParam: "offset",
			PageSizeParam: "limit", PageSize: 50, MaxPages: 10, DownloadURLTemplate: "/dl/{id}",
			ExtraHeaders: map[string]string{"X-App": "rag"},
			FieldMap: httpapi.DMSFieldMap{
				ItemsPath: "data.list", NextCursorField: "data.next", IDField: "id", NameField: "title",
				PathField: "path", DownloadURLField: "url", VersionField: "ver",
				ChecksumField: "sha", DeletedField: "deleted", HasMoreField: "hasMore",
			},
		},
		WebDAV: &httpapi.WebDAVConfig{
			BaseURL: "https://dav.local", RootPath: "/shared", MaxDepth: 4,
			IncludeExtensions: []string{".md"}, ExcludePrefixes: []string{"trash/"}, SkipUnsupportedFiles: &skipUnsup,
		},
	}
	s3Cred := httpapi.CredentialInput{Type: "s3_static", AccessKey: "ak", SecretKey: "sk", SessionToken: "st", HeaderName: "X-Key"}
	createdFull := CreateConnectorInput(httpapi.ConnectorCreateRequest{Name: "full", Type: "s3", Config: fullCfg, Credential: &s3Cred})
	if createdFull.Config.TargetFolderID != "fld-1" || createdFull.Config.S3 == nil || createdFull.Config.EnterpriseDMS == nil || createdFull.Config.EnterpriseDMS.FieldMap.ItemsPath != "data.list" || createdFull.Config.WebDAV == nil {
		t.Fatalf("full connector config mapping failed: %+v", createdFull.Config)
	}
	if createdFull.Credential == nil || createdFull.Credential.AccessKey != "ak" || createdFull.Credential.HeaderName != "X-Key" {
		t.Fatalf("full credential mapping failed: %+v", createdFull.Credential)
	}
	roundTripView := Connector(datasource.ConnectorView{ID: "conn-full", Type: "s3", Config: createdFull.Config})
	if roundTripView.Config.S3 == nil || roundTripView.Config.EnterpriseDMS == nil || roundTripView.Config.WebDAV == nil || roundTripView.Config.TargetFolderID != "fld-1" {
		t.Fatalf("connector view round-trip failed: %+v", roundTripView.Config)
	}
	testView := ConnectorTestResult(datasource.TestResult{OK: true, LatencyMS: 12, SampleCount: 3, Message: "ok"})
	if !testView.OK || testView.SampleCount != 3 || testView.LatencyMS != 12 {
		t.Fatalf("connector test result view = %+v", testView)
	}

	if items := Conversations([]models.Conversation{{ID: "conv-1"}}); len(items) != 1 || items[0].ID != "conv-1" {
		t.Fatalf("conversations = %+v", items)
	}
	if items := Citations([]conversation.CitationView{{ChunkID: "chunk-1"}}); len(items) != 1 || items[0].ChunkID != "chunk-1" {
		t.Fatalf("citations = %+v", items)
	}
	if items := MessageViews([]conversation.MessageView{}); len(items) != 0 || items == nil {
		t.Fatalf("message views = %#v", items)
	}
	_ = CreateConversationInput(httpapi.ConversationCreateRequest{KnowledgeBaseID: "kb-1"})
	_ = AskInput("conv-1", httpapi.MessageCreateRequest{Query: "q"}, "req-1")

	_ = UploadResult(ingestion.UploadResult{})
	_ = DocumentEnvelope(models.Document{ID: "doc-1"})
	_ = PreviewBlock(ingestion.PreviewBlock{})
	_ = EmbeddingMigration(models.EmbeddingMigration{ID: "mig-1"})

	if items := TenantMembers([]authz.TenantMemberView{{UserID: "user-1"}}); len(items) != 1 || items[0].UserID != "user-1" {
		t.Fatalf("tenant members = %+v", items)
	}
	_ = TenantOverview(tenant.Overview{ID: "tenant-1"})
	quota := TenantQuota(tenantquota.Effective{MaxDocuments: tenantquota.Field{Value: 5, Overridden: true}})
	if quota.MaxDocuments.Source != "tenant" || quota.MaxDocuments.Unlimited {
		t.Fatalf("tenant quota = %+v", quota.MaxDocuments)
	}
	unlimited := TenantQuota(tenantquota.Effective{MaxDocuments: tenantquota.Field{Value: 0}})
	if unlimited.MaxDocuments.Source != "deployment" || !unlimited.MaxDocuments.Unlimited {
		t.Fatalf("unlimited quota = %+v", unlimited.MaxDocuments)
	}
	if items := AuditEvents([]models.AuditLog{{ID: 1}}); len(items) != 1 || items[0].ID != 1 {
		t.Fatalf("audit events = %+v", items)
	}
	_ = User(models.User{ID: "user-1"})
	if keys := APIKeys([]identity.APIKeyView{{ID: "key-1"}}); len(keys) != 1 || keys[0].ID != "key-1" {
		t.Fatalf("api keys = %+v", keys)
	}
	_ = CreateAPIKeyInput(httpapi.APIKeyCreateRequest{Name: "key"})
	_ = DevLogin(identity.SessionResult{})

	if items := KnowledgeBases([]models.KnowledgeBase{{ID: "kb-1", PresetName: "team-pack"}}); len(items) != 1 || items[0].PresetName != "team-pack" {
		t.Fatalf("knowledge bases = %+v", items)
	}
	if members := KnowledgeBaseMembers([]models.KnowledgeBaseMember{{UserID: "user-1"}}); len(members) != 1 {
		t.Fatalf("knowledge base members = %+v", members)
	}
	_ = CreateKnowledgeBaseInput(httpapi.KnowledgeBaseCreateRequest{Name: "kb", PresetName: "team-pack"})
	_ = UpdateKnowledgeBaseInput(httpapi.KnowledgeBaseUpdateRequest{})
	_ = AddKnowledgeBaseMemberInput(httpapi.KnowledgeBaseMemberCreateRequest{UserID: "user-1"})
	_ = IndexingStrategyInput(httpapi.IndexingStrategy{VectorEnabled: true})
	topK := 5
	embTopK := 25
	kwTopK := 30
	vecThresh := 0.35
	kwThresh := 0.15
	rerankOn := true
	rerankTopK := 6
	rerankThresh := -1.5
	efSearch := 80
	oversample := 4
	iterScan := false
	tokenLimit := 4096
	adjExp := 2
	maxAdj := 4
	maxPerDoc := 5
	rrfK := 45
	expFactor := 0.75

	fullOverride := retrieval.ParamsOverride{
		TopK: &topK, EmbeddingTopK: &embTopK, KeywordTopK: &kwTopK,
		VectorThreshold: &vecThresh, KeywordThreshold: &kwThresh,
		RerankEnabled: &rerankOn, RerankTopK: &rerankTopK, RerankThreshold: &rerankThresh,
		VectorEFSearch: &efSearch, VectorOversample: &oversample, VectorIterativeScan: &iterScan,
		ContextTokenLimit: &tokenLimit, AdjacentExpansion: &adjExp, MaxAdjacentChunks: &maxAdj,
		MaxPerDocument: &maxPerDoc, RRFK: &rrfK, ExpansionScoreFactor: &expFactor,
	}
	wireOverride := RetrievalOverride(fullOverride)
	if roundTrip := ParamsOverride(wireOverride); roundTrip != fullOverride {
		t.Fatalf("retrieval override round-trip mismatch: got %+v, want %+v", roundTrip, fullOverride)
	}
	fullParams := retrieval.DefaultParams()
	planParams := QueryPlanParams(fullParams)
	kbParams := RetrievalParams(knowledgebase.DefaultRetrievalParams())
	if kbParams.TopK != planParams.TopK || kbParams.RRFK != planParams.RRFK || kbParams.VectorIterativeScan != planParams.VectorIterativeScan || kbParams.ExpansionScoreFactor != planParams.ExpansionScoreFactor {
		t.Fatalf("RetrievalParams / QueryPlanParams mismatch: kb=%+v plan=%+v", kbParams, planParams)
	}

	if providers := ModelProviders([]modelregistry.Provider{{ID: "provider-1", Models: []modelregistry.CatalogEntry{{Model: "m"}}}}); len(providers) != 1 || len(providers[0].Models) != 1 {
		t.Fatalf("model providers = %+v", providers)
	}
	if catalog := ModelCatalog([]modelregistry.CatalogModel{{Model: "m"}}); len(catalog.Items) != 1 {
		t.Fatalf("model catalog = %+v", catalog)
	}
	_ = ModelProviderInput(httpapi.ModelProviderUpsertRequest{Name: "p"})
	_ = ModelProviderTestResult(modelregistry.ProviderTestResult{Healthy: true})
	_ = VisionModelSetting(modelregistry.VisionModelSetting{Mode: "inherit"})
	if budgets := ModelBudgetPolicies([]modelregistry.BudgetPolicy{{ID: "mbp-1", TenantID: "t1"}}); len(budgets) != 1 || budgets[0].ID != "mbp-1" {
		t.Fatalf("model budget policies = %+v", budgets)
	}
	_ = ModelBudgetPolicyInput(httpapi.ModelBudgetPolicyUpsertRequest{DailyTokenWarn: 100})
	usageView := ModelUsageSummaryResponse(modelregistry.ModelUsageSummaryReport{
		WindowDays:      30,
		ByKnowledgeBase: []modelregistry.KnowledgeBaseUsageSummary{{KnowledgeBaseID: "kb-1", DailyTokens: 10}},
		ByModel:         []modelregistry.ModelUsageSummary{{Model: "m1", Operation: "chat", DailyTokens: 10}},
		BudgetStatuses: []modelregistry.BudgetScopeStatus{{
			Policy: modelregistry.BudgetPolicy{ID: "mbp-1"},
			Status: "warning",
			Alerts: []modelregistry.BudgetAlert{{Scope: "tenant", Window: "daily", Metric: "tokens", Level: "warning"}},
		}},
	})
	if len(usageView.ByKnowledgeBase) != 1 || len(usageView.ByModel) != 1 || len(usageView.BudgetStatuses) != 1 || len(usageView.BudgetStatuses[0].Alerts) != 1 {
		t.Fatalf("unexpected usage summary view: %+v", usageView)
	}

	if items := TaskDeadLetters([]models.TaskDeadLetter{{IdempotencyKey: "k"}}); len(items) != 1 {
		t.Fatalf("dead letters = %+v", items)
	}
	if items := WikiPageSummaries([]knowledgeprojection.PageSummary{{Page: models.WikiPage{ID: "page-1"}}}); len(items) != 1 {
		t.Fatalf("wiki page summaries = %+v", items)
	}
	_ = WikiPageVersions([]models.WikiPageVersion{{ID: "wv-1"}})
}
