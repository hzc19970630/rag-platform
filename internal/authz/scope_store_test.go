package authz

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openScopeStoreTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&models.Membership{},
		&models.KnowledgeBase{},
		&models.KnowledgeBaseMember{},
		&models.Folder{},
		&models.FolderACLEntry{},
		&models.Department{},
		&models.DepartmentMember{},
		&models.SCIMGroupMember{},
		&models.Document{},
		&models.DocumentVersion{},
		&models.Chunk{},
		&models.DocumentSourceACL{},
	); err != nil {
		t.Fatalf("migrate scope store schema: %v", err)
	}
	return db
}

func TestForEachIDBatchDeduplicatesAndChunks(t *testing.T) {
	t.Run("empty and blank-only slices never invoke callback", func(t *testing.T) {
		called := 0
		if err := forEachIDBatch(nil, 500, func([]string) error {
			called++
			return nil
		}); err != nil {
			t.Fatalf("nil slice error: %v", err)
		}
		if err := forEachIDBatch([]string{"", ""}, 500, func([]string) error {
			called++
			return nil
		}); err != nil {
			t.Fatalf("blank slice error: %v", err)
		}
		if called != 0 {
			t.Fatalf("callback invoked %d times, want 0", called)
		}
	})

	t.Run("deduplicates preserving order and chunks across boundary", func(t *testing.T) {
		ids := make([]string, 0, 1205)
		for i := 0; i < 1050; i++ {
			ids = append(ids, fmt.Sprintf("id-%04d", i))
			if i%10 == 0 {
				ids = append(ids, fmt.Sprintf("id-%04d", i), "")
			}
		}
		var batchSizes []int
		var flattened []string
		err := forEachIDBatch(ids, authzInBatchSize, func(batch []string) error {
			batchSizes = append(batchSizes, len(batch))
			flattened = append(flattened, batch...)
			return nil
		})
		if err != nil {
			t.Fatalf("forEachIDBatch: %v", err)
		}
		wantSizes := []int{500, 500, 50}
		if len(batchSizes) != len(wantSizes) {
			t.Fatalf("batchSizes = %v, want %v", batchSizes, wantSizes)
		}
		for i, want := range wantSizes {
			if batchSizes[i] != want {
				t.Fatalf("batchSizes[%d] = %d, want %d", i, batchSizes[i], want)
			}
		}
		if len(flattened) != 1050 || flattened[0] != "id-0000" || flattened[1049] != "id-1049" {
			t.Fatalf("unexpected flattened output: len=%d first=%q last=%q", len(flattened), flattened[0], flattened[len(flattened)-1])
		}
	})

	t.Run("stops on first callback error", func(t *testing.T) {
		ids := make([]string, 600)
		for i := range ids {
			ids[i] = fmt.Sprintf("id-%04d", i)
		}
		wantErr := errors.New("batch boom")
		calls := 0
		err := forEachIDBatch(ids, authzInBatchSize, func([]string) error {
			calls++
			return wantErr
		})
		if !errors.Is(err, wantErr) || calls != 1 {
			t.Fatalf("got err=%v calls=%d, want err=%v calls=1", err, calls, wantErr)
		}
	})
}

