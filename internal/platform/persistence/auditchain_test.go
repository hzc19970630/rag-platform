package persistence

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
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

	if _, err := signer.SignExportBytes([]byte("export-payload")); err == nil {
		t.Fatal("SignExportBytes must fail closed on SM2 error")
	}
}

func TestSignAndVerifyExportBytesStandardAndHMAC(t *testing.T) {
	body := []byte("{\"id\":1,\"action\":\"audit_export\"}\n")

	// 1. Unkeyed standard signer: single-pass SHA-256 (no double hash).
	std := NewAuditChainSigner("", "")
	got, err := std.SignExportBytes(body)
	if err != nil {
		t.Fatalf("SignExportBytes(std): %v", err)
	}
	wantSHA := cryptoagile.DigestHex(cryptoagile.ProfileStandard, body)
	if got.DigestAlg != AuditHashAlgSHA256 || got.Digest != wantSHA || got.SHA256 != wantSHA ||
		got.Signature != wantSHA || got.SignAlg != AuditHashAlgSHA256 || got.SignKID != "" ||
		got.SignatureVersion != ExportSignatureVersion {
		t.Fatalf("unexpected unkeyed SignExportBytes: %+v", got)
	}
	if !std.VerifyExportBytes(body, got.Signature, got.SignAlg, got.SignKID) {
		t.Fatal("VerifyExportBytes failed on valid unkeyed sha256 export")
	}
	if std.VerifyExportBytes([]byte("tampered"), got.Signature, got.SignAlg, got.SignKID) {
		t.Fatal("VerifyExportBytes accepted tampered payload")
	}

	// 2. HMAC-SHA256 signer with key rotation support.
	hmacOld := NewAuditChainSigner("old-export-hmac-key", "kid-old")
	signedOld, err := hmacOld.SignExportBytes(body)
	if err != nil {
		t.Fatalf("SignExportBytes(hmacOld): %v", err)
	}
	wantMAC := cryptoagile.MACHex(cryptoagile.ProfileStandard, []byte("old-export-hmac-key"), body)
	if signedOld.Signature != wantMAC || signedOld.SignAlg != AuditHashAlgHMACSHA256 ||
		signedOld.SignKID != "kid-old" || signedOld.SignatureVersion != ExportSignatureVersion {
		t.Fatalf("unexpected hmac SignExportBytes: %+v", signedOld)
	}
	hmacRotated := NewAuditChainSigner("new-export-hmac-key", "kid-new").WithVerifyKeys(map[string][]byte{
		"kid-old": []byte("old-export-hmac-key"),
	})
	if !hmacRotated.VerifyExportBytes(body, signedOld.Signature, signedOld.SignAlg, signedOld.SignKID) {
		t.Fatal("rotated signer failed to verify historical HMAC export signature")
	}
	if hmacRotated.VerifyExportBytes(body, signedOld.Signature, signedOld.SignAlg, "kid-missing") {
		t.Fatal("VerifyExportBytes accepted unknown KID")
	}
	if hmacRotated.VerifyExportBytes(body, signedOld.Signature, "unsupported-alg", signedOld.SignKID) {
		t.Fatal("VerifyExportBytes accepted unsupported algorithm")
	}

	// 3. Algorithm-downgrade defense: HMAC-configured signer rejects unkeyed sha256/sm3
	//    unless AllowUnkeyedLegacy is explicitly opted in.
	shaDigest := cryptoagile.DigestHex(cryptoagile.ProfileStandard, body)
	sm3Digest := cryptoagile.DigestHex(cryptoagile.ProfileSM, body)
	if hmacRotated.VerifyExportBytes(body, shaDigest, AuditHashAlgSHA256, "") {
		t.Fatal("HMAC-configured signer must reject unkeyed sha256 export downgrade by default")
	}
	if hmacRotated.VerifyExportBytes(body, sm3Digest, AuditHashAlgSM3, "") {
		t.Fatal("HMAC-configured signer must reject unkeyed sm3 export downgrade by default")
	}
	hmacLegacy := NewAuditChainSigner("new-export-hmac-key", "kid-new").WithAllowUnkeyedLegacy(true)
	if !hmacLegacy.VerifyExportBytes(body, shaDigest, AuditHashAlgSHA256, "") {
		t.Fatal("opt-in AllowUnkeyedLegacy HMAC signer should verify legacy unkeyed sha256 export")
	}
	if !hmacLegacy.VerifyExportBytes(body, sm3Digest, AuditHashAlgSM3, "") {
		t.Fatal("opt-in AllowUnkeyedLegacy HMAC signer should verify legacy unkeyed sm3 export")
	}

	// Nil signer allows unkeyed digests but rejects keyed algorithms.
	var nilSigner *AuditChainSigner
	if !nilSigner.VerifyExportBytes(body, shaDigest, AuditHashAlgSHA256, "") {
		t.Fatal("nil signer should verify unkeyed sha256 digest")
	}
	if nilSigner.VerifyExportBytes(body, signedOld.Signature, AuditHashAlgHMACSHA256, signedOld.SignKID) {
		t.Fatal("nil signer must reject hmac-sha256")
	}
}

