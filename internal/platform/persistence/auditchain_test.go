package persistence

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestAuditChainSignerSHA256AndHMACProgressive(t *testing.T) {
	ts := time.Date(2026, 12, 29, 10, 20, 30, 123456789, time.UTC)
	entry := models.AuditLog{
		TenantID:     "t-1",
		ChainSeq:     1,
		PrevHash:     GenesisAuditHash,
		ActorID:      "u-1",
		Action:       "update_member",
		ResourceType: "membership",
		ResourceID:   "u-2",
		Allowed:      true,
		Reason:       "role=admin|injected:123",
		RequestID:    "req-1",
		IPAddress:    "10.0.0.1",
		UserAgent:    "test",
		CreatedAt:    ts,
	}

	shaSigner := NewAuditChainSigner("", "")
	hash, alg, kid := shaSigner.Sign(entry)
	if alg != AuditHashAlgSHA256 || kid != "" || len(hash) != 64 {
		t.Fatalf("unexpected sha256 sign: alg=%s kid=%s len=%d", alg, kid, len(hash))
	}
	entry.EntryHash = hash
	entry.HashAlg = alg
	entry.HashKID = kid

	// Microsecond truncation ensures Postgres TIMESTAMPTZ round-trip matches.
	entryPG := entry
	entryPG.CreatedAt = ts.Truncate(time.Microsecond)
	if ok, reason := shaSigner.VerifyEntry(entryPG); !ok {
		t.Fatalf("expected truncated PG timestamp to verify, got %s", reason)
	}

	// Tampering any field breaks verification.
	tampered := entryPG
	tampered.Reason = "role=viewer|injected:123"
	if ok, _ := shaSigner.VerifyEntry(tampered); ok {
		t.Fatalf("expected tampered reason to fail verification")
	}

	// By default, an HMAC-configured signer rejects unkeyed sha256 rows to
	// block DB-level algorithm downgrade attacks.
	hmacSigner := NewAuditChainSigner("super-secret-hmac-key", "hmac-2026")
	if ok, reason := hmacSigner.VerifyEntry(entryPG); ok || reason != "alg_downgrade_rejected" {
		t.Fatalf("expected default HMAC signer to reject unkeyed sha256 row with alg_downgrade_rejected, got ok=%v reason=%q", ok, reason)
	}
	// Explicit legacy opt-in allows verifying historical pre-HMAC sha256 rows.
	hmacLegacySigner := NewAuditChainSigner("super-secret-hmac-key", "hmac-2026").WithAllowUnkeyedLegacy(true)
	if ok, reason := hmacLegacySigner.VerifyEntry(entryPG); !ok {
		t.Fatalf("expected opt-in HMAC signer to verify historical sha256 row, got %s", reason)
	}
	entry2 := entryPG
	entry2.ChainSeq = 2
	entry2.PrevHash = entryPG.EntryHash
	h2, a2, k2 := hmacSigner.Sign(entry2)
	if a2 != AuditHashAlgHMACSHA256 || k2 != "hmac-2026" {
		t.Fatalf("unexpected hmac metadata: %s %s", a2, k2)
	}
	entry2.EntryHash, entry2.HashAlg, entry2.HashKID = h2, a2, k2
	if ok, reason := hmacSigner.VerifyEntry(entry2); !ok {
		t.Fatalf("expected hmac entry to verify, got %s", reason)
	}
	if ok, reason := shaSigner.VerifyEntry(entry2); ok || reason != "hmac_key_missing" {
		t.Fatalf("expected missing HMAC key error, got ok=%v reason=%s", ok, reason)
	}
}

