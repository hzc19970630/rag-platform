package persistence

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"log/slog"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

const (
	AuditHashAlgLegacy     = "legacy"
	AuditHashAlgSHA256     = "sha256"
	AuditHashAlgHMACSHA256 = "hmac-sha256"
	AuditHashAlgSM3        = "sm3"
	AuditHashAlgHMACSM3    = "hmac-sm3"
	AuditSignAlgSM2SM3     = "sm2-sm3"

	// GenesisAuditHash is the prev_hash of the first chained audit entry for a
	// tenant (64 hex zeros).
	GenesisAuditHash = "0000000000000000000000000000000000000000000000000000000000000000"

	// ExportSignatureVersion identifies the unified v2 compliance export signing
	// format where signatures are computed directly over raw export payload bytes
	// rather than re-hashing a 32-byte digest.
	ExportSignatureVersion         = "v2"
	ExportSigningInputPayload      = "payload"
	ExportSigningInputDigestLegacy = "digest"
)

// ExportIntegrity holds unified cryptographic integrity metadata for a
// compliance export signed over its raw payload bytes (SignatureVersion "v2").
type ExportIntegrity struct {
	DigestAlg        string
	Digest           string
	SHA256           string
	Signature        string
	SignAlg          string
	SignKID          string
	SignatureVersion string
}

// AuditChainSignerOptions configures profile-aware audit hash chaining and
// export signing (standard SHA-256/HMAC-SHA256 or GM SM3/HMAC-SM3/SM2-SM3).
type AuditChainSignerOptions struct {
	Profile            cryptoagile.Profile
	HMACKey            string
	HMACKID            string
	HMACVerifyKeys     map[string][]byte
	SM2Signer          *cryptoagile.SM2Signer
	AllowUnkeyedLegacy bool
}

// AuditChainSigner computes and verifies tamper-evident audit hashes.
// Under standard profile: SHA-256 (or HMAC-SHA256 when HMACKey is set).
// Under sm profile: SM3 (or HMAC-SM3 when HMACKey is set) for per-row chain
// hashing, and SM2-with-SM3 asymmetric signing for export payloads and chain
// head attestations when SM2Signer is configured. Verification dispatches in
// O(1) by row.HashAlg so mixed historical chains verify seamlessly.
type AuditChainSigner struct {
	mu                 sync.RWMutex
	profile            cryptoagile.Profile
	hmacKey            []byte
	hmacKID            string
	hmacKeys           map[string][]byte
	allowUnkeyedLegacy bool
	sm2Signer          *cryptoagile.SM2Signer
	sm2SignFunc        func([]byte) (string, error)
}

// NewAuditChainSigner constructs a standard-profile signer from optional HMAC key material.
func NewAuditChainSigner(hmacKey, hmacKID string) *AuditChainSigner {
	return NewAuditChainSignerWithOptions(AuditChainSignerOptions{
		Profile: cryptoagile.ProfileStandard,
		HMACKey: hmacKey,
		HMACKID: hmacKID,
	})
}

// NewAuditChainSignerWithOptions constructs a profile-aware audit chain signer.
func NewAuditChainSignerWithOptions(opts AuditChainSignerOptions) *AuditChainSigner {
	profile := opts.Profile
	if profile == "" {
		profile = cryptoagile.ProfileStandard
	}
	trimmed := strings.TrimSpace(opts.HMACKey)
	kid := strings.TrimSpace(opts.HMACKID)
	if trimmed != "" && kid == "" {
		kid = "hmac-v1"
	}
	s := &AuditChainSigner{
		profile:            profile,
		hmacKeys:           map[string][]byte{},
		allowUnkeyedLegacy: opts.AllowUnkeyedLegacy,
		sm2Signer:          opts.SM2Signer,
	}
	if len(opts.HMACVerifyKeys) > 0 {
		s.WithVerifyKeys(opts.HMACVerifyKeys)
	}
	if trimmed != "" {
		keyCopy := []byte(trimmed)
		s.hmacKey = keyCopy
		s.hmacKID = kid
		s.hmacKeys[kid] = append([]byte(nil), keyCopy...)
	}
	return s
}

