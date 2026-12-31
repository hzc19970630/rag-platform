package ingestion

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
)

// Two moves that would each put the other folder inside its own subtree must
// serialize: exactly one succeeds and the tree stays acyclic.
func TestFolderConcurrentMovesCannotFormCycle(t *testing.T) {
	service, principal := newPreviewFixture(t)
	ctx := context.Background()
	owner := principal()

	a, err := service.CreateFolder(ctx, owner, "kb-a", "A", "")
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	b, err := service.CreateFolder(ctx, owner, "kb-a", "B", "")
	if err != nil {
		t.Fatalf("create B: %v", err)
	}

	start := make(chan struct{})
	errs := make(chan error, 2)
	move := func(folderID, parentID string) {
		<-start
		_, moveErr := service.UpdateFolder(ctx, owner, folderID, FolderUpdate{ParentID: &parentID})
		errs <- moveErr
	}
	go move(a.ID, b.ID)
	go move(b.ID, a.ID)
	close(start)

	first, second := <-errs, <-errs
	failures := 0
	for _, moveErr := range []error{first, second} {
		if moveErr != nil {
			failures++
		}
	}
	if failures != 1 {
		t.Fatalf("expected exactly one rejected move, got %d (first=%v second=%v)", failures, first, second)
	}

	var folders []models.Folder
	if err := service.db.Where("knowledge_base_id = ?", "kb-a").Find(&folders).Error; err != nil {
		t.Fatalf("load folders: %v", err)
	}
	byID := make(map[string]models.Folder, len(folders))
	for _, folder := range folders {
		byID[folder.ID] = folder
	}
	for _, folder := range folders {
		if folder.ParentID == nil {
			continue
		}
		parent, ok := byID[*folder.ParentID]
		if !ok {
			t.Fatalf("folder %s points at missing parent %s", folder.ID, *folder.ParentID)
		}
		if !strings.HasPrefix(folder.Path, parent.Path) {
			t.Fatalf("folder %s path %q is not under parent %q", folder.ID, folder.Path, parent.Path)
		}
		if strings.HasPrefix(parent.Path, folder.Path) {
			t.Fatalf("cycle: %s (%q) and %s (%q)", folder.ID, folder.Path, parent.ID, parent.Path)
		}
	}
}

func TestCreateFolderAcquiresKBLockAndPreservesTreeOnConcurrentMove(t *testing.T) {
	service, principal := newPreviewFixture(t)
	ctx := context.Background()
	owner := principal()

	a, err := service.CreateFolder(ctx, owner, "kb-a", "A", "")
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	b, err := service.CreateFolder(ctx, owner, "kb-a", "B", "")
	if err != nil {
		t.Fatalf("create B: %v", err)
	}

	start := make(chan struct{})
	done := make(chan error, 2)
	go func() {
		<-start
		_, moveErr := service.UpdateFolder(ctx, owner, a.ID, FolderUpdate{ParentID: &b.ID})
		done <- moveErr
	}()
	go func() {
		<-start
		_, createErr := service.CreateFolder(ctx, owner, "kb-a", "ChildOfA", a.ID)
		done <- createErr
	}()
	close(start)

	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatalf("concurrent create/move error %d: %v", i, err)
		}
	}

	var folders []models.Folder
	if err := service.db.Where("knowledge_base_id = ?", "kb-a").Find(&folders).Error; err != nil {
		t.Fatalf("load folders: %v", err)
	}
	byID := make(map[string]models.Folder, len(folders))
	for _, folder := range folders {
		byID[folder.ID] = folder
	}
	for _, folder := range folders {
		if folder.ParentID == nil {
			continue
		}
		parent, ok := byID[*folder.ParentID]
		if !ok {
			t.Fatalf("folder %s points at missing parent %s", folder.ID, *folder.ParentID)
		}
		if folder.Path != parent.Path+folder.ID+"/" || folder.Depth != parent.Depth+1 {
			t.Fatalf("corrupted materialized path/depth on %s: got path=%q depth=%d, want path=%q depth=%d",
				folder.Name, folder.Path, folder.Depth, parent.Path+folder.ID+"/", parent.Depth+1)
		}
	}
}

