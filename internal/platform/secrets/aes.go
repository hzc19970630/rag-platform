package secrets

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"strings"
	"time"
)

const (
	legacyKeyID         = "legacy"
	envelopeV1Prefix    = "v1:"
	envelopeV2Prefix    = "v2:"
	envelopeV2SM4Prefix = "v2-sm4:"
)

// Cipher encrypts connector credentials before they reach PostgreSQL. It is
// deliberately a small envelope rather than a KMS client: the key source can be
// replaced by a managed KMS later without changing the stored format, because
// the version and key id are part of the value.
//
// New values are always encrypted with the active key as
// "v2:<kid>:<base64(nonce||sealed)>". Decryption accepts any registered key and
// still reads the historical "v1:" envelope, which was always sealed with the
// legacy key.
type Cipher struct {
	profile  cryptoagile.Profile
	active   string
	aeads    map[string]cipher.AEAD
	sm4AEADs map[string]cipher.AEAD
	kms      KeyManager
	dekCache *dekCache
}

// KeyringOptions configures a profile-aware credential Cipher supporting both
// AES-256-GCM (standard) and SM4-GCM (sm) envelopes, with optional external or
// SM2 KMS DEK wrapping.
type KeyringOptions struct {
	EntriesCSV  string
	LegacyKey   string
	ActiveKeyID string
	KMS         KeyManager
	DEKCacheTTL time.Duration
	Profile     cryptoagile.Profile
}

// NewKeyringWithKMS creates a Cipher that wraps new secrets through an
// external KeyManager (v3 envelopes) while still decrypting historical local
// v1/v2 envelopes from the configured keyring. Passing a nil KeyManager
// behaves identically to NewKeyring.
func NewKeyringWithKMS(entriesCSV, legacyKey, activeKeyID string, kms KeyManager, dekCacheTTL time.Duration) (*Cipher, error) {
	return NewKeyringWithOptions(KeyringOptions{
		EntriesCSV:  entriesCSV,
		LegacyKey:   legacyKey,
		ActiveKeyID: activeKeyID,
		KMS:         kms,
		DEKCacheTTL: dekCacheTTL,
		Profile:     cryptoagile.ProfileStandard,
	})
}

// NewKeyringWithOptions constructs a profile-aware Cipher. Under ProfileSM,
// new secrets are sealed with SM4-GCM (v2-sm4: or v3-sm4:) while historical
// v1:/v2:/v3: AES envelopes remain seamlessly readable for zero-downtime migration.
func NewKeyringWithOptions(opts KeyringOptions) (*Cipher, error) {
	profile := opts.Profile
	if profile == "" {
		profile = cryptoagile.ProfileStandard
	}
	var c *Cipher
	if strings.TrimSpace(opts.EntriesCSV) != "" || strings.TrimSpace(opts.LegacyKey) != "" {
		var err error
		c, err = newKeyringWithProfile(opts.EntriesCSV, opts.LegacyKey, opts.ActiveKeyID, profile)
		if err != nil {
			return nil, err
		}
	} else if opts.KMS != nil {
		c = &Cipher{
			profile:  profile,
			active:   opts.KMS.KeyID(),
			aeads:    map[string]cipher.AEAD{},
			sm4AEADs: map[string]cipher.AEAD{},
		}
	} else {
		return nil, fmt.Errorf("CONNECTOR_ENCRYPTION_KEY, CONNECTOR_ENCRYPTION_KEYS, or external KMS is required")
	}
	if opts.KMS != nil {
		c.kms = opts.KMS
		c.dekCache = newDEKCache(opts.DEKCacheTTL)
	}
	return c, nil
}

// Profile returns the active cryptographic profile ("standard" or "sm").
func (c *Cipher) Profile() cryptoagile.Profile {
	if c == nil || c.profile == "" {
		return cryptoagile.ProfileStandard
	}
	return c.profile
}