// WithVerifyKeys registers historical HMAC verification keys indexed by HashKID
// so VerifyEntry continues to verify pre-rotation audit entries after HMAC key
// rotation. Keys are defensively copied; returns s for chaining.
func (s *AuditChainSigner) WithVerifyKeys(keys map[string][]byte) *AuditChainSigner {
	if s == nil || len(keys) == 0 {
		return s
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hmacKeys == nil {
		s.hmacKeys = map[string][]byte{}
	}
	for rawKID, key := range keys {
		kid := strings.TrimSpace(rawKID)
		if kid == "" || len(key) == 0 {
			continue
		}
		if len(s.hmacKey) > 0 && kid == s.hmacKID {
			continue
		}
		s.hmacKeys[kid] = append([]byte(nil), key...)
	}
	return s
}

func (s *AuditChainSigner) lookupHMACKey(kid string) ([]byte, bool) {
	if s == nil {
		return nil, false
	}
	trimmed := strings.TrimSpace(kid)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if trimmed == "" || trimmed == s.hmacKID {
		if len(s.hmacKey) > 0 {
			return s.hmacKey, true
		}
		if trimmed == "" {
			return nil, false
		}
	}
	if key, ok := s.hmacKeys[trimmed]; ok && len(key) > 0 {
		return key, true
	}
	return nil, false
}

func (s *AuditChainSigner) Profile() cryptoagile.Profile {
	if s == nil {
		return cryptoagile.ProfileStandard
	}
	s.mu.RLock()
	p := s.profile
	s.mu.RUnlock()
	if p == "" {
		return cryptoagile.ProfileStandard
	}
	return p
}

func (s *AuditChainSigner) DigestAlgorithm() string {
	return cryptoagile.DigestAlgorithm(s.Profile())
}

func (s *AuditChainSigner) NewDigestHash() hash.Hash {
	return cryptoagile.NewHash(s.Profile())
}

func (s *AuditChainSigner) DigestBytes(data []byte) []byte {
	sum := cryptoagile.DigestBytes(s.Profile(), data)
	return sum[:]
}

func (s *AuditChainSigner) Algorithm() string {
	if s == nil {
		return cryptoagile.DigestAlgorithm(cryptoagile.ProfileStandard)
	}
	s.mu.RLock()
	hasKey := len(s.hmacKey) > 0
	p := s.profile
	s.mu.RUnlock()
	if p == "" {
		p = cryptoagile.ProfileStandard
	}
	if hasKey {
		return cryptoagile.HMACAlgorithm(p)
	}
	return cryptoagile.DigestAlgorithm(p)
}

func (s *AuditChainSigner) KeyID() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.hmacKey) > 0 {
		return s.hmacKID
	}
	return ""
}

func (s *AuditChainSigner) HMACConfigured() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.hmacKey) > 0
}

// AllowUnkeyedLegacy reports whether this signer permits verifying historical
// pre-HMAC unkeyed (sha256/sm3) rows when an HMAC key is configured. Defaults
// to false to block database-level algorithm downgrade attacks.
func (s *AuditChainSigner) AllowUnkeyedLegacy() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.allowUnkeyedLegacy
}

// WithAllowUnkeyedLegacy toggles explicit opt-in verification of historical
// unkeyed (sha256/sm3) rows prior to HMAC adoption. Returns s for chaining.
func (s *AuditChainSigner) WithAllowUnkeyedLegacy(allow bool) *AuditChainSigner {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.allowUnkeyedLegacy = allow
	s.mu.Unlock()
	return s
}

// IsKeyedAuditHashAlg reports whether alg is a keyed MAC algorithm.
func IsKeyedAuditHashAlg(alg string) bool {
	switch strings.ToLower(strings.TrimSpace(alg)) {
	case AuditHashAlgHMACSHA256, AuditHashAlgHMACSM3:
		return true
	default:
		return false
	}
}

func (s *AuditChainSigner) SM2SigningEnabled() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	p := s.profile
	signer := s.sm2Signer
	s.mu.RUnlock()
	if p == "" {
		p = cryptoagile.ProfileStandard
	}
	return p.IsSM() && signer != nil && signer.CanSign()
}

func (s *AuditChainSigner) SM2KeyID() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	p := s.profile
	signer := s.sm2Signer
	s.mu.RUnlock()
	if p == "" {
		p = cryptoagile.ProfileStandard
	}
	if !p.IsSM() || signer == nil || !signer.CanSign() {
		return ""
	}
	return signer.KeyID()
}

