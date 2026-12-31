package identity

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	totpSecretBytes      = 20
	totpPeriodSeconds    = int64(30)
	totpDigits           = 6
	mfaRecoveryCodeCount = 10
	mfaRecoverySaltBytes = 16
	// 32-character unambiguous uppercase alphabet (no 0/1/I/O) -> 5 bits/char.
	// 8 characters (XXXX-XXXX) yield 40 bits of uniform entropy per code.
	mfaRecoveryCodeAlphabet   = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
	mfaFallbackCipherV1Prefix = "mfa-fallback-v1:"
	mfaFallbackCipherV2Prefix = "mfa-fallback-v2:"
)

func isFallbackMFACiphertext(encoded string) bool {
	return strings.HasPrefix(encoded, mfaFallbackCipherV2Prefix) || strings.HasPrefix(encoded, mfaFallbackCipherV1Prefix)
}

var base32NoPad = base32.StdEncoding.WithPadding(base32.NoPadding)

type recoveryCodeEntry struct {
	Salt string `json:"salt"`
	Hash string `json:"hash"`
}

func generateTOTPSecret() ([]byte, string, error) {
	secret := make([]byte, totpSecretBytes)
	if _, err := rand.Read(secret); err != nil {
		return nil, "", fmt.Errorf("generate totp secret: %w", err)
	}
	return secret, base32NoPad.EncodeToString(secret), nil
}

func decodeTOTPSecret(encoded string) ([]byte, error) {
	cleaned := strings.ToUpper(strings.TrimSpace(encoded))
	cleaned = strings.NewReplacer(" ", "", "-", "", "\t", "", "\r", "", "\n", "").Replace(cleaned)
	if cleaned == "" {
		return nil, fmt.Errorf("empty totp secret")
	}
	return base32NoPad.DecodeString(cleaned)
}

func buildOTPAuthURI(issuer, account, secretBase32 string) string {
	cleanIssuer := strings.TrimSpace(issuer)
	if cleanIssuer == "" {
		cleanIssuer = "RAG Platform"
	}
	cleanAccount := strings.TrimSpace(account)
	label := url.PathEscape(cleanIssuer) + ":" + url.PathEscape(cleanAccount)
	escapedIssuer := strings.ReplaceAll(url.QueryEscape(cleanIssuer), "+", "%20")
	return fmt.Sprintf("otpauth://totp/%s?secret=%s&issuer=%s&algorithm=SHA1&digits=%d&period=%d",
		label, url.QueryEscape(secretBase32), escapedIssuer, totpDigits, totpPeriodSeconds)
}

func generateTOTPWithHash(hashFunc func() hash.Hash, secret []byte, step int64, digits int) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step))
	mac := hmac.New(hashFunc, secret)
	mac.Write(counter[:])
	sum := mac.Sum(nil)

	offset := sum[len(sum)-1] & 0x0f
	binCode := (uint32(sum[offset]&0x7f) << 24) |
		(uint32(sum[offset+1]) << 16) |
		(uint32(sum[offset+2]) << 8) |
		uint32(sum[offset+3])

	mod := uint32(1)
	for i := 0; i < digits; i++ {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", digits, binCode%mod)
}

func generateTOTPCode(secret []byte, step int64) string {
	return generateTOTPWithHash(sha1.New, secret, step, totpDigits)
}

func isSixASCIIDigits(code string) bool {
	if len(code) != totpDigits {
		return false
	}
	for i := 0; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}

// verifyTOTP checks a 6-digit RFC 6238 SHA-1 TOTP code against the current
// 30-second window and adjacent ±1 drift steps using constant-time comparison,
// rejecting any step <= lastUsedStep to prevent single-window replay.
func verifyTOTP(secret []byte, code string, now time.Time, lastUsedStep int64) (int64, bool) {
	if len(secret) == 0 || !isSixASCIIDigits(code) {
		return 0, false
	}
	currentStep := now.Unix() / totpPeriodSeconds
	codeBytes := []byte(code)

	var matchedStep int64
	matched := false
	for _, offset := range []int64{-1, 0, 1} {
		step := currentStep + offset
		if step < 0 {
			continue
		}
		expected := generateTOTPCode(secret, step)
		if subtle.ConstantTimeCompare(codeBytes, []byte(expected)) == 1 && !matched {
			if step > lastUsedStep {
				matchedStep = step
				matched = true
			}
		}
	}
	return matchedStep, matched
}

func normalizeRecoveryCode(raw string) string {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	return strings.NewReplacer("-", "", " ", "", "\t", "", "\r", "", "\n", "").Replace(upper)
}