func TestScopeStoreSubjectChunkedBatchingAcross560PrincipalsAndKBs(t *testing.T) {
	db := openScopeStoreTestDB(t)
	ctx := context.Background()
	tenantID := "tenant-chunked"
	userID := "u-heavy"

	if err := db.Create(&models.Membership{TenantID: tenantID, UserID: userID, Role: "member"}).Error; err != nil {
		t.Fatalf("seed membership: %v", err)
	}

	const count = 560 // > authzInBatchSize (500)
	depts := make([]models.Department, 0, count)
	deptMembers := make([]models.DepartmentMember, 0, count)
	groupMembers := make([]models.SCIMGroupMember, 0, count)
	kbs := make([]models.KnowledgeBase, 0, count+4)
	folders := make([]models.Folder, 0, count*2)
	folderACLs := make([]models.FolderACLEntry, 0, count+4)
	docs := make([]models.Document, 0, count+4)
	sourceACLs := make([]models.DocumentSourceACL, 0, 6)

	for i := 0; i < count; i++ {
		deptID := fmt.Sprintf("dept-%04d", i)
		grpID := fmt.Sprintf("grp-%04d", i)
		kbID := fmt.Sprintf("kb-%04d", i)
		rootFldID := fmt.Sprintf("fld-root-%04d", i)
		childFldID := fmt.Sprintf("fld-child-%04d", i)
		// Reverse path prefix across KBs so post-batch sorting is genuinely exercised.
		rootPath := fmt.Sprintf("/z-%04d/", count-1-i)
		childPath := fmt.Sprintf("/z-%04d/sub/", count-1-i)

		depts = append(depts, models.Department{
			ID: deptID, TenantID: tenantID, Name: deptID, Path: "/" + deptID + "/", Depth: 1,
		})
		deptMembers = append(deptMembers, models.DepartmentMember{
			TenantID: tenantID, DepartmentID: deptID, UserID: userID,
		})
		groupMembers = append(groupMembers, models.SCIMGroupMember{
			TenantID: tenantID, GroupID: grpID, UserID: userID,
		})
		kbs = append(kbs, models.KnowledgeBase{
			ID: kbID, TenantID: tenantID, OwnerID: "owner-1", Name: kbID,
		})
		folders = append(folders,
			models.Folder{ID: rootFldID, TenantID: tenantID, KnowledgeBaseID: kbID, Name: "root", Path: rootPath, Depth: 1},
			models.Folder{ID: childFldID, TenantID: tenantID, KnowledgeBaseID: kbID, Name: "child", Path: childPath, Depth: 2},
		)

		// Spread folder grants across user, batch-2 dept, and batch-2 group, with deliberate overlaps on kb-0550.
		switch {
		case i == 550:
			// Granted by user (viewer), batch-2 dept (editor), AND batch-2 group (viewer) -> must dedup cleanly and promote writable!
			folderACLs = append(folderACLs,
				models.FolderACLEntry{TenantID: tenantID, KnowledgeBaseID: kbID, FolderID: rootFldID, PrincipalType: models.FolderACLPrincipalUser, PrincipalID: userID, UserID: userID, Role: "viewer"},
				models.FolderACLEntry{TenantID: tenantID, KnowledgeBaseID: kbID, FolderID: rootFldID, PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: deptID, Role: "editor"},
				models.FolderACLEntry{TenantID: tenantID, KnowledgeBaseID: kbID, FolderID: rootFldID, PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: grpID, Role: "viewer"},
			)
		case i%2 == 0:
			folderACLs = append(folderACLs,
				models.FolderACLEntry{TenantID: tenantID, KnowledgeBaseID: kbID, FolderID: rootFldID, PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: deptID, Role: "viewer"},
			)
		default:
			folderACLs = append(folderACLs,
				models.FolderACLEntry{TenantID: tenantID, KnowledgeBaseID: kbID, FolderID: rootFldID, PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: grpID, Role: "viewer"},
			)
		}

		// Mark kb-0555 as source-ACL restricted via an enforced document.
		if i == 555 {
			docs = append(docs, models.Document{
				ID: "doc-restricted-555", TenantID: tenantID, KnowledgeBaseID: kbID, OwnerID: "owner-1",
				Filename: "r555.txt", MimeType: "text/plain", Status: "ready", SourceACLEnforced: true,
			})
		}
	}

	// Extra source-ACL-only KBs granted via user, batch-2 dept (dept-0551), and batch-2 group (grp-0552), plus overlapping grant on kb-src-overlap.
	for _, extra := range []struct {
		kbID          string
		docID         string
		principalType string
		principalID   string
	}{
		{"kb-src-user", "doc-src-user", models.FolderACLPrincipalUser, userID},
		{"kb-src-dept", "doc-src-dept", models.FolderACLPrincipalDepartment, "dept-0551"},
		{"kb-src-group", "doc-src-group", models.FolderACLPrincipalGroup, "grp-0552"},
		{"kb-src-overlap", "doc-src-overlap", models.FolderACLPrincipalUser, userID},
	} {
		kbs = append(kbs, models.KnowledgeBase{ID: extra.kbID, TenantID: tenantID, OwnerID: "owner-1", Name: extra.kbID})
		docs = append(docs, models.Document{
			ID: extra.docID, TenantID: tenantID, KnowledgeBaseID: extra.kbID, OwnerID: "owner-1",
			Filename: extra.docID + ".txt", MimeType: "text/plain", Status: "ready", SourceACLEnforced: true,
		})
		sourceACLs = append(sourceACLs, models.DocumentSourceACL{
			TenantID: tenantID, KnowledgeBaseID: extra.kbID, DocumentID: extra.docID,
			PrincipalType: extra.principalType, PrincipalID: extra.principalID,
		})
	}
	// Duplicate KB discovery grant via dept-0553 and grp-0553 on kb-src-overlap to verify deduplication.
	sourceACLs = append(sourceACLs,
		models.DocumentSourceACL{TenantID: tenantID, KnowledgeBaseID: "kb-src-overlap", DocumentID: "doc-src-overlap", PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: "dept-0553"},
		models.DocumentSourceACL{TenantID: tenantID, KnowledgeBaseID: "kb-src-overlap", DocumentID: "doc-src-overlap", PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: "grp-0553"},
	)

	if err := db.CreateInBatches(&depts, 200).Error; err != nil {
		t.Fatalf("seed depts: %v", err)
	}
	if err := db.CreateInBatches(&deptMembers, 200).Error; err != nil {
		t.Fatalf("seed dept members: %v", err)
	}
	if err := db.CreateInBatches(&groupMembers, 200).Error; err != nil {
		t.Fatalf("seed group members: %v", err)
	}
	if err := db.CreateInBatches(&kbs, 200).Error; err != nil {
		t.Fatalf("seed kbs: %v", err)
	}
	if err := db.CreateInBatches(&folders, 200).Error; err != nil {
		t.Fatalf("seed folders: %v", err)
	}
	if err := db.CreateInBatches(&folderACLs, 200).Error; err != nil {
		t.Fatalf("seed folder acls: %v", err)
	}
	if err := db.CreateInBatches(&docs, 200).Error; err != nil {
		t.Fatalf("seed docs: %v", err)
	}
	if err := db.CreateInBatches(&sourceACLs, 200).Error; err != nil {
		t.Fatalf("seed source acls: %v", err)
	}

	store := NewPostgresScopeStore(db)
	subject, found, err := store.Subject(ctx, tenantID, userID)
	if err != nil || !found {
		t.Fatalf("Subject = (%+v, %v, %v)", subject, found, err)
	}

	if len(subject.EffectiveDepartmentIDs) != count {
		t.Fatalf("EffectiveDepartmentIDs = %d, want %d", len(subject.EffectiveDepartmentIDs), count)
	}
	if len(subject.EffectiveGroupIDs) != count {
		t.Fatalf("EffectiveGroupIDs = %d, want %d", len(subject.EffectiveGroupIDs), count)
	}
	wantTotalKBs := count + 4
	if len(subject.KnowledgeBaseIDs) != wantTotalKBs {
		t.Fatalf("KnowledgeBaseIDs = %d, want %d", len(subject.KnowledgeBaseIDs), wantTotalKBs)
	}
	// Verify KB IDs have no duplicates.
	kbSeen := make(map[string]struct{}, len(subject.KnowledgeBaseIDs))
	for _, id := range subject.KnowledgeBaseIDs {
		if _, dup := kbSeen[id]; dup {
			t.Fatalf("duplicate KB ID in Subject: %s", id)
		}
		kbSeen[id] = struct{}{}
	}

	// Verify folder scopes across both batches (kb-0000 and kb-0550) include both root and descendant child folder.
	for _, idx := range []int{0, 500, 550, 559} {
		kbID := fmt.Sprintf("kb-%04d", idx)
		access, ok := subject.FolderScopes[kbID]
		if !ok {
			t.Fatalf("missing FolderScope for %s", kbID)
		}
		wantChild := fmt.Sprintf("fld-child-%04d", idx)
		wantRoot := fmt.Sprintf("fld-root-%04d", idx)
		if len(access.FolderIDs) != 2 || access.FolderIDs[0] != wantChild || access.FolderIDs[1] != wantRoot {
			t.Fatalf("FolderScopes[%s].FolderIDs = %v, want [%s %s]", kbID, access.FolderIDs, wantChild, wantRoot)
		}
	}
	// kb-0550 has editor grant from batch-2 dept-0550 -> must appear in WritableFolderIDs with both root & child.
	if writable := subject.WritableFolderIDs["kb-0550"]; len(writable) != 2 {
		t.Fatalf("WritableFolderIDs[kb-0550] = %v, want 2 folders", writable)
	}
	// Source-ACL-only KBs from user, batch-2 dept, batch-2 group, and overlap must all be present.
	for _, kbID := range []string{"kb-src-user", "kb-src-dept", "kb-src-group", "kb-src-overlap"} {
		if !subject.SourceACLOnlyKBs[kbID] {
			t.Fatalf("expected %s in SourceACLOnlyKBs", kbID)
		}
		if !subject.SourceACLRestrictedKBs[kbID] {
			t.Fatalf("expected %s in SourceACLRestrictedKBs", kbID)
		}
	}
	// kb-0555 (batch 2 of sourceACLRestrictedKnowledgeBases) must be flagged restricted.
	if !subject.SourceACLRestrictedKBs["kb-0555"] {
		t.Fatal("expected kb-0555 in SourceACLRestrictedKBs across batch boundary")
	}
}