func (s *AuditChainSigner) SM2PublicKeyFingerprint() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	signer := s.sm2Signer
	s.mu.RUnlock()
	if signer == nil {
		return ""
	}
	return signer.PublicKeyFingerprint()
}

// CanonicalAuditPayload encodes every security-relevant field of an audit row
// using unambiguous length-prefixed UTF-8 segments in O(len) time. Timestamps
// are truncated to UTC microseconds to match PostgreSQL TIMESTAMPTZ precision.
func CanonicalAuditPayload(entry models.AuditLog) []byte {
	var buf bytes.Buffer
	buf.Grow(256)
	buf.WriteString("v1")
	writeField := func(val string) {
		buf.WriteByte('|')
		buf.WriteString(strconv.Itoa(len(val)))
		buf.WriteByte(':')
		buf.WriteString(val)
	}
	ts := entry.CreatedAt.UTC().Truncate(time.Microsecond).Format("2006-01-02T15:04:05.000000Z")
	writeField(entry.TenantID)
	writeField(strconv.FormatInt(entry.ChainSeq, 10))
	writeField(entry.PrevHash)
	writeField(entry.ActorID)
	writeField(entry.Action)
	writeField(entry.ResourceType)
	writeField(entry.ResourceID)
	writeField(strconv.FormatBool(entry.Allowed))
	writeField(entry.Reason)
	writeField(entry.RequestID)
	writeField(entry.IPAddress)
	writeField(entry.UserAgent)
	writeField(ts)
	return buf.Bytes()
}

// Sign computes the entry hash and algorithm metadata for entry.
func (s *AuditChainSigner) Sign(entry models.AuditLog) (hash, alg, kid string) {
	payload := CanonicalAuditPayload(entry)
	profile := cryptoagile.ProfileStandard
	var (
		hmacKey []byte
		hmacKID string
	)
	if s != nil {
		s.mu.RLock()
		if s.profile != "" {
			profile = s.profile
		}
		hmacKey = s.hmacKey
		hmacKID = s.hmacKID
		s.mu.RUnlock()
	}
	if len(hmacKey) > 0 {
		return cryptoagile.MACHex(profile, hmacKey, payload), cryptoagile.HMACAlgorithm(profile), hmacKID
	}
	return cryptoagile.DigestHex(profile, payload), cryptoagile.DigestAlgorithm(profile), ""
}

// SignExportPayloadStrict computes an export integrity signature over data:
//   - Under sm with SM2 private key: SM2-with-SM3 ASN.1 DER hex ("sm2-sm3");
//     fails closed with an error if SM2 signing fails instead of downgrading.
//   - Under sm with HMAC key: HMAC-SM3 ("hmac-sm3"), otherwise SM3 ("sm3")
//   - Under standard: HMAC-SHA256 when HMAC key is set, otherwise SHA-256.
func (s *AuditChainSigner) SignExportPayloadStrict(data []byte) (sig, alg, kid string, err error) {
	profile := cryptoagile.ProfileStandard
	var (
		sm2Signer   *cryptoagile.SM2Signer
		sm2SignFunc func([]byte) (string, error)
		hmacKey     []byte
		hmacKID     string
	)
	if s != nil {
		s.mu.RLock()
		if s.profile != "" {
			profile = s.profile
		}
		sm2Signer = s.sm2Signer
		sm2SignFunc = s.sm2SignFunc
		hmacKey = s.hmacKey
		hmacKID = s.hmacKID
		s.mu.RUnlock()
	}
	if profile.IsSM() && sm2Signer != nil && sm2Signer.CanSign() {
		signFn := sm2Signer.SignHex
		if sm2SignFunc != nil {
			signFn = sm2SignFunc
		}
		sigHex, signErr := signFn(data)
		if signErr != nil {
			return "", "", "", fmt.Errorf("sm2 sign export payload: %w", signErr)
		}
		return sigHex, AuditSignAlgSM2SM3, sm2Signer.KeyID(), nil
	}
	if len(hmacKey) > 0 {
		return cryptoagile.MACHex(profile, hmacKey, data), cryptoagile.HMACAlgorithm(profile), hmacKID, nil
	}
	return cryptoagile.DigestHex(profile, data), cryptoagile.DigestAlgorithm(profile), "", nil
}