type auditOrderRecorder struct {
	execs           []string
	execArgs        [][]any
	locks           []string
	writes          []string
	prevLockTimeout string
	failLockState   string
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
	vals := make([]any, 0, len(args))
	for _, a := range args {
		vals = append(vals, a.Value)
	}
	c.rec.execArgs = append(c.rec.execArgs, vals)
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
func (c *auditFakeConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "current_setting('lock_timeout'") && c.rec.prevLockTimeout != "" {
		return &auditSingleStringRow{val: c.rec.prevLockTimeout}, nil
	}
	return &auditEmptyRows{}, nil
}

type auditSingleStringRow struct {
	val  string
	done bool
}

func (*auditSingleStringRow) Columns() []string { return []string{"current_setting"} }
func (*auditSingleStringRow) Close() error      { return nil }
func (r *auditSingleStringRow) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.val
	return nil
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
	// Verify bounded lock_timeout is set before the first 64-bit advisory lock.
	if len(rec.execs) < 2 || !strings.Contains(rec.execs[0], "lock_timeout") || !strings.Contains(rec.execs[1], "pg_advisory_xact_lock(hashtextextended(") {
		t.Fatalf("expected lock_timeout before 64-bit pg_advisory_xact_lock(hashtextextended(...)), execs=%v", rec.execs)
	}

	// Verify outer transaction lock_timeout is restored after sealing succeeds.
	recRestore := &auditOrderRecorder{prevLockTimeout: "20s"}
	sqlDB2 := sql.OpenDB(&auditFakeConnector{rec: recRestore})
	defer sqlDB2.Close()
	db2, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 sqlDB2,
		PreferSimpleProtocol: true,
	}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open fake pg 2: %v", err)
	}
	if err := sealAuditLogs(db2.WithContext(context.Background()), []*models.AuditLog{{TenantID: "tenant-r", Action: "a"}}); err != nil {
		t.Fatalf("sealAuditLogs restore: %v", err)
	}
	lastIdx := len(recRestore.execs) - 1
	if lastIdx < 2 || !strings.Contains(recRestore.execs[lastIdx], "set_config('lock_timeout'") || len(recRestore.execArgs[lastIdx]) == 0 || recRestore.execArgs[lastIdx][0] != "20s" {
		t.Fatalf("expected outer lock_timeout restored to 20s, execs=%v args=%v", recRestore.execs, recRestore.execArgs)
	}

	// Verify PostgreSQL lock timeout SQLSTATE 55P03 maps cleanly to apperror.ErrConflict.
	rec.failLockState = "55P03"
	err = sealAuditLogs(tx, []*models.AuditLog{{TenantID: "tenant-a", Action: "timeout"}})
	if !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("expected 55P03 lock timeout to map to apperror.ErrConflict, got %v", err)
	}
}