func TestScopeStoreResolveResourceFoldersAndAccessChunked560(t *testing.T) {
	db := openScopeStoreTestDB(t)
	ctx := context.Background()
	tenantID := "tenant-res"
	kbID := "kb-1"
	userID := "u-reader"

	if err := db.Create(&models.KnowledgeBase{ID: kbID, TenantID: tenantID, OwnerID: "owner-1", Name: "KB"}).Error; err != nil {
		t.Fatalf("seed kb: %v", err)
	}

	const total = 560 // > authzInBatchSize (500)
	docs := make([]models.Document, 0, total+2)
	versions := make([]models.DocumentVersion, 0, total+2)
	chunks := make([]models.Chunk, 0, total+2)
	sourceACLs := make([]models.DocumentSourceACL, 0, total)

	chunkIDs := make([]string, 0, total+10)
	docIDs := make([]string, 0, total+10)
	deptIDs := make([]string, total)
	groupIDs := make([]string, total)
	for i := 0; i < total; i++ {
		deptIDs[i] = fmt.Sprintf("dept-%04d", i)
		groupIDs[i] = fmt.Sprintf("grp-%04d", i)
	}

	for i := 0; i < total; i++ {
		docID := fmt.Sprintf("doc-%04d", i)
		verID := fmt.Sprintf("ver-%04d", i)
		chunkID := fmt.Sprintf("chk-%04d", i)
		fldID := fmt.Sprintf("fld-%04d", i)

		docs = append(docs, models.Document{
			ID: docID, TenantID: tenantID, KnowledgeBaseID: kbID, OwnerID: "owner-1",
			Filename: docID + ".txt", MimeType: "text/plain", Status: "ready",
			LatestVersionID: verID, FolderID: fldID, SourceACLEnforced: true,
		})
		versions = append(versions, models.DocumentVersion{
			ID: verID, DocumentID: docID, TenantID: tenantID, KnowledgeBaseID: kbID,
			Version: 1, ContentHash: "h", SourceObjectKey: "k", Status: "ready",
		})
		chunks = append(chunks, models.Chunk{
			ID: chunkID, TenantID: tenantID, KnowledgeBaseID: kbID, DocumentVersionID: verID,
			Ordinal: 1, Content: "hello", ContentHash: "h",
		})
		docIDs = append(docIDs, docID)
		chunkIDs = append(chunkIDs, chunkID)
		if i%100 == 0 {
			// Inject duplicate IDs to confirm deduplication.
			docIDs = append(docIDs, docID)
			chunkIDs = append(chunkIDs, chunkID)
		}

		// Grant pattern across all 3 principal axes and both batch 1 and batch 2:
		// i%4 == 0: user grant
		// i%4 == 1: department grant (using deptIDs[i], so i >= 500 hits inner batch 2 AND outer batch 2!)
		// i%4 == 2: group grant (using groupIDs[i], so i >= 500 hits inner batch 2 AND outer batch 2!)
		// i%4 == 3: NO grant (must stay SourceACLAllowed == false!)
		switch i % 4 {
		case 0:
			sourceACLs = append(sourceACLs, models.DocumentSourceACL{
				TenantID: tenantID, KnowledgeBaseID: kbID, DocumentID: docID,
				PrincipalType: models.FolderACLPrincipalUser, PrincipalID: userID,
			})
			if i == 520 {
				// Overlapping dept+group grant on same doc to test deduplication.
				sourceACLs = append(sourceACLs,
					models.DocumentSourceACL{TenantID: tenantID, KnowledgeBaseID: kbID, DocumentID: docID, PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: deptIDs[520]},
					models.DocumentSourceACL{TenantID: tenantID, KnowledgeBaseID: kbID, DocumentID: docID, PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: groupIDs[520]},
				)
			}
		case 1:
			sourceACLs = append(sourceACLs, models.DocumentSourceACL{
				TenantID: tenantID, KnowledgeBaseID: kbID, DocumentID: docID,
				PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: deptIDs[i],
			})
		case 2:
			sourceACLs = append(sourceACLs, models.DocumentSourceACL{
				TenantID: tenantID, KnowledgeBaseID: kbID, DocumentID: docID,
				PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: groupIDs[i],
			})
		}
	}

	// Add a soft-deleted document and a superseded chunk to verify they are excluded.
	deletedAt := time.Now().UTC()
	docs = append(docs, models.Document{
		ID: "doc-deleted", TenantID: tenantID, KnowledgeBaseID: kbID, OwnerID: "owner-1",
		Filename: "del.txt", MimeType: "text/plain", Status: "ready",
		LatestVersionID: "ver-deleted", FolderID: "fld-deleted", DeletedAt: &deletedAt,
	})
	versions = append(versions, models.DocumentVersion{
		ID: "ver-deleted", DocumentID: "doc-deleted", TenantID: tenantID, KnowledgeBaseID: kbID,
		Version: 1, ContentHash: "h", SourceObjectKey: "k", Status: "ready",
	})
	chunks = append(chunks, models.Chunk{
		ID: "chk-deleted", TenantID: tenantID, KnowledgeBaseID: kbID, DocumentVersionID: "ver-deleted",
		Ordinal: 1, Content: "gone", ContentHash: "h",
	})
	docIDs = append(docIDs, "doc-deleted")
	chunkIDs = append(chunkIDs, "chk-deleted")

	if err := db.CreateInBatches(&docs, 200).Error; err != nil {
		t.Fatalf("seed docs: %v", err)
	}
	if err := db.CreateInBatches(&versions, 200).Error; err != nil {
		t.Fatalf("seed versions: %v", err)
	}
	if err := db.CreateInBatches(&chunks, 200).Error; err != nil {
		t.Fatalf("seed chunks: %v", err)
	}
	if err := db.CreateInBatches(&sourceACLs, 200).Error; err != nil {
		t.Fatalf("seed source acls: %v", err)
	}

	store := NewPostgresScopeStore(db)

	// 1. ResolveResourceFolders across 560+ chunks & docs.
	chunkFolders, docFolders, err := store.ResolveResourceFolders(ctx, tenantID, chunkIDs, docIDs)
	if err != nil {
		t.Fatalf("ResolveResourceFolders: %v", err)
	}
	if len(chunkFolders) != total || len(docFolders) != total {
		t.Fatalf("ResolveResourceFolders counts = (chunks=%d, docs=%d), want (%d, %d)", len(chunkFolders), len(docFolders), total, total)
	}
	if _, ok := docFolders["doc-deleted"]; ok {
		t.Fatal("soft-deleted document must not resolve")
	}
	if _, ok := chunkFolders["chk-deleted"]; ok {
		t.Fatal("chunk of soft-deleted document must not resolve")
	}
	for _, idx := range []int{0, 499, 500, 559} {
		wantFld := fmt.Sprintf("fld-%04d", idx)
		if got := chunkFolders[fmt.Sprintf("chk-%04d", idx)]; got != wantFld {
			t.Fatalf("chunkFolders[chk-%04d] = %q, want %q", idx, got, wantFld)
		}
		if got := docFolders[fmt.Sprintf("doc-%04d", idx)]; got != wantFld {
			t.Fatalf("docFolders[doc-%04d] = %q, want %q", idx, got, wantFld)
		}
	}

	// 2. ResolveResourceAccess across 560 enforced docs x (user + 560 depts + 560 groups).
	scope := AuthorizationScope{
		TenantID:               tenantID,
		SubjectID:              userID,
		EffectiveDepartmentIDs: deptIDs,
		EffectiveGroupIDs:      groupIDs,
	}
	chunkMeta, docMeta, err := store.ResolveResourceAccess(ctx, scope, chunkIDs, docIDs)
	if err != nil {
		t.Fatalf("ResolveResourceAccess: %v", err)
	}
	if len(chunkMeta) != total || len(docMeta) != total {
		t.Fatalf("ResolveResourceAccess counts = (chunks=%d, docs=%d), want (%d, %d)", len(chunkMeta), len(docMeta), total, total)
	}
	for i := 0; i < total; i++ {
		wantAllowed := i%4 != 3
		wantFld := fmt.Sprintf("fld-%04d", i)
		dm := docMeta[fmt.Sprintf("doc-%04d", i)]
		if dm.KnowledgeBaseID != kbID || dm.FolderID != wantFld || !dm.SourceACLEnforced || dm.SourceACLAllowed != wantAllowed {
			t.Fatalf("docMeta[doc-%04d] = %+v, want kb=%s fld=%s enforced=true allowed=%v", i, dm, kbID, wantFld, wantAllowed)
		}
		cm := chunkMeta[fmt.Sprintf("chk-%04d", i)]
		if cm.KnowledgeBaseID != kbID || cm.FolderID != wantFld || !cm.SourceACLEnforced || cm.SourceACLAllowed != wantAllowed {
			t.Fatalf("chunkMeta[chk-%04d] = %+v, want kb=%s fld=%s enforced=true allowed=%v", i, cm, kbID, wantFld, wantAllowed)
		}
	}
}

