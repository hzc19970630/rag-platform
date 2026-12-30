package storage

import (
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
)

const (
	// SM4EnvelopeMagic identifies streaming chunked SM4-GCM objects (version 1).
	SM4EnvelopeMagic = "RAGSM401"

	sm4DefaultChunkSize = 64 * 1024
	sm4MaxChunkSize     = 1 * 1024 * 1024
	sm4GCMNonceSize     = 12
	sm4GCMTagSize       = 16
	sm4MultipartPrefix  = "sm4mp-"
	sm4StagingRoot      = ".sm4-parts/"

	metaEncHeader       = "Rag-Enc"
	metaPlainSizeHeader = "Rag-Plain-Size"
	metaCipherKIDHeader = "Rag-Cipher-Kid"
)

// NewSM4EnvelopeEncryptReader wraps a plaintext stream of known length plainSize
// into a streaming RAGSM401 SM4-GCM ciphertext reader and returns the exact
// encrypted byte length in O(1). Time: O(plainSize), memory: O(1) (~chunkSize).
func NewSM4EnvelopeEncryptReader(ctx context.Context, objectKey string, plain io.Reader, plainSize int64, chunkSize int, wrapper *secrets.Cipher) (io.Reader, int64, error) {
	if wrapper == nil {
		return nil, 0, fmt.Errorf("sm4 object encryption requires a credential cipher")
	}
	if plainSize < 0 {
		return nil, 0, fmt.Errorf("sm4 object encryption requires non-negative plain size")
	}
	if chunkSize <= 0 {
		chunkSize = sm4DefaultChunkSize
	}
	if chunkSize > sm4MaxChunkSize {
		chunkSize = sm4MaxChunkSize
	}

	dek := make([]byte, cryptoagile.AEADKeySize(cryptoagile.ProfileSM))
	defer clear(dek)
	if _, err := rand.Read(dek); err != nil {
		return nil, 0, fmt.Errorf("generate object sm4 dek: %w", err)
	}
	aead, err := cryptoagile.NewAEAD(cryptoagile.ProfileSM, dek)
	if err != nil {
		return nil, 0, fmt.Errorf("create object sm4-gcm: %w", err)
	}
	wrappedDEK, err := wrapper.EncryptContext(ctx, dek)
	if err != nil {
		return nil, 0, fmt.Errorf("wrap object sm4 dek: %w", err)
	}
	wrappedBytes := []byte(wrappedDEK)
	if len(wrappedBytes) > 65535 {
		return nil, 0, fmt.Errorf("wrapped object dek exceeds 65535 bytes")
	}
	var baseNonce [sm4GCMNonceSize]byte
	if _, err := rand.Read(baseNonce[:]); err != nil {
		return nil, 0, fmt.Errorf("generate object sm4 base nonce: %w", err)
	}

	header := make([]byte, 0, 8+4+8+2+len(wrappedBytes)+sm4GCMNonceSize)
	header = append(header, SM4EnvelopeMagic...)
	header = binary.BigEndian.AppendUint32(header, uint32(chunkSize))
	header = binary.BigEndian.AppendUint64(header, uint64(plainSize))
	header = binary.BigEndian.AppendUint16(header, uint16(len(wrappedBytes)))
	header = append(header, wrappedBytes...)
	header = append(header, baseNonce[:]...)

	var numFrames int64 = 1
	if plainSize > 0 {
		numFrames = (plainSize + int64(chunkSize) - 1) / int64(chunkSize)
	}
	encSize := int64(len(header)) + numFrames*(4+sm4GCMTagSize) + plainSize

	r := &sm4EncryptReader{
		src:       plain,
		objectKey: objectKey,
		aead:      aead,
		baseNonce: baseNonce,
		chunkSize: chunkSize,
		remaining: plainSize,
		plainBuf:  make([]byte, chunkSize),
		outBuf:    header,
		outOff:    0,
		emitEmpty: plainSize == 0,
	}
	return r, encSize, nil
}

type sm4EncryptReader struct {
	src       io.Reader
	objectKey string
	aead      cipher.AEAD
	baseNonce [sm4GCMNonceSize]byte
	chunkSize int
	remaining int64
	chunkIdx  uint64
	plainBuf  []byte
	outBuf    []byte
	outOff    int
	emitEmpty bool
	done      bool
}

