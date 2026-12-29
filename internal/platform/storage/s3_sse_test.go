package storage

import (
	"testing"

	"github.com/minio/minio-go/v7"
)

func TestNewS3WithSSEAndPutOptions(t *testing.T) {
	t.Run("default none mode", func(t *testing.T) {
		store, err := NewS3("127.0.0.1:9000", "http://127.0.0.1:9000", "ak", "sk", "us-east-1", "bucket", false, true, 1024)
		if err != nil {
			t.Fatalf("NewS3: %v", err)
		}
		if store.SSEMode() != SSEModeNone || store.SSEKMSKeyID() != "" {
			t.Fatalf("unexpected sse config: %s %s", store.SSEMode(), store.SSEKMSKeyID())
		}
		opts, err := store.putOptions("text/plain")
		if err != nil {
			t.Fatalf("putOptions: %v", err)
		}
		if opts.ServerSideEncryption != nil || opts.ContentType != "text/plain" {
			t.Fatalf("unexpected putOptions: %+v", opts)
		}
	})

	t.Run("sse-s3 mode", func(t *testing.T) {
		store, err := NewS3WithSSE("127.0.0.1:9000", "", "ak", "sk", "us-east-1", "bucket", false, true, 1024, SSEOptions{Mode: "S3"})
		if err != nil {
			t.Fatalf("NewS3WithSSE s3: %v", err)
		}
		if store.SSEMode() != SSEModeS3 {
			t.Fatalf("SSEMode = %s, want s3", store.SSEMode())
		}
		opts, err := store.putOptions("application/pdf")
		if err != nil {
			t.Fatalf("putOptions s3: %v", err)
		}
		if opts.ServerSideEncryption == nil {
			t.Fatalf("expected non-nil ServerSideEncryption for sse-s3")
		}
	})

	t.Run("sse-kms mode", func(t *testing.T) {
		store, err := NewS3WithSSE("127.0.0.1:9000", "", "ak", "sk", "us-east-1", "bucket", false, true, 1024, SSEOptions{
			Mode:     SSEModeKMS,
			KMSKeyID: "arn:aws:kms:cn-north-1:123456789012:key/test",
		})
		if err != nil {
			t.Fatalf("NewS3WithSSE kms: %v", err)
		}
		if store.SSEMode() != SSEModeKMS || store.SSEKMSKeyID() != "arn:aws:kms:cn-north-1:123456789012:key/test" {
			t.Fatalf("unexpected kms sse config: %s %s", store.SSEMode(), store.SSEKMSKeyID())
		}
		opts, err := store.putOptions("application/octet-stream")
		if err != nil {
			t.Fatalf("putOptions kms: %v", err)
		}
		if opts.ServerSideEncryption == nil {
			t.Fatalf("expected non-nil ServerSideEncryption for sse-kms")
		}
	})

	t.Run("validation errors and nil receivers", func(t *testing.T) {
		if _, err := NewS3WithSSE("127.0.0.1:9000", "", "ak", "sk", "us-east-1", "bucket", false, true, 0, SSEOptions{Mode: "sse-c"}); err == nil {
			t.Fatalf("expected error for unsupported SSE mode")
		}
		if _, err := NewS3WithSSE("127.0.0.1:9000", "", "ak", "sk", "us-east-1", "bucket", false, true, 0, SSEOptions{Mode: SSEModeKMS}); err == nil {
			t.Fatalf("expected error when kms key id is missing")
		}
		if _, err := NewS3WithSSE("127.0.0.1:9000", "not-a-url", "ak", "sk", "us-east-1", "bucket", false, true, 0, SSEOptions{}); err == nil {
			t.Fatalf("expected error for relative public endpoint")
		}
		var nilStore *S3Store
		if nilStore.SSEMode() != SSEModeNone || nilStore.SSEKMSKeyID() != "" {
			t.Fatalf("nil receiver should report none / empty")
		}
		if !missingMultipart(minio.ErrorResponse{Code: "NoSuchUpload"}) || missingMultipart(minio.ErrorResponse{Code: "AccessDenied"}) {
			t.Fatalf("unexpected missingMultipart classification")
		}
	})
}