// SignExportPayload computes an export integrity signature over data.
// When SM2 signing is enabled and fails, it fails closed (returning empty
// strings) instead of silently downgrading to HMAC or SM3. Callers that can
// propagate signing errors should prefer SignExportPayloadStrict.
func (s *AuditChainSigner) SignExportPayload(data []byte) (sig, alg, kid string) {
	sig, alg, kid, err := s.SignExportPayloadStrict(data)
	if err != nil {
		slog.Error("audit_export_sm2_sign_failed", "error", err)
		return "", "", ""
	}
	return sig, alg, kid
}

// SignExportBytes computes the profile-aware content digest and signs the raw
// export body bytes directly (v2 / signingInput="payload", eliminating double-
// hashing across audit, provenance, and eDiscovery exports). Fails closed when
// SM2 signing errors.
func (s *AuditChainSigner) SignExportBytes(body []byte) (ExportIntegrity, error) {
	profile := s.Profile()
	digestAlg := cryptoagile.DigestAlgorithm(profile)
	digestHex := cryptoagile.DigestHex(profile, body)
	sig, signAlg, signKID, err := s.SignExportPayloadStrict(body)
	if err != nil {
		return ExportIntegrity{}, err
	}
	sha256Val := ""
	if !profile.IsSM() {
		sha256Val = digestHex
	}
	return ExportIntegrity{
		DigestAlg:        digestAlg,
		Digest:           digestHex,
		SHA256:           sha256Val,
		Signature:        sig,
		SignAlg:          signAlg,
		SignKID:          signKID,
		SignatureVersion: ExportSignatureVersion,
	}, nil
}

func (s *AuditChainSigner) exportVerifyPolicy() (sm2Enabled, sm2Configured, hmacConfigured, allowUnkeyedLegacy bool, sm2Signer *cryptoagile.SM2Signer) {
	if s == nil {
		return false, false, false, false, nil
	}
	s.mu.RLock()
	p := s.profile
	sm2Signer = s.sm2Signer
	hmacConfigured = len(s.hmacKey) > 0
	allowUnkeyedLegacy = s.allowUnkeyedLegacy
	s.mu.RUnlock()
	if p == "" {
		p = cryptoagile.ProfileStandard
	}
	sm2Configured = sm2Signer != nil
	sm2Enabled = p.IsSM() && sm2Signer != nil && sm2Signer.CanSign()
	return sm2Enabled, sm2Configured, hmacConfigured, allowUnkeyedLegacy, sm2Signer
}

// VerifyExportBytes checks a v2 export signature produced by SignExportBytes
// directly over raw payload bytes.
func (s *AuditChainSigner) VerifyExportBytes(body []byte, sig, alg, kid string) bool {
	sigNorm := strings.ToLower(strings.TrimSpace(sig))
	if sigNorm == "" {
		return false
	}
	sm2Enabled, sm2Configured, hmacConfigured, allowUnkeyedLegacy, sm2Signer := s.exportVerifyPolicy()
	switch strings.ToLower(strings.TrimSpace(alg)) {
	case AuditSignAlgSM2SM3:
		if sm2Signer == nil {
			return false
		}
		return sm2Signer.VerifyHex(body, sigNorm, kid)
	case AuditHashAlgHMACSHA256:
		if (sm2Enabled || sm2Configured) && !hmacConfigured {
			return false
		}
		key, ok := s.lookupHMACKey(kid)
		if !ok {
			return false
		}
		expected := cryptoagile.MACHex(cryptoagile.ProfileStandard, key, body)
		return hmac.Equal([]byte(expected), []byte(sigNorm))
	case AuditHashAlgHMACSM3:
		if (sm2Enabled || sm2Configured) && !hmacConfigured {
			return false
		}
		key, ok := s.lookupHMACKey(kid)
		if !ok {
			return false
		}
		expected := cryptoagile.MACHex(cryptoagile.ProfileSM, key, body)
		return hmac.Equal([]byte(expected), []byte(sigNorm))
	case AuditHashAlgSHA256:
		if (sm2Enabled || sm2Configured || hmacConfigured) && !allowUnkeyedLegacy {
			return false
		}
		expected := cryptoagile.DigestHex(cryptoagile.ProfileStandard, body)
		return hmac.Equal([]byte(expected), []byte(sigNorm))
	case AuditHashAlgSM3:
		if (sm2Enabled || sm2Configured || hmacConfigured) && !allowUnkeyedLegacy {
			return false
		}
		expected := cryptoagile.DigestHex(cryptoagile.ProfileSM, body)
		return hmac.Equal([]byte(expected), []byte(sigNorm))
	default:
		return false
	}
}