func (r *sm4EncryptReader) Read(p []byte) (int, error) {
	for {
		if r.outOff < len(r.outBuf) {
			n := copy(p, r.outBuf[r.outOff:])
			r.outOff += n
			return n, nil
		}
		if r.done {
			return 0, io.EOF
		}
		if r.emitEmpty {
			r.sealFrame(nil, true)
			r.emitEmpty = false
			r.done = true
			continue
		}
		toRead := int64(r.chunkSize)
		if r.remaining < toRead {
			toRead = r.remaining
		}
		buf := r.plainBuf[:toRead]
		n, err := io.ReadFull(r.src, buf)
		if err != nil {
			return 0, fmt.Errorf("read plaintext chunk for sm4 encryption (read %d of %d): %w", n, toRead, err)
		}
		r.remaining -= int64(n)
		isFinal := r.remaining == 0
		r.sealFrame(buf[:n], isFinal)
		if isFinal {
			r.done = true
		}
	}
}

func (r *sm4EncryptReader) sealFrame(plain []byte, isFinal bool) {
	nonce := deriveChunkNonce(r.baseNonce, r.chunkIdx)
	aad := buildChunkAAD(r.objectKey, r.chunkIdx, isFinal)
	r.chunkIdx++

	needed := 4 + len(plain) + sm4GCMTagSize
	if cap(r.outBuf) < needed {
		r.outBuf = make([]byte, 4, needed)
	} else {
		r.outBuf = r.outBuf[:4]
	}
	binary.BigEndian.PutUint32(r.outBuf[:4], uint32(len(plain)))
	r.outBuf = r.aead.Seal(r.outBuf, nonce[:], plain, aad)
	r.outOff = 0
}

// SM4OpenOptions controls streaming envelope decryption behavior.
type SM4OpenOptions struct {
	// RequireEncrypted disables legacy plaintext passthrough and fails closed
	// if the stream does not begin with SM4EnvelopeMagic ("RAGSM401").
	RequireEncrypted bool
	// PlaintextFallback, when true and RequireEncrypted is false, validates the
	// SM4 envelope header (chunk size, exact object length when ObjectSize > 0,
	// and wrapped DEK authentication) before committing to decryption. If the
	// stream is not a valid SM4 envelope, all peeked bytes plus the remainder of
	// src are passed through untouched so arbitrary unencrypted files starting
	// with "RAGSM401" are never misclassified as ciphertext.
	PlaintextFallback bool
	// ObjectSize is the optional known byte length of src (for example from S3
	// Stat). When positive, it is cross-checked against the exact expected SM4
	// envelope length before unwrapping the DEK.
	ObjectSize int64
}

func expectedSM4EnvelopeSize(chunkSize int, plainSize uint64, wrappedLen int) (int64, bool) {
	if chunkSize <= 0 || chunkSize > sm4MaxChunkSize || wrappedLen <= 0 || plainSize > uint64(math.MaxInt64) {
		return 0, false
	}
	headerLen := int64(len(SM4EnvelopeMagic) + 4 + 8 + 2 + wrappedLen + sm4GCMNonceSize)
	var numFrames uint64 = 1
	if plainSize > 0 {
		cs := uint64(chunkSize)
		numFrames = (plainSize-1)/cs + 1
	}
	const perFrameOverhead = uint64(4 + sm4GCMTagSize)
	if numFrames > uint64(math.MaxInt64)/perFrameOverhead {
		return 0, false
	}
	overhead := int64(numFrames * perFrameOverhead)
	plain := int64(plainSize)
	if headerLen > math.MaxInt64-overhead || headerLen+overhead > math.MaxInt64-plain {
		return 0, false
	}
	return headerLen + overhead + plain, true
}

// OpenSM4EnvelopeStream inspects the first 8 bytes of src. If it matches
// SM4EnvelopeMagic ("RAGSM401"), it returns a streaming O(n)-time, O(1)-space
// SM4-GCM decrypting reader. Otherwise it transparently passes through legacy
// plaintext objects unchanged. Callers that know an object is SM4-encrypted
// (for example via S3 metadata) should call OpenSM4EnvelopeStreamWithOptions
// with RequireEncrypted=true to prevent plaintext downgrade attacks.
func OpenSM4EnvelopeStream(ctx context.Context, objectKey string, src io.ReadCloser, wrapper *secrets.Cipher) (io.ReadCloser, error) {
	return OpenSM4EnvelopeStreamWithOptions(ctx, objectKey, src, wrapper, SM4OpenOptions{})
}

