package legalhold

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

var safeFilenamePattern = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

type downloadTokenClaims struct {
	ExportID  string `json:"e"`
	TenantID  string `json:"t"`
	SubjectID string `json:"s"`
	ExpiresAt int64  `json:"x"`
}

type manifestEntry struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"sizeBytes"`
	SHA256    string `json:"sha256,omitempty"`
	DigestAlg string `json:"digestAlg,omitempty"`
	Digest    string `json:"digest,omitempty"`
}

type manifestDocument struct {
	ExportID        string          `json:"exportId"`
	TenantID        string          `json:"tenantId"`
	GeneratedAt     time.Time       `json:"generatedAt"`
	DigestAlg       string          `json:"digestAlg,omitempty"`
	BundleScopeHash string          `json:"bundleScopeHash"`
	FileCount       int             `json:"fileCount"`
	Files           []manifestEntry `json:"files"`
}

type exportBundleOutput struct {
	scopeBytes     []byte
	objectKey      string
	bundleDigest   string
	manifestDigest string
	digestAlg      string
	bundleSize     int64
}

func (s *Service) buildAndStoreExportBundle(
	ctx context.Context,
	job models.EDiscoveryExport,
	now time.Time,
	holdIDs []string,
	authorizedDocs []models.Document,
	excludedUnauthorized int,
	docsTruncated bool,
	related exportRelatedRecords,
) (exportBundleOutput, error) {
	docByID := make(map[string]models.Document, len(authorizedDocs))
	for _, doc := range authorizedDocs {
		docByID[doc.ID] = doc
	}

	// Stream files directly into a temp-file ZIP archive while hashing each byte
	// once so peak memory and /tmp disk usage stay bounded even for large corpora.
	bundle, err := newZipBundleBuilder(now, s.maxExportBundleBytes())
	if err != nil {
		return exportBundleOutput{}, err
	}
	defer bundle.cleanup()
	missingObjects := make([]map[string]any, 0)

	// 1. Metadata JSONL files (sorted order).
	metadataEntries := []struct {
		path string
		data []byte
	}{
		{"metadata/audit_logs.jsonl", encodeAuditsJSONL(related.audits)},
		{"metadata/citations.jsonl", encodeCitationsJSONL(related.citations)},
		{"metadata/documents.jsonl", encodeDocumentsJSONL(authorizedDocs)},
		{"metadata/versions.jsonl", encodeVersionsJSONL(related.versions)},
	}
	for _, entry := range metadataEntries {
		if _, err := bundle.writeBytes(entry.path, entry.data); err != nil {
			_ = bundle.close()
			return exportBundleOutput{}, fmt.Errorf("write %s: %w", entry.path, err)
		}
	}

	// 2. Original source files (streamed via Open) + normalized parsed text.
	// Only versions missing readable normalized objects need a batched chunk query.
	chunkFallbackVersions := make([]models.DocumentVersion, 0)
	for _, ver := range related.versions {
		doc := docByID[ver.DocumentID]
		safeName := sanitizeArchiveFilename(doc.Filename)
		if ver.SourceObjectKey != "" && !doc.MetadataOnly {
			rc, openErr := s.objects.Open(ctx, ver.SourceObjectKey)
			if openErr == nil {
				_, writeErr := bundle.writeStream(fmt.Sprintf("files/%s/v%d_%s", ver.DocumentID, ver.Version, safeName), rc)
				_ = rc.Close()
				if writeErr != nil {
					_ = bundle.close()
					return exportBundleOutput{}, fmt.Errorf("stream source object %s: %w", ver.SourceObjectKey, writeErr)
				}
			} else {
				missingObjects = append(missingObjects, map[string]any{
					"documentId": ver.DocumentID,
					"versionId":  ver.ID,
					"kind":       "source",
					"reason":     "object_unavailable",
				})
			}
		}
		wroteParsed := false
		if ver.NormalizedKey != "" && !doc.MetadataOnly {
			if rawParsed, getErr := s.objects.Get(ctx, ver.NormalizedKey); getErr == nil && len(rawParsed) > 0 {
				if _, err := bundle.writeBytes(fmt.Sprintf("parsed/%s/v%d.txt", ver.DocumentID, ver.Version), rawParsed); err != nil {
					_ = bundle.close()
					return exportBundleOutput{}, fmt.Errorf("write parsed object %s: %w", ver.NormalizedKey, err)
				}
				wroteParsed = true
			}
		}
		if !wroteParsed && !doc.MetadataOnly {
			chunkFallbackVersions = append(chunkFallbackVersions, ver)
		}
	}

	if len(chunkFallbackVersions) > 0 {
		chunksByVersion, err := s.loadExportChunkFallbacks(ctx, job.TenantID, chunkFallbackVersions)
		if err != nil {
			_ = bundle.close()
			return exportBundleOutput{}, err
		}
		for _, ver := range chunkFallbackVersions {
			verChunks := chunksByVersion[ver.ID]
			if len(verChunks) == 0 {
				continue
			}
			var builder strings.Builder
			for i, ch := range verChunks {
				if i > 0 {
					builder.WriteString("\n\n")
				}
				if ch.HeadingPath != "" {
					builder.WriteString("# " + ch.HeadingPath + "\n")
				}
				builder.WriteString(ch.Content)
			}
			if _, err := bundle.writeBytes(fmt.Sprintf("parsed/%s/v%d.txt", ver.DocumentID, ver.Version), []byte(builder.String())); err != nil {
				_ = bundle.close()
				return exportBundleOutput{}, fmt.Errorf("write chunk parsed fallback: %w", err)
			}
		}
	}

	// 3. Scope declaration JSON.
	digestAlg := cryptoagile.DigestAlgorithm(bundle.profile)
	scopeDecl := map[string]any{
		"exportId":    job.ID,
		"tenantId":    job.TenantID,
		"requestedBy": job.RequestedBy,
		"generatedAt": now.UTC().Format(time.RFC3339),
		"digestAlg":   digestAlg,
		"filters": map[string]any{
			"legalHoldId":     job.LegalHoldID,
			"caseNumber":      job.CaseNumber,
			"custodian":       job.Custodian,
			"knowledgeBaseId": job.KnowledgeBaseID,
			"documentIds":     decodeIDList(job.DocumentIDs),
			"dateFrom":        job.DateFrom,
			"dateTo":          job.DateTo,
		},
		"matchedHoldIds":            holdIDs,
		"excludedUnauthorizedCount": excludedUnauthorized,
		"truncated":                 docsTruncated || related.auditsTruncated,
		"documentsTruncated":        docsTruncated,
		"auditEventsTruncated":      related.auditsTruncated,
		"counts": map[string]int{
			"documents":   len(authorizedDocs),
			"versions":    len(related.versions),
			"citations":   len(related.citations),
			"auditEvents": len(related.audits),
		},
		"missingObjects": missingObjects,
	}
	scopeBytes, err := json.MarshalIndent(scopeDecl, "", "  ")
	if err != nil {
		_ = bundle.close()
		return exportBundleOutput{}, fmt.Errorf("encode scope declaration: %w", err)
	}
	scopeHash, err := bundle.writeBytes("scope_declaration.json", scopeBytes)
	if err != nil {
		_ = bundle.close()
		return exportBundleOutput{}, fmt.Errorf("write scope declaration: %w", err)
	}

	// 4. Deterministic manifest.json + digest manifest (manifest.sha256 under
	// standard profile, manifest.sm3 + optional SM2 manifest.sig.json under sm)
	// reusing the single-pass digests recorded during streaming.
	sort.Slice(bundle.entries, func(i, j int) bool { return bundle.entries[i].Path < bundle.entries[j].Path })
	manifestObj := manifestDocument{
		ExportID:        job.ID,
		TenantID:        job.TenantID,
		GeneratedAt:     now.UTC(),
		DigestAlg:       digestAlg,
		BundleScopeHash: scopeHash,
		FileCount:       len(bundle.entries),
		Files:           append([]manifestEntry(nil), bundle.entries...),
	}
	manifestJSONBytes, err := json.MarshalIndent(manifestObj, "", "  ")
	if err != nil {
		_ = bundle.close()
		return exportBundleOutput{}, fmt.Errorf("encode manifest json: %w", err)
	}
	if _, err := bundle.writeBytes("manifest.json", manifestJSONBytes); err != nil {
		_ = bundle.close()
		return exportBundleOutput{}, fmt.Errorf("write manifest json: %w", err)
	}

	sort.Slice(bundle.entries, func(i, j int) bool { return bundle.entries[i].Path < bundle.entries[j].Path })
	var digestLines strings.Builder
	for _, entry := range bundle.entries {
		lineDigest := entry.Digest
		if lineDigest == "" {
			lineDigest = entry.SHA256
		}
		digestLines.WriteString(fmt.Sprintf("%s  %s\n", lineDigest, entry.Path))
	}
	manifestDigestName := "manifest.sha256"
	if bundle.profile.IsSM() {
		manifestDigestName = "manifest.sm3"
	}
	manifestBytes := []byte(digestLines.String())
	manifestDigest, err := bundle.writeBytes(manifestDigestName, manifestBytes)
	if err != nil {
		_ = bundle.close()
		return exportBundleOutput{}, fmt.Errorf("write %s: %w", manifestDigestName, err)
	}
	signer := persistence.DefaultAuditChainSigner()
	if signer != nil && (signer.SM2SigningEnabled() || signer.HMACConfigured()) {
		integrity, err := signer.SignExportBytes(manifestBytes)
		if err != nil {
			_ = bundle.close()
			return exportBundleOutput{}, fmt.Errorf("sign ediscovery manifest: %w", err)
		}
		sigDoc, _ := json.MarshalIndent(map[string]string{
			"schemaVersion": integrity.SignatureVersion,
			"signingInput":  persistence.ExportSigningInputPayload,
			"target":        manifestDigestName,
			"digestAlg":     integrity.DigestAlg,
			"digest":        integrity.Digest,
			"algorithm":     integrity.SignAlg,
			"keyId":         integrity.SignKID,
			"signature":     integrity.Signature,
		}, "", "  ")
		if _, err := bundle.writeBytes("manifest.sig.json", sigDoc); err != nil {
			_ = bundle.close()
			return exportBundleOutput{}, fmt.Errorf("write manifest.sig.json: %w", err)
		}
	}

	if err := bundle.close(); err != nil {
		return exportBundleOutput{}, fmt.Errorf("finalize ediscovery zip: %w", err)
	}
	objectKey := fmt.Sprintf("ediscovery/tenant=%s/export=%s/bundle.zip", job.TenantID, job.ID)
	if err := s.storeExportBundle(ctx, objectKey, bundle.path, bundle.bundleSize); err != nil {
		return exportBundleOutput{}, fmt.Errorf("store ediscovery bundle: %w", err)
	}
	return exportBundleOutput{
		scopeBytes:     scopeBytes,
		objectKey:      objectKey,
		bundleDigest:   bundle.bundleDigest,
		manifestDigest: manifestDigest,
		digestAlg:      digestAlg,
		bundleSize:     bundle.bundleSize,
	}, nil
}

func (s *Service) signDownloadToken(claims downloadTokenClaims) (string, error) {
	if s == nil || len(s.signingKey) == 0 {
		if s != nil && s.signingKeyErr != nil {
			return "", s.signingKeyErr
		}
		return "", ErrDownloadSigningKeyRequired
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	encodedPayload := base64.RawURLEncoding.EncodeToString(payload)
	mac := cryptoagile.NewHMAC(cryptoagile.DefaultProfile(), s.signingKey)
	_, _ = mac.Write([]byte(encodedPayload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encodedPayload + "." + sig, nil
}

func (s *Service) verifyDownloadToken(raw string) (downloadTokenClaims, error) {
	if s == nil || (len(s.signingKey) == 0 && len(s.verifyKeys) == 0) {
		return downloadTokenClaims{}, apperror.ErrForbidden
	}
	parts := strings.Split(strings.TrimSpace(raw), ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return downloadTokenClaims{}, apperror.ErrForbidden
	}
	profile := cryptoagile.DefaultProfile()
	matched := false
	verifyWith := func(key []byte) bool {
		if len(key) == 0 {
			return false
		}
		mac := cryptoagile.NewHMAC(profile, key)
		_, _ = mac.Write([]byte(parts[0]))
		expectedSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
		return hmac.Equal([]byte(parts[1]), []byte(expectedSig))
	}
	if verifyWith(s.signingKey) {
		matched = true
	} else {
		for _, key := range s.verifyKeys {
			if verifyWith(key) {
				matched = true
				break
			}
		}
	}
	if !matched {
		return downloadTokenClaims{}, apperror.ErrForbidden
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return downloadTokenClaims{}, apperror.ErrForbidden
	}
	var claims downloadTokenClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return downloadTokenClaims{}, apperror.ErrForbidden
	}
	return claims, nil
}

func (s *Service) maxExportBundleBytes() int64 {
	if s != nil && s.maxExportBundleSize > 0 {
		return s.maxExportBundleSize
	}
	return DefaultMaxExportBundleBytes
}

type streamObjectPutter interface {
	PutReader(ctx context.Context, key string, body io.Reader, size int64, contentType string) error
}

func (s *Service) storeExportBundle(ctx context.Context, objectKey, tempPath string, size int64) error {
	if sp, ok := s.objects.(streamObjectPutter); ok {
		f, err := os.Open(tempPath)
		if err != nil {
			return fmt.Errorf("open temp ediscovery zip: %w", err)
		}
		defer f.Close()
		return sp.PutReader(ctx, objectKey, f, size, "application/zip")
	}
	zipBytes, err := os.ReadFile(tempPath)
	if err != nil {
		return fmt.Errorf("read temp ediscovery zip: %w", err)
	}
	return s.objects.Put(ctx, objectKey, zipBytes, "application/zip")
}

type countingWriter struct {
	w     io.Writer
	n     int64
	limit int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	if c.limit > 0 && c.n+int64(len(p)) > c.limit {
		return 0, fmt.Errorf("%w: compressed archive exceeds %d bytes", ErrExportBundleTooLarge, c.limit)
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

type zipBundleBuilder struct {
	profile           cryptoagile.Profile
	file              *os.File
	path              string
	bundleHasher      hash.Hash
	counter           *countingWriter
	zw                *zip.Writer
	modTime           time.Time
	entries           []manifestEntry
	seen              map[string]struct{}
	closed            bool
	bundleDigest      string
	bundleSize        int64
	maxBytes          int64
	uncompressedBytes int64
}

func newZipBundleBuilder(modified time.Time, maxBytes int64) (*zipBundleBuilder, error) {
	tmpFile, err := os.CreateTemp("", "ediscovery-*.zip")
	if err != nil {
		return nil, fmt.Errorf("create temp ediscovery zip: %w", err)
	}
	if err := tmpFile.Chmod(0o600); err != nil {
		name := tmpFile.Name()
		_ = tmpFile.Close()
		_ = os.Remove(name)
		return nil, fmt.Errorf("chmod temp ediscovery zip: %w", err)
	}
	profile := cryptoagile.DefaultProfile()
	bundleHasher := cryptoagile.NewHash(profile)
	counter := &countingWriter{w: io.MultiWriter(tmpFile, bundleHasher), limit: maxBytes}
	b := &zipBundleBuilder{
		profile:      profile,
		file:         tmpFile,
		path:         tmpFile.Name(),
		bundleHasher: bundleHasher,
		counter:      counter,
		modTime:      modified.UTC(),
		entries:      make([]manifestEntry, 0, 16),
		seen:         map[string]struct{}{},
		maxBytes:     maxBytes,
	}
	b.zw = zip.NewWriter(counter)
	return b, nil
}

func (b *zipBundleBuilder) uniquePath(name string) string {
	if _, exists := b.seen[name]; !exists {
		b.seen[name] = struct{}{}
		return name
	}
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s_%d%s", stem, i, ext)
		if _, exists := b.seen[candidate]; !exists {
			b.seen[candidate] = struct{}{}
			return candidate
		}
	}
}

func (b *zipBundleBuilder) recordEntry(actual string, sizeBytes int64, digest string) {
	entry := manifestEntry{
		Path:      actual,
		SizeBytes: sizeBytes,
		DigestAlg: cryptoagile.DigestAlgorithm(b.profile),
		Digest:    digest,
	}
	if !b.profile.IsSM() {
		entry.SHA256 = digest
	}
	b.entries = append(b.entries, entry)
}

func (b *zipBundleBuilder) writeBytes(name string, data []byte) (string, error) {
	if b.maxBytes > 0 && b.uncompressedBytes+int64(len(data)) > b.maxBytes {
		return "", fmt.Errorf("%w: uncompressed payload exceeds %d bytes", ErrExportBundleTooLarge, b.maxBytes)
	}
	actual := b.uniquePath(name)
	writer, err := b.zw.CreateHeader(&zip.FileHeader{
		Name:     actual,
		Method:   zip.Deflate,
		Modified: b.modTime,
	})
	if err != nil {
		return "", err
	}
	if _, err := writer.Write(data); err != nil {
		return "", err
	}
	b.uncompressedBytes += int64(len(data))
	digest := cryptoagile.DigestHex(b.profile, data)
	b.recordEntry(actual, int64(len(data)), digest)
	return digest, nil
}

func (b *zipBundleBuilder) writeStream(name string, src io.Reader) (string, error) {
	actual := b.uniquePath(name)
	writer, err := b.zw.CreateHeader(&zip.FileHeader{
		Name:     actual,
		Method:   zip.Deflate,
		Modified: b.modTime,
	})
	if err != nil {
		return "", err
	}
	hasher := cryptoagile.NewHash(b.profile)
	reader := src
	var remaining int64
	if b.maxBytes > 0 {
		remaining = b.maxBytes - b.uncompressedBytes
		if remaining < 0 {
			return "", fmt.Errorf("%w: uncompressed payload exceeds %d bytes", ErrExportBundleTooLarge, b.maxBytes)
		}
		reader = io.LimitReader(src, remaining+1)
	}
	written, err := io.Copy(io.MultiWriter(writer, hasher), reader)
	if err != nil {
		return "", err
	}
	if b.maxBytes > 0 && written > remaining {
		return "", fmt.Errorf("%w: uncompressed payload exceeds %d bytes", ErrExportBundleTooLarge, b.maxBytes)
	}
	b.uncompressedBytes += written
	digest := hex.EncodeToString(hasher.Sum(nil))
	b.recordEntry(actual, written, digest)
	return digest, nil
}

func (b *zipBundleBuilder) close() error {
	if b.closed {
		return nil
	}
	b.closed = true
	zwErr := b.zw.Close()
	if zwErr == nil {
		b.bundleSize = b.counter.n
		b.bundleDigest = hex.EncodeToString(b.bundleHasher.Sum(nil))
	}
	var fileErr error
	if b.file != nil {
		fileErr = b.file.Close()
	}
	if zwErr != nil {
		return zwErr
	}
	return fileErr
}

func (b *zipBundleBuilder) cleanup() {
	if b == nil {
		return
	}
	if !b.closed {
		_ = b.close()
	}
	if b.path != "" {
		_ = os.Remove(b.path)
	}
}

func encodeDocumentsJSONL(docs []models.Document) []byte {
	var buf bytes.Buffer
	for _, doc := range docs {
		line, _ := json.Marshal(map[string]any{
			"id":              doc.ID,
			"tenantId":        doc.TenantID,
			"knowledgeBaseId": doc.KnowledgeBaseID,
			"ownerId":         doc.OwnerID,
			"filename":        doc.Filename,
			"mimeType":        doc.MimeType,
			"status":          doc.Status,
			"latestVersionId": doc.LatestVersionID,
			"folderId":        doc.FolderID,
			"deletedAt":       doc.DeletedAt,
			"deletedBy":       doc.DeletedBy,
			"purgeAfter":      doc.PurgeAfter,
			"metadataOnly":    doc.MetadataOnly,
			"purgedContentAt": doc.PurgedContentAt,
			"createdAt":       doc.CreatedAt,
			"updatedAt":       doc.UpdatedAt,
		})
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func encodeVersionsJSONL(versions []models.DocumentVersion) []byte {
	var buf bytes.Buffer
	for _, ver := range versions {
		line, _ := json.Marshal(map[string]any{
			"id":              ver.ID,
			"documentId":      ver.DocumentID,
			"tenantId":        ver.TenantID,
			"knowledgeBaseId": ver.KnowledgeBaseID,
			"version":         ver.Version,
			"contentHash":     ver.ContentHash,
			"sizeBytes":       ver.SizeBytes,
			"status":          ver.Status,
			"aclVersion":      ver.ACLVersion,
			"indexMode":       ver.IndexMode,
			"storageMode":     ver.StorageMode,
			"parseStatus":     ver.ParseStatus,
			"createdAt":       ver.CreatedAt,
			"updatedAt":       ver.UpdatedAt,
		})
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func encodeCitationsJSONL(citations []models.MessageCitation) []byte {
	var buf bytes.Buffer
	for _, c := range citations {
		line, _ := json.Marshal(map[string]any{
			"id":                c.ID,
			"messageId":         c.MessageID,
			"tenantId":          c.TenantID,
			"knowledgeBaseId":   c.KnowledgeBaseID,
			"documentId":        c.DocumentID,
			"documentVersionId": c.DocumentVersionID,
			"chunkId":           c.ChunkID,
			"citationIndex":     c.CitationIndex,
			"rank":              c.Rank,
			"score":             c.Score,
			"quote":             c.Quote,
			"createdAt":         c.CreatedAt,
		})
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func encodeAuditsJSONL(audits []models.AuditLog) []byte {
	var buf bytes.Buffer
	for _, a := range audits {
		entry := map[string]any{
			"id":           a.ID,
			"tenantId":     a.TenantID,
			"actorId":      a.ActorID,
			"action":       a.Action,
			"resourceType": a.ResourceType,
			"resourceId":   a.ResourceID,
			"allowed":      a.Allowed,
			"reason":       a.Reason,
			"requestId":    a.RequestID,
			"ipAddress":    a.IPAddress,
			"userAgent":    a.UserAgent,
			"chainSeq":     a.ChainSeq,
			"prevHash":     a.PrevHash,
			"entryHash":    a.EntryHash,
			"hashAlg":      a.HashAlg,
			"createdAt":    a.CreatedAt.UTC().Truncate(time.Microsecond).Format("2006-01-02T15:04:05.000000Z"),
		}
		if a.HashKID != "" {
			entry["hashKid"] = a.HashKID
		}
		line, _ := json.Marshal(entry)
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	return cryptoagile.DigestHex(cryptoagile.ProfileStandard, data)
}

func sanitizeArchiveFilename(name string) string {
	base := path.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == "/" {
		return "document.bin"
	}
	cleaned := safeFilenamePattern.ReplaceAllString(base, "_")
	if len(cleaned) > 120 {
		cleaned = cleaned[len(cleaned)-120:]
	}
	return cleaned
}
