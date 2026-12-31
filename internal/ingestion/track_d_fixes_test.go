package ingestion

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

type readerSpyObjects struct {
	*memoryObjects
	putReaderCalls atomic.Int32
	putCalls       atomic.Int32
	openDelay      time.Duration
}

func (o *readerSpyObjects) Put(ctx context.Context, key string, content []byte, contentType string) error {
	o.putCalls.Add(1)
	return o.memoryObjects.Put(ctx, key, content, contentType)
}

func (o *readerSpyObjects) PutReader(_ context.Context, key string, body io.Reader, sizeBytes int64, _ string) error {
	o.putReaderCalls.Add(1)
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(data)) != sizeBytes {
		return errors.New("streamed size mismatch")
	}
	o.memoryObjects.data[key] = data
	return nil
}

type slowChunkReader struct {
	data  []byte
	pos   int
	delay time.Duration
}

func (r *slowChunkReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	time.Sleep(r.delay)
	end := min(r.pos+2, len(r.data))
	n := copy(p, r.data[r.pos:end])
	r.pos += n
	return n, nil
}

func (r *slowChunkReader) Close() error { return nil }

func (o *readerSpyObjects) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	if o.openDelay > 0 {
		raw, ok := o.memoryObjects.data[key]
		if !ok {
			return nil, apperror.ErrNotFound
		}
		return &slowChunkReader{data: append([]byte(nil), raw...), delay: o.openDelay}, nil
	}
	return o.memoryObjects.Open(ctx, key)
}

// Re-uploading a previous (now cancelled/superseded) version's content must
// create a new version (rollback) rather than returning the old cancelled version.
func TestUploadRollbackToPreviousContentCreatesNewVersion(t *testing.T) {
	service, db, _, principal := newUploadFixture(t, UploadSupport{})
	if err := db.AutoMigrate(&models.Chunk{}, &models.EvidencePackage{}); err != nil {
		t.Fatalf("migrate chunks/packages: %v", err)
	}
	ctx := context.Background()

	v1, err := service.Upload(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a",
		Filename:        "policy.txt",
		MimeType:        "text/plain",
		Content:         []byte("version-one-content"),
		IdempotencyKey:  "rollback-v1",
	})
	if err != nil {
		t.Fatalf("upload v1: %v", err)
	}
	v2, err := service.Upload(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a",
		DocumentID:      v1.Document.ID,
		Filename:        "policy.txt",
		MimeType:        "text/plain",
		Content:         []byte("version-two-content"),
		IdempotencyKey:  "rollback-v2",
	})
	if err != nil {
		t.Fatalf("upload v2: %v", err)
	}
	if v2.Version.Version != 2 {
		t.Fatalf("v2.Version = %d, want 2", v2.Version.Version)
	}

	// Re-uploading active latest version content still deduplicates.
	dupV2, err := service.Upload(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a",
		DocumentID:      v1.Document.ID,
		Filename:        "policy.txt",
		MimeType:        "text/plain",
		Content:         []byte("version-two-content"),
		IdempotencyKey:  "rollback-dup-v2",
	})
	if err != nil {
		t.Fatalf("duplicate v2: %v", err)
	}
	if dupV2.Version.ID != v2.Version.ID {
		t.Fatalf("expected active latest duplicate to reuse v2 (%s), got %s", v2.Version.ID, dupV2.Version.ID)
	}

	// Re-uploading v1's content must create v3 (rollback) instead of returning cancelled v1!
	v3, err := service.Upload(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a",
		DocumentID:      v1.Document.ID,
		Filename:        "policy.txt",
		MimeType:        "text/plain",
		Content:         []byte("version-one-content"),
		IdempotencyKey:  "rollback-v3",
	})
	if err != nil {
		t.Fatalf("rollback v3: %v", err)
	}
	if v3.Version.ID == v1.Version.ID || v3.Version.Version != 3 {
		t.Fatalf("rollback should create v3, got id=%s version=%d", v3.Version.ID, v3.Version.Version)
	}
	var doc models.Document
	if err := db.First(&doc, "id = ?", v1.Document.ID).Error; err != nil {
		t.Fatalf("load doc: %v", err)
	}
	if doc.LatestVersionID != v3.Version.ID {
		t.Fatalf("LatestVersionID = %s, want %s", doc.LatestVersionID, v3.Version.ID)
	}
}