// OpenSM4EnvelopeStreamWithOptions opens an SM4-GCM envelope stream with
// explicit downgrade protection controls.
func OpenSM4EnvelopeStreamWithOptions(ctx context.Context, objectKey string, src io.ReadCloser, wrapper *secrets.Cipher, opts SM4OpenOptions) (io.ReadCloser, error) {
	if src == nil {
		return nil, fmt.Errorf("nil object stream")
	}
	var magic [len(SM4EnvelopeMagic)]byte
	n, err := io.ReadFull(src, magic[:])
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			if opts.RequireEncrypted {
				return nil, fmt.Errorf("sm4 encrypted object %s is missing %s header", objectKey, SM4EnvelopeMagic)
			}
			return &passthroughReadCloser{Reader: io.MultiReader(bytes.NewReader(magic[:n]), src), closer: src}, nil
		}
		return nil, err
	}
	if string(magic[:]) != SM4EnvelopeMagic {
		if opts.RequireEncrypted {
			return nil, fmt.Errorf("sm4 encrypted object %s is missing %s header", objectKey, SM4EnvelopeMagic)
		}
		return &passthroughReadCloser{Reader: io.MultiReader(bytes.NewReader(magic[:]), src), closer: src}, nil
	}
	if wrapper == nil {
		return nil, fmt.Errorf("sm4 encrypted object requires a configured credential cipher")
	}

	allowFallback := opts.PlaintextFallback && !opts.RequireEncrypted
	peeked := make([]byte, 0, len(SM4EnvelopeMagic)+14)
	peeked = append(peeked, magic[:]...)
	passthrough := func() io.ReadCloser {
		return &passthroughReadCloser{Reader: io.MultiReader(bytes.NewReader(peeked), src), closer: src}
	}

	var fixed [4 + 8 + 2]byte
	fn, err := io.ReadFull(src, fixed[:])
	peeked = append(peeked, fixed[:fn]...)
	if err != nil {
		if allowFallback && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
			return passthrough(), nil
		}
		return nil, fmt.Errorf("read sm4 object header: %w", err)
	}
	chunkSize := int(binary.BigEndian.Uint32(fixed[0:4]))
	plainSize := binary.BigEndian.Uint64(fixed[4:12])
	wrappedLen := int(binary.BigEndian.Uint16(fixed[12:14]))
	if chunkSize <= 0 || chunkSize > sm4MaxChunkSize {
		if allowFallback {
			return passthrough(), nil
		}
		return nil, fmt.Errorf("invalid sm4 object chunk size %d", chunkSize)
	}
	if wrappedLen == 0 {
		if allowFallback {
			return passthrough(), nil
		}
		return nil, fmt.Errorf("invalid sm4 object wrapped dek length 0")
	}
	if opts.ObjectSize > 0 {
		expectedSize, ok := expectedSM4EnvelopeSize(chunkSize, plainSize, wrappedLen)
		if !ok || expectedSize != opts.ObjectSize {
			if allowFallback {
				return passthrough(), nil
			}
			return nil, fmt.Errorf("sm4 object size %d does not match envelope header", opts.ObjectSize)
		}
	}

	wrappedBytes := make([]byte, wrappedLen)
	wn, err := io.ReadFull(src, wrappedBytes)
	peeked = append(peeked, wrappedBytes[:wn]...)
	if err != nil {
		if allowFallback && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
			return passthrough(), nil
		}
		return nil, fmt.Errorf("read sm4 wrapped dek: %w", err)
	}
	var baseNonce [sm4GCMNonceSize]byte
	bn, err := io.ReadFull(src, baseNonce[:])
	peeked = append(peeked, baseNonce[:bn]...)
	if err != nil {
		if allowFallback && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
			return passthrough(), nil
		}
		return nil, fmt.Errorf("read sm4 base nonce: %w", err)
	}

	dek, err := wrapper.DecryptContext(ctx, string(wrappedBytes))
	if err != nil {
		if allowFallback {
			return passthrough(), nil
		}
		return nil, fmt.Errorf("unwrap object sm4 dek: %w", err)
	}
	defer clear(dek)
	aead, err := cryptoagile.NewAEAD(cryptoagile.ProfileSM, dek)
	if err != nil {
		return nil, fmt.Errorf("create object sm4-gcm decryptor: %w", err)
	}

	// Bound the ciphertext frame buffer to min(chunkSize, plainSize) so a
	// tampered header chunkSize on a small object cannot amplify memory use.
	allocChunk := chunkSize
	if plainSize < uint64(allocChunk) {
		allocChunk = int(plainSize)
	}

	return &sm4DecryptReadCloser{
		src:       src,
		objectKey: objectKey,
		aead:      aead,
		baseNonce: baseNonce,
		chunkSize: chunkSize,
		remaining: plainSize,
		expectZ:   plainSize == 0,
		ctBuf:     make([]byte, allocChunk+sm4GCMTagSize),
	}, nil
}

