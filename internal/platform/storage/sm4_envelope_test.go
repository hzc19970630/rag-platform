package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"

	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
)

func newTestSM4Cipher(t *testing.T) *secrets.Cipher {
	t.Helper()
	c, err := secrets.NewKeyringWithOptions(secrets.KeyringOptions{
		LegacyKey: strings.Repeat("5a", 16),
		Profile:   cryptoagile.ProfileSM,
	})
	if err != nil {
		t.Fatalf("newTestSM4Cipher: %v", err)
	}
	return c
}

func TestSM4EnvelopeRoundTripEmptySmallAndMultiChunk(t *testing.T) {
	ctx := context.Background()
	wrapper := newTestSM4Cipher(t)

	// Test empty, tiny (<8 bytes), exact chunk boundary, and multi-chunk payloads.
	multi := make([]byte, 3*sm4DefaultChunkSize+137)
	if _, err := rand.Read(multi); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	cases := []struct {
		name string
		key  string
		data []byte
	}{
		{name: "empty", key: "docs/empty.bin", data: nil},
		{name: "tiny-3B", key: "docs/tiny.txt", data: []byte("abc")},
		{name: "exact-chunk", key: "docs/64k.bin", data: bytes.Repeat([]byte("A"), sm4DefaultChunkSize)},
		{name: "multi-chunk", key: "docs/multi.pdf", data: multi},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			encR, wantSize, err := NewSM4EnvelopeEncryptReader(ctx, tc.key, bytes.NewReader(tc.data), int64(len(tc.data)), sm4DefaultChunkSize, wrapper)
			if err != nil {
				t.Fatalf("NewSM4EnvelopeEncryptReader: %v", err)
			}
			ct, err := io.ReadAll(encR)
			if err != nil {
				t.Fatalf("read encrypted stream: %v", err)
			}
			if int64(len(ct)) != wantSize {
				t.Fatalf("encrypted size = %d, predicted %d", len(ct), wantSize)
			}
			if !bytes.HasPrefix(ct, []byte(SM4EnvelopeMagic)) {
				t.Fatalf("missing RAGSM401 magic prefix")
			}
			if len(tc.data) > 16 && bytes.Contains(ct, tc.data[:16]) {
				t.Fatalf("ciphertext contains raw plaintext bytes")
			}

			decR, err := OpenSM4EnvelopeStream(ctx, tc.key, io.NopCloser(bytes.NewReader(ct)), wrapper)
			if err != nil {
				t.Fatalf("OpenSM4EnvelopeStream: %v", err)
			}
			defer decR.Close()
			got, err := io.ReadAll(decR)
			if err != nil {
				t.Fatalf("read decrypted stream: %v", err)
			}
			if !bytes.Equal(got, tc.data) {
				t.Fatalf("decrypted payload mismatch: got %d bytes, want %d bytes", len(got), len(tc.data))
			}

			// Key substitution attack must fail AAD authentication.
			wrongKeyR, err := OpenSM4EnvelopeStream(ctx, "docs/other-key.bin", io.NopCloser(bytes.NewReader(ct)), wrapper)
			if err != nil {
				t.Fatalf("OpenSM4EnvelopeStream wrong key open: %v", err)
			}
			defer wrongKeyR.Close()
			if _, err := io.ReadAll(wrongKeyR); err == nil {
				t.Fatalf("expected SM4-GCM authentication error on object key substitution")
			}

			// Truncation attack must fail.
			truncR, err := OpenSM4EnvelopeStream(ctx, tc.key, io.NopCloser(bytes.NewReader(ct[:len(ct)-1])), wrapper)
			if err == nil {
				defer truncR.Close()
				if _, err := io.ReadAll(truncR); err == nil {
					t.Fatalf("expected error on truncated SM4 envelope")
				}
			}

			// Trailing bytes appended after final frame must fail.
			appended := append(append([]byte(nil), ct...), 0x00)
			extraR, err := OpenSM4EnvelopeStream(ctx, tc.key, io.NopCloser(bytes.NewReader(appended)), wrapper)
			if err != nil {
				t.Fatalf("OpenSM4EnvelopeStream trailing open: %v", err)
			}
			defer extraR.Close()
			if _, err := io.ReadAll(extraR); err == nil {
				t.Fatalf("expected error on trailing bytes after final SM4 frame")
			}
		})
	}
}

