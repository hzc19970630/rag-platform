package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openAdminctlTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{},
		&models.User{},
		&models.Membership{},
		&models.AuthSession{},
		&models.AuditLog{},
		&models.AuthorizationRevision{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return db
}

func TestAdminctlBootstrapResetAndStatus(t *testing.T) {
	ctx := context.Background()
	db := openAdminctlTestDB(t)

	// Missing password mode flag fails cleanly.
	var out, errOut bytes.Buffer
	if err := run(ctx, db, 12, []string{"bootstrap", "--tenant-id", "t1", "--tenant-name", "Org", "--email", "admin@org.test"}, strings.NewReader(""), &out, &errOut); err == nil {
		t.Fatal("expected error when neither --password-stdin nor --generate-password is given")
	}

	// Bootstrap via --password-stdin with --json.
	out.Reset()
	errOut.Reset()
	if err := run(ctx, db, 12, []string{
		"bootstrap", "--tenant-id", "t1", "--tenant-name", "Bank Org",
		"--email", "admin@bank.test", "--password-stdin", "--json",
	}, strings.NewReader("StrongInit#2026!\n"), &out, &errOut); err != nil {
		t.Fatalf("bootstrap failed: %v (%s)", err, errOut.String())
	}
	var bootResp struct {
		identity.BootstrapLocalAdminResult
		InitialPassword string `json:"initialPassword"`
	}
	if err := json.Unmarshal(out.Bytes(), &bootResp); err != nil {
		t.Fatalf("decode bootstrap json: %v (%s)", err, out.String())
	}
	if bootResp.TenantID != "t1" || bootResp.Email != "admin@bank.test" || !bootResp.MustChangePassword || bootResp.InitialPassword != "" {
		t.Fatalf("unexpected bootstrap output: %+v", bootResp)
	}

	// Status reports the local admin without exposing password hashes.
	out.Reset()
	if err := run(ctx, db, 12, []string{"status"}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if !strings.Contains(out.String(), "admin@bank.test") || strings.Contains(out.String(), "$argon2id$") {
		t.Fatalf("unexpected status output: %q", out.String())
	}

	// Reset password with --generate-password --json prints one-time strong password.
	out.Reset()
	if err := run(ctx, db, 12, []string{
		"reset-password", "--email", "admin@bank.test", "--generate-password", "--json",
	}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("reset-password failed: %v", err)
	}
	var resetResp struct {
		identity.LocalAdminInfo
		InitialPassword string `json:"initialPassword"`
	}
	if err := json.Unmarshal(out.Bytes(), &resetResp); err != nil {
		t.Fatalf("decode reset json: %v", err)
	}
	if len(resetResp.InitialPassword) < 12 || !resetResp.MustChangePassword {
		t.Fatalf("unexpected reset response: %+v", resetResp)
	}

	// Status --json returns structured array without password hashes.
	out.Reset()
	if err := run(ctx, db, 12, []string{"status", "--json"}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("status --json failed: %v", err)
	}
	var listed []identity.LocalAdminInfo
	if err := json.Unmarshal(out.Bytes(), &listed); err != nil || len(listed) != 1 || listed[0].Email != "admin@bank.test" {
		t.Fatalf("unexpected status json: %v (%s)", err, out.String())
	}

	// Human-readable bootstrap --generate-password and reset-password paths.
	out.Reset()
	if err := run(ctx, db, 12, []string{
		"bootstrap", "--tenant-id", "t2", "--tenant-name", "Clinic Org",
		"--email", "owner@clinic.test", "--generate-password",
	}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("bootstrap human failed: %v", err)
	}
	if !strings.Contains(out.String(), "initial_password:") {
		t.Fatalf("expected initial_password in human output: %q", out.String())
	}
	out.Reset()
	if err := run(ctx, db, 12, []string{
		"reset-password", "--email", "owner@clinic.test", "--generate-password",
	}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("reset human failed: %v", err)
	}
	if !strings.Contains(out.String(), "temporary_password:") {
		t.Fatalf("expected temporary_password in human output: %q", out.String())
	}

	// Error & edge paths: empty args, unknown command, conflicting flags, empty stdin, empty status.
	for _, tc := range []struct {
		args  []string
		stdin string
	}{
		{args: nil},
		{args: []string{"unknown"}},
		{args: []string{"bootstrap", "--tenant-id", "t1", "--email", "a@b.test", "--password-stdin", "--generate-password"}},
		{args: []string{"bootstrap", "--tenant-id", "t1", "--email", "a@b.test", "--password-stdin"}, stdin: "\n"},
		{args: []string{"reset-password", "--email", "missing@bank.test", "--generate-password"}},
	} {
		out.Reset()
		errOut.Reset()
		if err := run(ctx, db, 12, tc.args, strings.NewReader(tc.stdin), &out, &errOut); err == nil {
			t.Fatalf("expected error for args %v", tc.args)
		}
	}

	// High configured minPasswordLen (>20) is honoured by --generate-password.
	out.Reset()
	if err := run(ctx, db, 28, []string{
		"reset-password", "--email", "owner@clinic.test", "--generate-password", "--json",
	}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("reset with minPasswordLen=28 failed: %v", err)
	}
	var longResetResp struct {
		InitialPassword string `json:"initialPassword"`
	}
	if err := json.Unmarshal(out.Bytes(), &longResetResp); err != nil || len(longResetResp.InitialPassword) < 28 {
		t.Fatalf("expected generated password >= 28 chars, err=%v got len=%d", err, len(longResetResp.InitialPassword))
	}

	emptyDB := openAdminctlTestDB(t)
	defer closeDB(emptyDB)
	out.Reset()
	if err := run(ctx, emptyDB, 12, []string{"status"}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("empty status failed: %v", err)
	}
	if !strings.Contains(out.String(), "No auth_source=local administrators") {
		t.Fatalf("unexpected empty status output: %q", out.String())
	}
}