// SignChainHead produces an optional SM2-with-SM3 attestation over a tenant's
// audit chain head ("rag-audit-head-v1|<tenantId>|<lastSeq>|<lastHash>").
func (s *AuditChainSigner) SignChainHead(tenantID string, lastSeq int64, lastHash string) (sig, alg, kid string) {
	if s == nil || lastSeq <= 0 || strings.TrimSpace(lastHash) == "" {
		return "", "", ""
	}
	s.mu.RLock()
	p := s.profile
	signer := s.sm2Signer
	s.mu.RUnlock()
	if p == "" {
		p = cryptoagile.ProfileStandard
	}
	if !p.IsSM() || signer == nil || !signer.CanSign() {
		return "", "", ""
	}
	msg := canonicalChainHeadPayload(tenantID, lastSeq, lastHash)
	sigHex, err := signer.SignHex(msg)
	if err != nil {
		return "", "", ""
	}
	return sigHex, AuditSignAlgSM2SM3, signer.KeyID()
}

// VerifyChainHead checks an SM2 chain-head attestation produced by SignChainHead.
func (s *AuditChainSigner) VerifyChainHead(tenantID string, lastSeq int64, lastHash, sigHex, kid string) bool {
	if s == nil || strings.TrimSpace(sigHex) == "" {
		return false
	}
	s.mu.RLock()
	signer := s.sm2Signer
	s.mu.RUnlock()
	if signer == nil {
		return false
	}
	return signer.VerifyHex(canonicalChainHeadPayload(tenantID, lastSeq, lastHash), sigHex, kid)
}

func canonicalChainHeadPayload(tenantID string, lastSeq int64, lastHash string) []byte {
	return []byte(fmt.Sprintf("rag-audit-head-v1|%s|%d|%s", tenantID, lastSeq, lastHash))
}

// VerifyEntry validates entry.EntryHash against its canonical payload in O(1)
// algorithm dispatch, supporting mixed historical standard + SM rows.
func (s *AuditChainSigner) VerifyEntry(entry models.AuditLog) (bool, string) {
	alg := strings.ToLower(strings.TrimSpace(entry.HashAlg))
	payload := CanonicalAuditPayload(entry)
	switch alg {
	case AuditHashAlgSHA256:
		if s.HMACConfigured() && !s.AllowUnkeyedLegacy() {
			return false, "alg_downgrade_rejected"
		}
		sum := sha256.Sum256(payload)
		expected := hex.EncodeToString(sum[:])
		if !hmac.Equal([]byte(expected), []byte(entry.EntryHash)) {
			return false, "sha256_mismatch"
		}
		return true, ""
	case AuditHashAlgHMACSHA256:
		key, ok := s.lookupHMACKey(entry.HashKID)
		if !ok {
			return false, "hmac_key_missing"
		}
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write(payload)
		expected := hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(expected), []byte(entry.EntryHash)) {
			return false, "hmac_mismatch"
		}
		return true, ""
	case AuditHashAlgSM3:
		if s.HMACConfigured() && !s.AllowUnkeyedLegacy() {
			return false, "alg_downgrade_rejected"
		}
		expected := cryptoagile.DigestHex(cryptoagile.ProfileSM, payload)
		if !hmac.Equal([]byte(expected), []byte(entry.EntryHash)) {
			return false, "sm3_mismatch"
		}
		return true, ""
	case AuditHashAlgHMACSM3:
		key, ok := s.lookupHMACKey(entry.HashKID)
		if !ok {
			return false, "hmac_key_missing"
		}
		expected := cryptoagile.MACHex(cryptoagile.ProfileSM, key, payload)
		if !hmac.Equal([]byte(expected), []byte(entry.EntryHash)) {
			return false, "hmac_sm3_mismatch"
		}
		return true, ""
	default:
		return false, "unsupported_hash_alg"
	}
}