// CipherAlgorithm reports the symmetric AEAD algorithm used for new envelopes.
func (c *Cipher) CipherAlgorithm() string {
	return cryptoagile.AEADAlgorithm(c.Profile())
}

// ActiveKeyRef reports the currently active envelope provider and key id.
func (c *Cipher) ActiveKeyRef() (provider, keyID string) {
	if c == nil {
		return KMSProviderLocal, ""
	}
	if c.kms != nil {
		return c.kms.Provider(), c.kms.KeyID()
	}
	return KMSProviderLocal, c.active
}

// Ready checks the external KMS health when configured; local keyring is always
// ready once constructed.
func (c *Cipher) Ready(ctx context.Context) error {
	if c == nil {
		return fmt.Errorf("credential cipher is not configured")
	}
	if c.kms != nil {
		return c.kms.Ready(ctx)
	}
	if len(c.aeads) == 0 && len(c.sm4AEADs) == 0 {
		return fmt.Errorf("credential cipher has no keys")
	}
	return nil
}

type keyIDFreshnessChecker interface {
	MatchesEnvelopeKeyID(envelopeKeyID string) bool
}

// NeedsRotation reports in O(1) whether envelope is sealed with an older
// version, algorithm profile, provider, or key id than the active key.
func (c *Cipher) NeedsRotation(envelope string) bool {
	if c == nil || strings.TrimSpace(envelope) == "" {
		return false
	}
	if c.kms != nil {
		prefix := envelopeV3Prefix
		if c.Profile().IsSM() {
			prefix = envelopeV3SM4Prefix
		}
		providerPrefix := prefix + c.kms.Provider() + ":"
		if !strings.HasPrefix(envelope, providerPrefix) {
			return true
		}
		keyID, _, ok := strings.Cut(strings.TrimPrefix(envelope, providerPrefix), ":")
		if !ok || keyID == "" {
			return true
		}
		if matcher, ok := c.kms.(keyIDFreshnessChecker); ok {
			return !matcher.MatchesEnvelopeKeyID(keyID)
		}
		return keyID != c.kms.KeyID()
	}
	prefix := envelopeV2Prefix
	if c.Profile().IsSM() {
		prefix = envelopeV2SM4Prefix
	}
	expectedPrefix := prefix + c.active + ":"
	return !strings.HasPrefix(envelope, expectedPrefix)
}

// NewCipher keeps the single-key contract for callers and tests: the key is
// registered as kid "legacy" and becomes the active key.
func NewCipher(encoded string) (*Cipher, error) {
	return NewKeyring("", encoded, legacyKeyID)
}

// NewKeyring builds a rotation-capable cipher. entriesCSV is a comma-separated
// list of "kid:key" pairs; legacyKey is registered as kid "legacy"; activeKeyID
// selects the encryption key and defaults to "legacy" when entriesCSV is empty.
// Every registered key stays usable for decryption, so a rotation only needs the
// new key added and ACTIVE_KID switched.
func NewKeyring(entriesCSV, legacyKey, activeKeyID string) (*Cipher, error) {
	return newKeyringWithProfile(entriesCSV, legacyKey, activeKeyID, cryptoagile.ProfileStandard)
}