type scopeFakePGRecorder struct {
	begins     int
	commits    int
	rollbacks  int
	setConfigs int
	queries    int
	deptRows   int
}

func (r *scopeFakePGRecorder) reset() {
	r.begins = 0
	r.commits = 0
	r.rollbacks = 0
	r.setConfigs = 0
	r.queries = 0
}

type scopeFakePGConnector struct{ rec *scopeFakePGRecorder }

func (c *scopeFakePGConnector) Connect(context.Context) (driver.Conn, error) {
	return &scopeFakePGConn{rec: c.rec}, nil
}
func (c *scopeFakePGConnector) Driver() driver.Driver { return &scopeFakePGDriver{rec: c.rec} }

type scopeFakePGDriver struct{ rec *scopeFakePGRecorder }

func (d *scopeFakePGDriver) Open(string) (driver.Conn, error) {
	return &scopeFakePGConn{rec: d.rec}, nil
}

type scopeFakePGConn struct{ rec *scopeFakePGRecorder }

func (c *scopeFakePGConn) Prepare(string) (driver.Stmt, error) { return scopeFakePGStmt{}, nil }
func (c *scopeFakePGConn) Close() error                        { return nil }
func (c *scopeFakePGConn) Begin() (driver.Tx, error) {
	c.rec.begins++
	return &scopeFakePGTx{rec: c.rec}, nil
}
func (c *scopeFakePGConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.rec.begins++
	return &scopeFakePGTx{rec: c.rec}, nil
}
func (c *scopeFakePGConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if strings.Contains(query, "set_config") {
		c.rec.setConfigs++
	}
	return driver.RowsAffected(1), nil
}
func (c *scopeFakePGConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.rec.queries++
	if strings.Contains(query, "department_members") && c.rec.deptRows > 0 {
		return &scopeFakeDeptMemberRows{total: c.rec.deptRows}, nil
	}
	return &scopeFakeEmptyRows{}, nil
}