var (
	auditSignerMu sync.RWMutex
	auditSigner   = NewAuditChainSigner("", "")

	// sqliteAuditMu serializes SQLite test writes per process when PostgreSQL
	// advisory locks are unavailable.
	sqliteAuditMu sync.Mutex
)

// ConfigureAuditChainSigner sets the process-wide standard-profile signer.
func ConfigureAuditChainSigner(hmacKey, hmacKID string) *AuditChainSigner {
	return ConfigureAuditChainSignerWithOptions(AuditChainSignerOptions{
		Profile: cryptoagile.ProfileStandard,
		HMACKey: hmacKey,
		HMACKID: hmacKID,
	})
}

// ConfigureAuditChainSignerWithOptions sets the process-wide profile-aware
// signer used by GORM callbacks, audit verification, and signed exports.
func ConfigureAuditChainSignerWithOptions(opts AuditChainSignerOptions) *AuditChainSigner {
	signer := NewAuditChainSignerWithOptions(opts)
	auditSignerMu.Lock()
	auditSigner = signer
	auditSignerMu.Unlock()
	return signer
}

// DefaultAuditChainSigner returns the active process-wide signer.
func DefaultAuditChainSigner() *AuditChainSigner {
	auditSignerMu.RLock()
	signer := auditSigner
	auditSignerMu.RUnlock()
	return signer
}

// InstallAuditChainCallbacks registers the GORM Create callback that seals
// every audit_logs insertion into its tenant's tamper-evident hash chain.
// Because it runs after tenant:scope and before gorm:create inside the active
// transaction, every write path across all packages is automatically covered.
func InstallAuditChainCallbacks(db *gorm.DB) {
	if db == nil {
		return
	}
	callback := func(tx *gorm.DB) {
		if tx == nil || tx.Error != nil || tx.DryRun || tx.Statement == nil {
			return
		}
		if !isAuditLogsTable(tx.Statement) {
			return
		}
		rows, err := extractAuditLogPointers(tx.Statement.ReflectValue)
		if err != nil {
			_ = tx.AddError(err)
			return
		}
		if len(rows) == 0 {
			return
		}
		if err := sealAuditLogs(tx, rows); err != nil {
			_ = tx.AddError(err)
		}
	}

	cb := db.Callback().Create()
	if cb.Get("tenant:scope") != nil {
		_ = cb.After("tenant:scope").Before("gorm:create").Register("audit:hash_chain", callback)
	} else {
		_ = cb.Before("gorm:create").Register("audit:hash_chain", callback)
	}
}

func isAuditLogsTable(stmt *gorm.Statement) bool {
	if stmt == nil {
		return false
	}
	if stmt.Schema != nil && strings.EqualFold(stmt.Schema.Table, "audit_logs") {
		return true
	}
	if normalizeAuditTableName(stmt.Table) == "audit_logs" {
		return true
	}
	if stmt.TableExpr != nil && normalizeAuditTableName(stmt.TableExpr.SQL) == "audit_logs" {
		return true
	}
	return false
}

func normalizeAuditTableName(raw string) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return ""
	}
	name := strings.Trim(fields[0], "\"`")
	if idx := strings.LastIndex(name, "."); idx >= 0 {
		name = strings.Trim(name[idx+1:], "\"`")
	}
	return strings.ToLower(name)
}

