package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/encrypt"
)

const (
	SSEModeNone = "none"
	SSEModeS3   = "s3"
	SSEModeKMS  = "kms"
	SSEModeSM4  = "sm4"
)

// SSEOptions configures S3-compatible server-side or application-level envelope
// encryption for written objects. SSE-S3 and SSE-KMS are transparent to
// multipart upload parts and browser presigned direct uploads. SSEModeSM4
// applies chunked streaming SM4-GCM encryption with per-object DEKs wrapped by
// Cipher (and forces proxy multipart uploads so zero plaintext hits S3).
type SSEOptions struct {
	Mode                string
	KMSKeyID            string
	Cipher              *secrets.Cipher
	UseWorkloadIdentity bool
}

type S3Store struct {
	client *minio.Client
	// core owns multipart calls; the high-level Client does not expose them.
	core *minio.Core
	// signer uses the browser-reachable endpoint. Nil means direct uploads are
	// disabled and the API proxies parts instead.
	signer         *minio.Client
	bucket         string
	region         string
	maxObjectBytes int64
	sseMode        string
	sseKMSKeyID    string
	cipher         *secrets.Cipher
}

func NewS3(endpoint, publicEndpoint, accessKey, secretKey, region, bucket string, useTLS, forcePathStyle bool, maxObjectBytes int64) (*S3Store, error) {
	return NewS3WithSSE(endpoint, publicEndpoint, accessKey, secretKey, region, bucket, useTLS, forcePathStyle, maxObjectBytes, SSEOptions{})
}

func NewS3WithSSE(endpoint, publicEndpoint, accessKey, secretKey, region, bucket string, useTLS, forcePathStyle bool, maxObjectBytes int64, sse SSEOptions) (*S3Store, error) {
	sseMode := strings.ToLower(strings.TrimSpace(sse.Mode))
	if sseMode == "" {
		sseMode = SSEModeNone
	}
	switch sseMode {
	case SSEModeNone, SSEModeS3, SSEModeKMS, SSEModeSM4:
	default:
		return nil, fmt.Errorf("unsupported S3_SSE_MODE %q (expected none, s3, kms, or sm4)", sse.Mode)
	}
	sseKMSKeyID := strings.TrimSpace(sse.KMSKeyID)
	if sseMode == SSEModeKMS && sseKMSKeyID == "" {
		return nil, fmt.Errorf("S3_SSE_KMS_KEY_ID is required when S3_SSE_MODE=kms")
	}
	if sseMode == SSEModeSM4 && sse.Cipher == nil {
		return nil, fmt.Errorf("credential cipher is required when S3_SSE_MODE=sm4")
	}
	var creds *credentials.Credentials
	if sse.UseWorkloadIdentity || (strings.TrimSpace(accessKey) == "" && strings.TrimSpace(secretKey) == "") {
		// Support AWS workload identity (EKS IRSA, ECS / EKS Pod Identity, EC2
		// IMDS) and standard AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY env
		// credentials without static S3_ACCESS_KEY / S3_SECRET_KEY pairs.
		// Unlike credentials.NewChainCredentials (which swallows errors and
		// falls back to SignatureAnonymous), workloadIdentityProvider fails
		// closed and surfaces the underlying IAM/STS error.
		creds = credentials.New(&workloadIdentityProvider{
			env: &credentials.EnvAWS{},
			iam: &credentials.IAM{
				Client: &http.Client{Timeout: 5 * time.Second},
				Region: region,
			},
		})
	} else {
		creds = credentials.NewStaticV4(accessKey, secretKey, "")
	}
	options := &minio.Options{Creds: creds, Secure: useTLS, Region: region}
	if forcePathStyle {
		// S3-compatible endpoints such as MinIO cannot be addressed as
		// bucket.host, so path-style has to be requested explicitly. Leaving the
		// option at its zero value keeps the client's own endpoint detection.
		options.BucketLookup = minio.BucketLookupPath
	}
	client, err := minio.New(endpoint, options)
	if err != nil {
		return nil, fmt.Errorf("create object storage client: %w", err)
	}
	core, err := minio.NewCore(endpoint, options)
	if err != nil {
		return nil, fmt.Errorf("create object storage core client: %w", err)
	}
	var signer *minio.Client
	if public := strings.TrimSpace(publicEndpoint); public != "" {
		parsed, parseErr := url.Parse(public)
		if parseErr != nil || parsed.Host == "" {
			return nil, fmt.Errorf("S3_PUBLIC_ENDPOINT must be an absolute URL")
		}
		publicOptions := &minio.Options{
			Creds:        options.Creds,
			Secure:       parsed.Scheme == "https",
			Region:       region,
			BucketLookup: options.BucketLookup,
		}
		signer, err = minio.New(parsed.Host, publicOptions)
		if err != nil {
			return nil, fmt.Errorf("create public object storage client: %w", err)
		}
	}
	return &S3Store{
		client: client, core: core, signer: signer, bucket: bucket, region: region,
		maxObjectBytes: maxObjectBytes, sseMode: sseMode, sseKMSKeyID: sseKMSKeyID,
		cipher: sse.Cipher,
	}, nil
}

