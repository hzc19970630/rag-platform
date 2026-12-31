package archtest

import (
	"reflect"
	"testing"
)

func TestRepositoryTableOwnership(t *testing.T) {
	files, err := LoadTenancyFiles("../..", "internal", "cmd")
	if err != nil {
		t.Fatalf("load repository files: %v", err)
	}
	report, err := CheckTableOwnershipReport(files)
	if err != nil {
		t.Fatalf("CheckTableOwnershipReport: %v", err)
	}
	for _, v := range report.Violations {
		t.Error(v)
	}
	for _, s := range report.Stale {
		t.Errorf("stale table ownership allowlist entry %s on %s: remove it and tighten TestTableOwnershipAllowlistLocked", s.File, s.Table)
	}
}

func TestTableOwnershipAllowlistLocked(t *testing.T) {
	want := []struct {
		file  string
		table string
	}{
		{"internal/accessreview/revocation.go", "folder_acl_entries"},
		{"internal/accessreview/revocation.go", "knowledge_base_members"},
		{"internal/accessreview/revocation.go", "knowledge_bases"},
		{"internal/authz/deprovision.go", "knowledge_base_members"},
		{"internal/authz/deprovision.go", "knowledge_bases"},
		{"internal/compliance/service.go", "users"},
		{"internal/datasource/acl_mapping.go", "document_source_acls"},
		{"internal/datasource/acl_mapping.go", "documents"},
		{"internal/datasource/acl_mapping.go", "folder_acl_entries"},
		{"internal/datasource/worker.go", "document_source_acls"},
		{"internal/datasource/worker.go", "knowledge_bases"},
		{"internal/embeddingmigration/service.go", "knowledge_bases"},
		{"internal/identity/departments.go", "document_source_acls"},
		{"internal/identity/departments.go", "folder_acl_entries"},
		{"internal/identity/departments_sync.go", "document_source_acls"},
		{"internal/identity/departments_sync.go", "folder_acl_entries"},
		{"internal/ingestion/folders.go", "folder_acl_entries"},
		{"internal/ingestion/rebuild.go", "knowledge_bases"},
		{"internal/platform/evidenceindex/postgres.go", "document_versions"},
	}
	got := make([]struct {
		file  string
		table string
	}, 0, len(TableOwnershipAllowlist))
	for _, entry := range TableOwnershipAllowlist {
		got = append(got, struct {
			file  string
			table string
		}{entry.File, entry.Table})
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("TableOwnershipAllowlist drifted:\ngot:  %#v\nwant: %#v", got, want)
	}
}