type passthroughReadCloser struct {
	io.Reader
	closer io.Closer
}

func (p *passthroughReadCloser) Close() error {
	if p.closer == nil {
		return nil
	}
	return p.closer.Close()
}

type sm4DecryptReadCloser struct {
	src       io.ReadCloser
	objectKey string
	aead      cipher.AEAD
	baseNonce [sm4GCMNonceSize]byte
	chunkSize int
	remaining uint64
	expectZ   bool
	chunkIdx  uint64
	ctBuf     []byte
	plainBuf  []byte
	plainOff  int
	done      bool
}

func (r *sm4DecryptReadCloser) Read(p []byte) (int, error) {
	for {
		if r.plainOff < len(r.plainBuf) {
			n := copy(p, r.plainBuf[r.plainOff:])
			r.plainOff += n
			return n, nil
		}
		if r.done {
			return 0, io.EOF
		}

		var lenBuf [4]byte
		if _, err := io.ReadFull(r.src, lenBuf[:]); err != nil {
			return 0, fmt.Errorf("sm4 object stream truncated before final frame: %w", err)
		}
		plainLen := uint64(binary.BigEndian.Uint32(lenBuf[:]))
		if plainLen > uint64(r.chunkSize) || plainLen > r.remaining {
			return 0, fmt.Errorf("sm4 object frame length %d exceeds expected bounds", plainLen)
		}
		if !r.expectZ && plainLen == 0 {
			return 0, fmt.Errorf("unexpected empty sm4 frame before EOF")
		}

		ctLen := int(plainLen) + sm4GCMTagSize
		ct := r.ctBuf[:ctLen]
		if _, err := io.ReadFull(r.src, ct); err != nil {
			return 0, fmt.Errorf("read sm4 ciphertext frame: %w", err)
		}

		isFinal := r.expectZ || plainLen == r.remaining
		nonce := deriveChunkNonce(r.baseNonce, r.chunkIdx)
		aad := buildChunkAAD(r.objectKey, r.chunkIdx, isFinal)
		r.chunkIdx++

		opened, err := r.aead.Open(r.plainBuf[:0], nonce[:], ct, aad)
		if err != nil {
			return 0, fmt.Errorf("sm4 object authentication failed: %w", err)
		}
		r.remaining -= plainLen
		r.expectZ = false
		if isFinal {
			// Reject trailing unauthenticated bytes appended after the final frame
			// BEFORE exposing opened plaintext to subsequent Read calls.
			// Use io.ReadFull so compliant io.Readers that return (0, nil) once
			// before io.EOF are handled accurately.
			var extra [1]byte
			if n, err := io.ReadFull(r.src, extra[:]); n > 0 || !errors.Is(err, io.EOF) {
				clear(opened)
				r.plainBuf = nil
				r.plainOff = 0
				return 0, fmt.Errorf("sm4 object has unexpected trailing data after final frame")
			}
			r.plainBuf = opened
			r.plainOff = 0
			r.done = true
			if len(opened) == 0 {
				return 0, io.EOF
			}
		} else {
			r.plainBuf = opened
			r.plainOff = 0
		}
	}
}

func (r *sm4DecryptReadCloser) Close() error {
	if r.src == nil {
		return nil
	}
	return r.src.Close()
}

func deriveChunkNonce(base [sm4GCMNonceSize]byte, chunkIdx uint64) [sm4GCMNonceSize]byte {
	var nonce [sm4GCMNonceSize]byte
	copy(nonce[:], base[:])
	var seq [8]byte
	binary.BigEndian.PutUint64(seq[:], chunkIdx)
	for i := 0; i < 8; i++ {
		nonce[4+i] ^= seq[i]
	}
	return nonce
}

