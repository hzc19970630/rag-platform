package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"strings"
	"testing"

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