// SSEMode returns the configured server-side encryption mode (none, s3, or kms).
func (s *S3Store) SSEMode() string {
	if s == nil || s.sseMode == "" {
		return SSEModeNone
	}
	return s.sseMode
}

// SSEKMSKeyID returns the configured SSE-KMS key identifier, if any.
func (s *S3Store) SSEKMSKeyID() string {
	if s == nil {
		return ""
	}
	return s.sseKMSKeyID
}

func (s *S3Store) putOptions(contentType string) (minio.PutObjectOptions, error) {
	opts := minio.PutObjectOptions{ContentType: contentType}
	switch s.sseMode {
	case SSEModeS3:
		opts.ServerSideEncryption = encrypt.NewSSE()
	case SSEModeKMS:
		sse, err := encrypt.NewSSEKMS(s.sseKMSKeyID, nil)
		if err != nil {
			return minio.PutObjectOptions{}, fmt.Errorf("configure s3 sse-kms: %w", err)
		}
		opts.ServerSideEncryption = sse
	}
	return opts, nil
}

// Ready reports whether the configured bucket is reachable. A TCP check on the
// endpoint passes even when credentials are wrong or the bucket was removed.
func (s *S3Store) Ready(ctx context.Context) error {
	exists, err := s.client.BucketExists(ctx, s.bucket)
	if err != nil {
		return fmt.Errorf("check object bucket: %w", err)
	}
	if !exists {
		return fmt.Errorf("s3 bucket %q does not exist", s.bucket)
	}
	return nil
}

func (s *S3Store) EnsureBucket(ctx context.Context) error {
	exists, err := s.client.BucketExists(ctx, s.bucket)
	if err != nil {
		return fmt.Errorf("check object bucket: %w", err)
	}
	if exists {
		return nil
	}
	// The existence check and the create are not atomic. Every component calls
	// this while bootstrapping, so on a fresh bucket the losers of that race get
	// BucketAlreadyOwnedByYou; that is the state this call is asking for, and
	// failing here would only depend on start-up ordering.
	if err := s.client.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{Region: s.region}); err != nil {
		switch minio.ToErrorResponse(err).Code {
		case "BucketAlreadyOwnedByYou", "BucketAlreadyExists":
			return nil
		}
		return fmt.Errorf("create object bucket: %w", err)
	}
	return nil
}

// ObjectCipher reports the effective encryption algorithm applied to stored objects.
func (s *S3Store) ObjectCipher() string {
	switch s.SSEMode() {
	case SSEModeS3:
		return "sse-s3-aes256"
	case SSEModeKMS:
		return "sse-kms"
	case SSEModeSM4:
		return "sm4-gcm-v1"
	default:
		return "none"
	}
}

func (s *S3Store) Put(ctx context.Context, key string, content []byte, contentType string) error {
	return s.PutReader(ctx, key, bytes.NewReader(content), int64(len(content)), contentType)
}

// PutReader streams an object of known byte length straight to S3/MinIO without
// buffering the full payload in memory.
func (s *S3Store) PutReader(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	if body == nil {
		if size > 0 {
			return fmt.Errorf("put object %s: nil body for size %d", key, size)
		}
		body = bytes.NewReader(nil)
	}
	if s.sseMode == SSEModeSM4 {
		return s.putSM4(ctx, key, body, size, contentType)
	}
	opts, err := s.putOptions(contentType)
	if err != nil {
		return err
	}
	if _, err := s.client.PutObject(ctx, s.bucket, key, body, size, opts); err != nil {
		return fmt.Errorf("put object %s: %w", key, err)
	}
	return nil
}