func buildChunkAAD(objectKey string, chunkIdx uint64, isFinal bool) []byte {
	buf := make([]byte, 0, len(SM4EnvelopeMagic)+1+len(objectKey)+1+8+1)
	buf = append(buf, SM4EnvelopeMagic...)
	buf = append(buf, ':')
	buf = append(buf, objectKey...)
	buf = append(buf, ':')
	buf = binary.BigEndian.AppendUint64(buf, chunkIdx)
	if isFinal {
		buf = append(buf, 1)
	} else {
		buf = append(buf, 0)
	}
	return buf
}

func extractPlainSize(stat minio.ObjectInfo) int64 {
	for k, v := range stat.UserMetadata {
		if strings.EqualFold(k, metaPlainSizeHeader) || strings.EqualFold(k, "X-Amz-Meta-"+metaPlainSizeHeader) {
			if parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && parsed >= 0 {
				return parsed
			}
		}
	}
	for k, vals := range stat.Metadata {
		if strings.EqualFold(k, metaPlainSizeHeader) || strings.EqualFold(k, "X-Amz-Meta-"+metaPlainSizeHeader) {
			for _, v := range vals {
				if parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && parsed >= 0 {
					return parsed
				}
			}
		}
	}
	return stat.Size
}

func hasSM4EncryptionMetadata(stat minio.ObjectInfo) bool {
	for k, v := range stat.UserMetadata {
		if (strings.EqualFold(k, metaEncHeader) || strings.EqualFold(k, "X-Amz-Meta-"+metaEncHeader)) && strings.TrimSpace(v) != "" {
			return true
		}
	}
	for k, vals := range stat.Metadata {
		if strings.EqualFold(k, metaEncHeader) || strings.EqualFold(k, "X-Amz-Meta-"+metaEncHeader) {
			for _, v := range vals {
				if strings.TrimSpace(v) != "" {
					return true
				}
			}
		}
	}
	return false
}

func (s *S3Store) putSM4(ctx context.Context, key string, plain io.Reader, plainSize int64, contentType string) error {
	encReader, encSize, err := NewSM4EnvelopeEncryptReader(ctx, key, plain, plainSize, sm4DefaultChunkSize, s.cipher)
	if err != nil {
		return fmt.Errorf("encrypt object %s: %w", key, err)
	}
	_, kid := s.cipher.ActiveKeyRef()
	opts := minio.PutObjectOptions{
		ContentType: contentType,
		UserMetadata: map[string]string{
			metaEncHeader:       "sm4-gcm-v1",
			metaPlainSizeHeader: strconv.FormatInt(plainSize, 10),
			metaCipherKIDHeader: kid,
		},
	}
	if _, err := s.client.PutObject(ctx, s.bucket, key, encReader, encSize, opts); err != nil {
		return fmt.Errorf("put sm4 object %s: %w", key, err)
	}
	return nil
}

// --- Multipart SM4-GCM streaming uploads (zero plaintext persisted to S3) ---

type sm4MultipartManifest struct {
	Key         string `json:"key"`
	ContentType string `json:"contentType"`
}

