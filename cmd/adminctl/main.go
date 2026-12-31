package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

const usage = `usage: adminctl <command> [flags]

Break-glass CLI for bootstrapping and recovering local administrators (B25)
when a deployment has no enterprise IdP (OIDC/LDAP). Local password login
stays disabled in the API unless LOCAL_ADMIN_LOGIN_ENABLED=true is set.

commands:
  bootstrap       create a tenant (if absent) and an auth_source=local owner
                  with must_change_password=true
  reset-password  rotate an existing auth_source=local administrator password,
                  revoke active sessions, and require password change on login
  reset-mfa       clear TOTP MFA credentials for a local administrator and
                  revoke active sessions
  status          list existing auth_source=local administrators (non-secret)

security note:
  Cleartext --password flags are intentionally omitted so secrets never enter
  process lists or shell history. Pass --password-stdin or --generate-password.`

func main() {
	if len(os.Args) < 2 || os.Args[1] == "-h" || os.Args[1] == "--help" {
		fmt.Fprintln(os.Stderr, usage)
		if len(os.Args) < 2 {
			os.Exit(2)
		}
		return
	}
	cfg := config.Load()
	if err := cfg.Validate("adminctl"); err != nil {
		fmt.Fprintf(os.Stderr, "adminctl: configuration invalid: %v\n", err)
		os.Exit(1)
	}
	if err := tenantdb.ConfigureRLSMode(cfg.TenantRLSMode); err != nil {
		fmt.Fprintf(os.Stderr, "adminctl: rls mode configuration failed: %v\n", err)
		os.Exit(1)
	}
	if err := configureAuditCrypto(cfg.Compliance); err != nil {
		fmt.Fprintf(os.Stderr, "adminctl: audit crypto initialization failed: %v\n", err)
		os.Exit(1)
	}
	db, err := persistence.Open(cfg.AdminDBURL(), persistence.PoolOptions{
		MaxOpenConns:    cfg.DatabaseMaxOpenConns,
		MaxIdleConns:    cfg.DatabaseMaxIdleConns,
		ConnMaxLifetime: time.Duration(cfg.DatabaseConnMaxLifetimeSeconds) * time.Second,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "adminctl: database open failed: %v\n", err)
		os.Exit(1)
	}
	// Route unexpected GORM errors to stderr and silence expected record-not-found
	// probes so --json output on stdout is never polluted.
	db.Logger = gormlogger.New(log.New(os.Stderr, "", log.LstdFlags), gormlogger.Config{
		LogLevel:                  gormlogger.Error,
		IgnoreRecordNotFoundError: true,
	})
	defer closeDB(db)

	if err := run(context.Background(), db, cfg.Auth.LocalAdmin.PasswordMinLength, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "adminctl: %v\n", err)
		os.Exit(1)
	}
}

func configureAuditCrypto(cfg config.ComplianceConfig) error {
	cryptoProfile, err := cryptoagile.NormalizeProfile(cfg.CryptoProfile)
	if err != nil {
		return err
	}
	if cryptoProfile.IsSM() {
		if err := cryptoagile.SelfTest(); err != nil {
			return fmt.Errorf("gm cryptographic self-test: %w", err)
		}
	}
	cryptoagile.SetDefaultProfile(cryptoProfile)
	sm2Signer, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{
		KeyID:      cfg.CryptoSM2KeyID,
		PrivateKey: cfg.CryptoSM2PrivateKey,
		PublicKey:  cfg.CryptoSM2PublicKey,
		VerifyKeys: cfg.CryptoSM2VerifyKeys,
	})
	if err != nil {
		return fmt.Errorf("initialize sm2 signer: %w", err)
	}
	verifyKeys, err := config.ParseAuditHMACVerifyKeys(cfg.AuditHMACVerifyKeys)
	if err != nil {
		return fmt.Errorf("parse audit hmac verify keys: %w", err)
	}
	persistence.ConfigureAuditChainSignerWithOptions(persistence.AuditChainSignerOptions{
		Profile:            cryptoProfile,
		HMACKey:            cfg.AuditHMACKey,
		HMACKID:            cfg.AuditHMACKID,
		HMACVerifyKeys:     verifyKeys,
		SM2Signer:          sm2Signer,
		AllowUnkeyedLegacy: cfg.AuditChainAllowUnkeyedLegacy,
	})
	return nil
}