func hashRecoveryCode(pepper []byte, saltHex, normalized string) string {
	mac := hmac.New(sha256.New, pepper)
	mac.Write([]byte(saltHex))
	mac.Write([]byte(":"))
	mac.Write([]byte(normalized))
	return hex.EncodeToString(mac.Sum(nil))
}

func generateOneRecoveryCode() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate recovery code: %w", err)
	}
	var out [9]byte
	for i := 0; i < 4; i++ {
		out[i] = mfaRecoveryCodeAlphabet[raw[i]&0x1f]
	}
	out[4] = '-'
	for i := 0; i < 4; i++ {
		out[5+i] = mfaRecoveryCodeAlphabet[raw[4+i]&0x1f]
	}
	return string(out[:]), nil
}

func generateRecoveryCodes(pepper []byte) ([]string, []recoveryCodeEntry, error) {
	plain := make([]string, 0, mfaRecoveryCodeCount)
	entries := make([]recoveryCodeEntry, 0, mfaRecoveryCodeCount)
	seen := make(map[string]struct{}, mfaRecoveryCodeCount)
	for len(plain) < mfaRecoveryCodeCount {
		code, err := generateOneRecoveryCode()
		if err != nil {
			return nil, nil, err
		}
		normalized := normalizeRecoveryCode(code)
		if _, dup := seen[normalized]; dup {
			continue
		}
		seen[normalized] = struct{}{}
		salt := make([]byte, mfaRecoverySaltBytes)
		if _, err := rand.Read(salt); err != nil {
			return nil, nil, fmt.Errorf("generate recovery code salt: %w", err)
		}
		saltHex := hex.EncodeToString(salt)
		plain = append(plain, code)
		entries = append(entries, recoveryCodeEntry{
			Salt: saltHex,
			Hash: hashRecoveryCode(pepper, saltHex, normalized),
		})
	}
	return plain, entries, nil
}

// consumeRecoveryCode checks candidate against every stored recovery code entry
// in constant time (never returning early on match) and returns the remaining
// entries with the consumed code removed.
func consumeRecoveryCode(entries []recoveryCodeEntry, candidate string, pepper []byte) ([]recoveryCodeEntry, bool) {
	normalized := normalizeRecoveryCode(candidate)
	if normalized == "" || len(entries) == 0 {
		return entries, false
	}
	matchedIdx := -1
	for i, entry := range entries {
		if entry.Salt == "" || entry.Hash == "" {
			continue
		}
		expected := hashRecoveryCode(pepper, entry.Salt, normalized)
		if subtle.ConstantTimeCompare([]byte(expected), []byte(entry.Hash)) == 1 && matchedIdx < 0 {
			matchedIdx = i
		}
	}
	if matchedIdx < 0 {
		return entries, false
	}
	remaining := make([]recoveryCodeEntry, 0, len(entries)-1)
	remaining = append(remaining, entries[:matchedIdx]...)
	remaining = append(remaining, entries[matchedIdx+1:]...)
	return remaining, true
}

func parseRecoveryCodeEntries(raw string) ([]recoveryCodeEntry, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return []recoveryCodeEntry{}, nil
	}
	var entries []recoveryCodeEntry
	if err := json.Unmarshal([]byte(trimmed), &entries); err != nil {
		return nil, fmt.Errorf("decode recovery code hashes: %w", err)
	}
	if entries == nil {
		return []recoveryCodeEntry{}, nil
	}
	return entries, nil
}

func marshalRecoveryCodeEntries(entries []recoveryCodeEntry) (string, error) {
	if entries == nil {
		entries = []recoveryCodeEntry{}
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return "", fmt.Errorf("encode recovery code hashes: %w", err)
	}
	return string(raw), nil
}

// fallbackMFACipher provides deterministic AES-256-GCM encryption derived from
// all configured signing keys when SetSecretCipher has not been called (e.g. in
// minimal unit tests). Production deployments wire the KMS-backed credential
// cipher via SetSecretCipher.
//
// New secrets encrypt under the active signing kid as
// "mfa-fallback-v2:<kid>:<base64(nonce||ciphertext)>" with AAD
// "mfa-fallback-v2:<kid>". Decryption supports both v2 (lookup by kid) and
// legacy "mfa-fallback-v1:" ciphertexts across all configured keys.
type fallbackMFACipher struct {
	activeKeyID string
	aeads       map[string]cipher.AEAD
	keyOrder    []string
}