func extractAuditLogPointers(v reflect.Value) ([]*models.AuditLog, error) {
	if !v.IsValid() {
		return nil, fmt.Errorf("audit chain: unsupported audit_logs insert payload; use *models.AuditLog")
	}
	for v.Kind() == reflect.Ptr || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return nil, fmt.Errorf("audit chain: nil audit_logs insert payload is not permitted")
		}
		v = v.Elem()
	}
	auditLogType := reflect.TypeOf(models.AuditLog{})
	switch v.Kind() {
	case reflect.Struct:
		if v.Type() == auditLogType && v.CanAddr() {
			return []*models.AuditLog{v.Addr().Interface().(*models.AuditLog)}, nil
		}
		return nil, fmt.Errorf("audit chain: audit_logs insert requires addressable *models.AuditLog, got %s", v.Type())
	case reflect.Slice, reflect.Array:
		elemType := v.Type().Elem()
		for elemType.Kind() == reflect.Ptr {
			elemType = elemType.Elem()
		}
		if elemType != auditLogType {
			return nil, fmt.Errorf("audit chain: unsupported audit_logs batch insert type %s; use []*models.AuditLog or []models.AuditLog", v.Type())
		}
		if v.Len() == 0 {
			return nil, nil
		}
		out := make([]*models.AuditLog, 0, v.Len())
		for i := 0; i < v.Len(); i++ {
			elem := v.Index(i)
			for elem.Kind() == reflect.Ptr || elem.Kind() == reflect.Interface {
				if elem.IsNil() {
					return nil, fmt.Errorf("audit chain: nil element at index %d in audit_logs batch insert", i)
				}
				elem = elem.Elem()
			}
			if elem.Kind() == reflect.Struct && elem.Type() == auditLogType && elem.CanAddr() {
				out = append(out, elem.Addr().Interface().(*models.AuditLog))
				continue
			}
			return nil, fmt.Errorf("audit chain: audit_logs batch element %d requires addressable models.AuditLog, got %s", i, elem.Type())
		}
		return out, nil
	default:
		return nil, fmt.Errorf("audit chain: unsupported %s insert into audit_logs; use *models.AuditLog to preserve hash chaining", v.Kind())
	}
}