func closeDB(db *gorm.DB) {
	if db == nil {
		return
	}
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
}

func run(ctx context.Context, db *gorm.DB, minPasswordLen int, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return fmt.Errorf("command is required")
	}
	switch args[0] {
	case "bootstrap":
		return runBootstrap(ctx, db, minPasswordLen, args[1:], stdin, stdout, stderr)
	case "reset-password":
		return runResetPassword(ctx, db, minPasswordLen, args[1:], stdin, stdout, stderr)
	case "reset-mfa":
		return runResetMFA(ctx, db, args[1:], stdout, stderr)
	case "status":
		return runStatus(ctx, db, args[1:], stdout, stderr)
	default:
		fmt.Fprintln(stderr, usage)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func runBootstrap(ctx context.Context, db *gorm.DB, minPasswordLen int, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	flags.SetOutput(stderr)
	tenantID := flags.String("tenant-id", "", "target tenant id (required)")
	tenantName := flags.String("tenant-name", "", "tenant display name (required if creating a new tenant)")
	email := flags.String("email", "", "local administrator email (required)")
	displayName := flags.String("display-name", "Local Administrator", "local administrator display name")
	userID := flags.String("user-id", "", "optional explicit user id")
	passwordStdin := flags.Bool("password-stdin", false, "read initial password from stdin")
	generatePassword := flags.Bool("generate-password", false, "generate a random strong one-time password")
	asJSON := flags.Bool("json", false, "emit JSON output")
	if err := flags.Parse(args); err != nil {
		return err
	}
	password, generated, err := resolveCLIPassword(*passwordStdin, *generatePassword, minPasswordLen, stdin)
	if err != nil {
		return err
	}
	res, err := identity.BootstrapLocalAdmin(ctx, db, identity.BootstrapLocalAdminInput{
		TenantID:          *tenantID,
		TenantName:        *tenantName,
		UserID:            *userID,
		Email:             *email,
		DisplayName:       *displayName,
		Password:          password,
		PasswordMinLength: minPasswordLen,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		payload := struct {
			identity.BootstrapLocalAdminResult
			InitialPassword string `json:"initialPassword,omitempty"`
		}{BootstrapLocalAdminResult: res}
		if generated {
			payload.InitialPassword = password
		}
		raw, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, string(raw))
		return nil
	}
	fmt.Fprintf(stdout, "Bootstrapped local administrator:\n")
	fmt.Fprintf(stdout, "  tenant_id:            %s (created=%t)\n", res.TenantID, res.TenantCreated)
	fmt.Fprintf(stdout, "  tenant_name:          %s\n", res.TenantName)
	fmt.Fprintf(stdout, "  user_id:              %s\n", res.UserID)
	fmt.Fprintf(stdout, "  email:                %s\n", res.Email)
	fmt.Fprintf(stdout, "  role:                 %s\n", res.Role)
	fmt.Fprintf(stdout, "  auth_source:          %s\n", res.AuthSource)
	fmt.Fprintf(stdout, "  must_change_password: %t\n", res.MustChangePassword)
	if generated {
		fmt.Fprintf(stdout, "  initial_password:     %s\n", password)
		fmt.Fprintf(stdout, "Store this one-time password securely; it will not be shown again and must be rotated on first login.\n")
	}
	return nil
}

func runResetPassword(ctx context.Context, db *gorm.DB, minPasswordLen int, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("reset-password", flag.ContinueOnError)
	flags.SetOutput(stderr)
	email := flags.String("email", "", "local administrator email (required)")
	passwordStdin := flags.Bool("password-stdin", false, "read new password from stdin")
	generatePassword := flags.Bool("generate-password", false, "generate a random strong one-time password")
	asJSON := flags.Bool("json", false, "emit JSON output")
	if err := flags.Parse(args); err != nil {
		return err
	}
	password, generated, err := resolveCLIPassword(*passwordStdin, *generatePassword, minPasswordLen, stdin)
	if err != nil {
		return err
	}
	info, err := identity.ResetLocalAdminPassword(ctx, db, *email, password, minPasswordLen)
	if err != nil {
		return err
	}
	if *asJSON {
		payload := struct {
			identity.LocalAdminInfo
			InitialPassword string `json:"initialPassword,omitempty"`
		}{LocalAdminInfo: info}
		if generated {
			payload.InitialPassword = password
		}
		raw, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, string(raw))
		return nil
	}
	fmt.Fprintf(stdout, "Reset password for local administrator %s (%s); all active sessions revoked, must_change_password=true.\n", info.Email, info.UserID)
	if generated {
		fmt.Fprintf(stdout, "  temporary_password: %s\n", password)
	}
	return nil
}