func TestAuditChainSignerHMACKeyRotationVerification(t *testing.T) {
	ts := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	base := models.AuditLog{
		TenantID:     "t-rot",
		ChainSeq:     1,
		PrevHash:     GenesisAuditHash,
		ActorID:      "u-1",
		Action:       "rotate",
		ResourceType: "kms",
		ResourceID:   "k-1",
		Allowed:      true,
		CreatedAt:    ts,
	}

	// Sign historical SHA-256 HMAC row with old key hmac-v1.
	oldSHA := NewAuditChainSigner("old-secret-v1", "hmac-v1")
	rowV1 := base
	rowV1.EntryHash, rowV1.HashAlg, rowV1.HashKID = oldSHA.Sign(rowV1)

	// Sign historical SM3 HMAC row with old key hmac-sm3-v1.
	oldSM := NewAuditChainSignerWithOptions(AuditChainSignerOptions{
		Profile: cryptoagile.ProfileSM,
		HMACKey: "old-sm-secret-v1",
		HMACKID: "hmac-sm3-v1",
	})
	rowSMV1 := base
	rowSMV1.ChainSeq = 2
	rowSMV1.PrevHash = rowV1.EntryHash
	rowSMV1.EntryHash, rowSMV1.HashAlg, rowSMV1.HashKID = oldSM.Sign(rowSMV1)

	// Rotate to new active key hmac-v2 while keeping old keys in WithVerifyKeys.
	v1Bytes := []byte("old-secret-v1")
	v1SMBytes := []byte("old-sm-secret-v1")
	rotated := NewAuditChainSigner("new-secret-v2", "hmac-v2").WithVerifyKeys(map[string][]byte{
		"hmac-v1":     v1Bytes,
		"hmac-sm3-v1": v1SMBytes,
	})
	// Mutating caller slices must not corrupt stored verify keys.
	clear(v1Bytes)
	clear(v1SMBytes)

	rowV2 := base
	rowV2.ChainSeq = 3
	rowV2.PrevHash = rowSMV1.EntryHash
	rowV2.EntryHash, rowV2.HashAlg, rowV2.HashKID = rotated.Sign(rowV2)

	// Entry with empty HashKID falls back to active key.
	rowEmptyKID := rowV2
	rowEmptyKID.HashKID = ""

	for label, row := range map[string]models.AuditLog{
		"v1-sha256": rowV1,
		"v1-sm3":    rowSMV1,
		"v2-active": rowV2,
		"empty-kid": rowEmptyKID,
	} {
		if ok, reason := rotated.VerifyEntry(row); !ok {
			t.Fatalf("%s failed verification after rotation: %s", label, reason)
		}
	}

	// Unknown KID must fail closed with hmac_key_missing.
	unknownKID := rowV1
	unknownKID.HashKID = "hmac-unknown"
	if ok, reason := rotated.VerifyEntry(unknownKID); ok || reason != "hmac_key_missing" {
		t.Fatalf("unknown kid = (%v, %q), want (false, hmac_key_missing)", ok, reason)
	}

	// Registering a stale key under the active KID in WithVerifyKeys must NOT shadow s.hmacKey.
	rotated.WithVerifyKeys(map[string][]byte{"hmac-v2": []byte("wrong-shadow-key")})
	if ok, reason := rotated.VerifyEntry(rowV2); !ok {
		t.Fatalf("WithVerifyKeys shadowed active key hmac-v2: %s", reason)
	}
}

func TestSignExportPayloadFailsClosedWhenSM2Errors(t *testing.T) {
	_, privHex, _, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair: %v", err)
	}
	sm2Signer, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{
		KeyID:      "sm2-strict-v1",
		PrivateKey: privHex,
	})
	if err != nil {
		t.Fatalf("NewSM2Signer: %v", err)
	}
	signer := NewAuditChainSignerWithOptions(AuditChainSignerOptions{
		Profile:   cryptoagile.ProfileSM,
		HMACKey:   "should-never-downgrade-to-hmac",
		HMACKID:   "hmac-fallback",
		SM2Signer: sm2Signer,
	})
	signer.sm2SignFunc = func([]byte) (string, error) {
		return "", errors.New("hsm signing failure")
	}

	sig, alg, kid, err := signer.SignExportPayloadStrict([]byte("export-payload"))
	if err == nil || sig != "" || alg != "" || kid != "" {
		t.Fatalf("SignExportPayloadStrict must fail closed on SM2 error, got sig=%q alg=%q kid=%q err=%v", sig, alg, kid, err)
	}

	sigLegacy, algLegacy, kidLegacy := signer.SignExportPayload([]byte("export-payload"))
	if sigLegacy != "" || algLegacy != "" || kidLegacy != "" {
		t.Fatalf("SignExportPayload must not downgrade to HMAC/SM3 on SM2 error, got sig=%q alg=%q kid=%q", sigLegacy, algLegacy, kidLegacy)
	}
}

type auditOrderRecorder struct {
	execs         []string
	locks         []string
	writes        []string
	failLockState string
}

type fakeSQLStateErr struct {
	code string
}