func TestAuditChainCallbackRejectsMapAndUnsupportedInserts(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.AuditLog{}, &models.AuditChainHead{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	InstallAuditChainCallbacks(db)
	ConfigureAuditChainSigner("callback-hmac-key", "kid-cb-1")
	t.Cleanup(func() { ConfigureAuditChainSigner("", "") })

	// 1. Map insert via Model(&models.AuditLog{}) must fail loudly (never write chain_seq=0).
	if err := db.Model(&models.AuditLog{}).Create(map[string]any{
		"tenant_id": "t-1", "actor_id": "u-1", "action": "bypass", "resource_type": "doc", "resource_id": "d-1", "allowed": true,
	}).Error; err == nil {
		t.Fatal("expected map insert via Model(&models.AuditLog{}) to fail loudly")
	}
	// 2. Map insert via Table("audit_logs") must also fail loudly.
	if err := db.Table("audit_logs").Create(map[string]any{
		"tenant_id": "t-1", "actor_id": "u-1", "action": "bypass", "resource_type": "doc", "resource_id": "d-1", "allowed": true,
	}).Error; err == nil {
		t.Fatal("expected map insert via Table(\"audit_logs\") to fail loudly")
	}
	// 3. Slice of maps insert must fail loudly.
	if err := db.Table("audit_logs").Create([]map[string]any{{
		"tenant_id": "t-1", "actor_id": "u-1", "action": "bypass", "resource_type": "doc", "resource_id": "d-1", "allowed": true,
	}}).Error; err == nil {
		t.Fatal("expected []map insert into audit_logs to fail loudly")
	}
	// 4. Non-addressable struct value insert must fail loudly.
	if err := db.Create(models.AuditLog{
		TenantID: "t-1", ActorID: "u-1", Action: "by_value", ResourceType: "doc", ResourceID: "d-1", Allowed: true,
	}).Error; err == nil {
		t.Fatal("expected non-addressable value insert into audit_logs to fail loudly")
	}

	var count int64
	db.Model(&models.AuditLog{}).Count(&count)
	if count != 0 {
		t.Fatalf("rejected inserts must not persist any unchained rows, got count=%d", count)
	}

	// 5. Valid *models.AuditLog insert seals cleanly.
	row := &models.AuditLog{
		TenantID: "t-1", ActorID: "u-1", Action: "valid", ResourceType: "doc", ResourceID: "d-1", Allowed: true,
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("valid *models.AuditLog insert failed: %v", err)
	}
	if row.ChainSeq != 1 || row.HashAlg != AuditHashAlgHMACSHA256 || row.HashKID != "kid-cb-1" {
		t.Fatalf("valid insert was not sealed properly: %+v", row)
	}
}

type sqlStateMsgErr struct {
	code string
	msg  string
}

func (e sqlStateMsgErr) Error() string    { return e.msg }
func (e sqlStateMsgErr) SQLState() string { return e.code }

func TestIsMissingAuditChainTableStrictMatching(t *testing.T) {
	cases := []struct {
		name string
		err  error
		isPG bool
		want bool
	}{
		{"nil error", nil, true, false},
		{"pg 42P01 audit_chain_heads", sqlStateMsgErr{code: "42P01", msg: `ERROR: relation "audit_chain_heads" does not exist (SQLSTATE 42P01)`}, true, true},
		{"pg 42P01 other table", sqlStateMsgErr{code: "42P01", msg: `ERROR: relation "other_table" does not exist (SQLSTATE 42P01)`}, true, false},
		{"pg 42703 missing column on audit_chain_heads", sqlStateMsgErr{code: "42703", msg: `ERROR: column "foo" of relation "audit_chain_heads" does not exist (SQLSTATE 42703)`}, true, false},
		{"pg 42883 missing function", sqlStateMsgErr{code: "42883", msg: `ERROR: function audit_chain_heads() does not exist (SQLSTATE 42883)`}, true, false},
		{"pg untyped relation missing", errors.New(`relation "public.audit_chain_heads" does not exist`), true, true},
		{"pg untyped column missing without relation", errors.New(`column audit_chain_heads_seq does not exist`), true, false},
		{"sqlite no such table audit_chain_heads", errors.New(`SQL logic error: no such table: audit_chain_heads`), false, true},
		{"sqlite no such table other", errors.New(`SQL logic error: no such table: audit_logs`), false, false},
		{"sqlite no such column", errors.New(`SQL logic error: no such column: audit_chain_heads`), false, false},
		{"sqlite does not exist rejected", errors.New(`audit_chain_heads does not exist`), false, false},
	}
	for _, tc := range cases {
		if got := isMissingAuditChainTable(tc.err, tc.isPG); got != tc.want {
			t.Errorf("%s: isMissingAuditChainTable(%v, isPG=%v) = %v, want %v", tc.name, tc.err, tc.isPG, got, tc.want)
		}
	}
}

func TestAuditChainSignerConcurrentSignAndWithVerifyKeysRaceFree(t *testing.T) {
	signer := NewAuditChainSigner("active-hmac-secret-32-bytes-minimum", "hmac-v2")
	entry := models.AuditLog{
		TenantID:     "t-race",
		ChainSeq:     1,
		PrevHash:     GenesisAuditHash,
		ActorID:      "u-1",
		Action:       "read",
		ResourceType: "document",
		ResourceID:   "doc-1",
		Allowed:      true,
		CreatedAt:    time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
	}

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				h, alg, kid := signer.Sign(entry)
				if h == "" || alg != AuditHashAlgHMACSHA256 || kid != "hmac-v2" {
					t.Errorf("unexpected Sign result: %q %q %q", h, alg, kid)
					return
				}
				sig, expAlg, expKid, err := signer.SignExportPayloadStrict([]byte("export-data"))
				if err != nil || sig == "" || expAlg != AuditHashAlgHMACSHA256 || expKid != "hmac-v2" {
					t.Errorf("unexpected SignExportPayloadStrict result: %q %q %q %v", sig, expAlg, expKid, err)
					return
				}
				signed := entry
				signed.EntryHash, signed.HashAlg, signed.HashKID = h, alg, kid
				if ok, reason := signer.VerifyEntry(signed); !ok {
					t.Errorf("VerifyEntry failed under concurrency: %s", reason)
					return
				}
			}
		}(g)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			signer.WithVerifyKeys(map[string][]byte{
				"hmac-v1": []byte("previous-hmac-secret"),
			})
			signer.WithAllowUnkeyedLegacy(i%2 == 0)
		}
	}()
	wg.Wait()
}