type scopeFakePGTx struct{ rec *scopeFakePGRecorder }

func (tx *scopeFakePGTx) Commit() error   { tx.rec.commits++; return nil }
func (tx *scopeFakePGTx) Rollback() error { tx.rec.rollbacks++; return nil }

type scopeFakePGStmt struct{}

func (scopeFakePGStmt) Close() error  { return nil }
func (scopeFakePGStmt) NumInput() int { return -1 }
func (scopeFakePGStmt) Exec([]driver.Value) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}
func (scopeFakePGStmt) Query([]driver.Value) (driver.Rows, error) { return &scopeFakeEmptyRows{}, nil }

type scopeFakeEmptyRows struct{}

func (*scopeFakeEmptyRows) Columns() []string         { return []string{"id"} }
func (*scopeFakeEmptyRows) Close() error              { return nil }
func (*scopeFakeEmptyRows) Next([]driver.Value) error { return io.EOF }

type scopeFakeDeptMemberRows struct {
	total int
	idx   int
}

func (*scopeFakeDeptMemberRows) Columns() []string {
	return []string{"tenant_id", "department_id", "user_id"}
}
func (*scopeFakeDeptMemberRows) Close() error { return nil }
func (r *scopeFakeDeptMemberRows) Next(dest []driver.Value) error {
	if r.idx >= r.total {
		return io.EOF
	}
	dest[0] = "tenant-batch"
	dest[1] = fmt.Sprintf("dept-%04d", r.idx)
	dest[2] = "user-1"
	r.idx++
	return nil
}