// NewMultipart starts a resumable upload. The content type is fixed on the
// upload so the completed object carries it without a second metadata write.
func (s *S3Store) NewMultipart(ctx context.Context, key, contentType string) (string, error) {
	if s.sseMode == SSEModeSM4 {
		return s.newSM4Multipart(ctx, key, contentType)
	}
	opts, err := s.putOptions(contentType)
	if err != nil {
		return "", err
	}
	uploadID, err := s.core.NewMultipartUpload(ctx, s.bucket, key, opts)
	if err != nil {
		return "", fmt.Errorf("start multipart upload %s: %w", key, err)
	}
	return uploadID, nil
}

func (s *S3Store) PutPart(ctx context.Context, key, uploadID string, part int, body io.Reader, size int64) (ports.MultipartPart, error) {
	if s.sseMode == SSEModeSM4 || strings.HasPrefix(uploadID, sm4MultipartPrefix) {
		return s.putSM4Part(ctx, key, uploadID, part, body, size)
	}
	stored, err := s.core.PutObjectPart(ctx, s.bucket, key, uploadID, part, body, size, minio.PutObjectPartOptions{})
	if err != nil {
		return ports.MultipartPart{}, fmt.Errorf("put part %d of %s: %w", part, key, err)
	}
	return ports.MultipartPart{Number: stored.PartNumber, Size: stored.Size, ETag: stored.ETag}, nil
}

func (s *S3Store) PresignPart(ctx context.Context, key, uploadID string, part int, ttl time.Duration) (string, error) {
	if s.sseMode == SSEModeSM4 || strings.HasPrefix(uploadID, sm4MultipartPrefix) {
		return "", fmt.Errorf("direct presigned uploads are disabled when S3_SSE_MODE=sm4")
	}
	if s.signer == nil {
		return "", fmt.Errorf("direct uploads are not configured")
	}
	params := url.Values{"partNumber": {strconv.Itoa(part)}, "uploadId": {uploadID}}
	signed, err := s.signer.PresignHeader(ctx, http.MethodPut, s.bucket, key, ttl, params, nil)
	if err != nil {
		return "", fmt.Errorf("presign part %d of %s: %w", part, key, err)
	}
	return signed.String(), nil
}

func (s *S3Store) ListParts(ctx context.Context, key, uploadID string) ([]ports.MultipartPart, error) {
	if s.sseMode == SSEModeSM4 || strings.HasPrefix(uploadID, sm4MultipartPrefix) {
		return s.listSM4Parts(ctx, key, uploadID)
	}
	var parts []ports.MultipartPart
	marker := 0
	for {
		result, err := s.core.ListObjectParts(ctx, s.bucket, key, uploadID, marker, 1000)
		if err != nil {
			if missingMultipart(err) {
				return nil, apperror.ErrNotFound
			}
			return nil, fmt.Errorf("list parts of %s: %w", key, err)
		}
		for _, part := range result.ObjectParts {
			parts = append(parts, ports.MultipartPart{Number: part.PartNumber, Size: part.Size, ETag: part.ETag})
		}
		if !result.IsTruncated || result.NextPartNumberMarker <= marker {
			return parts, nil
		}
		marker = result.NextPartNumberMarker
	}
}

func (s *S3Store) CompleteMultipart(ctx context.Context, key, uploadID string, parts []ports.MultipartPart) (int64, error) {
	if s.sseMode == SSEModeSM4 || strings.HasPrefix(uploadID, sm4MultipartPrefix) {
		return s.completeSM4Multipart(ctx, key, uploadID, parts)
	}
	completed := make([]minio.CompletePart, 0, len(parts))
	for _, part := range parts {
		completed = append(completed, minio.CompletePart{PartNumber: part.Number, ETag: part.ETag})
	}
	info, err := s.core.CompleteMultipartUpload(ctx, s.bucket, key, uploadID, completed, minio.PutObjectOptions{})
	if err != nil {
		return 0, fmt.Errorf("complete multipart upload %s: %w", key, err)
	}
	return info.Size, nil
}