func isValidSM4UploadID(uploadID string) bool {
	if !strings.HasPrefix(uploadID, sm4MultipartPrefix) {
		return false
	}
	suffix := strings.TrimPrefix(uploadID, sm4MultipartPrefix)
	if len(suffix) != 32 {
		return false
	}
	for i := 0; i < len(suffix); i++ {
		c := suffix[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func sm4StagingPrefix(uploadID string) string {
	return sm4StagingRoot + uploadID + "/"
}

func sm4ManifestKey(uploadID string) string {
	return sm4StagingPrefix(uploadID) + "manifest"
}

func sm4PartKeyPrefix(uploadID string, part int) string {
	return fmt.Sprintf("%spart-%05d-", sm4StagingPrefix(uploadID), part)
}

func parseSM4PartObjectKey(prefix, fullKey string) (partNum int, plainSize int64, etag string, ok bool) {
	name := strings.TrimPrefix(fullKey, prefix)
	if !strings.HasPrefix(name, "part-") {
		return 0, 0, "", false
	}
	rest := strings.TrimPrefix(name, "part-")
	fields := strings.SplitN(rest, "-", 3)
	if len(fields) != 3 {
		return 0, 0, "", false
	}
	p, err1 := strconv.Atoi(fields[0])
	sz, err2 := strconv.ParseInt(fields[1], 10, 64)
	if err1 != nil || err2 != nil || p <= 0 || sz < 0 || strings.TrimSpace(fields[2]) == "" {
		return 0, 0, "", false
	}
	return p, sz, fields[2], true
}

func (s *S3Store) newSM4Multipart(ctx context.Context, key, contentType string) (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate sm4 multipart id: %w", err)
	}
	uploadID := sm4MultipartPrefix + hex.EncodeToString(raw[:])
	manifestBytes, err := json.Marshal(sm4MultipartManifest{Key: key, ContentType: contentType})
	if err != nil {
		return "", err
	}
	if err := s.putSM4(ctx, sm4ManifestKey(uploadID), bytes.NewReader(manifestBytes), int64(len(manifestBytes)), "application/json"); err != nil {
		return "", fmt.Errorf("create sm4 multipart manifest %s: %w", key, err)
	}
	return uploadID, nil
}

func (s *S3Store) putSM4Part(ctx context.Context, key, uploadID string, part int, body io.Reader, size int64) (ports.MultipartPart, error) {
	if !isValidSM4UploadID(uploadID) || part <= 0 || size < 0 {
		return ports.MultipartPart{}, fmt.Errorf("invalid sm4 multipart part %d", part)
	}
	var tagBytes [12]byte
	if _, err := rand.Read(tagBytes[:]); err != nil {
		return ports.MultipartPart{}, fmt.Errorf("generate part tag: %w", err)
	}
	etag := hex.EncodeToString(tagBytes[:])
	partPrefix := sm4PartKeyPrefix(uploadID, part)
	partKey := fmt.Sprintf("%s%d-%s", partPrefix, size, etag)
	// Upload the replacement part FIRST so a failed retry never destroys a
	// previously uploaded valid part.
	if err := s.putSM4(ctx, partKey, body, size, "application/octet-stream"); err != nil {
		return ports.MultipartPart{}, fmt.Errorf("put sm4 part %d of %s: %w", part, key, err)
	}
	// Best-effort cleanup of any stale prior attempts for the same part number.
	s.deleteStaleSM4Parts(ctx, partPrefix, partKey)
	return ports.MultipartPart{Number: part, Size: size, ETag: etag}, nil
}

func (s *S3Store) deleteStaleSM4Parts(ctx context.Context, partPrefix, keepKey string) {
	for object := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: partPrefix, Recursive: true}) {
		if object.Err != nil {
			return
		}
		if object.Key == keepKey {
			continue
		}
		_ = s.Delete(ctx, object.Key)
	}
}

func (s *S3Store) listSM4Parts(ctx context.Context, _ string, uploadID string) ([]ports.MultipartPart, error) {
	if !isValidSM4UploadID(uploadID) {
		return nil, apperror.ErrNotFound
	}
	prefix := sm4StagingPrefix(uploadID)
	hasManifest := false
	type latestPart struct {
		part    ports.MultipartPart
		modTime time.Time
		key     string
	}
	byPart := make(map[int]latestPart, 8)
	for object := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if object.Err != nil {
			return nil, fmt.Errorf("list sm4 multipart %s: %w", uploadID, object.Err)
		}
		if object.Key == sm4ManifestKey(uploadID) {
			hasManifest = true
			continue
		}
		if num, sz, etag, ok := parseSM4PartObjectKey(prefix, object.Key); ok {
			prev, exists := byPart[num]
			if !exists || object.LastModified.After(prev.modTime) || (object.LastModified.Equal(prev.modTime) && object.Key > prev.key) {
				byPart[num] = latestPart{
					part:    ports.MultipartPart{Number: num, Size: sz, ETag: etag},
					modTime: object.LastModified,
					key:     object.Key,
				}
			}
		}
	}
	if !hasManifest {
		return nil, apperror.ErrNotFound
	}
	parts := make([]ports.MultipartPart, 0, len(byPart))
	for _, entry := range byPart {
		parts = append(parts, entry.part)
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].Number < parts[j].Number })
	return parts, nil
}