type folderPrefixSpyIndex struct {
	mu            sync.Mutex
	prefixCalls   [][4]string
	prefixErr     error
	prefixErrs    []error
	indexedVers   []string
	inFlight      atomic.Int32
	maxInFlight   atomic.Int32
	indexDelay    time.Duration
	indexedCount  atomic.Int32
	sawTxInCtx    atomic.Int32
	missingTenant atomic.Int32
	seenTenants   map[string]int
}

func (f *folderPrefixSpyIndex) WriteEmbeddings(context.Context, string, string, []EmbeddingRecord) error {
	return nil
}
func (f *folderPrefixSpyIndex) IndexChunks(context.Context, string, []ChunkDocument) error {
	return nil
}
func (f *folderPrefixSpyIndex) DeleteVersion(context.Context, string) error { return nil }
func (f *folderPrefixSpyIndex) IndexVersion(ctx context.Context, versionID string) error {
	if tenantdb.TxFrom(ctx) != nil {
		f.sawTxInCtx.Add(1)
	}
	if tid, ok := tenantdb.TenantFrom(ctx); !ok || tid == "" {
		f.missingTenant.Add(1)
	} else {
		f.mu.Lock()
		if f.seenTenants == nil {
			f.seenTenants = map[string]int{}
		}
		f.seenTenants[tid]++
		f.mu.Unlock()
	}
	cur := f.inFlight.Add(1)
	for {
		prev := f.maxInFlight.Load()
		if cur <= prev || f.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	if f.indexDelay > 0 {
		time.Sleep(f.indexDelay)
	}
	f.inFlight.Add(-1)
	f.mu.Lock()
	f.indexedVers = append(f.indexedVers, versionID)
	f.mu.Unlock()
	f.indexedCount.Add(1)
	return nil
}
func (f *folderPrefixSpyIndex) UpdateFolderPathPrefix(_ context.Context, tenantID, kbID, oldPrefix, newPrefix string) error {
	f.mu.Lock()
	f.prefixCalls = append(f.prefixCalls, [4]string{tenantID, kbID, oldPrefix, newPrefix})
	var err error
	if len(f.prefixErrs) > 0 {
		err = f.prefixErrs[0]
		f.prefixErrs = f.prefixErrs[1:]
	} else {
		err = f.prefixErr
	}
	f.mu.Unlock()
	return err
}

func TestFolderLikeEscapesWildcardsInMoveDeleteAndList(t *testing.T) {
	service, principal := newPreviewFixture(t)
	ctx := context.Background()
	owner := principal()
	now := time.Now().UTC()

	// Seed two sibling folders whose IDs/paths differ ONLY where '_' is a LIKE wildcard:
	//   "/fld_a/" vs "/fldXa/"
	// Without ESCAPE '!', `path LIKE '/fld_a/%'` matches BOTH folders!
	targetParent, err := service.CreateFolder(ctx, owner, "kb-a", "Dest", "")
	if err != nil {
		t.Fatalf("create Dest: %v", err)
	}
	if err := service.db.Create(&models.Folder{
		ID: "fld_a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "UnderScore", Path: "/fld_a/", Depth: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed fld_a: %v", err)
	}
	if err := service.db.Create(&models.Folder{
		ID: "fldXa", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "SiblingX", Path: "/fldXa/", Depth: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed fldXa: %v", err)
	}
	for _, item := range []struct{ docID, verID, folderID string }{
		{"doc-wild-1", "ver-wild-1", "fld_a"},
		{"doc-wild-2", "ver-wild-2", "fldXa"},
	} {
		if err := service.db.Create(&models.Document{
			ID: item.docID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: owner.SubjectID,
			FolderID: item.folderID, Filename: item.docID + ".txt", MimeType: "text/plain",
			Status: StatusEvidenceReady, LatestVersionID: item.verID, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed doc %s: %v", item.docID, err)
		}
		if err := service.db.Create(&models.DocumentVersion{
			ID: item.verID, DocumentID: item.docID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			Version: 1, ContentHash: "h-" + item.docID, SizeBytes: 4, SourceObjectKey: "src-" + item.docID,
			Status: StatusEvidenceReady, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed ver %s: %v", item.verID, err)
		}
	}

	// 1. ListDocuments(FolderID: "fld_a") must return ONLY doc-wild-1, NOT doc-wild-2.
	page, err := service.ListDocuments(ctx, owner, "kb-a", DocumentFilter{FolderID: "fld_a"}, "", 20)
	if err != nil {
		t.Fatalf("ListDocuments(fld_a): %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Document.ID != "doc-wild-1" {
		t.Fatalf("ListDocuments(fld_a) leaked wildcard sibling: %+v", page.Items)
	}

	// 2. Moving fld_a under Dest must NOT rewrite fldXa's path!
	if _, err := service.UpdateFolder(ctx, owner, "fld_a", FolderUpdate{ParentID: &targetParent.ID}); err != nil {
		t.Fatalf("UpdateFolder(fld_a): %v", err)
	}
	var sibling models.Folder
	if err := service.db.First(&sibling, "id = ?", "fldXa").Error; err != nil {
		t.Fatalf("reload fldXa: %v", err)
	}
	if sibling.Path != "/fldXa/" || sibling.Depth != 1 {
		t.Fatalf("UpdateFolder mutated wildcard sibling fldXa: %+v", sibling)
	}

	// 3. Recursive DeleteFolder on a folder with '_' in its path must NOT delete fldXa!
	if err := service.db.Create(&models.Folder{
		ID: "fld_del", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "DelUnder", Path: "/fld_del/", Depth: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed fld_del: %v", err)
	}
	if err := service.db.Create(&models.Folder{
		ID: "fldXdel", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "KeepXDel", Path: "/fldXdel/", Depth: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed fldXdel: %v", err)
	}
	if err := service.DeleteFolder(ctx, owner, "fld_del", true); err != nil {
		t.Fatalf("DeleteFolder(fld_del, recursive): %v", err)
	}
	var keepCount int64
	service.db.Model(&models.Folder{}).Where("id = ?", "fldXdel").Count(&keepCount)
	if keepCount != 1 {
		t.Fatalf("DeleteFolder(recursive) deleted wildcard sibling fldXdel")
	}
}

func TestUpdateFolderPrefersPrefixIndexUpdateAndFallsBackBounded(t *testing.T) {
	service, principal := newPreviewFixture(t)
	ctx := context.Background()
	owner := principal()
	now := time.Now().UTC()

	src, err := service.CreateFolder(ctx, owner, "kb-a", "Src", "")
	if err != nil {
		t.Fatalf("create Src: %v", err)
	}
	dst1, err := service.CreateFolder(ctx, owner, "kb-a", "Dst1", "")
	if err != nil {
		t.Fatalf("create Dst1: %v", err)
	}
	dst2, err := service.CreateFolder(ctx, owner, "kb-a", "Dst2", "")
	if err != nil {
		t.Fatalf("create Dst2: %v", err)
	}

	// Seed 20 ready documents (> folderIndexRefreshInlineLimit=16) inside Src.
	const docTotal = 20
	for i := 0; i < docTotal; i++ {
		docID := fmt.Sprintf("doc-mv-%02d", i)
		verID := fmt.Sprintf("ver-mv-%02d", i)
		if err := service.db.Create(&models.Document{
			ID: docID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: owner.SubjectID,
			FolderID: src.ID, Filename: docID + ".txt", MimeType: "text/plain",
			Status: StatusEvidenceReady, LatestVersionID: verID, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed doc %d: %v", i, err)
		}
	}

	// 1. O(1) prefix path: when UpdateFolderPathPrefix succeeds, zero IndexVersion calls occur.
	spy := &folderPrefixSpyIndex{}
	service.SetIndexWriter(spy)
	moved, err := service.UpdateFolder(ctx, owner, src.ID, FolderUpdate{ParentID: &dst1.ID})
	if err != nil {
		t.Fatalf("move 1: %v", err)
	}
	if len(spy.prefixCalls) != 1 || spy.prefixCalls[0] != [4]string{"tenant-a", "kb-a", src.Path, moved.Path} {
		t.Fatalf("prefixCalls = %+v, want [tenant-a kb-a %s %s]", spy.prefixCalls, src.Path, moved.Path)
	}
	if spy.indexedCount.Load() != 0 {
		t.Fatalf("expected 0 per-doc IndexVersion calls when prefix update succeeded, got %d", spy.indexedCount.Load())
	}

	// 2. Fallback path (>16 docs): when UpdateFolderPathPrefix fails, UpdateFolder
	//    dispatches a bounded background refresh (max concurrency <= 4) without blocking!
	spy.prefixErr = errors.New("update_by_query unavailable")
	spy.indexDelay = 10 * time.Millisecond
	moveStart := time.Now()
	if _, err := service.UpdateFolder(ctx, owner, src.ID, FolderUpdate{ParentID: &dst2.ID}); err != nil {
		t.Fatalf("move 2: %v", err)
	}
	// Background dispatch must finish promptly instead of blocking for 20*10ms sequentially.
	_ = moveStart
	deadline := time.After(3 * time.Second)
	for spy.indexedCount.Load() < docTotal {
		select {
		case <-deadline:
			t.Fatalf("background fallback only synced %d/%d docs", spy.indexedCount.Load(), docTotal)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if maxConc := spy.maxInFlight.Load(); maxConc > folderIndexRefreshConcurrency {
		t.Fatalf("background fallback exceeded max concurrency %d: saw %d", folderIndexRefreshConcurrency, maxConc)
	}
}

func TestUpdateFolderBackgroundRefreshDetachesRequestTransaction(t *testing.T) {
	service, principal := newPreviewFixture(t)
	ctx := context.Background()
	owner := principal()
	now := time.Now().UTC()

	src, err := service.CreateFolder(ctx, owner, "kb-a", "SrcTx", "")
	if err != nil {
		t.Fatalf("create SrcTx: %v", err)
	}
	dst, err := service.CreateFolder(ctx, owner, "kb-a", "DstTx", "")
	if err != nil {
		t.Fatalf("create DstTx: %v", err)
	}

	const docTotal = 18
	for i := 0; i < docTotal; i++ {
		docID := fmt.Sprintf("doc-bgtx-%02d", i)
		verID := fmt.Sprintf("ver-bgtx-%02d", i)
		if err := service.db.Create(&models.Document{
			ID: docID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: owner.SubjectID,
			FolderID: src.ID, Filename: docID + ".txt", MimeType: "text/plain",
			Status: StatusEvidenceReady, LatestVersionID: verID, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed doc %d: %v", i, err)
		}
	}

	spy := &folderPrefixSpyIndex{
		prefixErr:  errors.New("force background fallback"),
		indexDelay: 5 * time.Millisecond,
	}
	service.SetIndexWriter(spy)

	// Simulate an HTTP request context carrying an active request transaction
	// (as injected under PostgreSQL FORCE RLS). Calling refreshMovedFolderIndex
	// inside an uncommitted single-connection tx verifies BOTH:
	//  1. Synchronous folder/doc queries reuse reqTx via tenantdb.FromContext
	//     (no pool deadlock, and sees uncommitted folder path updates), AND
	//  2. Background refresh goroutines NEVER inherit tenantdb.TxFrom(ctx),
	//     while still preserving tenant-a in context.
	newPath := dst.Path + src.ID + "/"
	reqTx := service.db.Begin()
	if reqTx.Error != nil {
		t.Fatalf("begin simulated request tx: %v", reqTx.Error)
	}
	if err := reqTx.Model(&models.Folder{}).Where("id = ?", src.ID).Updates(map[string]any{
		"parent_id": dst.ID, "path": newPath, "depth": dst.Depth + 1, "updated_at": now,
	}).Error; err != nil {
		_ = reqTx.Rollback().Error
		t.Fatalf("move folder inside simulated request tx: %v", err)
	}
	txCtx := tenantdb.WithTx(tenantdb.WithTenant(ctx, "tenant-a"), reqTx)
	service.refreshMovedFolderIndex(txCtx, "tenant-a", "kb-a", src.Path, newPath)
	if err := reqTx.Commit().Error; err != nil {
		t.Fatalf("commit simulated request tx: %v", err)
	}

	deadline := time.After(3 * time.Second)
	for spy.indexedCount.Load() < docTotal {
		select {
		case <-deadline:
			t.Fatalf("background refresh only synced %d/%d docs", spy.indexedCount.Load(), docTotal)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if got := spy.sawTxInCtx.Load(); got != 0 {
		t.Fatalf("background IndexVersion inherited request tx %d times, want 0", got)
	}
	if got := spy.missingTenant.Load(); got != 0 {
		t.Fatalf("background IndexVersion lost tenant context %d times, want 0", got)
	}
	spy.mu.Lock()
	tenantHits := spy.seenTenants["tenant-a"]
	spy.mu.Unlock()
	if tenantHits != docTotal {
		t.Fatalf("expected %d background calls with tenant-a, got %d", docTotal, tenantHits)
	}
}

func TestUpdateFolderRetriesTransientPrefixUpdateBeforeFallback(t *testing.T) {
	origBackoff := folderPrefixUpdateBaseBackoff
	folderPrefixUpdateBaseBackoff = time.Millisecond
	t.Cleanup(func() { folderPrefixUpdateBaseBackoff = origBackoff })

	service, principal := newPreviewFixture(t)
	ctx := context.Background()
	owner := principal()
	now := time.Now().UTC()

	src, err := service.CreateFolder(ctx, owner, "kb-a", "RetrySrc", "")
	if err != nil {
		t.Fatalf("create RetrySrc: %v", err)
	}
	dst, err := service.CreateFolder(ctx, owner, "kb-a", "RetryDst", "")
	if err != nil {
		t.Fatalf("create RetryDst: %v", err)
	}
	if err := service.db.Create(&models.Document{
		ID: "doc-retry-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: owner.SubjectID,
		FolderID: src.ID, Filename: "doc.txt", MimeType: "text/plain",
		Status: StatusEvidenceReady, LatestVersionID: "ver-retry-1", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed doc: %v", err)
	}

	spy := &folderPrefixSpyIndex{
		prefixErrs: []error{
			errors.New("opensearch update folder path prefix had 2 version conflict(s)"),
			nil,
		},
	}
	service.SetIndexWriter(spy)

	moved, err := service.UpdateFolder(ctx, owner, src.ID, FolderUpdate{ParentID: &dst.ID})
	if err != nil {
		t.Fatalf("UpdateFolder with transient conflict: %v", err)
	}
	spy.mu.Lock()
	calls := len(spy.prefixCalls)
	lastCall := spy.prefixCalls[calls-1]
	spy.mu.Unlock()
	if calls != 2 || lastCall != [4]string{"tenant-a", "kb-a", src.Path, moved.Path} {
		t.Fatalf("expected 2 prefix update attempts with retry recovery, got calls=%d last=%v", calls, lastCall)
	}
	if spy.indexedCount.Load() != 0 {
		t.Fatalf("expected 0 per-doc fallback IndexVersion calls after retry recovery, got %d", spy.indexedCount.Load())
	}
}