func TestSM4EnvelopeLegacyPlaintextPassthrough(t *testing.T) {
	ctx := context.Background()
	wrapper := newTestSM4Cipher(t)
	for _, sample := range [][]byte{
		{},
		[]byte("hi"),
		[]byte("legacy-unencrypted-financial-report-payload-1234567890"),
	} {
		r, err := OpenSM4EnvelopeStream(ctx, "legacy/doc.txt", io.NopCloser(bytes.NewReader(sample)), wrapper)
		if err != nil {
			t.Fatalf("OpenSM4EnvelopeStream legacy: %v", err)
		}
		got, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil || !bytes.Equal(got, sample) {
			t.Fatalf("legacy passthrough mismatch: got=%q want=%q err=%v", got, sample, err)
		}
	}
}

func TestS3StoreSM4ValidationAndPartKeyParsing(t *testing.T) {
	if _, err := NewS3WithSSE("127.0.0.1:9000", "", "ak", "sk", "us-east-1", "bucket", false, true, 0, SSEOptions{Mode: SSEModeSM4}); err == nil {
		t.Fatalf("expected error when S3_SSE_MODE=sm4 lacks cipher")
	}
	wrapper := newTestSM4Cipher(t)
	store, err := NewS3WithSSE("127.0.0.1:9000", "http://127.0.0.1:9000", "ak", "sk", "us-east-1", "bucket", false, true, 0, SSEOptions{
		Mode:   SSEModeSM4,
		Cipher: wrapper,
	})
	if err != nil {
		t.Fatalf("NewS3WithSSE(sm4): %v", err)
	}
	if store.SSEMode() != SSEModeSM4 || store.ObjectCipher() != "sm4-gcm-v1" {
		t.Fatalf("unexpected mode/cipher: %s / %s", store.SSEMode(), store.ObjectCipher())
	}
	if _, err := store.PresignPart(context.Background(), "k", "sm4mp-1", 1, 0); err == nil {
		t.Fatalf("expected PresignPart to be disabled under S3_SSE_MODE=sm4")
	}

	prefix := sm4StagingPrefix("sm4mp-abc")
	num, sz, etag, ok := parseSM4PartObjectKey(prefix, prefix+"part-00003-5242880-deadbeef")
	if !ok || num != 3 || sz != 5242880 || etag != "deadbeef" {
		t.Fatalf("parseSM4PartObjectKey got (%d, %d, %q, %v)", num, sz, etag, ok)
	}
	if _, _, _, ok := parseSM4PartObjectKey(prefix, prefix+"manifest"); ok {
		t.Fatalf("manifest key should not parse as part key")
	}

	// Defense-in-depth: uploadID must strictly match sm4mp-<32 lowercase hex>.
	validID := sm4MultipartPrefix + strings.Repeat("a1", 16)
	if !isValidSM4UploadID(validID) {
		t.Fatalf("expected valid uploadID %q", validID)
	}
	for _, bad := range []string{"", "sm4mp-", "sm4mp-../escape", "sm4mp-abc/def", "sm4mp-" + strings.Repeat("G", 32), "other-" + strings.Repeat("a1", 16)} {
		if isValidSM4UploadID(bad) {
			t.Fatalf("expected invalid uploadID %q to be rejected", bad)
		}
	}
}