func TestScopeStoreMultiBatchRunsInSingleEnforceTransaction(t *testing.T) {
	if err := tenantdb.ConfigureRLSMode(string(tenantdb.RLSModeEnforce)); err != nil {
		t.Fatalf("configure enforce mode: %v", err)
	}
	defer func() { _ = tenantdb.ConfigureRLSMode(string(tenantdb.RLSModeShadow)) }()

	rec := &scopeFakePGRecorder{}
	sqlDB := sql.OpenDB(&scopeFakePGConnector{rec: rec})
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 sqlDB,
		PreferSimpleProtocol: true,
	}), &gorm.Config{
		DisableAutomaticPing:   true,
		SkipDefaultTransaction: true,
		Logger:                 logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open fake postgres db: %v", err)
	}
	tenantdb.InstallOperationTxCallbacks(db)

	store := NewPostgresScopeStore(db)
	for _, table := range []string{
		"folders",
		"folder_acl_entries",
		"documents",
		"document_source_acls",
		"departments",
		"department_members",
	} {
		store.tables.present.Store(table, struct{}{})
	}

	const count = 600 // > authzInBatchSize (500) -> 2 batches per list
	ids := make([]string, count)
	for i := 0; i < count; i++ {
		ids[i] = fmt.Sprintf("id-%04d", i)
	}
	ctx := tenantdb.WithTenant(context.Background(), "tenant-batch")

	// 1. folderScopeSubject: 1 user query + 2 dept batches + 2 group batches -> 5 queries in 1 tx.
	rec.reset()
	if _, _, _, err := store.folderScopeSubject(ctx, "tenant-batch", "user-1", ids, ids, nil); err != nil {
		t.Fatalf("folderScopeSubject: %v", err)
	}
	if rec.begins != 1 || rec.commits != 1 || rec.setConfigs != 1 || rec.queries != 5 {
		t.Fatalf("folderScopeSubject tx counts = %+v, want begins=1 commits=1 setConfigs=1 queries=5", rec)
	}

	// 2. sourceACLRestrictedKnowledgeBases: 2 KB batches -> 2 queries in 1 tx.
	rec.reset()
	if _, err := store.sourceACLRestrictedKnowledgeBases(ctx, "tenant-batch", ids); err != nil {
		t.Fatalf("sourceACLRestrictedKnowledgeBases: %v", err)
	}
	if rec.begins != 1 || rec.commits != 1 || rec.setConfigs != 1 || rec.queries != 2 {
		t.Fatalf("sourceACLRestrictedKnowledgeBases tx counts = %+v, want begins=1 commits=1 setConfigs=1 queries=2", rec)
	}

	// 3. userEffectiveDepartmentIDs: 1 membership query returning 600 rows + 2 dept batches -> 3 queries in 1 tx.
	rec.reset()
	rec.deptRows = count
	if _, err := store.userEffectiveDepartmentIDs(ctx, "tenant-batch", "user-1"); err != nil {
		t.Fatalf("userEffectiveDepartmentIDs: %v", err)
	}
	if rec.begins != 1 || rec.commits != 1 || rec.setConfigs != 1 || rec.queries != 3 {
		t.Fatalf("userEffectiveDepartmentIDs tx counts = %+v, want begins=1 commits=1 setConfigs=1 queries=3", rec)
	}
}