func newKeyringWithProfile(entriesCSV, legacyKey, activeKeyID string, profile cryptoagile.Profile) (*Cipher, error) {
	if profile == "" {
		profile = cryptoagile.ProfileStandard
	}
	aeads := make(map[string]cipher.AEAD)
	sm4AEADs := make(map[string]cipher.AEAD)
	seen := make(map[string]struct{})
	register := func(keyID, encoded string) error {
		keyID = strings.TrimSpace(keyID)
		if keyID == "" {
			return fmt.Errorf("connector encryption key id must not be empty")
		}
		if _, exists := seen[keyID]; exists {
			return fmt.Errorf("connector encryption key id %q is duplicated", keyID)
		}
		raw, err := decodeKeyWithProfile(encoded, profile)
		if err != nil {
			return fmt.Errorf("connector encryption key %q: %w", keyID, err)
		}
		if len(raw) == 32 {
			aead, err := newAESGCM(raw)
			if err != nil {
				return fmt.Errorf("connector encryption key %q: %w", keyID, err)
			}
			aeads[keyID] = aead
		}
		sm4Key, err := cryptoagile.DeriveSM4Key(raw)
		if err != nil {
			return fmt.Errorf("connector encryption key %q: %w", keyID, err)
		}
		sm4AEAD, err := cryptoagile.NewAEAD(cryptoagile.ProfileSM, sm4Key)
		if err != nil {
			return fmt.Errorf("connector encryption key %q: %w", keyID, err)
		}
		sm4AEADs[keyID] = sm4AEAD
		seen[keyID] = struct{}{}
		return nil
	}
	for _, entry := range strings.Split(entriesCSV, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		separator := strings.IndexByte(entry, ':')
		if separator <= 0 || separator == len(entry)-1 {
			return nil, fmt.Errorf("CONNECTOR_ENCRYPTION_KEYS entry %q must be kid:key", entry)
		}
		if err := register(entry[:separator], entry[separator+1:]); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(legacyKey) != "" {
		if err := register(legacyKeyID, legacyKey); err != nil {
			return nil, err
		}
	}
	if len(seen) == 0 {
		return nil, fmt.Errorf("CONNECTOR_ENCRYPTION_KEY or CONNECTOR_ENCRYPTION_KEYS is required")
	}
	active := strings.TrimSpace(activeKeyID)
	if active == "" {
		active = legacyKeyID
	}
	if _, ok := seen[active]; !ok {
		return nil, fmt.Errorf("CONNECTOR_ENCRYPTION_ACTIVE_KID %q is not present in the configured keys", active)
	}
	if !profile.IsSM() {
		if _, ok := aeads[active]; !ok {
			return nil, fmt.Errorf("CONNECTOR_ENCRYPTION_ACTIVE_KID %q requires a 32-byte key in standard profile", active)
		}
	}
	return &Cipher{profile: profile, active: active, aeads: aeads, sm4AEADs: sm4AEADs}, nil
}

func newAESGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create connector credential cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create connector credential gcm: %w", err)
	}
	return aead, nil
}

func decodeKeyWithProfile(encoded string, profile cryptoagile.Profile) ([]byte, error) {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return nil, fmt.Errorf("connector encryption key is required")
	}
	validLen := func(n int) bool {
		if n == 32 {
			return true
		}
		return profile.IsSM() && n == 16
	}
	if decoded, err := base64.StdEncoding.DecodeString(encoded); err == nil && validLen(len(decoded)) {
		return decoded, nil
	}
	if decoded, err := base64.RawStdEncoding.DecodeString(encoded); err == nil && validLen(len(decoded)) {
		return decoded, nil
	}
	if decoded, err := hex.DecodeString(encoded); err == nil && validLen(len(decoded)) {
		return decoded, nil
	}
	if profile.IsSM() {
		return nil, fmt.Errorf("connector encryption key must be a 16-byte or 32-byte key encoded as base64 or hex")
	}
	return nil, fmt.Errorf("connector encryption key must be a 32-byte key encoded as base64 or hex")
}

func (c *Cipher) activeAEAD() (cipher.AEAD, string, error) {
	if c == nil {
		return nil, "", fmt.Errorf("connector credential cipher is not configured")
	}
	if c.Profile().IsSM() {
		aead, ok := c.sm4AEADs[c.active]
		if !ok {
			return nil, "", fmt.Errorf("connector credential sm4 cipher is not configured")
		}
		return aead, envelopeV2SM4Prefix, nil
	}
	aead, ok := c.aeads[c.active]
	if !ok {
		return nil, "", fmt.Errorf("connector credential cipher is not configured")
	}
	return aead, envelopeV2Prefix, nil
}

func (c *Cipher) Encrypt(plaintext []byte) (string, error) {
	return c.EncryptContext(context.Background(), plaintext)
}