func TestUploadFromReaderStreamsViaReaderObjectStoreAndEnforcesMaxBytes(t *testing.T) {
	service, _, mp, principal := newUploadFixture(t, UploadSupport{})
	spyObjects := &readerSpyObjects{memoryObjects: mp.objects}
	service.objects = spyObjects
	service.maxBytes = 64

	ctx := context.Background()

	payload := []byte("streamed upload body without full RAM read")
	res, err := service.UploadDocumentFromReader(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a",
		Filename:        "streamed.txt",
		MimeType:        "text/plain",
		IdempotencyKey:  "stream-1",
	}, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("UploadDocumentFromReader: %v", err)
	}
	if spyObjects.putReaderCalls.Load() != 1 || spyObjects.putCalls.Load() != 0 {
		t.Fatalf("expected PutReader=1 Put=0, got PutReader=%d Put=%d", spyObjects.putReaderCalls.Load(), spyObjects.putCalls.Load())
	}
	if res.Version.SizeBytes != int64(len(payload)) || res.Version.ContentHash != contentHash(payload) {
		t.Fatalf("unexpected version metadata: %+v", res.Version)
	}
	if got := spyObjects.memoryObjects.data[res.Version.SourceObjectKey]; !bytes.Equal(got, payload) {
		t.Fatalf("stored payload = %q, want %q", string(got), string(payload))
	}

	// Oversized reader fails validation cleanly without writing to object storage.
	if _, err := service.UploadFromReader(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a",
		Filename:        "too-big.txt",
		MimeType:        "text/plain",
		IdempotencyKey:  "stream-big",
	}, bytes.NewReader(bytes.Repeat([]byte("a"), 128))); err == nil || !strings.Contains(err.Error(), "maximum size") {
		t.Fatalf("expected max size error, got %v", err)
	}
	if spyObjects.putReaderCalls.Load() != 1 {
		t.Fatalf("oversized upload must not invoke PutReader")
	}

	// Empty reader fails validation cleanly.
	if _, err := service.UploadFromReader(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a",
		Filename:        "empty.txt",
		MimeType:        "text/plain",
	}, bytes.NewReader(nil)); err == nil {
		t.Fatal("expected error for empty stream")
	}
}