func TestSM4EnvelopeStrictDowngradeProtectionAndChunkSizeCap(t *testing.T) {
	ctx := context.Background()
	wrapper := newTestSM4Cipher(t)

	// Strict mode must fail closed instead of downgrading non-magic or short objects to plaintext.
	for _, sample := range [][]byte{
		{},
		[]byte("short"),
		[]byte("plain-text-attacker-injected-payload"),
	} {
		if _, err := OpenSM4EnvelopeStreamWithOptions(ctx, "docs/secret.pdf", io.NopCloser(bytes.NewReader(sample)), wrapper, SM4OpenOptions{RequireEncrypted: true}); err == nil {
			t.Fatalf("expected strict mode to reject non-SM4 payload %q", sample)
		}
	}

	// Metadata detector recognizes both UserMetadata and raw HTTP Metadata forms.
	if !hasSM4EncryptionMetadata(minio.ObjectInfo{UserMetadata: map[string]string{"Rag-Enc": "sm4-gcm-v1"}}) {
		t.Fatal("expected UserMetadata Rag-Enc to trigger strict SM4 mode")
	}
	if !hasSM4EncryptionMetadata(minio.ObjectInfo{Metadata: http.Header{"X-Amz-Meta-Rag-Enc": []string{"sm4-gcm-v1"}}}) {
		t.Fatal("expected Metadata X-Amz-Meta-Rag-Enc to trigger strict SM4 mode")
	}
	if hasSM4EncryptionMetadata(minio.ObjectInfo{UserMetadata: map[string]string{"Other": "value"}}) {
		t.Fatal("unrelated metadata must not trigger strict SM4 mode")
	}

	// Tampered header chunkSize above 1 MiB must be rejected to prevent memory amplification.
	encR, _, err := NewSM4EnvelopeEncryptReader(ctx, "docs/tiny.txt", bytes.NewReader([]byte("hello")), 5, sm4DefaultChunkSize, wrapper)
	if err != nil {
		t.Fatalf("NewSM4EnvelopeEncryptReader: %v", err)
	}
	ct, err := io.ReadAll(encR)
	if err != nil {
		t.Fatalf("read ciphertext: %v", err)
	}
	tampered := append([]byte(nil), ct...)
	binary.BigEndian.PutUint32(tampered[8:12], 2*1024*1024) // 2 MiB > 1 MiB cap
	if _, err := OpenSM4EnvelopeStream(ctx, "docs/tiny.txt", io.NopCloser(bytes.NewReader(tampered)), wrapper); err == nil {
		t.Fatal("expected chunkSize > 1 MiB to be rejected")
	}

	// Valid header with 1 MiB chunkSize on a tiny 5B payload must bound ctBuf to plainSize + tagSize.
	bounded := append([]byte(nil), ct...)
	binary.BigEndian.PutUint32(bounded[8:12], sm4MaxChunkSize)
	r, err := OpenSM4EnvelopeStream(ctx, "docs/tiny.txt", io.NopCloser(bytes.NewReader(bounded)), wrapper)
	if err != nil {
		t.Fatalf("open bounded chunkSize: %v", err)
	}
	dec, ok := r.(*sm4DecryptReadCloser)
	if !ok {
		t.Fatalf("unexpected reader type %T", r)
	}
	if cap(dec.ctBuf) > 5+sm4GCMTagSize {
		t.Fatalf("ctBuf cap = %d, want <= %d to prevent amplification", cap(dec.ctBuf), 5+sm4GCMTagSize)
	}
	_ = r.Close()

	// S3Store.Open fails closed when S3 metadata declares SM4 encryption but body lacks RAGSM401 magic.
	s3Mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Amz-Meta-Rag-Enc", "sm4-gcm-v1")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("ETag", `"deadbeef"`)
		w.Header().Set("Content-Length", "18")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("downgraded-plain!!"))
	}))
	defer s3Mock.Close()

	endpoint := strings.TrimPrefix(s3Mock.URL, "http://")
	store, err := NewS3WithSSE(endpoint, "", "ak", "sk", "us-east-1", "bucket", false, true, 1024, SSEOptions{
		Mode:   SSEModeSM4,
		Cipher: wrapper,
	})
	if err != nil {
		t.Fatalf("NewS3WithSSE: %v", err)
	}
	if _, err := store.Open(ctx, "docs/downgraded.bin"); err == nil {
		t.Fatal("S3Store.Open must fail closed when X-Amz-Meta-Rag-Enc is present without RAGSM401 magic")
	}

	// Trailing unauthenticated bytes error must NOT leave plaintext cached in plainBuf for a subsequent Read.
	appended := append(append([]byte(nil), ct...), 0x42)
	trailR, err := OpenSM4EnvelopeStream(ctx, "docs/tiny.txt", io.NopCloser(bytes.NewReader(appended)), wrapper)
	if err != nil {
		t.Fatalf("open trailing stream: %v", err)
	}
	defer trailR.Close()
	buf := make([]byte, 32)
	if n, err := trailR.Read(buf); err == nil || n != 0 {
		t.Fatalf("first read on trailing stream = (%d, %v), want (0, error)", n, err)
	}
	if n, err := trailR.Read(buf); err == nil || n != 0 {
		t.Fatalf("second read after trailing error leaked plaintext: (%d, %q, %v)", n, string(buf[:n]), err)
	}

	// extractPlainSize handles both UserMetadata and Metadata X-Amz-Meta-Rag-Plain-Size.
	if got := extractPlainSize(minio.ObjectInfo{Size: 999, Metadata: http.Header{"X-Amz-Meta-Rag-Plain-Size": []string{"42"}}}); got != 42 {
		t.Fatalf("extractPlainSize from Metadata = %d, want 42", got)
	}
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

