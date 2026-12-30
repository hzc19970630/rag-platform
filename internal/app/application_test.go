package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/dlp"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type pingStubLimiter struct {
	ratelimit.Limiter
	pingErr error
}

func (p pingStubLimiter) Ping(context.Context) error {
	return p.pingErr
}

func TestApplicationReadinessAndRedisReady(t *testing.T) {
	if got := (*Application)(nil).RedisReady(context.Background()); got != "" {
		t.Fatalf("nil Application RedisReady = %q, want empty", got)
	}

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}

	application := &Application{
		DB:      db,
		Limiter: pingStubLimiter{Limiter: ratelimit.New(10)},
	}
	dbStatus, objStatus := application.Readiness(context.Background())
	if dbStatus != "ok" || objStatus != "unreachable" {
		t.Fatalf("Readiness(sqlite, nil objects) = (%q, %q), want (\"ok\", \"unreachable\")", dbStatus, objStatus)
	}
	if got := application.RedisReady(context.Background()); got != "ok" {
		t.Fatalf("RedisReady(healthy) = %q, want ok", got)
	}

	application.Limiter = pingStubLimiter{Limiter: ratelimit.New(10), pingErr: errors.New("connection refused")}
	if got := application.RedisReady(context.Background()); got != "unreachable" {
		t.Fatalf("RedisReady(down) = %q, want unreachable", got)
	}

	_ = time.Second
	cfg := config.Config{
		RedisAddr:             "redis:6379",
		RedisPassword:         "pass",
		RedisSentinelAddrs:    []string{"s1:26379", "s2:26379"},
		RedisSentinelMaster:   "rag-primary",
		RedisSentinelPassword: "spass",
	}
	qOpts := QueueRedisOptions(cfg)
	if qOpts.SentinelMaster != "rag-primary" || len(qOpts.SentinelAddrs) != 2 || qOpts.SentinelPassword != "spass" {
		t.Fatalf("unexpected queueRedisOptions: %+v", qOpts)
	}
	aOpts := authzRedisOptions(cfg)
	if aOpts.SentinelMaster != "rag-primary" || len(aOpts.SentinelAddrs) != 2 || aOpts.SentinelPassword != "spass" {
		t.Fatalf("unexpected authzRedisOptions: %+v", aOpts)
	}
	rOpts := rateLimitRedisOptions(cfg)
	if rOpts.SentinelMaster != "rag-primary" || len(rOpts.SentinelAddrs) != 2 || rOpts.SentinelPassword != "spass" {
		t.Fatalf("unexpected rateLimitRedisOptions: %+v", rOpts)
	}
}

func TestCloserStackClosesInLIFOOrder(t *testing.T) {
	var closed []string
	stack := &closerStack{}
	stack.add(func() error { closed = append(closed, "first"); return nil })
	stack.add(func() error { closed = append(closed, "second"); return errors.New("boom") })
	stack.add(func() error { closed = append(closed, "third"); return nil })

	err := stack.closeAll()
	if err == nil || err.Error() != "boom" {
		t.Fatalf("closeAll() error = %v, want boom", err)
	}
	if len(closed) != 3 || closed[0] != "third" || closed[1] != "second" || closed[2] != "first" {
		t.Fatalf("close order = %v, want [third second first]", closed)
	}
	if err := stack.closeAll(); err != nil {
		t.Fatalf("second closeAll() error = %v, want nil", err)
	}
}

func TestIdentityOptionsMapsOIDCRoleSettings(t *testing.T) {
	authCfg := config.AuthConfig{
		OIDC: config.OIDCConfig{
			Enabled:       true,
			Issuer:        "https://idp.example.com/realms/rag",
			ClientID:      "rag-platform",
			GroupClaims:   []string{"groups", "realm_access.roles"},
			DefaultRole:   "viewer",
			GroupRoleMap:  "rag-admins=admin;rag-viewers=viewer",
			AutoProvision: true,
			DefaultTenant: "tenant-a",
		},
		SCIM: config.SCIMConfig{
			Enabled:      true,
			GroupRoleMap: "Eng-Admins=admin;Staff=member",
			DefaultRole:  "viewer",
		},
	}
	opts := identityOptions(authCfg)
	if len(opts.OIDC.GroupClaims) != 2 || opts.OIDC.GroupClaims[1] != "realm_access.roles" {
		t.Fatalf("OIDC.GroupClaims = %#v", opts.OIDC.GroupClaims)
	}
	if opts.OIDC.DefaultRole != "viewer" || opts.OIDC.GroupRoleMap != "rag-admins=admin;rag-viewers=viewer" {
		t.Fatalf("OIDC role options = %+v", opts.OIDC)
	}
	if !opts.SCIM.Enabled || opts.SCIM.GroupRoleMap != "Eng-Admins=admin;Staff=member" || opts.SCIM.DefaultRole != "viewer" {
		t.Fatalf("SCIM options = %+v", opts.SCIM)
	}
}

func TestDLPRuntimeAdapterOutputDLPActive(t *testing.T) {
	if active, err := (dlpRuntimeAdapter{}).OutputDLPActive(context.Background(), "tenant-1", "kb-1"); err != nil || active {
		t.Fatalf("nil service OutputDLPActive = (%v, %v), want (false, nil)", active, err)
	}

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.DLPPolicy{}); err != nil {
		t.Fatalf("migrate dlp_policies: %v", err)
	}
	adapter := dlpRuntimeAdapter{service: dlp.NewService(db, nil)}

	// No policies configured: delta streaming is safe.
	if active, err := adapter.OutputDLPActive(context.Background(), "tenant-1", "kb-1"); err != nil || active {
		t.Fatalf("no policy OutputDLPActive = (%v, %v), want (false, nil)", active, err)
	}

	// Enabled KB-specific override: fail closed and suppress raw delta streaming.
	if err := db.Create(&models.DLPPolicy{
		ID: "dlp-kb", TenantID: "tenant-1", KnowledgeBaseID: "kb-1",
		Enabled: true, Mode: dlp.ModeMask, ApplyOnOutput: true,
	}).Error; err != nil {
		t.Fatalf("seed kb dlp policy: %v", err)
	}
	if active, err := adapter.OutputDLPActive(context.Background(), "tenant-1", "kb-1"); err != nil || !active {
		t.Fatalf("enabled kb policy OutputDLPActive = (%v, %v), want (true, nil)", active, err)
	}
}
