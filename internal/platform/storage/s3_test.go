package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/minio/minio-go/v7"
)

func TestReadLimitedEnforcesObjectCap(t *testing.T) {
	tests := []struct {
		name    string
		content string
		limit   int64
		wantErr bool
	}{
		{"below limit", "abc", 4, false},
		{"exactly at limit", "abcd", 4, false},
		{"one byte over", "abcde", 4, true},
		{"zero disables limit", strings.Repeat("x", 1024), 0, false},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			content, err := readLimited(bytes.NewReader([]byte(testCase.content)), testCase.limit)
			if testCase.wantErr {
				if err == nil {
					t.Fatalf("expected an over-limit error, read %d bytes", len(content))
				}
				return
			}
			if err != nil {
				t.Fatalf("readLimited: %v", err)
			}
			if string(content) != testCase.content {
				t.Fatalf("content = %q, want %q", content, testCase.content)
			}
		})
	}
}

func TestMissingObjectClassification(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"no such key", minio.ErrorResponse{Code: "NoSuchKey"}, true},
		{"no such bucket", minio.ErrorResponse{Code: "NoSuchBucket"}, true},
		{"pointer no such key", &minio.ErrorResponse{Code: "NoSuchKey"}, true},
		{"wrapped no such key", fmt.Errorf("read object: %w", minio.ErrorResponse{Code: "NoSuchKey"}), true},
		{"access denied", minio.ErrorResponse{Code: "AccessDenied"}, false},
		{"generic", errors.New("connection refused"), false},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := missingObject(testCase.err); got != testCase.want {
				t.Fatalf("missingObject(%v) = %v, want %v", testCase.err, got, testCase.want)
			}
		})
	}
}

func TestS3StoreReadyChecksBucketExistence(t *testing.T) {
	var status atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
	}))
	defer srv.Close()

	endpoint := strings.TrimPrefix(srv.URL, "http://")
	store, err := NewS3(endpoint, "", "ak", "sk", "us-east-1", "rag-bucket", false, true, 0)
	if err != nil {
		t.Fatalf("NewS3: %v", err)
	}

	status.Store(http.StatusNotFound)
	if err := store.Ready(context.Background()); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("Ready on missing bucket = %v, want does not exist error", err)
	}

	status.Store(http.StatusOK)
	if err := store.Ready(context.Background()); err != nil {
		t.Fatalf("Ready on existing bucket = %v, want nil", err)
	}

	status.Store(http.StatusInternalServerError)
	if err := store.Ready(context.Background()); err == nil {
		t.Fatal("Ready on 500 must fail")
	}
}

func decodeAWSChunkedBody(raw []byte, contentSha256 string) []byte {
	if !strings.HasPrefix(contentSha256, "STREAMING-") {
		return raw
	}
	var out bytes.Buffer
	rest := raw
	for len(rest) > 0 {
		idx := bytes.Index(rest, []byte("\r\n"))
		if idx < 0 {
			break
		}
		header := string(rest[:idx])
		sizeHex, _, _ := strings.Cut(header, ";")
		var chunkLen int
		if _, err := fmt.Sscanf(strings.TrimSpace(sizeHex), "%x", &chunkLen); err != nil {
			break
		}
		rest = rest[idx+2:]
		if chunkLen == 0 {
			break
		}
		if len(rest) < chunkLen {
			break
		}
		out.Write(rest[:chunkLen])
		rest = rest[chunkLen:]
		if bytes.HasPrefix(rest, []byte("\r\n")) {
			rest = rest[2:]
		}
	}
	return out.Bytes()
}

func TestS3StorePutReaderStreamsDirectly(t *testing.T) {
	var (
		gotMethod      string
		gotPath        string
		gotContentType string
		gotBody        []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotContentType = r.Header.Get("Content-Type")
			raw, _ := io.ReadAll(r.Body)
			gotBody = decodeAWSChunkedBody(raw, r.Header.Get("X-Amz-Content-Sha256"))
			w.Header().Set("ETag", `"etag-stream-1"`)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	endpoint := strings.TrimPrefix(srv.URL, "http://")
	store, err := NewS3(endpoint, "", "ak", "sk", "us-east-1", "rag-bucket", false, true, 0)
	if err != nil {
		t.Fatalf("NewS3: %v", err)
	}
	payload := []byte("streamed straight to s3 via PutReader")
	if err := store.PutReader(context.Background(), "tenants/t1/doc.txt", bytes.NewReader(payload), int64(len(payload)), "text/plain"); err != nil {
		t.Fatalf("PutReader: %v", err)
	}
	if gotMethod != http.MethodPut || gotPath != "/rag-bucket/tenants/t1/doc.txt" || gotContentType != "text/plain" {
		t.Fatalf("unexpected PUT request: method=%s path=%s ct=%q", gotMethod, gotPath, gotContentType)
	}
	if !bytes.Equal(gotBody, payload) {
		t.Fatalf("PUT body = %q, want %q", string(gotBody), string(payload))
	}
	if err := store.PutReader(context.Background(), "tenants/t1/nil.txt", nil, 5, "text/plain"); err == nil {
		t.Fatal("PutReader with nil body and positive size must fail")
	}
}

func TestNewS3WithWorkloadIdentityAndEnsureBucketRegion(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "irsa-env-ak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "irsa-env-sk")

	var makeBucketBody string
	var gotAuthHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthHeader = r.Header.Get("Authorization")
		switch r.Method {
		case http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case http.MethodPut:
			raw, _ := io.ReadAll(r.Body)
			makeBucketBody = string(raw)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	endpoint := strings.TrimPrefix(srv.URL, "http://")
	store, err := NewS3WithSSE(endpoint, "", "", "", "ap-southeast-1", "rag-bucket", false, true, 0, SSEOptions{
		UseWorkloadIdentity: true,
	})
	if err != nil {
		t.Fatalf("NewS3WithSSE(workload identity): %v", err)
	}
	if err := store.EnsureBucket(context.Background()); err != nil {
		t.Fatalf("EnsureBucket: %v", err)
	}
	if !strings.Contains(gotAuthHeader, "irsa-env-ak") {
		t.Fatalf("expected workload-identity chain to sign with AWS env/IAM creds, got Authorization=%q", gotAuthHeader)
	}
	if !strings.Contains(makeBucketBody, "ap-southeast-1") {
		t.Fatalf("expected MakeBucket request to include region ap-southeast-1, got body=%q", makeBucketBody)
	}
}
