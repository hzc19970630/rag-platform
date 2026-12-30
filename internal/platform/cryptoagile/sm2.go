package cryptoagile

import (
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"strings"

	"github.com/emmansun/gmsm/sm2"
	"github.com/emmansun/gmsm/sm3"
	"github.com/emmansun/gmsm/smx509"
)

// SM2Signer provides GM/T 0003 SM2-with-SM3 signing, multi-key O(1) signature
// verification, and SM2 C1C3C2 asymmetric encryption/decryption (for DEK wrapping).
// Error messages never echo raw private key material.
type SM2Signer struct {
	keyID      string
	priv       *sm2.PrivateKey
	pub        *ecdsa.PublicKey
	verifyKeys map[string]*ecdsa.PublicKey
}

// SM2Config configures an SM2Signer. Either PrivateKey or PublicKey (or both)
// may be supplied; when PrivateKey is set, its public key is derived
// automatically and cross-checked if PublicKey is also provided.
type SM2Config struct {
	KeyID      string
	PrivateKey string
	PublicKey  string
	VerifyKeys string // optional comma-separated "kid=key" historical public keys
}

// NewSM2Signer constructs a validated SM2Signer. Returns (nil, nil) when no
// SM2 key material is configured.
func NewSM2Signer(cfg SM2Config) (*SM2Signer, error) {
	privRaw := strings.TrimSpace(cfg.PrivateKey)
	pubRaw := strings.TrimSpace(cfg.PublicKey)
	verifyRaw := strings.TrimSpace(cfg.VerifyKeys)
	if privRaw == "" && pubRaw == "" && verifyRaw == "" {
		return nil, nil
	}
	kid := strings.TrimSpace(cfg.KeyID)
	if kid == "" {
		kid = "sm2-v1"
	}

	var priv *sm2.PrivateKey
	var pub *ecdsa.PublicKey
	var err error
	if privRaw != "" {
		priv, err = ParseSM2PrivateKey(privRaw)
		if err != nil {
			return nil, err
		}
		pub = &priv.PublicKey
	}
	if pubRaw != "" {
		parsedPub, err := ParseSM2PublicKey(pubRaw)
		if err != nil {
			return nil, err
		}
		if pub != nil && !pub.Equal(parsedPub) {
			return nil, fmt.Errorf("CRYPTO_SM2_PUBLIC_KEY does not match CRYPTO_SM2_PRIVATE_KEY")
		}
		pub = parsedPub
	}

	verifyKeys, err := ParseSM2VerifyKeys(verifyRaw)
	if err != nil {
		return nil, err
	}
	if verifyKeys == nil {
		verifyKeys = make(map[string]*ecdsa.PublicKey, 1)
	}
	if pub != nil {
		verifyKeys[kid] = pub
	}

	return &SM2Signer{
		keyID:      kid,
		priv:       priv,
		pub:        pub,
		verifyKeys: verifyKeys,
	}, nil
}

// GenerateSM2KeyPair generates a fresh SM2 key pair and returns its raw hex
// private scalar (64 hex chars) and uncompressed public key (130 hex chars).
func GenerateSM2KeyPair() (priv *sm2.PrivateKey, privHex, pubHex string, err error) {
	priv, err = sm2.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", "", fmt.Errorf("generate sm2 key pair: %w", err)
	}
	return priv, FormatSM2PrivateKeyHex(priv), FormatSM2PublicKeyHex(&priv.PublicKey), nil
}

// KeyID returns the configured active key identifier.
func (s *SM2Signer) KeyID() string {
	if s == nil {
		return ""
	}
	return s.keyID
}

// CanSign reports whether private key material is loaded for signing/decrypting.
func (s *SM2Signer) CanSign() bool {
	return s != nil && s.priv != nil
}

// CanEncrypt reports whether an active public key is available for encryption.
func (s *SM2Signer) CanEncrypt() bool {
	return s != nil && s.pub != nil
}

// PublicKeyHex returns the active uncompressed SM2 public key in lowercase hex
// ("04" + 32-byte X + 32-byte Y), safe to display or export.
func (s *SM2Signer) PublicKeyHex() string {
	if s == nil || s.pub == nil {
		return ""
	}
	return FormatSM2PublicKeyHex(s.pub)
}

// PublicKeyFingerprint returns a short non-secret SM3 fingerprint of the active
// SM2 public key ("sm3:<32-hex>").
func (s *SM2Signer) PublicKeyFingerprint() string {
	if s == nil || s.pub == nil {
		return ""
	}
	return PublicKeyFingerprint(s.pub)
}

// SignHex computes an ASN.1 DER SM2-with-SM3 signature (GM/T 0003 default UID)
// over msg and returns lowercase hex. Time: O(len(msg)) for SM3 + O(1) EC op.
func (s *SM2Signer) SignHex(msg []byte) (string, error) {
	if !s.CanSign() {
		return "", fmt.Errorf("sm2 private key is not configured")
	}
	sig, err := sm2.SignASN1(rand.Reader, s.priv, msg, sm2.DefaultSM2SignerOpts)
	if err != nil {
		return "", fmt.Errorf("sm2 sign: %w", err)
	}
	return hex.EncodeToString(sig), nil
}