func sealAuditLogs(tx *gorm.DB, rows []*models.AuditLog) (retErr error) {
	ctx := tx.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}
	isPG := tx.Dialector != nil && tx.Dialector.Name() == "postgres"
	pool := tx.Statement.ConnPool
	if pool == nil {
		return fmt.Errorf("audit chain: missing connection pool")
	}
	if !isPG {
		sqliteAuditMu.Lock()
		defer sqliteAuditMu.Unlock()
	}

	signer := DefaultAuditChainSigner()
	// Collect and sort unique tenant IDs before acquiring advisory locks or
	// updating audit_chain_heads so concurrent multi-tenant batches always lock
	// tenants in a deterministic global order and cannot deadlock.
	seenTenants := make(map[string]struct{}, 1)
	tenantIDs := make([]string, 0, 1)
	for _, row := range rows {
		if row == nil || strings.TrimSpace(row.TenantID) == "" {
			continue
		}
		if _, dup := seenTenants[row.TenantID]; !dup {
			seenTenants[row.TenantID] = struct{}{}
			tenantIDs = append(tenantIDs, row.TenantID)
		}
	}
	if len(tenantIDs) == 0 {
		return nil
	}
	sort.Strings(tenantIDs)

	type headState struct {
		lastSeq  int64
		lastHash string
		exists   bool
	}
	heads := make(map[string]*headState, len(tenantIDs))
	now := time.Now().UTC().Truncate(time.Microsecond)

	var (
		prevLockTimeout     string
		havePrevLockTimeout bool
	)
	if isPG {
		if err := pool.QueryRowContext(ctx, "SELECT current_setting('lock_timeout', true)").Scan(&prevLockTimeout); err == nil && strings.TrimSpace(prevLockTimeout) != "" {
			havePrevLockTimeout = true
		}
		if _, err := pool.ExecContext(ctx, "SELECT set_config('lock_timeout', $1, true)", "5s"); err != nil {
			return fmt.Errorf("audit chain lock timeout: %w", err)
		}
		defer func() {
			if retErr == nil && havePrevLockTimeout {
				_, _ = pool.ExecContext(ctx, "SELECT set_config('lock_timeout', $1, true)", prevLockTimeout)
			}
		}()
	}

	for _, tenantID := range tenantIDs {
		if isPG {
			if _, err := pool.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "audit_chain:"+tenantID); err != nil {
				var state interface{ SQLState() string }
				if errors.As(err, &state) && state.SQLState() == "55P03" {
					return fmt.Errorf("audit chain lock timeout: %w", apperror.ErrConflict)
				}
				return fmt.Errorf("audit chain lock: %w", err)
			}
		}
		var lastSeq int64
		var lastHash string
		query := "SELECT last_seq, last_hash FROM audit_chain_heads WHERE tenant_id = ?"
		usedSavepoint := false
		if isPG {
			query = "SELECT last_seq, last_hash FROM audit_chain_heads WHERE tenant_id = $1"
			if _, spErr := pool.ExecContext(ctx, "SAVEPOINT audit_chain_head_probe"); spErr == nil {
				usedSavepoint = true
			}
		}
		err := pool.QueryRowContext(ctx, query, tenantID).Scan(&lastSeq, &lastHash)
		if err != nil {
			if isMissingAuditChainTable(err, isPG) {
				if usedSavepoint {
					_, _ = pool.ExecContext(ctx, "ROLLBACK TO SAVEPOINT audit_chain_head_probe")
					_, _ = pool.ExecContext(ctx, "RELEASE SAVEPOINT audit_chain_head_probe")
				}
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				if usedSavepoint {
					_, _ = pool.ExecContext(ctx, "ROLLBACK TO SAVEPOINT audit_chain_head_probe")
					_, _ = pool.ExecContext(ctx, "RELEASE SAVEPOINT audit_chain_head_probe")
				}
				return fmt.Errorf("load audit chain head: %w", err)
			}
			if usedSavepoint {
				_, _ = pool.ExecContext(ctx, "RELEASE SAVEPOINT audit_chain_head_probe")
			}
			heads[tenantID] = &headState{lastSeq: 0, lastHash: GenesisAuditHash, exists: false}
		} else {
			if usedSavepoint {
				_, _ = pool.ExecContext(ctx, "RELEASE SAVEPOINT audit_chain_head_probe")
			}
			if strings.TrimSpace(lastHash) == "" {
				lastHash = GenesisAuditHash
			}
			heads[tenantID] = &headState{lastSeq: lastSeq, lastHash: lastHash, exists: true}
		}
	}

	for _, row := range rows {
		if row == nil || strings.TrimSpace(row.TenantID) == "" {
			continue
		}
		state := heads[row.TenantID]
		if row.CreatedAt.IsZero() {
			row.CreatedAt = now
		} else {
			row.CreatedAt = row.CreatedAt.UTC().Truncate(time.Microsecond)
		}
		state.lastSeq++
		row.ChainSeq = state.lastSeq
		row.PrevHash = state.lastHash
		entryHash, alg, kid := signer.Sign(*row)
		row.EntryHash = entryHash
		row.HashAlg = alg
		row.HashKID = kid
		state.lastHash = entryHash
	}

	for _, tenantID := range tenantIDs {
		state := heads[tenantID]
		if state.exists {
			query := "UPDATE audit_chain_heads SET last_seq = ?, last_hash = ?, updated_at = ? WHERE tenant_id = ?"
			if isPG {
				query = "UPDATE audit_chain_heads SET last_seq = $1, last_hash = $2, updated_at = $3 WHERE tenant_id = $4"
			}
			if _, err := pool.ExecContext(ctx, query, state.lastSeq, state.lastHash, now, tenantID); err != nil {
				return fmt.Errorf("update audit chain head: %w", err)
			}
		} else {
			query := "INSERT INTO audit_chain_heads (tenant_id, last_seq, last_hash, anchor_seq, anchor_hash, last_verified_seq, updated_at) VALUES (?, ?, ?, 0, ?, 0, ?)"
			if isPG {
				query = "INSERT INTO audit_chain_heads (tenant_id, last_seq, last_hash, anchor_seq, anchor_hash, last_verified_seq, updated_at) VALUES ($1, $2, $3, 0, $4, 0, $5)"
			}
			if _, err := pool.ExecContext(ctx, query, tenantID, state.lastSeq, state.lastHash, GenesisAuditHash, now); err != nil {
				return fmt.Errorf("insert audit chain head: %w", err)
			}
		}
	}
	return nil
}

func isMissingAuditChainTable(err error, isPG bool) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "audit_chain_heads") {
		return false
	}
	if isPG {
		var state interface{ SQLState() string }
		if errors.As(err, &state) {
			return state.SQLState() == "42P01"
		}
		if strings.Contains(msg, "of relation") || strings.Contains(msg, "for relation") || strings.Contains(msg, "on relation") {
			return false
		}
		return strings.Contains(msg, `relation "audit_chain_heads" does not exist`) ||
			strings.Contains(msg, `.audit_chain_heads" does not exist`)
	}
	return strings.Contains(msg, "no such table")
}