// AbortMultipart is idempotent: a missing upload is already in the state the
// caller wants, which is what an expiry sweeper needs on a second pass.
func (s *S3Store) AbortMultipart(ctx context.Context, key, uploadID string) error {
	if strings.TrimSpace(uploadID) == "" {
		return nil
	}
	if s.sseMode == SSEModeSM4 || strings.HasPrefix(uploadID, sm4MultipartPrefix) {
		return s.abortSM4Multipart(ctx, uploadID)
	}
	if err := s.core.AbortMultipartUpload(ctx, s.bucket, key, uploadID); err != nil {
		if missingMultipart(err) {
			return nil
		}
		return fmt.Errorf("abort multipart upload %s: %w", key, err)
	}
	return nil
}

func missingMultipart(err error) bool {
	switch minio.ToErrorResponse(err).Code {
	case "NoSuchUpload", "NoSuchKey", "NotFound":
		return true
	}
	return false
}

func (s *S3Store) Get(ctx context.Context, key string) ([]byte, error) {
	if s.maxObjectBytes > 0 {
		if _, err := s.Stat(ctx, key); err != nil {
			return nil, err
		}
	}
	reader, err := s.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	content, err := readLimited(reader, s.maxObjectBytes)
	if err != nil {
		if missingObject(err) {
			return nil, apperror.ErrContentUnavailable
		}
		return nil, fmt.Errorf("read object %s: %w", key, err)
	}
	return content, nil
}

// Stat reports the stored object's plaintext size. Missing objects map to
// ErrContentUnavailable so callers can fail before writing headers.
func (s *S3Store) Stat(ctx context.Context, key string) (int64, error) {
	stat, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		if missingObject(err) {
			return 0, apperror.ErrContentUnavailable
		}
		return 0, fmt.Errorf("stat object %s: %w", key, err)
	}
	size := extractPlainSize(stat)
	if s.maxObjectBytes > 0 && size > s.maxObjectBytes {
		return 0, fmt.Errorf("object %s is %d bytes, above the %d byte read limit", key, size, s.maxObjectBytes)
	}
	return size, nil
}

// Open returns a lazy stream for callers that decode incrementally. When a
// credential cipher is attached, SM4-GCM envelopes ("RAGSM401") are decrypted
// on the fly in O(n) time and O(1) memory while legacy plaintext objects pass
// through unchanged. If S3 object metadata declares SM4 encryption (Rag-Enc /
// X-Amz-Meta-Rag-Enc), Open fails closed instead of downgrading to plaintext.
func (s *S3Store) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	object, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		if missingObject(err) {
			return nil, apperror.ErrContentUnavailable
		}
		return nil, fmt.Errorf("open object %s: %w", key, err)
	}
	info, statErr := object.Stat()
	if statErr != nil {
		_ = object.Close()
		if missingObject(statErr) {
			return nil, apperror.ErrContentUnavailable
		}
		return nil, fmt.Errorf("open object %s: %w", key, statErr)
	}
	requireEncrypted := hasSM4EncryptionMetadata(info)
	if s.cipher == nil {
		if requireEncrypted {
			_ = object.Close()
			return nil, fmt.Errorf("open object %s: sm4 encrypted object requires a configured credential cipher", key)
		}
		return object, nil
	}
	wrapped, err := OpenSM4EnvelopeStreamWithOptions(ctx, key, object, s.cipher, SM4OpenOptions{
		RequireEncrypted:  requireEncrypted,
		PlaintextFallback: !requireEncrypted,
		ObjectSize:        info.Size,
	})
	if err != nil {
		_ = object.Close()
		if missingObject(err) {
			return nil, apperror.ErrContentUnavailable
		}
		return nil, fmt.Errorf("open object %s: %w", key, err)
	}
	return wrapped, nil
}

// readLimited bounds how many bytes an object read may buffer. The +1 byte
// distinguishes "exactly at the limit" from "over the limit" without trusting
// a prior metadata call.
func readLimited(reader io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return io.ReadAll(reader)
	}
	content, err := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(content)) > maxBytes {
		return nil, fmt.Errorf("object exceeds the %d byte read limit", maxBytes)
	}
	return content, nil
}

