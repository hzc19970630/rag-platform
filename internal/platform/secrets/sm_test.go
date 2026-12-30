package secrets

import (
	"bytes"
	"context"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
)

func TestSM4LocalKeyringAndAESMigration(t *testing.T) {
	ctx := context.Background()
	key32 := strings.Repeat("ab", 32)
	key16 := strings.Repeat("cd", 16)

	// 1. Seal historical credential under standard (AES-256-GCM).
	stdCipher, err := NewKeyringWithOptions(KeyringOptions{
		EntriesCSV:  "k1:" + key32,
		ActiveKeyID: "k1",
		Profile:     cryptoagile.ProfileStandard,
	})
	if err != nil {
		t.Fatalf("NewKeyringWithOptions(standard): %v", err)
	}
	if stdCipher.CipherAlgorithm() != cryptoagile.AEADAlgAES256GCM {
		t.Fatalf("CipherAlgorithm = %s, want aes-256-gcm", stdCipher.CipherAlgorithm())
	}
	plain := []byte(`{"apiKey":"sk-financial-secret-1234"}`)
	v2Env, err := stdCipher.EncryptContext(ctx, plain)
	if err != nil {
		t.Fatalf("standard Encrypt: %v", err)
	}
	if !strings.HasPrefix(v2Env, "v2:k1:") {
		t.Fatalf("expected v2:k1: envelope, got %q", v2Env)
	}

	// 2. Switch to CRYPTO_PROFILE=sm with both legacy 32B key and native 16B SM4 key.
	smCipher, err := NewKeyringWithOptions(KeyringOptions{
		EntriesCSV:  "k1:" + key32 + ",sm4k2:" + key16,
		ActiveKeyID: "sm4k2",
		Profile:     cryptoagile.ProfileSM,
	})
	if err != nil {
		t.Fatalf("NewKeyringWithOptions(sm): %v", err)
	}
	if smCipher.CipherAlgorithm() != cryptoagile.AEADAlgSM4GCM {
		t.Fatalf("CipherAlgorithm = %s, want sm4-gcm", smCipher.CipherAlgorithm())
	}
	// Historical AES-GCM envelope stays readable and is flagged for rotation in O(1).
	if !smCipher.NeedsRotation(v2Env) {
		t.Fatalf("expected historical v2: AES envelope to need rotation under sm profile")
	}
	gotLegacy, err := smCipher.DecryptContext(ctx, v2Env)
	if err != nil || !bytes.Equal(gotLegacy, plain) {
		t.Fatalf("SM cipher failed to decrypt historical v2 AES envelope: err=%v got=%q", err, gotLegacy)
	}

	// New encryption produces v2-sm4: envelope and never contains plaintext.
	smEnv, err := smCipher.EncryptContext(ctx, plain)
	if err != nil {
		t.Fatalf("SM Encrypt: %v", err)
	}
	if !strings.HasPrefix(smEnv, "v2-sm4:sm4k2:") {
		t.Fatalf("expected v2-sm4:sm4k2: envelope, got %q", smEnv)
	}
	if strings.Contains(smEnv, "sk-financial-secret-1234") {
		t.Fatalf("encrypted envelope leaked plaintext")
	}
	if smCipher.NeedsRotation(smEnv) {
		t.Fatalf("fresh v2-sm4: envelope should not need rotation")
	}
	gotSM, err := smCipher.DecryptContext(ctx, smEnv)
	if err != nil || !bytes.Equal(gotSM, plain) {
		t.Fatalf("SM Decrypt failed: err=%v got=%q", err, gotSM)
	}

	// 32-byte key in sm profile also works seamlessly via SM3 KDF.
	smFrom32, err := NewKeyringWithOptions(KeyringOptions{
		LegacyKey: key32,
		Profile:   cryptoagile.ProfileSM,
	})
	if err != nil {
		t.Fatalf("NewKeyringWithOptions(sm, 32B): %v", err)
	}
	sm32Env, err := smFrom32.EncryptContext(ctx, plain)
	if err != nil || !strings.HasPrefix(sm32Env, "v2-sm4:legacy:") {
		t.Fatalf("expected v2-sm4:legacy: from 32B key, got %q err=%v", sm32Env, err)
	}
	if got, err := smFrom32.DecryptContext(ctx, sm32Env); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("decrypt v2-sm4:legacy: failed: err=%v", err)
	}
}