func deriveFallbackMFAAEAD(keyMaterial []byte) (cipher.AEAD, error) {
	if len(keyMaterial) == 0 {
		return nil, fmt.Errorf("fallback mfa cipher requires signing key material")
	}
	mac := hmac.New(sha256.New, keyMaterial)
	mac.Write([]byte("rag-platform:mfa-totp-secret-v1"))
	derivedKey := mac.Sum(nil)
	block, err := aes.NewCipher(derivedKey)
	clear(derivedKey)
	if err != nil {
		return nil, fmt.Errorf("init fallback mfa aes cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("init fallback mfa gcm: %w", err)
	}
	return aead, nil
}

func newFallbackMFACipher(keys map[string][]byte, activeKeyID string) (*fallbackMFACipher, error) {
	if len(keys) == 0 {
		return nil, fmt.Errorf("fallback mfa cipher requires signing key material")
	}
	if strings.TrimSpace(activeKeyID) == "" {
		return nil, fmt.Errorf("fallback mfa cipher requires an active key id")
	}
	if _, ok := keys[activeKeyID]; !ok {
		return nil, fmt.Errorf("fallback mfa cipher active key %q is not configured", activeKeyID)
	}
	aeads := make(map[string]cipher.AEAD, len(keys))
	otherKids := make([]string, 0, len(keys)-1)
	for kid, secret := range keys {
		if strings.TrimSpace(kid) == "" {
			return nil, fmt.Errorf("fallback mfa cipher key id must not be empty")
		}
		aead, err := deriveFallbackMFAAEAD(secret)
		if err != nil {
			return nil, err
		}
		aeads[kid] = aead
		if kid != activeKeyID {
			otherKids = append(otherKids, kid)
		}
	}
	sort.Strings(otherKids)
	keyOrder := make([]string, 0, len(keys))
	keyOrder = append(keyOrder, activeKeyID)
	keyOrder = append(keyOrder, otherKids...)
	return &fallbackMFACipher{
		activeKeyID: activeKeyID,
		aeads:       aeads,
		keyOrder:    keyOrder,
	}, nil
}

func (c *fallbackMFACipher) EncryptContext(_ context.Context, plaintext []byte) (string, error) {
	if c == nil {
		return "", fmt.Errorf("fallback mfa cipher is not configured")
	}
	aead, ok := c.aeads[c.activeKeyID]
	if !ok {
		return "", fmt.Errorf("fallback mfa cipher active key %q is not configured", c.activeKeyID)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate mfa cipher nonce: %w", err)
	}
	aad := mfaFallbackCipherV2Prefix + c.activeKeyID
	sealed := aead.Seal(nonce, nonce, plaintext, []byte(aad))
	return aad + ":" + base64.RawStdEncoding.EncodeToString(sealed), nil
}

func (c *fallbackMFACipher) DecryptContext(_ context.Context, encoded string) ([]byte, error) {
	if c == nil {
		return nil, fmt.Errorf("fallback mfa cipher is not configured")
	}
	switch {
	case strings.HasPrefix(encoded, mfaFallbackCipherV2Prefix):
		payload := strings.TrimPrefix(encoded, mfaFallbackCipherV2Prefix)
		kid, b64, ok := strings.Cut(payload, ":")
		if !ok || kid == "" || b64 == "" {
			return nil, fmt.Errorf("malformed fallback mfa v2 ciphertext")
		}
		aead, ok := c.aeads[kid]
		if !ok {
			return nil, fmt.Errorf("fallback mfa ciphertext references unknown key id %q", kid)
		}
		raw, err := base64.RawStdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("decode fallback mfa ciphertext: %w", err)
		}
		nonceSize := aead.NonceSize()
		if len(raw) <= nonceSize {
			return nil, fmt.Errorf("truncated fallback mfa ciphertext")
		}
		aad := mfaFallbackCipherV2Prefix + kid
		plain, err := aead.Open(nil, raw[:nonceSize], raw[nonceSize:], []byte(aad))
		if err != nil {
			return nil, fmt.Errorf("decrypt fallback mfa ciphertext: %w", err)
		}
		return plain, nil
	case strings.HasPrefix(encoded, mfaFallbackCipherV1Prefix):
		raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(encoded, mfaFallbackCipherV1Prefix))
		if err != nil {
			return nil, fmt.Errorf("decode fallback mfa ciphertext: %w", err)
		}
		var lastErr error
		for _, kid := range c.keyOrder {
			aead := c.aeads[kid]
			nonceSize := aead.NonceSize()
			if len(raw) <= nonceSize {
				return nil, fmt.Errorf("truncated fallback mfa ciphertext")
			}
			plain, err := aead.Open(nil, raw[:nonceSize], raw[nonceSize:], nil)
			if err == nil {
				return plain, nil
			}
			lastErr = err
		}
		if lastErr == nil {
			return nil, fmt.Errorf("fallback mfa cipher has no configured keys")
		}
		return nil, fmt.Errorf("decrypt fallback mfa ciphertext: %w", lastErr)
	default:
		return nil, fmt.Errorf("unsupported fallback mfa ciphertext prefix")
	}
}
