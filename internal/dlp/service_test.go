package dlp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestDLPServiceCRUDStagesAndAudit(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.KnowledgeBase{}, &models.DLPPolicy{}, &models.AuditLog{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	db.Create(&models.Tenant{ID: "t-1", Name: "Fin", CreatedAt: now})
	db.Create(&models.User{ID: "u-admin", Email: "a@fin.test", DisplayName: "Admin", CreatedAt: now})
	db.Create(&models.User{ID: "u-viewer", Email: "v@fin.test", DisplayName: "Viewer", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-1", UserID: "u-admin", Role: "admin", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-1", UserID: "u-viewer", Role: "viewer", CreatedAt: now})
	db.Create(&models.KnowledgeBase{ID: "kb-1", TenantID: "t-1", OwnerID: "u-admin", Name: "KB1", CreatedAt: now, UpdatedAt: now})

	svc := NewService(db, nil)
	ctx := context.Background()
	admin := authz.Principal{TenantID: "t-1", SubjectID: "u-admin"}
	viewer := authz.Principal{TenantID: "t-1", SubjectID: "u-viewer"}

	if _, err := svc.ListPolicies(ctx, viewer); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("expected viewer forbidden, got %v", err)
	}
	// API keys owned by tenant admins must be rejected on DLP admin APIs.
	adminAPIKey := authz.Principal{TenantID: "t-1", SubjectID: "u-admin", CredentialType: "api_key", Capabilities: []string{"knowledge_base:read", "knowledge_base:write"}}
	if _, err := svc.ListPolicies(ctx, adminAPIKey); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("expected api_key ListPolicies forbidden, got %v", err)
	}
	if _, err := svc.UpsertPolicy(ctx, adminAPIKey, UpsertInput{Enabled: true, Mode: ModeMask}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("expected api_key UpsertPolicy forbidden, got %v", err)
	}
	if err := svc.DeletePolicy(ctx, adminAPIKey, "any"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("expected api_key DeletePolicy forbidden, got %v", err)
	}
	if _, err := svc.DryRun(ctx, adminAPIKey, "", "13812345678", nil); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("expected api_key DryRun forbidden, got %v", err)
	}

	// Upsert tenant default mask policy.
	saved, err := svc.UpsertPolicy(ctx, admin, UpsertInput{
		Enabled: true, Mode: ModeMask, ApplyOnIngest: true, ApplyOnQuery: true, ApplyOnOutput: true,
		CustomRules: []CustomRuleConfig{{Name: "cust", Pattern: `CUST-\d{4}`, Action: ActionRedact, Enabled: true}},
	})
	if err != nil || !saved.Enabled || saved.ID == "" {
		t.Fatalf("UpsertPolicy default: %+v %v", saved, err)
	}
	// Update existing tenant default.
	saved2, err := svc.UpsertPolicy(ctx, admin, UpsertInput{
		Enabled: true, Mode: ModeMask, ApplyOnIngest: true, ApplyOnQuery: true, ApplyOnOutput: true,
	})
	if err != nil || saved2.ID != saved.ID {
		t.Fatalf("Update existing default: %+v %v", saved2, err)
	}

	// Upsert KB override in block mode.
	kbPol, err := svc.UpsertPolicy(ctx, admin, UpsertInput{
		KnowledgeBaseID: "kb-1", Enabled: true, Mode: ModeBlock,
		ApplyOnIngest: true, ApplyOnQuery: true, ApplyOnOutput: false,
	})
	if err != nil || kbPol.KnowledgeBaseID != "kb-1" {
		t.Fatalf("UpsertPolicy KB: %+v %v", kbPol, err)
	}

	list, err := svc.ListPolicies(ctx, admin)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListPolicies: len=%d err=%v", len(list), err)
	}

	enabled, mode, overrides, err := svc.SummaryForTenant(ctx, "t-1")
	if err != nil || !enabled || mode != ModeMask || overrides != 1 {
		t.Fatalf("SummaryForTenant: %v %s %d %v", enabled, mode, overrides, err)
	}

	// DryRun against persisted policy & candidate policy.
	dry, err := svc.DryRun(ctx, admin, "", "手机13812345678", nil)
	if err != nil || !dry.Modified || !strings.Contains(dry.Text, "138****5678") {
		t.Fatalf("DryRun persisted: %+v %v", dry, err)
	}
	cand := PolicySpec{Enabled: true, Mode: ModeAuditOnly, BuiltinRules: DefaultBuiltinRules()}
	dryAudit, err := svc.DryRun(ctx, admin, "", "手机13812345678", &cand)
	if err != nil || dryAudit.Modified || dryAudit.Total != 1 {
		t.Fatalf("DryRun audit_only: %+v %v", dryAudit, err)
	}
	// DryRun enforces MaxDryRunSampleBytes cap.
	if _, err := svc.DryRun(ctx, admin, "", strings.Repeat("a", MaxDryRunSampleBytes), &cand); err != nil {
		t.Fatalf("DryRun at exact MaxDryRunSampleBytes limit failed: %v", err)
	}
	if _, err := svc.DryRun(ctx, admin, "", strings.Repeat("a", MaxDryRunSampleBytes+1), &cand); err == nil {
		t.Fatal("expected DryRun exceeding MaxDryRunSampleBytes to fail")
	} else if _, isValidation := apperror.AsValidation(err); !isValidation {
		t.Fatalf("expected validation error for oversized DryRun sample, got %T: %v", err, err)
	}

	// ApplyStage on default (mask) and KB override (block on ingest, disabled on output).
	resMask, err := svc.ApplyStage(ctx, "t-1", "", StageIngest, "邮箱bob@bank.test")
	if err != nil || !resMask.Modified || !strings.Contains(resMask.Text, "bo***@bank.test") {
		t.Fatalf("ApplyStage mask: %+v %v", resMask, err)
	}
	svc.RecordEvent(ctx, "t-1", "u-admin", StageIngest, "document", "doc-1", false, resMask.Findings)

	resBlock, err := svc.ApplyStage(ctx, "t-1", "kb-1", StageQuery, "手机13812345678")
	if !errors.Is(err, apperror.ErrDLPBlocked) || !resBlock.Blocked {
		t.Fatalf("expected ErrDLPBlocked on kb-1 query, got %+v %v", resBlock, err)
	}
	svc.RecordEvent(ctx, "t-1", "u-admin", StageQuery, "knowledge_base", "kb-1", true, resBlock.Findings)

	resOut, err := svc.ApplyStage(ctx, "t-1", "kb-1", StageOutput, "手机13812345678")
	if err != nil || resOut.Modified {
		t.Fatalf("expected output stage skipped on kb-1, got %+v %v", resOut, err)
	}

	// Verify audit rows never contain raw PII.
	var audits []models.AuditLog
	db.Find(&audits)
	for _, a := range audits {
		if strings.Contains(a.Reason, "13812345678") || strings.Contains(a.Reason, "bob@bank.test") {
			t.Fatalf("raw PII leaked into audit reason: %s", a.Reason)
		}
	}

	// Delete KB override and confirm fallback to tenant default.
	if err := svc.DeletePolicy(ctx, admin, kbPol.ID); err != nil {
		t.Fatalf("DeletePolicy: %v", err)
	}
	if err := svc.DeletePolicy(ctx, admin, "missing"); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// Batch ingest resolves policy once and aggregates findings across many blocks.
	batchRes, err := svc.ApplyStageBatch(ctx, "t-1", "kb-1", StageIngest, []string{
		"块1手机13812345678",
		"块2普通文本无敏感信息",
		"块3手机13987654321 邮箱alice@fin.test",
	})
	if err != nil || !batchRes.Modified || batchRes.Total != 3 {
		t.Fatalf("unexpected batch result: %+v err=%v", batchRes, err)
	}
	if batchRes.Texts[0] != "块1手机138****5678" || batchRes.Texts[1] != "块2普通文本无敏感信息" || !strings.Contains(batchRes.Texts[2], "139****4321") {
		t.Fatalf("unexpected masked batch texts: %+v", batchRes.Texts)
	}
}