func TestUploadFromReaderAvoidsTempSpoolForSeekableReadersAndFallsBackForNonSeekable(t *testing.T) {
	service, _, mp, principal := newUploadFixture(t, UploadSupport{})
	spyObjects := &readerSpyObjects{memoryObjects: mp.objects}
	service.objects = spyObjects
	service.maxBytes = 256

	var spoolCreates atomic.Int32
	origCreate := createUploadSpool
	createUploadSpool = func() (*os.File, error) {
		spoolCreates.Add(1)
		return origCreate()
	}
	t.Cleanup(func() { createUploadSpool = origCreate })

	ctx := context.Background()

	// 1. Seekable reader (*bytes.Reader, mirroring multipart.File / boundedUploadReadSeeker)
	//    hashes and rewinds in-place with ZERO temporary spool files created.
	seekPayload := []byte("seekable multipart payload without duplicate temp file")
	res1, err := service.UploadFromReader(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a",
		Filename:        "seekable.txt",
		MimeType:        "text/plain",
		IdempotencyKey:  "seekable-no-spool",
	}, bytes.NewReader(seekPayload))
	if err != nil {
		t.Fatalf("UploadFromReader seekable: %v", err)
	}
	if spoolCreates.Load() != 0 {
		t.Fatalf("seekable reader created %d temp spool file(s), want 0", spoolCreates.Load())
	}
	if spyObjects.putReaderCalls.Load() != 1 || spyObjects.putCalls.Load() != 0 {
		t.Fatalf("expected PutReader=1 Put=0, got PutReader=%d Put=%d", spyObjects.putReaderCalls.Load(), spyObjects.putCalls.Load())
	}
	if got := spyObjects.memoryObjects.data[res1.Version.SourceObjectKey]; !bytes.Equal(got, seekPayload) {
		t.Fatalf("stored seekable payload = %q, want %q", string(got), string(seekPayload))
	}

	// 1b. Real disk-backed multipart.File (ReadForm with maxMemory=1 forces Go's
	//     multipart parser to spool once on disk) MUST NOT trigger a second
	//     /tmp/rag-upload-* spool file inside UploadFromReader.
	var mpBuf bytes.Buffer
	mpWriter := multipart.NewWriter(&mpBuf)
	partWriter, err := mpWriter.CreateFormFile("file", "disk-multipart.txt")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	mpPayload := []byte("real multipart.File payload already spooled by net/http")
	if _, err := partWriter.Write(mpPayload); err != nil {
		t.Fatalf("write multipart payload: %v", err)
	}
	if err := mpWriter.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	form, err := multipart.NewReader(&mpBuf, mpWriter.Boundary()).ReadForm(1)
	if err != nil {
		t.Fatalf("ReadForm: %v", err)
	}
	defer func() { _ = form.RemoveAll() }()
	mpFile, err := form.File["file"][0].Open()
	if err != nil {
		t.Fatalf("open multipart.File: %v", err)
	}
	defer mpFile.Close()
	resMP, err := service.UploadFromReader(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a",
		Filename:        "disk-multipart.txt",
		MimeType:        "text/plain",
		IdempotencyKey:  "multipart-file-no-double-spool",
	}, mpFile)
	if err != nil {
		t.Fatalf("UploadFromReader multipart.File: %v", err)
	}
	if spoolCreates.Load() != 0 {
		t.Fatalf("multipart.File upload created %d duplicate temp spool file(s), want 0", spoolCreates.Load())
	}
	if got := spyObjects.memoryObjects.data[resMP.Version.SourceObjectKey]; !bytes.Equal(got, mpPayload) {
		t.Fatalf("stored multipart payload = %q, want %q", string(got), string(mpPayload))
	}

	// 2. Non-seekable io.Reader falls back cleanly to createUploadSpool (1 temp file).
	nonSeekPayload := []byte("non-seekable pipe payload requires temp spool")
	nonSeekReader := struct{ io.Reader }{Reader: bytes.NewReader(nonSeekPayload)}
	res2, err := service.UploadFromReader(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a",
		Filename:        "pipe.txt",
		MimeType:        "text/plain",
		IdempotencyKey:  "non-seekable-spool",
	}, nonSeekReader)
	if err != nil {
		t.Fatalf("UploadFromReader non-seekable: %v", err)
	}
	if spoolCreates.Load() != 1 {
		t.Fatalf("non-seekable reader created %d temp spool file(s), want 1", spoolCreates.Load())
	}
	if spyObjects.putReaderCalls.Load() != 3 {
		t.Fatalf("expected PutReader=3, got %d", spyObjects.putReaderCalls.Load())
	}
	if got := spyObjects.memoryObjects.data[res2.Version.SourceObjectKey]; !bytes.Equal(got, nonSeekPayload) {
		t.Fatalf("stored non-seekable payload = %q, want %q", string(got), string(nonSeekPayload))
	}
}

func TestCompleteUploadSessionRefreshesLeaseDuringSlowHash(t *testing.T) {
	service, db, mp, principal := newUploadFixture(t, UploadSupport{Direct: false, PartSize: 8})
	spyObjects := &readerSpyObjects{memoryObjects: mp.objects, openDelay: 15 * time.Millisecond}
	service.objects = spyObjects

	prevInterval := uploadCompletingLeaseRefresh
	uploadCompletingLeaseRefresh = 12 * time.Millisecond
	t.Cleanup(func() { uploadCompletingLeaseRefresh = prevInterval })

	ctx := context.Background()
	payload := []byte("0123456789abcdef") // 16 bytes -> 8 reads * 15ms = ~120ms hashing
	created, err := service.CreateUploadSession(ctx, principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a",
		Filename:        "large.txt",
		MimeType:        "text/plain",
		SizeBytes:       int64(len(payload)),
		IdempotencyKey:  "slow-hash-session",
	})
	if err != nil {
		t.Fatalf("CreateUploadSession: %v", err)
	}
	if _, err := service.PutUploadPart(ctx, principal, created.Session.ID, 1, bytes.NewReader(payload[:8]), 8); err != nil {
		t.Fatalf("part 1: %v", err)
	}
	if _, err := service.PutUploadPart(ctx, principal, created.Session.ID, 2, bytes.NewReader(payload[8:]), 8); err != nil {
		t.Fatalf("part 2: %v", err)
	}

	beforeComplete := time.Now().UTC()
	res, err := service.CompleteUploadSession(ctx, principal, created.Session.ID, "req-1", "trace-1")
	if err != nil {
		t.Fatalf("CompleteUploadSession with slow hash: %v", err)
	}
	if res.Version.ContentHash != contentHash(payload) {
		t.Fatalf("hash mismatch: %s", res.Version.ContentHash)
	}
	var session models.UploadSession
	if err := db.First(&session, "id = ?", created.Session.ID).Error; err != nil {
		t.Fatalf("load session: %v", err)
	}
	if session.Status != uploadStatusCompleted || !session.UpdatedAt.After(beforeComplete) {
		t.Fatalf("expected completed session with refreshed updated_at, got status=%s updatedAt=%v", session.Status, session.UpdatedAt)
	}
}