func TestCheckTableOwnershipRejectsCrossDomainWrites(t *testing.T) {
	modelDefs := TenancyFile{
		Path: "internal/platform/persistence/models/models.go",
		Source: []byte(`package models
type Document struct{}
func (Document) TableName() string { return "documents" }
type OutboxEvent struct{}
func (OutboxEvent) TableName() string { return "outbox_events" }
type AuditLog struct{}
func (AuditLog) TableName() string { return "audit_logs" }
type AuditChainHead struct{}
func (AuditChainHead) TableName() string { return "audit_chain_heads" }
`),
	}
	imports := "import (\n\t\"gorm.io/gorm\"\n\t\"gorm.io/gorm/clause\"\n\t\"example.com/mod/internal/platform/persistence/models\"\n)\n"
	cases := []struct {
		name   string
		path   string
		source string
		want   int
	}{
		{
			name:   "owning package may write documents",
			path:   "internal/ingestion/service.go",
			source: "package ingestion\n" + imports + "func f(db *gorm.DB) { db.Model(&models.Document{}).Update(\"status\", \"READY\") }",
			want:   0,
		},
		{
			name:   "seed and migrate packages are exempt",
			path:   "cmd/seed/main.go",
			source: "package main\n" + imports + "func f(db *gorm.DB) { db.Create(&models.Document{}) }",
			want:   0,
		},
		{
			name:   "foreign domain GORM update to documents is rejected",
			path:   "internal/retrieval/service.go",
			source: "package retrieval\n" + imports + "func f(db *gorm.DB) { db.Model(&models.Document{}).Update(\"status\", \"READY\") }",
			want:   1,
		},
		{
			name:   "foreign domain typed-variable GORM create to documents is rejected",
			path:   "internal/conversation/service.go",
			source: "package conversation\n" + imports + "func f(db *gorm.DB) { var doc models.Document; db.Create(&doc) }",
			want:   1,
		},
		{
			name:   "foreign domain make slice CreateInBatches is rejected",
			path:   "internal/conversation/service.go",
			source: "package conversation\n" + imports + "func f(db *gorm.DB) { docs := make([]models.Document, 0, 2); db.CreateInBatches(&docs, 10) }",
			want:   1,
		},
		{
			name:   "foreign domain struct Updates and FirstOrCreate without Model are rejected",
			path:   "internal/conversation/service.go",
			source: "package conversation\n" + imports + "func f(db *gorm.DB) { db.Where(\"id = ?\", 1).Updates(&models.Document{}); db.FirstOrCreate(&models.Document{}) }",
			want:   2,
		},
		{
			name:   "foreign domain range loop and closure Save are rejected",
			path:   "internal/conversation/service.go",
			source: "package conversation\n" + imports + "func f(db *gorm.DB, docs []models.Document) { for _, d := range docs { db.Save(&d) }; fn := func(x *models.Document) { db.Delete(x) }; _ = fn }",
			want:   2,
		},
		{
			name:   "foreign domain multi-step query builder variable is rejected",
			path:   "internal/conversation/service.go",
			source: "package conversation\n" + imports + "func f(db *gorm.DB) { q := db.Model(&models.Document{}).Where(\"id = ?\", 1); q.Updates(map[string]any{\"status\": \"X\"}) }",
			want:   1,
		},
		{
			name:   "foreign domain aliased and schema-qualified Table write is rejected",
			path:   "internal/conversation/service.go",
			source: "package conversation\n" + imports + "func f(db *gorm.DB) { db.Table(`public.\"documents\" AS d`).Update(\"status\", \"X\") }",
			want:   1,
		},
		{
			name:   "foreign domain package-level var closure write is rejected",
			path:   "internal/conversation/service.go",
			source: "package conversation\n" + imports + "var badWriter = func(db *gorm.DB) { db.Create(&models.Document{}) }",
			want:   1,
		},
		{
			name:   "non-GORM struct with colliding name does not false-positive",
			path:   "internal/httpapi/handler.go",
			source: "package httpapi\ntype Document struct{}\ntype Cache interface{ Save(any) }\nfunc f(c Cache) { var doc Document; c.Save(&doc) }",
			want:   0,
		},
		{
			name:   "block-scoped variable shadowing does not bleed across blocks",
			path:   "internal/conversation/service.go",
			source: "package conversation\n" + imports + "func f(db *gorm.DB) { { var row models.OutboxEvent; db.Create(&row) }; { var row models.Document; db.First(&row) } }",
			want:   0,
		},
		{
			name:   "foreign domain append-only GORM Create on audit_logs is allowed",
			path:   "internal/retrieval/service.go",
			source: "package retrieval\n" + imports + "func f(db *gorm.DB) { _ = clause.OnConflict{}; db.Create(&models.AuditLog{}) }",
			want:   0,
		},
		{
			name:   "foreign domain GORM OnConflict UpdateAll on audit_logs is rejected",
			path:   "internal/retrieval/service.go",
			source: "package retrieval\n" + imports + "func f(db *gorm.DB) { db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&models.AuditLog{}) }",
			want:   1,
		},
		{
			name:   "foreign domain Delete on audit_logs is rejected",
			path:   "internal/retrieval/service.go",
			source: "package retrieval\n" + imports + "func f(db *gorm.DB) { db.Delete(&models.AuditLog{}, \"tenant_id = ?\", \"t1\") }",
			want:   1,
		},
		{
			name:   "foreign domain Create on audit_chain_heads is rejected",
			path:   "internal/retrieval/service.go",
			source: "package retrieval\n" + imports + "func f(db *gorm.DB) { db.Create(&models.AuditChainHead{}) }",
			want:   1,
		},
		{
			name:   "foreign domain raw SQL UPDATE, quoted schema, MERGE, UPSERT, and multi-table TRUNCATE are rejected",
			path:   "internal/retrieval/service.go",
			source: "package retrieval\n" + imports + "func f(db *gorm.DB) { db.Exec(`UPDATE \"public\".\"documents\" SET status = 'X' WHERE tenant_id = ?`, \"t1\"); db.Exec(`INSERT INTO audit_logs (id) VALUES (1) ON CONFLICT (id) DO UPDATE SET action = 'x'`); db.Exec(`MERGE INTO documents USING tmp ON true WHEN MATCHED THEN DELETE`); db.Exec(`TRUNCATE TABLE foo, audit_logs CASCADE`); db.Exec(`INSERT INTO audit_logs (id) VALUES (2)`) }",
			want:   4,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CheckTableOwnershipStrict([]TenancyFile{modelDefs, {Path: tc.path, Source: []byte(tc.source)}})
			if err != nil {
				t.Fatalf("CheckTableOwnershipStrict: %v", err)
			}
			if len(got) != tc.want {
				t.Fatalf("got %d violations (%v), want %d", len(got), got, tc.want)
			}
		})
	}
}

func TestCheckTableOwnershipAllowlistAndStaleDetection(t *testing.T) {
	modelDefs := TenancyFile{
		Path:   "internal/platform/persistence/models/models.go",
		Source: []byte("package models\ntype Document struct{}\nfunc (Document) TableName() string { return \"documents\" }\n"),
	}
	allowlisted := TenancyFile{
		Path:   "internal/datasource/acl_mapping.go",
		Source: []byte("package datasource\nimport (\n\t\"gorm.io/gorm\"\n\t\"example.com/mod/internal/platform/persistence/models\"\n)\nfunc f(db *gorm.DB) { db.Model(&models.Document{}).Update(\"status\", \"X\") }\n"),
	}
	report, err := CheckTableOwnershipReport([]TenancyFile{modelDefs, allowlisted})
	if err != nil {
		t.Fatalf("CheckTableOwnershipReport: %v", err)
	}
	if len(report.Violations) != 0 {
		t.Fatalf("expected 0 unallowlisted violations for frozen legacy pair, got %v", report.Violations)
	}
	if len(report.Stale) != len(TableOwnershipAllowlist)-1 {
		t.Fatalf("expected %d stale entries when only 1 allowlist pair is present, got %d", len(TableOwnershipAllowlist)-1, len(report.Stale))
	}
}