// VerifyHex checks a hex-encoded ASN.1 DER SM2-with-SM3 signature against the
// public key identified by keyID (falling back to the active key when keyID is
// empty). Key lookup is O(1); verification is O(len(msg)).
func (s *SM2Signer) VerifyHex(msg []byte, sigHex, keyID string) bool {
	if s == nil {
		return false
	}
	sigBytes, err := hex.DecodeString(strings.TrimSpace(sigHex))
	if err != nil || len(sigBytes) == 0 {
		return false
	}
	pub := s.lookupVerifyKey(keyID)
	if pub == nil {
		return false
	}
	return sm2.VerifyASN1WithSM2(pub, nil, msg, sigBytes)
}

func (s *SM2Signer) lookupVerifyKey(keyID string) *ecdsa.PublicKey {
	kid := strings.TrimSpace(keyID)
	if kid != "" {
		if pub, ok := s.verifyKeys[kid]; ok {
			return pub
		}
		if kid == s.keyID && s.pub != nil {
			return s.pub
		}
		return nil
	}
	return s.pub
}

// Encrypt seals plaintext using GM/T 0003 SM2 ASN.1 C1C3C2 encryption under the
// active public key. Intended for short secrets such as 16-byte SM4 DEKs.
func (s *SM2Signer) Encrypt(plaintext []byte) ([]byte, error) {
	if !s.CanEncrypt() {
		return nil, fmt.Errorf("sm2 public key is not configured")
	}
	ct, err := sm2.EncryptASN1(rand.Reader, s.pub, plaintext)
	if err != nil {
		return nil, fmt.Errorf("sm2 encrypt: %w", err)
	}
	return ct, nil
}

// Decrypt opens an SM2 ciphertext produced by Encrypt using the loaded private key.
func (s *SM2Signer) Decrypt(ciphertext []byte) ([]byte, error) {
	if !s.CanSign() {
		return nil, fmt.Errorf("sm2 private key is not configured")
	}
	pt, err := sm2.Decrypt(s.priv, ciphertext)
	if err != nil {
		return nil, fmt.Errorf("sm2 decrypt: %w", err)
	}
	return pt, nil
}

// ParseSM2PrivateKey parses an SM2 private key from PEM (PKCS#8 or SEC1/SM2),
// 64-char hex raw scalar, or base64 raw scalar. Never leaks raw input in errors.
func ParseSM2PrivateKey(raw string) (*sm2.PrivateKey, error) {
	normalized := normalizePEMOrToken(raw)
	if normalized == "" {
		return nil, fmt.Errorf("sm2 private key is empty")
	}
	if strings.Contains(normalized, "-----BEGIN") {
		block, _ := pem.Decode([]byte(normalized))
		if block == nil {
			return nil, fmt.Errorf("invalid sm2 private key PEM block")
		}
		if key, err := smx509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
			if sm2Key, ok := key.(*sm2.PrivateKey); ok {
				return sm2Key, nil
			}
			return nil, fmt.Errorf("PEM PKCS#8 private key is not an SM2 key")
		}
		if sm2Key, err := smx509.ParseSM2PrivateKey(block.Bytes); err == nil {
			return sm2Key, nil
		}
		return nil, fmt.Errorf("failed to parse SM2 private key from PEM")
	}

	var rawBytes []byte
	if decoded, err := hex.DecodeString(normalized); err == nil && len(decoded) == 32 {
		rawBytes = decoded
	} else if decoded, err := base64.StdEncoding.DecodeString(normalized); err == nil && len(decoded) == 32 {
		rawBytes = decoded
	} else if decoded, err := base64.RawStdEncoding.DecodeString(normalized); err == nil && len(decoded) == 32 {
		rawBytes = decoded
	}
	if len(rawBytes) == 32 {
		priv, err := sm2.NewPrivateKey(rawBytes)
		if err != nil {
			return nil, fmt.Errorf("invalid SM2 private key scalar")
		}
		return priv, nil
	}
	return nil, fmt.Errorf("SM2 private key must be a valid PEM block or 32-byte hex/base64 scalar")
}