func TestSM2KMSWrapperAndV3SM4Envelopes(t *testing.T) {
	ctx := context.Background()
	_, privHex, _, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair: %v", err)
	}
	signer, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{
		KeyID:      "sm2-kms-v1",
		PrivateKey: privHex,
	})
	if err != nil {
		t.Fatalf("NewSM2Signer: %v", err)
	}
	km, err := NewKeyManager(KMSOptions{
		Provider:  KMSProviderSM2,
		SM2Signer: signer,
	})
	if err != nil {
		t.Fatalf("NewKeyManager(sm2): %v", err)
	}
	if err := km.Ready(ctx); err != nil {
		t.Fatalf("SM2KeyManager.Ready: %v", err)
	}

	// Direct Wrap/Unwrap + AAD mismatch rejection.
	dek, _ := hex.DecodeString("0123456789abcdeffedcba9876543210")
	wrapped, kid, err := km.WrapKey(ctx, dek, []byte("ctx-a"))
	if err != nil || kid != "sm2-kms-v1" {
		t.Fatalf("WrapKey failed: kid=%q err=%v", kid, err)
	}
	unwrapped, err := km.UnwrapKey(ctx, wrapped, kid, []byte("ctx-a"))
	if err != nil || !bytes.Equal(unwrapped, dek) {
		t.Fatalf("UnwrapKey failed: err=%v", err)
	}
	if _, err := km.UnwrapKey(ctx, wrapped, kid, []byte("ctx-b")); err == nil {
		t.Fatalf("expected AAD mismatch error on UnwrapKey")
	}
	if _, err := km.UnwrapKey(ctx, wrapped, "sm2-wrong-kid", []byte("ctx-a")); err == nil || !strings.Contains(err.Error(), "does not match active key id") {
		t.Fatalf("expected key id mismatch error on UnwrapKey, got %v", err)
	}

	// Full v3-sm4:sm2: cipher + historical local v2 AES compatibility.
	legacyKey := strings.Repeat("11", 32)
	stdCipher, err := NewCipher(legacyKey)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	oldEnv, err := stdCipher.Encrypt([]byte("legacy-api-key"))
	if err != nil {
		t.Fatalf("legacy Encrypt: %v", err)
	}

	c, err := NewKeyringWithOptions(KeyringOptions{
		LegacyKey:   legacyKey,
		KMS:         km,
		DEKCacheTTL: time.Minute,
		Profile:     cryptoagile.ProfileSM,
	})
	if err != nil {
		t.Fatalf("NewKeyringWithOptions(sm2 kms): %v", err)
	}
	if provider, id := c.ActiveKeyRef(); provider != KMSProviderSM2 || id != "sm2-kms-v1" {
		t.Fatalf("ActiveKeyRef = (%s, %s), want (sm2, sm2-kms-v1)", provider, id)
	}
	if !c.NeedsRotation(oldEnv) {
		t.Fatalf("expected legacy v2: envelope to require rotation under sm2 KMS")
	}
	if got, err := c.DecryptContext(ctx, oldEnv); err != nil || string(got) != "legacy-api-key" {
		t.Fatalf("failed to decrypt historical v2 envelope: err=%v got=%q", err, got)
	}

	secret := []byte("top-secret-sm2-wrapped-credential")
	env, err := c.EncryptContext(ctx, secret)
	if err != nil {
		t.Fatalf("EncryptContext(v3-sm4:sm2): %v", err)
	}
	if !strings.HasPrefix(env, "v3-sm4:sm2:sm2-kms-v1:") {
		t.Fatalf("unexpected envelope prefix: %q", env)
	}
	if c.NeedsRotation(env) {
		t.Fatalf("fresh v3-sm4:sm2: envelope should not need rotation")
	}
	// First decrypt hits DEK cache; fresh cipher without cache hits SM2 Decrypt.
	if got, err := c.DecryptContext(ctx, env); err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("cached decrypt failed: err=%v got=%q", err, got)
	}
	cCold, err := NewKeyringWithOptions(KeyringOptions{
		KMS:         km,
		DEKCacheTTL: 0,
		Profile:     cryptoagile.ProfileSM,
	})
	if err != nil {
		t.Fatalf("cold cipher: %v", err)
	}
	if got, err := cCold.DecryptContext(ctx, env); err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("cold SM2 unwrap decrypt failed: err=%v got=%q", err, got)
	}
}