func TestServiceOutputDLPActiveInvalidatesImmediatelyOnUpsert(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.KnowledgeBase{}, &models.DLPPolicy{}, &models.AuditLog{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	db.Create(&models.Tenant{ID: "t-1", Name: "Fin", CreatedAt: now})
	db.Create(&models.User{ID: "u-admin", Email: "a@fin.test", DisplayName: "Admin", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-1", UserID: "u-admin", Role: "admin", CreatedAt: now})
	db.Create(&models.KnowledgeBase{ID: "kb-1", TenantID: "t-1", OwnerID: "u-admin", Name: "KB1", CreatedAt: now, UpdatedAt: now})
	db.Create(&models.KnowledgeBase{ID: "kb-2", TenantID: "t-1", OwnerID: "u-admin", Name: "KB2", CreatedAt: now, UpdatedAt: now})

	svc := NewService(db, nil)
	ctx := context.Background()
	admin := authz.Principal{TenantID: "t-1", SubjectID: "u-admin"}

	// Prime cache with disabled/absent policy.
	active, err := svc.OutputDLPActive(ctx, "t-1", "kb-1")
	if err != nil || active {
		t.Fatalf("expected inactive initially, got active=%v err=%v", active, err)
	}

	// Enable output DLP on tenant default — must invalidate immediately (no 30s staleness).
	if _, err := svc.UpsertPolicy(ctx, admin, UpsertInput{
		Enabled:       true,
		Mode:          ModeMask,
		ApplyOnOutput: true,
	}); err != nil {
		t.Fatalf("UpsertPolicy enable: %v", err)
	}
	active, err = svc.OutputDLPActive(ctx, "t-1", "kb-1")
	if err != nil || !active {
		t.Fatalf("expected OutputDLPActive=true immediately after enable, got active=%v err=%v", active, err)
	}

	// Override KB to disable output screening — must reflect immediately for kb-1 while staying true for kb-2.
	if _, err := svc.UpsertPolicy(ctx, admin, UpsertInput{
		KnowledgeBaseID: "kb-1",
		Enabled:         true,
		Mode:            ModeBlock,
		ApplyOnIngest:   true,
		ApplyOnOutput:   false,
	}); err != nil {
		t.Fatalf("UpsertPolicy kb override: %v", err)
	}
	if active, err := svc.OutputDLPActive(ctx, "t-1", "kb-1"); err != nil || active {
		t.Fatalf("expected OutputDLPActive=false for kb-1 override, got active=%v err=%v", active, err)
	}
	if active, err := svc.OutputDLPActive(ctx, "t-1", "kb-2"); err != nil || !active {
		t.Fatalf("expected OutputDLPActive=true for kb-2 default, got active=%v err=%v", active, err)
	}
}

type fakePubSubSub struct {
	mu   sync.Mutex
	conn net.Conn
}

func (s *fakePubSubSub) write(payload string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.conn.Write([]byte(payload))
}

func startFakeRedisPubSub(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake redis: %v", err)
	}
	var mu sync.Mutex
	subs := map[string]map[*fakePubSubSub]struct{}{}
	var conns []net.Conn
	var wg sync.WaitGroup

	stop := func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	}
	t.Cleanup(stop)

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			sub := &fakePubSubSub{conn: conn}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()

			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					mu.Lock()
					for _, set := range subs {
						delete(set, sub)
					}
					mu.Unlock()
					_ = conn.Close()
				}()
				r := bufio.NewReader(conn)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if !strings.HasPrefix(line, "*") {
						continue
					}
					argc, err := strconv.Atoi(strings.TrimSpace(line[1:]))
					if err != nil {
						return
					}
					args := make([]string, 0, argc)
					for i := 0; i < argc; i++ {
						hdr, err := r.ReadString('\n')
						if err != nil {
							return
						}
						size, err := strconv.Atoi(strings.TrimSpace(hdr[1:]))
						if err != nil {
							return
						}
						buf := make([]byte, size+2)
						if _, err := io.ReadFull(r, buf); err != nil {
							return
						}
						args = append(args, string(buf[:size]))
					}
					if len(args) == 0 {
						continue
					}
					switch strings.ToUpper(args[0]) {
					case "HELLO":
						sub.write("-ERR unknown command 'HELLO'\r\n")
					case "PING":
						sub.write("+PONG\r\n")
					case "SUBSCRIBE":
						for idx, ch := range args[1:] {
							mu.Lock()
							if subs[ch] == nil {
								subs[ch] = map[*fakePubSubSub]struct{}{}
							}
							subs[ch][sub] = struct{}{}
							mu.Unlock()
							sub.write(fmt.Sprintf("*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, idx+1))
						}
					case "PUBLISH":
						if len(args) < 3 {
							sub.write(":0\r\n")
							continue
						}
						ch, payload := args[1], args[2]
						mu.Lock()
						targets := make([]*fakePubSubSub, 0, len(subs[ch]))
						for target := range subs[ch] {
							targets = append(targets, target)
						}
						mu.Unlock()
						frame := fmt.Sprintf("*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(ch), ch, len(payload), payload)
						for _, target := range targets {
							target.write(frame)
						}
						sub.write(fmt.Sprintf(":%d\r\n", len(targets)))
					default:
						sub.write("+OK\r\n")
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), stop
}

type blockingInvalidationBus struct {
	calls atomic.Int32
}

func (b *blockingInvalidationBus) Publish(ctx context.Context, _ string) error {
	b.calls.Add(1)
	<-ctx.Done()
	return ctx.Err()
}

func TestDLPCrossReplicaPubSubInvalidationAndOutageIsolation(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s_%d?mode=memory&cache=shared", t.Name(), time.Now().UnixNano())), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.KnowledgeBase{}, &models.DLPPolicy{}, &models.AuditLog{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	db.Create(&models.Tenant{ID: "t-1", Name: "Fin", CreatedAt: now})
	db.Create(&models.User{ID: "u-admin", Email: "a@fin.test", DisplayName: "Admin", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-1", UserID: "u-admin", Role: "admin", CreatedAt: now})
	db.Create(&models.KnowledgeBase{ID: "kb-1", TenantID: "t-1", OwnerID: "u-admin", Name: "KB1", CreatedAt: now, UpdatedAt: now})

	addr, stopBroker := startFakeRedisPubSub(t)
	defer stopBroker()

	// Exercise NewRedisInvalidatorWithOptions: empty returns (nil, nil), unreachable errors, live connects.
	if inv, err := NewRedisInvalidatorWithOptions(context.Background(), RedisInvalidationOptions{}, ""); err != nil || inv != nil {
		t.Fatalf("empty options = (%v, %v), want (nil, nil)", inv, err)
	}
	if _, err := NewRedisInvalidatorWithOptions(context.Background(), RedisInvalidationOptions{
		SentinelAddrs:  []string{"127.0.0.1:1"},
		SentinelMaster: "rag-primary",
	}, ""); err == nil {
		t.Fatal("expected unreachable sentinel to error")
	}
	pubInv, err := NewRedisInvalidatorWithOptions(context.Background(), RedisInvalidationOptions{Addr: addr}, "")
	if err != nil || pubInv == nil || pubInv.Channel() != InvalidationChannel {
		t.Fatalf("NewRedisInvalidatorWithOptions live = (%v, %v)", pubInv, err)
	}
	defer pubInv.Close()

	subClient, err := NewRedisClient(context.Background(), RedisInvalidationOptions{Addr: addr})
	if err != nil || subClient == nil {
		t.Fatalf("NewRedisClient live = (%v, %v)", subClient, err)
	}
	defer subClient.Close()

	replicaA := NewService(db, nil)
	replicaB := NewService(db, nil)
	replicaA.SetInvalidationBus(pubInv)
	replicaB.SetInvalidationClient(subClient)

	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	if err := replicaB.StartInvalidationSubscriber(subCtx); err != nil {
		t.Fatalf("StartInvalidationSubscriber: %v", err)
	}

	ctx := context.Background()
	admin := authz.Principal{TenantID: "t-1", SubjectID: "u-admin"}

	// Prime replicaB's 30s cache with disabled policy.
	if active, err := replicaB.OutputDLPActive(ctx, "t-1", "kb-1"); err != nil || active {
		t.Fatalf("replicaB initial OutputDLPActive = (%v, %v), want (false, nil)", active, err)
	}

	// Upsert on replicaA -> publishes "t-1" on rag:dlp:invalidate -> replicaB evicts cache immediately!
	saved, err := replicaA.UpsertPolicy(ctx, admin, UpsertInput{
		Enabled:       true,
		Mode:          ModeMask,
		ApplyOnOutput: true,
	})
	if err != nil {
		t.Fatalf("replicaA UpsertPolicy: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		active, err := replicaB.OutputDLPActive(ctx, "t-1", "kb-1")
		if err != nil {
			t.Fatalf("replicaB OutputDLPActive: %v", err)
		}
		if active {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("replicaB did not invalidate DLP cache after replicaA UpsertPolicy")
		}
		time.Sleep(15 * time.Millisecond)
	}

	// DeletePolicy on replicaA also broadcasts invalidation to replicaB.
	if err := replicaA.DeletePolicy(ctx, admin, saved.ID); err != nil {
		t.Fatalf("replicaA DeletePolicy: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		active, err := replicaB.OutputDLPActive(ctx, "t-1", "kb-1")
		if err != nil {
			t.Fatalf("replicaB OutputDLPActive after delete: %v", err)
		}
		if !active {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("replicaB did not invalidate DLP cache after replicaA DeletePolicy")
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Concurrent reads + writes + invalidations under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = replicaB.OutputDLPActive(ctx, "t-1", "kb-1")
			}
		}()
	}
	for j := 0; j < 5; j++ {
		_, _ = replicaA.UpsertPolicy(ctx, admin, UpsertInput{Enabled: j%2 == 0, Mode: ModeMask, ApplyOnOutput: true})
	}
	wg.Wait()

	// Cancel subscriber context and confirm clean shutdown.
	cancelSub()
	replicaB.StopInvalidationSubscriber()

	// Blocking/unreachable bus must not fail or hang UpsertPolicy (bounded by 200ms publish timeout).
	bus := &blockingInvalidationBus{}
	replicaA.SetInvalidationBus(bus)
	started := time.Now()
	if _, err := replicaA.UpsertPolicy(ctx, admin, UpsertInput{Enabled: true, Mode: ModeMask, ApplyOnIngest: true}); err != nil {
		t.Fatalf("UpsertPolicy must succeed when invalidation bus times out: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("UpsertPolicy blocked too long on slow invalidation bus: %v", elapsed)
	}
	if bus.calls.Load() != 1 {
		t.Fatalf("expected 1 publish attempt on blocking bus, got %d", bus.calls.Load())
	}

	// Clearing client disables subscriber cleanly without error.
	replicaB.SetInvalidationClient(nil)
	if err := replicaB.StartInvalidationSubscriber(context.Background()); err != nil {
		t.Fatalf("StartInvalidationSubscriber(nil client) = %v, want nil", err)
	}
	// Unreachable client fails subscribe cleanly.
	replicaB.SetInvalidationClient(redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 50 * time.Millisecond, MaxRetries: 0}))
	failCtx, cancelFail := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancelFail()
	if err := replicaB.StartInvalidationSubscriber(failCtx); err == nil {
		t.Fatal("expected StartInvalidationSubscriber on unreachable client to fail")
	}
}

func TestUpsertPolicyPreservesCustomRulesWhenOmittedAndClearsWhenExplicitEmpty(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.KnowledgeBase{}, &models.DLPPolicy{}, &models.AuditLog{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	db.Create(&models.Tenant{ID: "t-1", Name: "Fin", CreatedAt: now})
	db.Create(&models.User{ID: "u-admin", Email: "a@fin.test", DisplayName: "Admin", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-1", UserID: "u-admin", Role: "admin", CreatedAt: now})

	svc := NewService(db, nil)
	ctx := context.Background()
	admin := authz.Principal{TenantID: "t-1", SubjectID: "u-admin"}

	custom := []CustomRuleConfig{
		{Name: "acct_code", Pattern: `ACCT-\d{6}`, Action: ActionRedact, Replacement: "[ACCT]", Enabled: true},
	}
	created, err := svc.UpsertPolicy(ctx, admin, UpsertInput{
		Enabled: true, Mode: ModeMask, ApplyOnIngest: true, ApplyOnQuery: true, ApplyOnOutput: true,
		CustomRules: custom,
	})
	if err != nil || len(created.CustomRules) != 1 || created.CustomRules[0].Name != "acct_code" {
		t.Fatalf("initial UpsertPolicy with custom rule: %+v err=%v", created, err)
	}

	// Updating mode with CustomRules == nil must preserve existing custom rules.
	updated, err := svc.UpsertPolicy(ctx, admin, UpsertInput{
		Enabled: true, Mode: ModeBlock, ApplyOnIngest: true, ApplyOnQuery: true, ApplyOnOutput: true,
		CustomRules: nil,
	})
	if err != nil {
		t.Fatalf("UpsertPolicy with nil CustomRules: %v", err)
	}
	if len(updated.CustomRules) != 1 || updated.CustomRules[0].Name != "acct_code" {
		t.Fatalf("nil CustomRules wiped existing custom rules: %+v", updated.CustomRules)
	}
	// Verify persisted policy still enforces the preserved custom rule.
	if _, err := svc.ApplyStage(ctx, "t-1", "", StageIngest, "customer ACCT-123456"); !errors.Is(err, apperror.ErrDLPBlocked) {
		t.Fatalf("preserved custom rule did not trigger after update: %v", err)
	}

	// Explicit empty non-nil slice clears custom rules.
	cleared, err := svc.UpsertPolicy(ctx, admin, UpsertInput{
		Enabled: true, Mode: ModeBlock, ApplyOnIngest: true, ApplyOnQuery: true, ApplyOnOutput: true,
		CustomRules: []CustomRuleConfig{},
	})
	if err != nil {
		t.Fatalf("UpsertPolicy with empty CustomRules: %v", err)
	}
	if len(cleared.CustomRules) != 0 {
		t.Fatalf("explicit empty CustomRules must clear custom rules, got %+v", cleared.CustomRules)
	}
	res, err := svc.ApplyStage(ctx, "t-1", "", StageIngest, "customer ACCT-123456")
	if err != nil || res.Blocked || res.Modified {
		t.Fatalf("cleared custom rule still fired: res=%+v err=%v", res, err)
	}
}

func startGatedDLPRedisPubSub(t *testing.T) (boundAddr string, dropSubscribers func(), setOutage func(bool), stop func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake redis: %v", err)
	}
	var mu sync.Mutex
	outage := false
	subs := map[string]map[*fakePubSubSub]struct{}{}
	conns := map[net.Conn]struct{}{}
	var wg sync.WaitGroup

	dropSubscribers = func() {
		mu.Lock()
		var toClose []net.Conn
		for _, set := range subs {
			for s := range set {
				toClose = append(toClose, s.conn)
			}
		}
		mu.Unlock()
		for _, c := range toClose {
			_ = c.Close()
		}
	}
	setOutage = func(down bool) {
		mu.Lock()
		outage = down
		var toClose []net.Conn
		if down {
			for c := range conns {
				toClose = append(toClose, c)
			}
			clear(conns)
			clear(subs)
		}
		mu.Unlock()
		for _, c := range toClose {
			_ = c.Close()
		}
	}
	var stopOnce sync.Once
	stop = func() {
		stopOnce.Do(func() {
			_ = ln.Close()
			mu.Lock()
			toClose := make([]net.Conn, 0, len(conns))
			for c := range conns {
				toClose = append(toClose, c)
			}
			clear(conns)
			clear(subs)
			mu.Unlock()
			for _, c := range toClose {
				_ = c.Close()
			}
			wg.Wait()
		})
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if outage {
				mu.Unlock()
				_ = conn.Close()
				continue
			}
			conns[conn] = struct{}{}
			mu.Unlock()
			sub := &fakePubSubSub{conn: conn}

			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					mu.Lock()
					delete(conns, conn)
					for _, set := range subs {
						delete(set, sub)
					}
					mu.Unlock()
					_ = conn.Close()
				}()
				r := bufio.NewReader(conn)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if !strings.HasPrefix(line, "*") {
						continue
					}
					argc, err := strconv.Atoi(strings.TrimSpace(line[1:]))
					if err != nil {
						return
					}
					args := make([]string, 0, argc)
					for i := 0; i < argc; i++ {
						hdr, err := r.ReadString('\n')
						if err != nil {
							return
						}
						size, err := strconv.Atoi(strings.TrimSpace(hdr[1:]))
						if err != nil {
							return
						}
						buf := make([]byte, size+2)
						if _, err := io.ReadFull(r, buf); err != nil {
							return
						}
						args = append(args, string(buf[:size]))
					}
					if len(args) == 0 {
						continue
					}
					switch strings.ToUpper(args[0]) {
					case "HELLO":
						sub.write("-ERR unknown command 'HELLO'\r\n")
					case "PING":
						sub.write("+PONG\r\n")
					case "SUBSCRIBE":
						for idx, ch := range args[1:] {
							mu.Lock()
							if subs[ch] == nil {
								subs[ch] = map[*fakePubSubSub]struct{}{}
							}
							subs[ch][sub] = struct{}{}
							mu.Unlock()
							sub.write(fmt.Sprintf("*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, idx+1))
						}
					case "PUBLISH":
						if len(args) < 3 {
							sub.write(":0\r\n")
							continue
						}
						ch, payload := args[1], args[2]
						mu.Lock()
						targets := make([]*fakePubSubSub, 0, len(subs[ch]))
						for target := range subs[ch] {
							targets = append(targets, target)
						}
						mu.Unlock()
						frame := fmt.Sprintf("*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(ch), ch, len(payload), payload)
						for _, target := range targets {
							target.write(frame)
						}
						sub.write(fmt.Sprintf(":%d\r\n", len(targets)))
					default:
						sub.write("+OK\r\n")
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), dropSubscribers, setOutage, stop
}

func TestDLPPubSubReconnectEvictsCacheAndRecoversAfterOutage(t *testing.T) {
	prevBase, prevMax := invalidationReconnectBaseDelay, invalidationReconnectMaxDelay
	invalidationReconnectBaseDelay = 20 * time.Millisecond
	invalidationReconnectMaxDelay = 100 * time.Millisecond
	t.Cleanup(func() {
		invalidationReconnectBaseDelay = prevBase
		invalidationReconnectMaxDelay = prevMax
	})

	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s_%d?mode=memory&cache=shared", t.Name(), time.Now().UnixNano())), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := db.AutoMigrate(&models.Tenant{}, &models.DLPPolicy{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	db.Create(&models.Tenant{ID: "t-dlp-reconn", Name: "DLP Reconnect", CreatedAt: now})

	addr, dropSubs, setOutage, stopBroker := startGatedDLPRedisPubSub(t)
	t.Cleanup(stopBroker)

	subClient, err := NewRedisClient(context.Background(), RedisInvalidationOptions{Addr: addr})
	if err != nil || subClient == nil {
		t.Fatalf("NewRedisClient: %v", err)
	}
	defer subClient.Close()

	svc := NewService(db, nil)
	svc.SetInvalidationClient(subClient)

	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	if err := svc.StartInvalidationSubscriber(subCtx); err != nil {
		t.Fatalf("StartInvalidationSubscriber: %v", err)
	}
	defer svc.StopInvalidationSubscriber()

	ctx := context.Background()

	// 1. Prime cache: output DLP is initially disabled.
	if active, err := svc.OutputDLPActive(ctx, "t-dlp-reconn", "kb-1"); err != nil || active {
		t.Fatalf("initial OutputDLPActive = (%v, %v), want (false, nil)", active, err)
	}

	// 2. Enable output DLP directly in DB (simulating missed PUBLISH during network drop),
	//    then forcibly drop subscriber connection so go-redis reconnects and emits *redis.Subscription.
	if err := db.Create(&models.DLPPolicy{
		ID: "dlp-reconn-1", TenantID: "t-dlp-reconn", KnowledgeBaseID: "",
		Enabled: true, Mode: ModeMask, ApplyOnOutput: true, BuiltinRules: "[]", CustomRules: "[]",
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed dlp policy: %v", err)
	}
	dropSubs()

	deadline := time.Now().Add(3 * time.Second)
	for {
		active, err := svc.OutputDLPActive(ctx, "t-dlp-reconn", "kb-1")
		if err != nil {
			t.Fatalf("OutputDLPActive after reconnect: %v", err)
		}
		if active {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("DLP cache was not evicted upon Pub/Sub *redis.Subscription reconnect event")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 3. Full broker outage & recovery through stable TCP gate (never releases OS port)
	//    -> subscriber reconnects and processes PUBLISH.
	setOutage(true)
	time.Sleep(80 * time.Millisecond)
	setOutage(false)

	db.Model(&models.DLPPolicy{}).Where("id = ?", "dlp-reconn-1").Update("enabled", false)
	pubClient, err := NewRedisClient(context.Background(), RedisInvalidationOptions{Addr: addr})
	if err != nil {
		t.Fatalf("pubClient after restart: %v", err)
	}
	defer pubClient.Close()
	pubInv := NewRedisInvalidator(pubClient, InvalidationChannel)

	deadline = time.Now().Add(4 * time.Second)
	for {
		_ = pubInv.Publish(context.Background(), "t-dlp-reconn")
		active, err := svc.OutputDLPActive(ctx, "t-dlp-reconn", "kb-1")
		if err != nil {
			t.Fatalf("OutputDLPActive after broker restart: %v", err)
		}
		if !active {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("DLP subscriber failed to recover after broker outage and restart")
		}
		time.Sleep(40 * time.Millisecond)
	}
}