func (s *S3Store) completeSM4Multipart(ctx context.Context, key, uploadID string, parts []ports.MultipartPart) (int64, error) {
	if !isValidSM4UploadID(uploadID) {
		return 0, apperror.ErrNotFound
	}
	if len(parts) == 0 {
		return 0, fmt.Errorf("sm4 multipart complete requires at least one part")
	}
	manifestRaw, err := s.Get(ctx, sm4ManifestKey(uploadID))
	if err != nil {
		if errors.Is(err, apperror.ErrContentUnavailable) {
			return 0, apperror.ErrNotFound
		}
		return 0, fmt.Errorf("load sm4 multipart manifest: %w", err)
	}
	var manifest sm4MultipartManifest
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		return 0, fmt.Errorf("decode sm4 multipart manifest: %w", err)
	}
	if manifest.Key != key {
		return 0, fmt.Errorf("sm4 multipart manifest key mismatch")
	}

	prefix := sm4StagingPrefix(uploadID)
	type stagingPart struct {
		key     string
		size    int64
		etag    string
		modTime time.Time
	}
	byPart := make(map[int][]stagingPart, len(parts))
	for object := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if object.Err != nil {
			return 0, fmt.Errorf("list sm4 staging parts: %w", object.Err)
		}
		if num, sz, etag, ok := parseSM4PartObjectKey(prefix, object.Key); ok {
			byPart[num] = append(byPart[num], stagingPart{
				key: object.Key, size: sz, etag: etag, modTime: object.LastModified,
			})
		}
	}

	ordered := append([]ports.MultipartPart(nil), parts...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Number < ordered[j].Number })
	seenParts := make(map[int]struct{}, len(ordered))
	partKeys := make([]string, 0, len(ordered))
	var totalPlain int64
	for _, want := range ordered {
		if _, dup := seenParts[want.Number]; dup {
			return 0, fmt.Errorf("duplicate sm4 staging part %d", want.Number)
		}
		seenParts[want.Number] = struct{}{}
		candidates := byPart[want.Number]
		if len(candidates) == 0 {
			return 0, fmt.Errorf("missing sm4 staging part %d", want.Number)
		}
		var found stagingPart
		matched := false
		if want.ETag != "" {
			for _, cand := range candidates {
				if cand.etag == want.ETag {
					found = cand
					matched = true
					break
				}
			}
			if !matched {
				return 0, fmt.Errorf("etag mismatch for sm4 staging part %d", want.Number)
			}
		} else {
			found = candidates[0]
			for _, cand := range candidates[1:] {
				if cand.modTime.After(found.modTime) || (cand.modTime.Equal(found.modTime) && cand.key > found.key) {
					found = cand
				}
			}
		}
		if found.size > math.MaxInt64-totalPlain {
			return 0, fmt.Errorf("sm4 multipart total size overflow")
		}
		partKeys = append(partKeys, found.key)
		totalPlain += found.size
	}

	// Stream decrypt every staging part sequentially into one canonical RAGSM401
	// object using an io.Pipe so memory stays O(1) regardless of file size.
	pipeCtx, cancelPipe := context.WithCancel(ctx)
	defer cancelPipe()
	pr, pw := io.Pipe()
	go func() {
		var copyErr error
		buf := make([]byte, sm4DefaultChunkSize)
		for _, partKey := range partKeys {
			partReader, openErr := s.Open(pipeCtx, partKey)
			if openErr != nil {
				copyErr = openErr
				break
			}
			_, copyErr = io.CopyBuffer(pw, partReader, buf)
			closeErr := partReader.Close()
			if copyErr != nil {
				break
			}
			if closeErr != nil {
				copyErr = closeErr
				break
			}
		}
		_ = pw.CloseWithError(copyErr)
	}()

	putErr := s.putSM4(ctx, key, pr, totalPlain, manifest.ContentType)
	cancelPipe()
	_ = pr.Close()
	if putErr != nil {
		return 0, fmt.Errorf("finalize sm4 multipart %s: %w", key, putErr)
	}
	_ = s.DeletePrefix(ctx, prefix)
	return totalPlain, nil
}

func (s *S3Store) abortSM4Multipart(ctx context.Context, uploadID string) error {
	if !isValidSM4UploadID(uploadID) {
		return nil
	}
	return s.DeletePrefix(ctx, sm4StagingPrefix(uploadID))
}