func TestSM2KeyManagerSupportsFallbackPreviousSignersForRotation(t *testing.T) {
	ctx := context.Background()
	_, privHex1, _, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair v1: %v", err)
	}
	_, privHex2, _, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair v2: %v", err)
	}
	signerV1, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{KeyID: "sm2-v1", PrivateKey: privHex1})
	if err != nil {
		t.Fatalf("NewSM2Signer v1: %v", err)
	}
	signerV2, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{KeyID: "sm2-v2", PrivateKey: privHex2})
	if err != nil {
		t.Fatalf("NewSM2Signer v2: %v", err)
	}

	kmV1, err := NewKeyManager(KMSOptions{Provider: KMSProviderSM2, SM2Signer: signerV1})
	if err != nil {
		t.Fatalf("NewKeyManager v1: %v", err)
	}
	cV1, err := NewKeyringWithOptions(KeyringOptions{KMS: kmV1, Profile: cryptoagile.ProfileSM})
	if err != nil {
		t.Fatalf("NewKeyringWithOptions v1: %v", err)
	}
	secret := []byte("credential-before-sm2-rotation")
	oldEnv, err := cV1.EncryptContext(ctx, secret)
	if err != nil {
		t.Fatalf("encrypt v1: %v", err)
	}

	// Rotate to v2 while retaining v1 as fallback decrypt signer.
	kmV2, err := NewKeyManager(KMSOptions{
		Provider:           KMSProviderSM2,
		SM2Signer:          signerV2,
		SM2PreviousSigners: []*cryptoagile.SM2Signer{signerV1},
	})
	if err != nil {
		t.Fatalf("NewKeyManager v2: %v", err)
	}
	cV2, err := NewKeyringWithOptions(KeyringOptions{KMS: kmV2, Profile: cryptoagile.ProfileSM})
	if err != nil {
		t.Fatalf("NewKeyringWithOptions v2: %v", err)
	}
	if !cV2.NeedsRotation(oldEnv) {
		t.Fatal("expected v1 envelope to need rotation under v2 active signer")
	}
	gotOld, err := cV2.DecryptContext(ctx, oldEnv)
	if err != nil || !bytes.Equal(gotOld, secret) {
		t.Fatalf("rotated SM2 manager failed to decrypt historical v1 envelope: err=%v got=%q", err, gotOld)
	}

	// Also test WithPreviousSigners chaining API.
	kmV2Chained := (&SM2KeyManager{signer: signerV2}).WithPreviousSigners(signerV1)
	cV2Chained, err := NewKeyringWithOptions(KeyringOptions{KMS: kmV2Chained, Profile: cryptoagile.ProfileSM})
	if err != nil {
		t.Fatalf("NewKeyringWithOptions v2 chained: %v", err)
	}
	gotChained, err := cV2Chained.DecryptContext(ctx, oldEnv)
	if err != nil || !bytes.Equal(gotChained, secret) {
		t.Fatalf("WithPreviousSigners failed to decrypt v1 envelope: err=%v got=%q", err, gotChained)
	}

	// New envelopes use v2 and do not need rotation.
	newEnv, err := cV2.EncryptContext(ctx, secret)
	if err != nil || !strings.HasPrefix(newEnv, "v3-sm4:sm2:sm2-v2:") {
		t.Fatalf("unexpected v2 envelope: %q err=%v", newEnv, err)
	}
	if cV2.NeedsRotation(newEnv) {
		t.Fatal("fresh v2 envelope should not need rotation")
	}
}
