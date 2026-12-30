package secrets

import (
	"context"
	"crypto/hmac"
	"encoding/binary"
	"fmt"
	"strings"
	"sync"

	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
)

// SM2KeyManager implements KeyManager using GM/T 0003 SM2 asymmetric C1C3C2
// encapsulation for data encryption keys, binding AAD inside the ciphertext so
// wrapped DEKs cannot be transplanted across envelope contexts.
type SM2KeyManager struct {
	mu        sync.RWMutex
	signer    *cryptoagile.SM2Signer
	fallbacks map[string]*cryptoagile.SM2Signer
}

func (m *SM2KeyManager) Provider() string { return KMSProviderSM2 }
func (m *SM2KeyManager) KeyID() string {
	if m == nil || m.signer == nil {
		return ""
	}
	return m.signer.KeyID()
}

// AddDecryptSigner registers a historical SM2 private key for decrypting
// envelopes wrapped under an older key ID during zero-downtime key rotation.
func (m *SM2KeyManager) AddDecryptSigner(signer *cryptoagile.SM2Signer) error {
	if m == nil {
		return fmt.Errorf("sm2 kms manager is nil")
	}
	if signer == nil || !signer.CanSign() {
		return fmt.Errorf("sm2 fallback decrypt signer requires a private key")
	}
	kid := strings.TrimSpace(signer.KeyID())
	if kid == "" {
		return fmt.Errorf("sm2 fallback decrypt signer requires a non-empty key id")
	}
	m.mu.Lock()
	if m.fallbacks == nil {
		m.fallbacks = map[string]*cryptoagile.SM2Signer{}
	}
	m.fallbacks[kid] = signer
	m.mu.Unlock()
	return nil
}

// WithPreviousSigners registers optional historical SM2 private keys for
// decryption and returns m for chaining.
func (m *SM2KeyManager) WithPreviousSigners(signers ...*cryptoagile.SM2Signer) *SM2KeyManager {
	if m == nil {
		return nil
	}
	for _, s := range signers {
		if s == nil || !s.CanSign() {
			continue
		}
		_ = m.AddDecryptSigner(s)
	}
	return m
}

func (m *SM2KeyManager) decryptSignerFor(kid string) (*cryptoagile.SM2Signer, error) {
	if m == nil || m.signer == nil || !m.signer.CanSign() {
		return nil, fmt.Errorf("sm2 kms private key is not configured")
	}
	if kid == "" || kid == m.signer.KeyID() {
		return m.signer, nil
	}
	m.mu.RLock()
	fallback := m.fallbacks[kid]
	m.mu.RUnlock()
	if fallback != nil && fallback.CanSign() {
		return fallback, nil
	}
	return nil, fmt.Errorf("sm2 kms key id %q does not match active key id %q", kid, m.signer.KeyID())
}

func (m *SM2KeyManager) WrapKey(_ context.Context, dek []byte, aad []byte) ([]byte, string, error) {
	if m == nil || m.signer == nil || !m.signer.CanSign() {
		return nil, "", fmt.Errorf("sm2 kms private key is not configured")
	}
	if len(aad) > 65535 {
		return nil, "", fmt.Errorf("sm2 wrap aad exceeds 65535 bytes")
	}
	buf := make([]byte, 2+len(aad)+len(dek))
	defer clear(buf)
	binary.BigEndian.PutUint16(buf[:2], uint16(len(aad)))
	copy(buf[2:2+len(aad)], aad)
	copy(buf[2+len(aad):], dek)
	wrapped, err := m.signer.Encrypt(buf)
	if err != nil {
		return nil, "", err
	}
	return wrapped, m.signer.KeyID(), nil
}

func (m *SM2KeyManager) UnwrapKey(_ context.Context, wrapped []byte, keyID string, aad []byte) ([]byte, error) {
	signer, err := m.decryptSignerFor(strings.TrimSpace(keyID))
	if err != nil {
		return nil, err
	}
	plain, err := signer.Decrypt(wrapped)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	if len(plain) < 2 {
		return nil, fmt.Errorf("sm2 wrapped key payload is truncated")
	}
	aadLen := int(binary.BigEndian.Uint16(plain[:2]))
	if 2+aadLen >= len(plain) {
		return nil, fmt.Errorf("sm2 wrapped key payload has invalid aad length")
	}
	gotAAD := plain[2 : 2+aadLen]
	if !hmac.Equal(gotAAD, aad) {
		return nil, fmt.Errorf("sm2 wrapped key aad mismatch")
	}
	dek := make([]byte, len(plain)-(2+aadLen))
	copy(dek, plain[2+aadLen:])
	return dek, nil
}

func (m *SM2KeyManager) Ready(_ context.Context) error {
	if m == nil || m.signer == nil || !m.signer.CanSign() {
		return fmt.Errorf("sm2 kms private key is not configured")
	}
	return nil
}
