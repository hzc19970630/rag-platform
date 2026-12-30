package cryptoagile

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"strings"
	"sync/atomic"

	"github.com/emmansun/gmsm/sm2"
	"github.com/emmansun/gmsm/sm3"
	"github.com/emmansun/gmsm/sm4"
)

// Profile identifies the active cryptographic algorithm suite.
type Profile string

const (
	ProfileStandard Profile = "standard"
	ProfileSM       Profile = "sm"

	DigestAlgSHA256 = "sha256"
	DigestAlgSM3    = "sm3"

	HMACAlgSHA256 = "hmac-sha256"
	HMACAlgSM3    = "hmac-sm3"

	AEADAlgAES256GCM = "aes-256-gcm"
	AEADAlgSM4GCM    = "sm4-gcm"

	SignAlgSM2SM3 = "sm2-sm3"
)

var defaultProfile atomic.Value

func init() {
	defaultProfile.Store(ProfileStandard)
}

// NormalizeProfile parses and validates CRYPTO_PROFILE. Empty defaults to
// ProfileStandard so existing deployments remain 100% unchanged.
func NormalizeProfile(raw string) (Profile, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(ProfileStandard):
		return ProfileStandard, nil
	case string(ProfileSM):
		return ProfileSM, nil
	default:
		return "", fmt.Errorf("CRYPTO_PROFILE must be standard or sm, got %q", raw)
	}
}

// SetDefaultProfile stores the process-wide cryptographic profile in O(1).
func SetDefaultProfile(p Profile) {
	if p != ProfileSM {
		p = ProfileStandard
	}
	defaultProfile.Store(p)
}

// DefaultProfile returns the process-wide cryptographic profile in O(1).
func DefaultProfile() Profile {
	if v := defaultProfile.Load(); v != nil {
		if p, ok := v.(Profile); ok && p == ProfileSM {
			return ProfileSM
		}
	}
	return ProfileStandard
}

// IsSM reports whether p selects the Chinese GM/T (SM2/SM3/SM4) suite.
func (p Profile) IsSM() bool {
	return p == ProfileSM
}

// DigestAlgorithm returns the canonical digest algorithm name for p.
func DigestAlgorithm(p Profile) string {
	if p == ProfileSM {
		return DigestAlgSM3
	}
	return DigestAlgSHA256
}

// HMACAlgorithm returns the canonical keyed MAC algorithm name for p.
func HMACAlgorithm(p Profile) string {
	if p == ProfileSM {
		return HMACAlgSM3
	}
	return HMACAlgSHA256
}

// AEADAlgorithm returns the canonical symmetric AEAD algorithm name for p.
func AEADAlgorithm(p Profile) string {
	if p == ProfileSM {
		return AEADAlgSM4GCM
	}
	return AEADAlgAES256GCM
}

// AEADKeySize returns the symmetric key size in bytes (32 for AES-256, 16 for SM4).
func AEADKeySize(p Profile) int {
	if p == ProfileSM {
		return sm4.BlockSize
	}
	return 32
}

// NewHash constructs a streaming O(n)-time, O(1)-space hash.Hash for p.
func NewHash(p Profile) hash.Hash {
	if p == ProfileSM {
		return sm3.New()
	}
	return sha256.New()
}

// DigestBytes computes a single-pass O(n) 32-byte digest for p.
func DigestBytes(p Profile, data []byte) [32]byte {
	if p == ProfileSM {
		return sm3.Sum(data)
	}
	return sha256.Sum256(data)
}

// DigestHex returns the lowercase 64-char hex digest of data for p.
func DigestHex(p Profile, data []byte) string {
	sum := DigestBytes(p, data)
	return hex.EncodeToString(sum[:])
}

// NewHMAC constructs a streaming O(n)-time, O(1)-space HMAC for p.
func NewHMAC(p Profile, key []byte) hash.Hash {
	if p == ProfileSM {
		return hmac.New(sm3.New, key)
	}
	return hmac.New(sha256.New, key)
}

// MACHex computes a single-pass O(n) lowercase hex HMAC for p.
func MACHex(p Profile, key, data []byte) string {
	mac := NewHMAC(p, key)
	_, _ = mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}

// NewAEAD constructs an authenticated cipher (AES-256-GCM or SM4-GCM).
func NewAEAD(p Profile, key []byte) (cipher.AEAD, error) {
	if p == ProfileSM {
		if len(key) != sm4.BlockSize {
			return nil, fmt.Errorf("sm4-gcm requires a %d-byte key, got %d bytes", sm4.BlockSize, len(key))
		}
		block, err := sm4.NewCipher(key)
		if err != nil {
			return nil, fmt.Errorf("create sm4 cipher: %w", err)
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, fmt.Errorf("create sm4-gcm: %w", err)
		}
		return aead, nil
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("aes-256-gcm requires a 32-byte key, got %d bytes", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create aes cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create aes-gcm: %w", err)
	}
	return aead, nil
}

// DeriveSM4Key returns a 16-byte SM4 key from configured key material.
// If raw is already 16 bytes, a copy is returned directly; otherwise a
// domain-separated SM3 digest derives a deterministic 16-byte subkey in O(1)
// so existing 32-byte keyring secrets work seamlessly under CRYPTO_PROFILE=sm.
func DeriveSM4Key(raw []byte) ([]byte, error) {
	if len(raw) == sm4.BlockSize {
		out := make([]byte, sm4.BlockSize)
		copy(out, raw)
		return out, nil
	}
	if len(raw) < sm4.BlockSize {
		return nil, fmt.Errorf("sm4 key material must be at least %d bytes", sm4.BlockSize)
	}
	h := sm3.New()
	_, _ = h.Write([]byte("rag-platform:sm4-key-v1:"))
	_, _ = h.Write(raw)
	sum := h.Sum(nil)
	out := make([]byte, sm4.BlockSize)
	copy(out, sum[:sm4.BlockSize])
	return out, nil
}

// SelfTest executes built-in GM/T 0002, 0003 and 0004 algorithm self-tests.
func SelfTest() error {
	if err := sm3.SelfTest(); err != nil {
		return fmt.Errorf("sm3 self-test failed: %w", err)
	}
	if err := sm4.SelfTest(); err != nil {
		return fmt.Errorf("sm4 self-test failed: %w", err)
	}
	if err := sm2.SelfTest(); err != nil {
		return fmt.Errorf("sm2 self-test failed: %w", err)
	}
	return nil
}