// missingObject recognizes the S3 codes for an absent key or bucket. The
// object key itself stays out of the returned error so callers can surface a
// stable error to clients.
func missingObject(err error) bool {
	if err == nil {
		return false
	}
	var value minio.ErrorResponse
	if errors.As(err, &value) {
		return value.Code == "NoSuchKey" || value.Code == "NoSuchBucket"
	}
	var pointer *minio.ErrorResponse
	if errors.As(err, &pointer) && pointer != nil {
		return pointer.Code == "NoSuchKey" || pointer.Code == "NoSuchBucket"
	}
	return false
}

func (s *S3Store) Delete(ctx context.Context, key string) error {
	if err := s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("delete object %s: %w", key, err)
	}
	return nil
}

// DeletePrefix removes every object under a prefix. The prefix is matched after
// trimming a leading slash; an empty prefix would address the whole bucket and
// is rejected.
func (s *S3Store) DeletePrefix(ctx context.Context, prefix string) error {
	prefix = strings.TrimPrefix(strings.TrimSpace(prefix), "/")
	if prefix == "" {
		return fmt.Errorf("delete prefix: empty prefix")
	}
	keys := make([]string, 0, 64)
	for object := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if object.Err != nil {
			return fmt.Errorf("list prefix %s: %w", prefix, object.Err)
		}
		keys = append(keys, object.Key)
	}
	for start := 0; start < len(keys); start += 500 {
		end := start + 500
		if end > len(keys) {
			end = len(keys)
		}
		batch := keys[start:end]
		objects := make(chan minio.ObjectInfo, len(batch))
		for _, key := range batch {
			objects <- minio.ObjectInfo{Key: key}
		}
		close(objects)
		for removal := range s.client.RemoveObjects(ctx, s.bucket, objects, minio.RemoveObjectsOptions{}) {
			if removal.Err != nil {
				return fmt.Errorf("delete object %s: %w", removal.ObjectName, removal.Err)
			}
		}
	}
	return nil
}

// workloadIdentityProvider resolves AWS credentials from complete environment
// variables (AWS_ACCESS_KEY_ID + AWS_SECRET_ACCESS_KEY) or AWS workload
// identity (EKS IRSA, ECS / EKS Pod Identity, EC2 IMDS). Unlike minio-go's
// credentials.Chain, it fails closed and propagates IAM/STS errors rather than
// silently downgrading requests to SignatureAnonymous.
type workloadIdentityProvider struct {
	env    *credentials.EnvAWS
	iam    *credentials.IAM
	mu     sync.Mutex
	active credentials.Provider
}

func (p *workloadIdentityProvider) Retrieve() (credentials.Value, error) {
	return p.RetrieveWithCredContext(nil)
}

func (p *workloadIdentityProvider) RetrieveWithCredContext(cc *credentials.CredContext) (credentials.Value, error) {
	if p.env != nil {
		if creds, err := p.env.RetrieveWithCredContext(cc); err == nil &&
			strings.TrimSpace(creds.AccessKeyID) != "" &&
			strings.TrimSpace(creds.SecretAccessKey) != "" {
			p.mu.Lock()
			p.active = p.env
			p.mu.Unlock()
			return creds, nil
		}
	}
	if p.iam == nil {
		return credentials.Value{}, fmt.Errorf("aws workload identity credentials provider is not configured")
	}
	creds, err := p.iam.RetrieveWithCredContext(cc)
	if err != nil {
		return credentials.Value{}, fmt.Errorf("aws workload identity credentials: %w", err)
	}
	if strings.TrimSpace(creds.AccessKeyID) == "" || strings.TrimSpace(creds.SecretAccessKey) == "" {
		return credentials.Value{}, fmt.Errorf("aws workload identity credentials: empty access/secret key")
	}
	p.mu.Lock()
	p.active = p.iam
	p.mu.Unlock()
	return creds, nil
}

func (p *workloadIdentityProvider) IsExpired() bool {
	p.mu.Lock()
	active := p.active
	p.mu.Unlock()
	if active == nil {
		return true
	}
	return active.IsExpired()
}