// ParseSM2PublicKey parses an SM2 public key from PEM (PKIX), uncompressed hex
// (04||X||Y or X||Y), compressed hex (02/03||X), or base64.
func ParseSM2PublicKey(raw string) (*ecdsa.PublicKey, error) {
	normalized := normalizePEMOrToken(raw)
	if normalized == "" {
		return nil, fmt.Errorf("sm2 public key is empty")
	}
	if strings.Contains(normalized, "-----BEGIN") {
		block, _ := pem.Decode([]byte(normalized))
		if block == nil {
			return nil, fmt.Errorf("invalid sm2 public key PEM block")
		}
		pubAny, err := smx509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("failed to parse SM2 public key PEM: %w", err)
		}
		pub, ok := pubAny.(*ecdsa.PublicKey)
		if !ok || !sm2.IsSM2PublicKey(pub) {
			return nil, fmt.Errorf("PEM public key is not an SM2 public key")
		}
		return pub, nil
	}

	rawBytes, ok := decodeKeyBytes(normalized)
	if !ok {
		return nil, fmt.Errorf("SM2 public key must be PEM or uncompressed/compressed hex/base64")
	}
	if len(rawBytes) == 64 {
		// Accept raw X||Y by prepending uncompressed prefix 0x04.
		prefixed := make([]byte, 65)
		prefixed[0] = 0x04
		copy(prefixed[1:], rawBytes)
		rawBytes = prefixed
	}
	pub, err := sm2.NewPublicKey(rawBytes)
	if err != nil {
		return nil, fmt.Errorf("invalid SM2 public key bytes: %w", err)
	}
	return pub, nil
}

// ParseSM2VerifyKeys parses a comma-separated list of "kid=publicKey" pairs
// into an O(1)-lookup verification map.
func ParseSM2VerifyKeys(csv string) (map[string]*ecdsa.PublicKey, error) {
	trimmed := strings.TrimSpace(csv)
	if trimmed == "" {
		return nil, nil
	}
	out := make(map[string]*ecdsa.PublicKey)
	for _, entry := range strings.Split(trimmed, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		kid, keyRaw, ok := strings.Cut(entry, "=")
		kid = strings.TrimSpace(kid)
		keyRaw = strings.TrimSpace(keyRaw)
		if !ok || kid == "" || keyRaw == "" {
			return nil, fmt.Errorf("CRYPTO_SM2_VERIFY_KEYS entry must use kid=publicKey format")
		}
		if _, dup := out[kid]; dup {
			return nil, fmt.Errorf("duplicate SM2 verify key id %q", kid)
		}
		pub, err := ParseSM2PublicKey(keyRaw)
		if err != nil {
			return nil, fmt.Errorf("parse SM2 verify key %q: %w", kid, err)
		}
		out[kid] = pub
	}
	return out, nil
}

// FormatSM2PrivateKeyHex encodes the 32-byte private scalar D as 64 lowercase hex chars.
func FormatSM2PrivateKeyHex(priv *sm2.PrivateKey) string {
	if priv == nil || priv.D == nil {
		return ""
	}
	var buf [32]byte
	priv.D.FillBytes(buf[:])
	return hex.EncodeToString(buf[:])
}

// FormatSM2PublicKeyHex encodes an SM2 public key in uncompressed 65-byte form
// ("04" + 32-byte X + 32-byte Y) as 130 lowercase hex characters.
func FormatSM2PublicKeyHex(pub *ecdsa.PublicKey) string {
	if pub == nil || pub.X == nil || pub.Y == nil {
		return ""
	}
	var buf [65]byte
	buf[0] = 0x04
	pub.X.FillBytes(buf[1:33])
	pub.Y.FillBytes(buf[33:65])
	return hex.EncodeToString(buf[:])
}

// FormatSM2PublicKeyPEM encodes an SM2 public key as PKIX PEM.
func FormatSM2PublicKeyPEM(pub *ecdsa.PublicKey) (string, error) {
	if pub == nil {
		return "", fmt.Errorf("sm2 public key is nil")
	}
	der, err := smx509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", fmt.Errorf("marshal sm2 public key: %w", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), nil
}

// PublicKeyFingerprint returns "sm3:<first 32 hex chars of SM3(uncompressed pubkey)>".
func PublicKeyFingerprint(pub *ecdsa.PublicKey) string {
	if pub == nil || pub.X == nil || pub.Y == nil {
		return ""
	}
	var buf [65]byte
	buf[0] = 0x04
	pub.X.FillBytes(buf[1:33])
	pub.Y.FillBytes(buf[33:65])
	sum := sm3.Sum(buf[:])
	return "sm3:" + hex.EncodeToString(sum[:16])
}

func normalizePEMOrToken(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.Contains(s, `\n`) {
		s = strings.ReplaceAll(s, `\n`, "\n")
	}
	return strings.TrimSpace(s)
}

func decodeKeyBytes(s string) ([]byte, bool) {
	if decoded, err := hex.DecodeString(s); err == nil && (len(decoded) == 33 || len(decoded) == 64 || len(decoded) == 65) {
		return decoded, true
	}
	if decoded, err := base64.StdEncoding.DecodeString(s); err == nil && (len(decoded) == 33 || len(decoded) == 64 || len(decoded) == 65) {
		return decoded, true
	}
	if decoded, err := base64.RawStdEncoding.DecodeString(s); err == nil && (len(decoded) == 33 || len(decoded) == 64 || len(decoded) == 65) {
		return decoded, true
	}
	return nil, false
}