func TestMaxFAQPairRunesHonorsTokenAwareChunker(t *testing.T) {
	tokSmall := NewTokenAwareChunker(TokenAwareChunkerOptions{TargetTokens: 200}) // ChunkSize = 400 -> 800
	if got := maxFAQPairRunes(tokSmall); got != 800 {
		t.Fatalf("maxFAQPairRunes(TargetTokens=200) = %d, want 800", got)
	}
	tokLarge := NewTokenAwareChunker(TokenAwareChunkerOptions{ChunkSize: 1200}) // 2400
	if got := maxFAQPairRunes(tokLarge); got != 2400 {
		t.Fatalf("maxFAQPairRunes(ChunkSize=1200) = %d, want 2400", got)
	}
	tokTiny := NewTokenAwareChunker(TokenAwareChunkerOptions{TargetTokens: 100}) // 400 -> floor 600
	if got := maxFAQPairRunes(tokTiny); got != 600 {
		t.Fatalf("maxFAQPairRunes(TargetTokens=100) = %d, want 600", got)
	}
	runeCh := NewRuneChunker(RuneChunkerOptions{Size: 500})
	if got := maxFAQPairRunes(runeCh); got != 1000 {
		t.Fatalf("maxFAQPairRunes(RuneChunker=500) = %d, want 1000", got)
	}
}

// Regression test: replaceAndIndexVersionChunks must run DeleteVersion AFTER DB
// commit so a cancelled/superseded version never deletes external index entries
// before rolling back.
func TestWorkerChunkRunsDeleteVersionAfterDBCommit(t *testing.T) {
	worker, db, objects, writer, _ := newWorkerFixture(t)
	seedNormalizedObject(t, db, objects)

	// Mark version cancelled before StageChunk runs.
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").
		Update("status", StatusCancelled).Error; err != nil {
		t.Fatalf("cancel version: %v", err)
	}
	err := worker.replaceAndIndexVersionChunks(
		context.Background(),
		models.DocumentVersion{ID: "ver-1", DocumentID: "doc-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a"},
		[]chunkRow{{ID: "p-1", Content: "body", ContentHash: "h", Ordinal: 0, IndexRole: IndexRoleBoth}},
		nil,
		IndexModeStandard,
		newChunkCoverage(),
	)
	if !errors.Is(err, apperror.ErrVersionSuperseded) {
		t.Fatalf("expected ErrVersionSuperseded, got %v", err)
	}
	if len(writer.deletedVersions) != 0 {
		t.Fatalf("DeleteVersion must NOT be called when DB transaction rejects superseded version, got %v", writer.deletedVersions)
	}
}

type failingChunkIndexWriter struct {
	*chunkRevSpyIndexWriter
	err error
}

func (w *failingChunkIndexWriter) IndexChunks(ctx context.Context, versionID string, chunks []ChunkDocument) error {
	_ = w.chunkRevSpyIndexWriter.IndexChunks(ctx, versionID, chunks)
	return w.err
}

func TestEditChunkMarksProjectionsStaleEvenIfExternalIndexFails(t *testing.T) {
	service, _, _, writer, proj := newChunkRevFixture(t, true)
	service.SetIndexWriter(&failingChunkIndexWriter{
		chunkRevSpyIndexWriter: writer,
		err:                    errors.New("opensearch unavailable"),
	})
	expectedRev := 1
	editor := authz.Principal{SubjectID: "editor-a", TenantID: "tenant-a", CredentialType: "session"}
	_, err := service.EditChunk(context.Background(), editor, "chunk-1", EditChunkInput{
		Content:          "Updated clause after review",
		Reason:           "compliance fix",
		ExpectedRevision: &expectedRev,
	})
	if err == nil || !strings.Contains(err.Error(), "index edited chunk") {
		t.Fatalf("expected index error, got %v", err)
	}
	if len(proj.staled) != 1 || proj.staled[0] != "doc-a" {
		t.Fatalf("MarkDocumentStale must still run after DB commit when IndexChunks fails, got %v", proj.staled)
	}
}