func decodeAWSChunked(raw []byte) []byte {
	var out bytes.Buffer
	rest := raw
	for len(rest) > 0 {
		idx := bytes.Index(rest, []byte("\r\n"))
		if idx < 0 {
			break
		}
		header := string(rest[:idx])
		if semi := strings.IndexByte(header, ';'); semi >= 0 {
			header = header[:semi]
		}
		chunkLen, err := strconv.ParseInt(strings.TrimSpace(header), 16, 64)
		if err != nil || chunkLen <= 0 {
			break
		}
		rest = rest[idx+2:]
		if int64(len(rest)) < chunkLen {
			out.Write(rest)
			break
		}
		out.Write(rest[:chunkLen])
		rest = rest[chunkLen:]
		rest = bytes.TrimPrefix(rest, []byte("\r\n"))
	}
	return out.Bytes()
}

type memS3Object struct {
	data    []byte
	headers http.Header
	modTime time.Time
}

func newMockS3Server(t *testing.T) (*httptest.Server, *sync.Mutex, map[string]memS3Object) {
	t.Helper()
	var mu sync.Mutex
	objects := map[string]memS3Object{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		parts := strings.SplitN(path, "/", 2)
		if len(parts) == 1 || parts[1] == "" {
			// Bucket-level ListObjectsV2 or HEAD bucket.
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			prefix := r.URL.Query().Get("prefix")
			type s3Content struct {
				Key          string `xml:"Key"`
				LastModified string `xml:"LastModified"`
				ETag         string `xml:"ETag"`
				Size         int    `xml:"Size"`
			}
			type listBucketResult struct {
				XMLName     xml.Name    `xml:"ListBucketResult"`
				Name        string      `xml:"Name"`
				Prefix      string      `xml:"Prefix"`
				KeyCount    int         `xml:"KeyCount"`
				IsTruncated bool        `xml:"IsTruncated"`
				Contents    []s3Content `xml:"Contents"`
			}
			mu.Lock()
			keys := make([]string, 0, len(objects))
			for k := range objects {
				if strings.HasPrefix(k, prefix) {
					keys = append(keys, k)
				}
			}
			sort.Strings(keys)
			res := listBucketResult{Name: parts[0], Prefix: prefix}
			for _, k := range keys {
				obj := objects[k]
				res.Contents = append(res.Contents, s3Content{
					Key:          k,
					LastModified: obj.modTime.UTC().Format(time.RFC3339),
					ETag:         `"etag"`,
					Size:         len(obj.data),
				})
			}
			mu.Unlock()
			res.KeyCount = len(res.Contents)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_ = xml.NewEncoder(w).Encode(res)
			return
		}
		key := parts[1]
		switch r.Method {
		case http.MethodPut:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
				body = decodeAWSChunked(body)
			}
			hdrs := http.Header{}
			for k, vals := range r.Header {
				if strings.HasPrefix(strings.ToLower(k), "x-amz-meta-") || strings.EqualFold(k, "Content-Type") {
					hdrs[k] = append([]string(nil), vals...)
				}
			}
			mu.Lock()
			objects[key] = memS3Object{data: body, headers: hdrs, modTime: time.Now().UTC()}
			mu.Unlock()
			w.Header().Set("ETag", `"etag"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodHead, http.MethodGet:
			mu.Lock()
			obj, ok := objects[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			for k, vals := range obj.headers {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.Header().Set("ETag", `"etag"`)
			w.Header().Set("Last-Modified", obj.modTime.UTC().Format(http.TimeFormat))
			w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write(obj.data)
			}
		case http.MethodDelete:
			mu.Lock()
			delete(objects, key)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	return srv, &mu, objects
}

func TestS3StoreOpenPlaintextStartingWithRAGSM401Magic(t *testing.T) {
	ctx := context.Background()
	wrapper := newTestSM4Cipher(t)
	srv, mu, objects := newMockS3Server(t)
	defer srv.Close()

	// Build a crafted plaintext payload that starts with RAGSM401 + valid header fields + bogus DEK.
	craftedPlain := make([]byte, 0, 80)
	craftedPlain = append(craftedPlain, SM4EnvelopeMagic...)
	craftedPlain = binary.BigEndian.AppendUint32(craftedPlain, 64)
	craftedPlain = binary.BigEndian.AppendUint64(craftedPlain, 10)
	craftedPlain = binary.BigEndian.AppendUint16(craftedPlain, 12)
	craftedPlain = append(craftedPlain, []byte("not-a-valid!")...)
	craftedPlain = append(craftedPlain, bytes.Repeat([]byte("N"), sm4GCMNonceSize)...)
	craftedPlain = append(craftedPlain, bytes.Repeat([]byte("X"), 4+10+sm4GCMTagSize)...)

	cases := map[string][]byte{
		"plain/short.txt":   []byte("RAGSM401\n\n"),
		"plain/doc.md":      []byte("RAGSM401 is the documented magic prefix for our object envelope."),
		"plain/crafted.bin": craftedPlain,
	}
	mu.Lock()
	for k, v := range cases {
		objects[k] = memS3Object{data: v, headers: http.Header{"Content-Type": []string{"text/plain"}}, modTime: time.Now().UTC()}
	}
	mu.Unlock()

	store, err := NewS3WithSSE(strings.TrimPrefix(srv.URL, "http://"), "", "ak", "sk", "us-east-1", "bucket", false, true, 1<<20, SSEOptions{
		Mode:   SSEModeSM4,
		Cipher: wrapper,
	})
	if err != nil {
		t.Fatalf("NewS3WithSSE: %v", err)
	}

	// Unencrypted objects without Rag-Enc metadata starting with "RAGSM401" must pass through untouched.
	for k, want := range cases {
		got, err := store.Get(ctx, k)
		if err != nil {
			t.Fatalf("Get(%s) misclassified plaintext starting with RAGSM401: %v", k, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("Get(%s) = %q, want %q", k, got, want)
		}
	}

	// Genuine SM4 ciphertext without metadata still decrypts cleanly.
	wantSecret := []byte("real encrypted payload without metadata")
	encR, _, err := NewSM4EnvelopeEncryptReader(ctx, "enc/nometa.bin", bytes.NewReader(wantSecret), int64(len(wantSecret)), sm4DefaultChunkSize, wrapper)
	if err != nil {
		t.Fatalf("NewSM4EnvelopeEncryptReader: %v", err)
	}
	ct, err := io.ReadAll(encR)
	if err != nil {
		t.Fatalf("read ct: %v", err)
	}
	mu.Lock()
	objects["enc/nometa.bin"] = memS3Object{data: ct, headers: http.Header{"Content-Type": []string{"application/octet-stream"}}, modTime: time.Now().UTC()}
	mu.Unlock()
	gotSecret, err := store.Get(ctx, "enc/nometa.bin")
	if err != nil || !bytes.Equal(gotSecret, wantSecret) {
		t.Fatalf("Get(enc/nometa.bin) = (%q, %v), want %q", gotSecret, err, wantSecret)
	}
}

func TestPutSM4PartPreservesExistingPartOnRetryFailureAndCleansStaleOnSuccess(t *testing.T) {
	ctx := context.Background()
	wrapper := newTestSM4Cipher(t)
	srv, mu, objects := newMockS3Server(t)
	defer srv.Close()

	store, err := NewS3WithSSE(strings.TrimPrefix(srv.URL, "http://"), "", "ak", "sk", "us-east-1", "bucket", false, true, 1<<20, SSEOptions{
		Mode:   SSEModeSM4,
		Cipher: wrapper,
	})
	if err != nil {
		t.Fatalf("NewS3WithSSE: %v", err)
	}

	uploadID, err := store.NewMultipart(ctx, "docs/report.bin", "application/octet-stream")
	if err != nil {
		t.Fatalf("NewMultipart: %v", err)
	}
	part1Orig, err := store.PutPart(ctx, "docs/report.bin", uploadID, 1, bytes.NewReader([]byte("original-part-1")), 15)
	if err != nil {
		t.Fatalf("PutPart 1 initial: %v", err)
	}

	// Retry part 1 with a failing reader: the prior uploaded part MUST survive intact!
	if _, err := store.PutPart(ctx, "docs/report.bin", uploadID, 1, failingReader{err: errors.New("network reset")}, 15); err == nil {
		t.Fatal("expected failed retry upload to return error")
	}
	partsAfterFail, err := store.ListParts(ctx, "docs/report.bin", uploadID)
	if err != nil {
		t.Fatalf("ListParts after failed retry: %v", err)
	}
	if len(partsAfterFail) != 1 || partsAfterFail[0].ETag != part1Orig.ETag {
		t.Fatalf("failed retry destroyed prior valid part: got %+v, want etag %s", partsAfterFail, part1Orig.ETag)
	}

	// Successful retry uploads replacement first and cleans up the stale old part.
	part1New, err := store.PutPart(ctx, "docs/report.bin", uploadID, 1, bytes.NewReader([]byte("replaced-part-1")), 15)
	if err != nil {
		t.Fatalf("PutPart 1 replacement: %v", err)
	}
	mu.Lock()
	part1Keys := 0
	for k := range objects {
		if strings.HasPrefix(k, sm4PartKeyPrefix(uploadID, 1)) {
			part1Keys++
		}
	}
	mu.Unlock()
	if part1Keys != 1 {
		t.Fatalf("expected stale part 1 to be cleaned after replacement, found %d keys", part1Keys)
	}

	size, err := store.CompleteMultipart(ctx, "docs/report.bin", uploadID, []ports.MultipartPart{part1New})
	if err != nil || size != 15 {
		t.Fatalf("CompleteMultipart = (%d, %v), want (15, nil)", size, err)
	}
	got, err := store.Get(ctx, "docs/report.bin")
	if err != nil || string(got) != "replaced-part-1" {
		t.Fatalf("completed multipart content = (%q, %v), want replaced-part-1", got, err)
	}
}