func (e fakeSQLStateErr) Error() string    { return "sqlstate " + e.code }
func (e fakeSQLStateErr) SQLState() string { return e.code }

type auditFakeConnector struct{ rec *auditOrderRecorder }

func (c *auditFakeConnector) Connect(context.Context) (driver.Conn, error) {
	return &auditFakeConn{rec: c.rec}, nil
}
func (c *auditFakeConnector) Driver() driver.Driver { return &auditFakeDriver{rec: c.rec} }

type auditFakeDriver struct{ rec *auditOrderRecorder }

func (d *auditFakeDriver) Open(string) (driver.Conn, error) { return &auditFakeConn{rec: d.rec}, nil }

type auditFakeConn struct{ rec *auditOrderRecorder }

func (c *auditFakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *auditFakeConn) Close() error                        { return nil }
func (c *auditFakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }
func (c *auditFakeConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.rec.execs = append(c.rec.execs, query)
	if strings.Contains(query, "pg_advisory_xact_lock") {
		if c.rec.failLockState != "" {
			return nil, fakeSQLStateErr{code: c.rec.failLockState}
		}
		if len(args) > 0 {
			if s, ok := args[0].Value.(string); ok {
				c.rec.locks = append(c.rec.locks, s)
			}
		}
	}
	if strings.Contains(query, "INSERT INTO audit_chain_heads") && len(args) > 0 {
		if s, ok := args[0].Value.(string); ok {
			c.rec.writes = append(c.rec.writes, s)
		}
	}
	return driver.RowsAffected(1), nil
}
func (c *auditFakeConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	return &auditEmptyRows{}, nil
}

type auditEmptyRows struct{}

func (*auditEmptyRows) Columns() []string         { return []string{"last_seq", "last_hash"} }
func (*auditEmptyRows) Close() error              { return nil }
func (*auditEmptyRows) Next([]driver.Value) error { return io.EOF }

func TestSealAuditLogsSortsTenantsForDeadlockFreeLocking(t *testing.T) {
	rec := &auditOrderRecorder{}
	sqlDB := sql.OpenDB(&auditFakeConnector{rec: rec})
	defer sqlDB.Close()

	db, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 sqlDB,
		PreferSimpleProtocol: true,
	}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open fake pg: %v", err)
	}
	tx := db.WithContext(context.Background())

	// Unsorted multi-tenant batch with duplicate tenant entries.
	rows := []*models.AuditLog{
		{TenantID: "tenant-z", Action: "a1"},
		{TenantID: "tenant-a", Action: "a2"},
		{TenantID: "tenant-m", Action: "a3"},
		{TenantID: "tenant-a", Action: "a4"},
	}
	if err := sealAuditLogs(tx, rows); err != nil {
		t.Fatalf("sealAuditLogs: %v", err)
	}

	wantLocks := []string{"audit_chain:tenant-a", "audit_chain:tenant-m", "audit_chain:tenant-z"}
	if !reflect.DeepEqual(rec.locks, wantLocks) {
		t.Fatalf("advisory lock order = %v, want sorted %v", rec.locks, wantLocks)
	}
	wantWrites := []string{"tenant-a", "tenant-m", "tenant-z"}
	if !reflect.DeepEqual(rec.writes, wantWrites) {
		t.Fatalf("head write order = %v, want sorted %v", rec.writes, wantWrites)
	}
	if rows[1].ChainSeq != 1 || rows[3].ChainSeq != 2 || rows[3].PrevHash != rows[1].EntryHash {
		t.Fatalf("tenant-a rows not chained sequentially: row1=%+v row3=%+v", rows[1], rows[3])
	}
	// Verify bounded lock_timeout is set before the first advisory lock.
	if len(rec.execs) < 2 || !strings.Contains(rec.execs[0], "lock_timeout") || !strings.Contains(rec.execs[1], "pg_advisory_xact_lock") {
		t.Fatalf("expected SET LOCAL lock_timeout before pg_advisory_xact_lock, execs=%v", rec.execs)
	}

	// Verify PostgreSQL lock timeout SQLSTATE 55P03 maps cleanly to apperror.ErrConflict.
	rec.failLockState = "55P03"
	err = sealAuditLogs(tx, []*models.AuditLog{{TenantID: "tenant-a", Action: "timeout"}})
	if !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("expected 55P03 lock timeout to map to apperror.ErrConflict, got %v", err)
	}
}
