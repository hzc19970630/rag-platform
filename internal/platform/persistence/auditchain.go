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
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

const (
	AuditHashAlgLegacy     = "legacy"
	AuditHashAlgSHA256     = "sha256"
	AuditHashAlgHMACSHA256 = "hmac-sha256"

	// GenesisAuditHash is the prev_hash of the first chained audit entry for a
	// tenant (64 hex zeros).
	GenesisAuditHash = "0000000000000000000000000000000000000000000000000000000000000000"
)

// AuditChainSigner computes and verifies tamper-evident audit hashes. When
// HMACKey is empty, entries use SHA-256; when configured, new entries upgrade
// to HMAC-SHA256 while verification continues to validate historical SHA-256
// entries seamlessly.
type AuditChainSigner struct {
	hmacKey []byte
	hmacKID string
}

// NewAuditChainSigner constructs a signer from optional HMAC key material.
func NewAuditChainSigner(hmacKey, hmacKID string) *AuditChainSigner {
	trimmed := strings.TrimSpace(hmacKey)
	kid := strings.TrimSpace(hmacKID)
	if trimmed != "" && kid == "" {
		kid = "hmac-v1"
	}
	if trimmed == "" {
		return &AuditChainSigner{}
	}
	return &AuditChainSigner{hmacKey: []byte(trimmed), hmacKID: kid}
}

func (s *AuditChainSigner) Algorithm() string {
	if s != nil && len(s.hmacKey) > 0 {
		return AuditHashAlgHMACSHA256
	}
	return AuditHashAlgSHA256
}

func (s *AuditChainSigner) KeyID() string {
	if s != nil && len(s.hmacKey) > 0 {
		return s.hmacKID
	}
	return ""
}

func (s *AuditChainSigner) HMACConfigured() bool {
	return s != nil && len(s.hmacKey) > 0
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
	if s != nil && len(s.hmacKey) > 0 {
		mac := hmac.New(sha256.New, s.hmacKey)
		_, _ = mac.Write(payload)
		return hex.EncodeToString(mac.Sum(nil)), AuditHashAlgHMACSHA256, s.hmacKID
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), AuditHashAlgSHA256, ""
}

// SignExportPayload computes an HMAC-SHA256 signature (or SHA-256 digest when
// no HMAC key is configured) over an audit export stream digest.
func (s *AuditChainSigner) SignExportPayload(data []byte) (sig, alg, kid string) {
	if s != nil && len(s.hmacKey) > 0 {
		mac := hmac.New(sha256.New, s.hmacKey)
		_, _ = mac.Write(data)
		return hex.EncodeToString(mac.Sum(nil)), AuditHashAlgHMACSHA256, s.hmacKID
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), AuditHashAlgSHA256, ""
}

// VerifyEntry validates entry.EntryHash against its canonical payload.
func (s *AuditChainSigner) VerifyEntry(entry models.AuditLog) (bool, string) {
	alg := strings.ToLower(strings.TrimSpace(entry.HashAlg))
	payload := CanonicalAuditPayload(entry)
	switch alg {
	case AuditHashAlgSHA256:
		sum := sha256.Sum256(payload)
		expected := hex.EncodeToString(sum[:])
		if !hmac.Equal([]byte(expected), []byte(entry.EntryHash)) {
			return false, "sha256_mismatch"
		}
		return true, ""
	case AuditHashAlgHMACSHA256:
		if s == nil || len(s.hmacKey) == 0 {
			return false, "hmac_key_missing"
		}
		mac := hmac.New(sha256.New, s.hmacKey)
		_, _ = mac.Write(payload)
		expected := hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(expected), []byte(entry.EntryHash)) {
			return false, "hmac_mismatch"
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

// ConfigureAuditChainSigner sets the process-wide signer used by the GORM
// audit-chain callback and verification services.
func ConfigureAuditChainSigner(hmacKey, hmacKID string) *AuditChainSigner {
	signer := NewAuditChainSigner(hmacKey, hmacKID)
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
		if tx == nil || tx.Error != nil || tx.DryRun || tx.Statement == nil || tx.Statement.Schema == nil {
			return
		}
		if tx.Statement.Schema.Table != "audit_logs" {
			return
		}
		rows := extractAuditLogPointers(tx.Statement.ReflectValue)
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

func extractAuditLogPointers(v reflect.Value) []*models.AuditLog {
	if !v.IsValid() {
		return nil
	}
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Struct:
		if v.Type() == reflect.TypeOf(models.AuditLog{}) && v.CanAddr() {
			return []*models.AuditLog{v.Addr().Interface().(*models.AuditLog)}
		}
	case reflect.Slice, reflect.Array:
		out := make([]*models.AuditLog, 0, v.Len())
		for i := 0; i < v.Len(); i++ {
			elem := v.Index(i)
			for elem.Kind() == reflect.Ptr {
				if elem.IsNil() {
					break
				}
				elem = elem.Elem()
			}
			if elem.Kind() == reflect.Struct && elem.Type() == reflect.TypeOf(models.AuditLog{}) && elem.CanAddr() {
				out = append(out, elem.Addr().Interface().(*models.AuditLog))
			}
		}
		return out
	}
	return nil
}

func sealAuditLogs(tx *gorm.DB, rows []*models.AuditLog) error {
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
	// Group rows by tenant in insertion order so each tenant acquires its lock
	// and updates audit_chain_heads only once per Create call (O(k)).
	type headState struct {
		lastSeq  int64
		lastHash string
		exists   bool
	}
	heads := make(map[string]*headState, 1)
	now := time.Now().UTC().Truncate(time.Microsecond)

	for _, row := range rows {
		if row == nil || strings.TrimSpace(row.TenantID) == "" {
			continue
		}
		state, ok := heads[row.TenantID]
		if !ok {
			if isPG {
				if _, err := pool.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", "audit_chain:"+row.TenantID); err != nil {
					return fmt.Errorf("audit chain lock: %w", err)
				}
			}
			var lastSeq int64
			var lastHash string
			query := "SELECT last_seq, last_hash FROM audit_chain_heads WHERE tenant_id = ?"
			if isPG {
				query = "SELECT last_seq, last_hash FROM audit_chain_heads WHERE tenant_id = $1"
			}
			err := pool.QueryRowContext(ctx, query, row.TenantID).Scan(&lastSeq, &lastHash)
			if err != nil {
				if isMissingAuditChainTable(err) {
					return nil
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("load audit chain head: %w", err)
				}
				state = &headState{lastSeq: 0, lastHash: GenesisAuditHash, exists: false}
			} else {
				if strings.TrimSpace(lastHash) == "" {
					lastHash = GenesisAuditHash
				}
				state = &headState{lastSeq: lastSeq, lastHash: lastHash, exists: true}
			}
			heads[row.TenantID] = state
		}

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

	for tenantID, state := range heads {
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

func isMissingAuditChainTable(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such table") || strings.Contains(msg, "does not exist")
}