func runResetMFA(ctx context.Context, db *gorm.DB, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("reset-mfa", flag.ContinueOnError)
	flags.SetOutput(stderr)
	email := flags.String("email", "", "local administrator email (required)")
	tenantID := flags.String("tenant-id", "", "optional tenant id membership guard")
	asJSON := flags.Bool("json", false, "emit JSON output")
	if err := flags.Parse(args); err != nil {
		return err
	}
	info, err := identity.ResetLocalAdminMFA(ctx, db, *email, *tenantID)
	if err != nil {
		return err
	}
	if *asJSON {
		raw, err := json.MarshalIndent(info, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, string(raw))
		return nil
	}
	fmt.Fprintf(stdout, "Reset MFA for local administrator %s (%s); all active sessions revoked, mfa_enabled=false.\n", info.Email, info.UserID)
	return nil
}

func runStatus(ctx context.Context, db *gorm.DB, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("status", flag.ContinueOnError)
	flags.SetOutput(stderr)
	asJSON := flags.Bool("json", false, "emit JSON output")
	if err := flags.Parse(args); err != nil {
		return err
	}
	admins, err := identity.ListLocalAdmins(ctx, db)
	if err != nil {
		return err
	}
	if *asJSON {
		raw, err := json.MarshalIndent(admins, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, string(raw))
		return nil
	}
	if len(admins) == 0 {
		fmt.Fprintln(stdout, "No auth_source=local administrators configured.")
		return nil
	}
	for _, admin := range admins {
		roles := make([]string, 0, len(admin.Memberships))
		for _, m := range admin.Memberships {
			roles = append(roles, m.TenantID+":"+m.Role)
		}
		fmt.Fprintf(stdout, "%s\t%s\tmust_change_password=%t\tmfa_enabled=%t\ttenants=%s\n",
			admin.UserID, admin.Email, admin.MustChangePassword, admin.MFAEnabled, strings.Join(roles, ","))
	}
	return nil
}

func resolveCLIPassword(fromStdin, generate bool, minPasswordLen int, stdin io.Reader) (string, bool, error) {
	if fromStdin == generate {
		return "", false, fmt.Errorf("specify exactly one of --password-stdin or --generate-password")
	}
	if generate {
		targetLen := 20
		if minPasswordLen > targetLen {
			targetLen = minPasswordLen
		}
		pwd, err := identity.GenerateLocalPassword(targetLen)
		if err != nil {
			return "", false, err
		}
		return pwd, true, nil
	}
	reader := bufio.NewReader(stdin)
	line, err := reader.ReadString('\n')
	if err != nil && err != io.EOF {
		return "", false, fmt.Errorf("read password from stdin: %w", err)
	}
	password := strings.TrimRight(line, "\r\n")
	if password == "" {
		return "", false, fmt.Errorf("password read from stdin is empty")
	}
	return password, false, nil
}
