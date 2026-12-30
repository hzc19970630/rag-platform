package secrets

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
)

const (
	envelopeV3Prefix    = "v3:"
	envelopeV3SM4Prefix = "v3-sm4:"
)

func v3EnvelopePrefix(profile cryptoagile.Profile) string {
	if profile.IsSM() {
		return envelopeV3SM4Prefix
	}
	return envelopeV3Prefix
}

func (c *Cipher) encryptV3WithProfile(ctx context.Context, plaintext []byte, profile cryptoagile.Profile) (string, error) {
	if profile == "" {
		profile = cryptoagile.ProfileStandard
	}
	prefix := v3EnvelopePrefix(profile)
	dek := make([]byte, cryptoagile.AEADKeySize(profile))
	defer clear(dek)
	if _, err := rand.Read(dek); err != nil {
		return "", fmt.Errorf("generate data encryption key: %w", err)
	}
	aead, err := cryptoagile.NewAEAD(profile, dek)
	if err != nil {
		return "", fmt.Errorf("create data gcm: %w", err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate envelope nonce: %w", err)
	}
	provider := c.kms.Provider()
	aadHint := []byte(prefix + provider)
	wrapped, keyID, err := c.kms.WrapKey(ctx, dek, aadHint)
	if err != nil {
		return "", fmt.Errorf("kms wrap key: %w", err)
	}
	if strings.TrimSpace(keyID) == "" {
		keyID = c.kms.KeyID()
	}
	aad := prefix + provider + ":" + keyID
	sealed := aead.Seal(nil, nonce, plaintext, []byte(aad))
	if c.dekCache != nil {
		c.dekCache.set(dekCacheKey(profile, provider, keyID, wrapped), dek, time.Now())
	}
	return prefix + provider + ":" + keyID + ":" +
		base64.RawStdEncoding.EncodeToString(wrapped) + ":" +
		base64.RawStdEncoding.EncodeToString(append(nonce, sealed...)), nil
}

func (c *Cipher) decryptV3WithProfile(ctx context.Context, envelope string, profile cryptoagile.Profile) ([]byte, error) {
	if profile == "" {
		profile = cryptoagile.ProfileStandard
	}
	prefix := v3EnvelopePrefix(profile)
	if c.kms == nil {
		return nil, fmt.Errorf("%s credential envelope requires an external KMS provider", strings.TrimSuffix(prefix, ":"))
	}
	parts := strings.SplitN(strings.TrimPrefix(envelope, prefix), ":", 4)
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return nil, fmt.Errorf("malformed %s credential envelope", strings.TrimSuffix(prefix, ":"))
	}
	provider, keyID, wrappedEnc, dataEnc := parts[0], parts[1], parts[2], parts[3]
	if provider != c.kms.Provider() {
		return nil, fmt.Errorf("credential envelope provider %q does not match configured KMS provider %q", provider, c.kms.Provider())
	}
	wrapped, err := base64.RawStdEncoding.DecodeString(wrappedEnc)
	if err != nil {
		return nil, fmt.Errorf("decode wrapped key: %w", err)
	}
	cacheKey := dekCacheKey(profile, provider, keyID, wrapped)
	var dek []byte
	defer func() { clear(dek) }()
	var ok bool
	if c.dekCache != nil {
		dek, ok = c.dekCache.get(cacheKey, time.Now())
	}
	if !ok {
		aadHint := []byte(prefix + provider)
		dek, err = c.kms.UnwrapKey(ctx, wrapped, keyID, aadHint)
		if err != nil {
			return nil, fmt.Errorf("kms unwrap key: %w", err)
		}
		if len(dek) != cryptoagile.AEADKeySize(profile) {
			return nil, fmt.Errorf("kms returned invalid dek length %d", len(dek))
		}
		if c.dekCache != nil {
			c.dekCache.set(cacheKey, dek, time.Now())
		}
	}
	aead, err := cryptoagile.NewAEAD(profile, dek)
	if err != nil {
		return nil, fmt.Errorf("create data gcm: %w", err)
	}
	return openEnvelope(aead, prefix+provider+":"+keyID, dataEnc)
}