func (c *Cipher) EncryptContext(ctx context.Context, plaintext []byte) (string, error) {
	if c != nil && c.kms != nil {
		return c.encryptV3WithProfile(ctx, plaintext, c.Profile())
	}
	aead, prefix, err := c.activeAEAD()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate credential nonce: %w", err)
	}
	aad := prefix + c.active
	sealed := aead.Seal(nil, nonce, plaintext, []byte(aad))
	return prefix + c.active + ":" + base64.RawStdEncoding.EncodeToString(append(nonce, sealed...)), nil
}

func (c *Cipher) Decrypt(envelope string) ([]byte, error) {
	return c.DecryptContext(context.Background(), envelope)
}

func (c *Cipher) DecryptContext(ctx context.Context, envelope string) ([]byte, error) {
	if c == nil {
		return nil, fmt.Errorf("connector credential cipher is not configured")
	}
	if strings.HasPrefix(envelope, envelopeV3SM4Prefix) {
		return c.decryptV3WithProfile(ctx, envelope, cryptoagile.ProfileSM)
	}
	if strings.HasPrefix(envelope, envelopeV3Prefix) {
		return c.decryptV3WithProfile(ctx, envelope, cryptoagile.ProfileStandard)
	}
	switch {
	case strings.HasPrefix(envelope, envelopeV2SM4Prefix):
		if len(c.sm4AEADs) == 0 {
			return nil, fmt.Errorf("connector credential sm4 cipher is not configured")
		}
		payload := strings.TrimPrefix(envelope, envelopeV2SM4Prefix)
		separator := strings.IndexByte(payload, ':')
		if separator <= 0 || separator == len(payload)-1 {
			return nil, fmt.Errorf("malformed connector credential envelope")
		}
		keyID := payload[:separator]
		aead, ok := c.sm4AEADs[keyID]
		if !ok {
			return nil, fmt.Errorf("connector credential envelope references unknown key id %q", keyID)
		}
		return openEnvelope(aead, envelopeV2SM4Prefix+keyID, payload[separator+1:])
	case strings.HasPrefix(envelope, envelopeV1Prefix):
		if len(c.aeads) == 0 {
			return nil, fmt.Errorf("connector credential cipher is not configured")
		}
		aead, ok := c.aeads[legacyKeyID]
		if !ok {
			return nil, fmt.Errorf("no connector credential key is configured for v1 envelopes")
		}
		return openEnvelope(aead, envelopeV1Prefix, strings.TrimPrefix(envelope, envelopeV1Prefix))
	case strings.HasPrefix(envelope, envelopeV2Prefix):
		if len(c.aeads) == 0 {
			return nil, fmt.Errorf("connector credential cipher is not configured")
		}
		payload := strings.TrimPrefix(envelope, envelopeV2Prefix)
		separator := strings.IndexByte(payload, ':')
		if separator <= 0 || separator == len(payload)-1 {
			return nil, fmt.Errorf("malformed connector credential envelope")
		}
		keyID := payload[:separator]
		aead, ok := c.aeads[keyID]
		if !ok {
			return nil, fmt.Errorf("connector credential envelope references unknown key id %q", keyID)
		}
		return openEnvelope(aead, envelopeV2Prefix+keyID, payload[separator+1:])
	default:
		return nil, fmt.Errorf("unsupported connector credential envelope")
	}
}

func openEnvelope(aead cipher.AEAD, aad, encoded string) ([]byte, error) {
	raw, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode connector credential envelope: %w", err)
	}
	nonceSize := aead.NonceSize()
	if len(raw) <= nonceSize {
		return nil, fmt.Errorf("connector credential envelope is truncated")
	}
	plaintext, err := aead.Open(nil, raw[:nonceSize], raw[nonceSize:], []byte(aad))
	if err != nil {
		return nil, fmt.Errorf("decrypt connector credential: %w", err)
	}
	return plaintext, nil
}
