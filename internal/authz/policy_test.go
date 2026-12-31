package authz

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestKnownCapabilityClosedSet(t *testing.T) {
	valid := []string{
		"knowledge_base:read",
		"knowledge_base:write",
		"knowledge_base:delete",
		"knowledge_base:manage_members",
		"chat",
		"mcp:write",
	}
	for _, capability := range valid {
		if !KnownCapability(capability) {
			t.Fatalf("KnownCapability(%q) = false, want true", capability)
		}
	}
	for _, capability := range []string{"", "tenant:admin", "knowledge_base:admin", "CHAT"} {
		if KnownCapability(capability) {
			t.Fatalf("KnownCapability(%q) = true, want false", capability)
		}
	}
}

func TestKnownMCPToolsClosedSet(t *testing.T) {
	tools := KnownMCPTools()
	if len(tools) != 21 {
		t.Fatalf("KnownMCPTools count = %d, want 21 (%v)", len(tools), tools)
	}
	for _, tool := range tools {
		if !KnownMCPTool(tool) {
			t.Fatalf("KnownMCPTool(%q) = false, want true", tool)
		}
	}
	for _, bad := range []string{"", "ASK", "admin_probe", "resources:list"} {
		if KnownMCPTool(bad) {
			t.Fatalf("KnownMCPTool(%q) = true, want false", bad)
		}
	}
}

func TestIntersect(t *testing.T) {
	tests := []struct {
		name  string
		left  []string
		right []string
		want  []string
	}{
		{name: "nil left", left: nil, right: []string{"a"}, want: []string{}},
		{name: "empty right", left: []string{"a"}, right: nil, want: []string{}},
		{name: "keeps left order and duplicates", left: []string{"b", "a", "b"}, right: []string{"a", "b"}, want: []string{"b", "a", "b"}},
		{name: "drops missing values", left: []string{"a", "b"}, right: []string{"b"}, want: []string{"b"}},
		{name: "empty left", left: []string{}, right: []string{"a"}, want: []string{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := intersect(test.left, test.right)
			if len(got) != len(test.want) {
				t.Fatalf("intersect = %#v, want %#v", got, test.want)
			}
			for index := range got {
				if got[index] != test.want[index] {
					t.Fatalf("intersect = %#v, want %#v", got, test.want)
				}
			}
		})
	}
}

func TestStartInvalidationSkipsEmptyAddress(t *testing.T) {
	service := &Service{}
	if err := service.StartInvalidation(context.Background(), "  ", ""); err != nil {
		t.Fatalf("StartInvalidation(empty) = %v, want nil", err)
	}
}

func TestStartInvalidationReportsUnreachableRedis(t *testing.T) {
	service := &Service{}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := service.StartInvalidation(ctx, "127.0.0.1:1", "")
	if err == nil {
		t.Fatal("StartInvalidation(unreachable) = nil, want error")
	}
	if !strings.Contains(err.Error(), "connect authorization invalidation redis") {
		t.Fatalf("StartInvalidation error = %v", err)
	}
	if closeErr := service.Close(); closeErr != nil {
		t.Fatalf("Close after failed invalidation = %v", closeErr)
	}
}

func TestCloseWithoutRedis(t *testing.T) {
	service := &Service{}
	if err := service.Close(); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
}

func TestRefreshPoliciesClearsCaches(t *testing.T) {
	db := openAuthzDB(t)
	seedAuthz(t, db)
	service, err := NewService(NewPostgresStores(db))
	if err != nil {
		t.Fatalf("new authz service: %v", err)
	}
	ctx := context.Background()
	owner := Principal{TenantID: "tenant-a", SubjectID: "owner-a"}
	if _, err := service.BuildScope(ctx, owner, QueryTarget{}); err != nil {
		t.Fatalf("BuildScope: %v", err)
	}
	if allowed, err := service.Authorize(ctx, owner, "read", "/knowledge-bases/kb-a"); err != nil || !allowed {
		t.Fatalf("Authorize = %v, %v", allowed, err)
	}
	service.mu.RLock()
	tenants := len(service.tenants)
	scopes := len(service.scopes)
	revisions := len(service.revisionByTenant)
	service.mu.RUnlock()
	if tenants == 0 || scopes == 0 || revisions == 0 {
		t.Fatalf("caches not populated: tenants=%d scopes=%d revisions=%d", tenants, scopes, revisions)
	}
	if err := service.RefreshPolicies(ctx); err != nil {
		t.Fatalf("RefreshPolicies: %v", err)
	}
	service.mu.RLock()
	defer service.mu.RUnlock()
	if len(service.tenants) != 0 || len(service.scopes) != 0 || len(service.revisionByTenant) != 0 {
		t.Fatalf("caches not cleared: %d/%d/%d", len(service.tenants), len(service.scopes), len(service.revisionByTenant))
	}
}

func TestPrincipalAllowsActionForAPIKeys(t *testing.T) {
	cases := []struct {
		name      string
		principal Principal
		action    string
		want      bool
	}{
		{"session credentials always pass", Principal{CredentialType: "session"}, "delete", true},
		{"api key without capabilities is denied", Principal{CredentialType: "api_key"}, "write", false},
		{"api key with read", Principal{CredentialType: "api_key", Capabilities: []string{"knowledge_base:read"}}, "read", true},
		{"api key missing read", Principal{CredentialType: "api_key", Capabilities: []string{"knowledge_base:write"}}, "read", false},
		{"api key with write", Principal{CredentialType: "api_key", Capabilities: []string{"knowledge_base:write"}}, "write", true},
		{"api key missing delete", Principal{CredentialType: "api_key", Capabilities: []string{"knowledge_base:read"}}, "delete", false},
		{"api key with manage_members", Principal{CredentialType: "api_key", Capabilities: []string{"knowledge_base:manage_members"}}, "manage_members", true},
		{"unknown actions fail closed for api keys", Principal{CredentialType: "api_key", Capabilities: []string{"chat"}}, "custom_action", false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := principalAllowsAction(test.principal, test.action); got != test.want {
				t.Fatalf("principalAllowsAction(%q) = %v, want %v", test.action, got, test.want)
			}
		})
	}
}

func startMinimalPingServer(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ping server: %v", err)
	}
	stop := func() { _ = ln.Close() }
	t.Cleanup(stop)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if strings.HasPrefix(line, "*") {
						count := 0
						for i := 1; i < len(line) && line[i] >= '0' && line[i] <= '9'; i++ {
							count = count*10 + int(line[i]-'0')
						}
						cmd := ""
						for i := 0; i < count; i++ {
							hdr, err := r.ReadString('\n')
							if err != nil {
								return
							}
							if !strings.HasPrefix(hdr, "$") {
								continue
							}
							val, err := r.ReadString('\n')
							if err != nil {
								return
							}
							if i == 0 {
								cmd = strings.ToUpper(strings.TrimSpace(val))
							}
						}
						switch cmd {
						case "HELLO":
							_, _ = c.Write([]byte("-ERR unknown command 'HELLO'\r\n"))
						case "PING":
							_, _ = c.Write([]byte("+PONG\r\n"))
						case "SUBSCRIBE":
							_, _ = c.Write([]byte("*3\r\n$9\r\nsubscribe\r\n$23\r\nauthz:policy:changed:v1\r\n:1\r\n"))
						default:
							_, _ = c.Write([]byte("+OK\r\n"))
						}
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String(), stop
}

func TestStartInvalidationWithOptionsAndRedisReady(t *testing.T) {
	service := &Service{}
	if got := service.RedisReady(context.Background()); got != "" {
		t.Fatalf("RedisReady without client = %q, want empty", got)
	}
	if err := service.StartInvalidationWithOptions(context.Background(), RedisInvalidationOptions{}); err != nil {
		t.Fatalf("StartInvalidationWithOptions(empty) = %v, want nil", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := service.StartInvalidationWithOptions(ctx, RedisInvalidationOptions{
		SentinelAddrs:  []string{"127.0.0.1:1"},
		SentinelMaster: "rag-primary",
	}); err == nil || !strings.Contains(err.Error(), "connect authorization invalidation redis") {
		t.Fatalf("expected sentinel connect error, got %v", err)
	}

	addr, stop := startMinimalPingServer(t)
	if err := service.StartInvalidationWithOptions(context.Background(), RedisInvalidationOptions{Addr: addr}); err != nil {
		t.Fatalf("StartInvalidationWithOptions(live) = %v, want nil", err)
	}
	if got := service.RedisReady(context.Background()); got != "ok" {
		t.Fatalf("RedisReady on live server = %q, want ok", got)
	}
	stop()
	// Also test unreachable RedisReady with a fast-failing client.
	service.mu.Lock()
	_ = service.redis.Close()
	service.redis = redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 50 * time.Millisecond, MaxRetries: 0})
	service.mu.Unlock()
	if got := service.RedisReady(context.Background()); got != "unreachable" {
		t.Fatalf("RedisReady on unreachable client = %q, want unreachable", got)
	}
	_ = service.Close()
}

func TestRedisInvalidationIgnoresMalformedAndReconnectClearsRevisionOnly(t *testing.T) {
	db := openAuthzDB(t)
	seedAuthz(t, db)
	service, err := NewService(NewPostgresStores(db))
	if err != nil {
		t.Fatalf("new authz service: %v", err)
	}
	ctx := context.Background()
	ownerA := Principal{TenantID: "tenant-a", SubjectID: "owner-a"}
	ownerB := Principal{TenantID: "tenant-b", SubjectID: "owner-b"}

	for _, p := range []Principal{ownerA, ownerB} {
		if _, err := service.BuildScope(ctx, p, QueryTarget{}); err != nil {
			t.Fatalf("BuildScope(%s): %v", p.TenantID, err)
		}
		if ok, err := service.Authorize(ctx, p, "read", "/knowledge-bases"); err != nil || !ok {
			t.Fatalf("Authorize(%s) = (%v, %v), want (true, nil)", p.TenantID, ok, err)
		}
	}

	assertTenantsPresent := func(label string, wantA, wantB, wantRevA, wantRevB bool) {
		t.Helper()
		service.mu.RLock()
		defer service.mu.RUnlock()
		_, hasTenantA := service.tenants["tenant-a"]
		_, hasTenantB := service.tenants["tenant-b"]
		_, hasScopeA := service.scopes["tenant-a"]
		_, hasScopeB := service.scopes["tenant-b"]
		_, hasRevA := service.revisionByTenant["tenant-a"]
		_, hasRevB := service.revisionByTenant["tenant-b"]
		if hasTenantA != wantA || hasScopeA != wantA || hasTenantB != wantB || hasScopeB != wantB || hasRevA != wantRevA || hasRevB != wantRevB {
			t.Fatalf("%s: got tenantA=%v scopeA=%v revA=%v tenantB=%v scopeB=%v revB=%v; want A=%v/%v B=%v/%v",
				label, hasTenantA, hasScopeA, hasRevA, hasTenantB, hasScopeB, hasRevB, wantA, wantRevA, wantB, wantRevB)
		}
	}

	assertTenantsPresent("initial warm cache", true, true, true, true)

	// Malformed JSON and empty/whitespace tenantId must be ignored without dropping ANY tenant cache.
	for _, bad := range []string{
		"",
		"not-json",
		"{broken",
		"{}",
		`{"tenantId":""}`,
		`{"tenantId":"   ","revision":9}`,
	} {
		service.handleInvalidationPayload(bad)
		assertTenantsPresent("after malformed payload "+bad, true, true, true, true)
	}

	// Valid message evicts ONLY tenant-a, preserving tenant-b intact.
	service.handleInvalidationPayload(`{"tenantId":"tenant-a","revision":2}`)
	assertTenantsPresent("after valid tenant-a invalidation", false, true, false, true)

	// Re-warm tenant-a, then test subscription/reconnect lifecycle via handleInvalidationEvent.
	if _, err := service.BuildScope(ctx, ownerA, QueryTarget{}); err != nil {
		t.Fatalf("re-warm BuildScope(tenant-a): %v", err)
	}
	if ok, err := service.Authorize(ctx, ownerA, "read", "/knowledge-bases"); err != nil || !ok {
		t.Fatalf("re-warm Authorize(tenant-a): %v %v", ok, err)
	}
	assertTenantsPresent("re-warmed", true, true, true, true)

	subscribed := false
	// Initial subscribe event must NOT clear any cache.
	service.handleInvalidationEvent(&redis.Subscription{Kind: "subscribe", Channel: authorizationChangedChannel, Count: 1}, &subscribed)
	if !subscribed {
		t.Fatal("initial subscribe must set subscribed=true")
	}
	assertTenantsPresent("after initial subscribe", true, true, true, true)

	// Malformed *redis.Message event must NOT clear any cache.
	service.handleInvalidationEvent(&redis.Message{Channel: authorizationChangedChannel, Payload: "{bad"}, &subscribed)
	assertTenantsPresent("after malformed redis.Message", true, true, true, true)

	// Subsequent *redis.Subscription (reconnect) must clear ONLY revisionByTenant, leaving tenants and scopes intact.
	service.handleInvalidationEvent(&redis.Subscription{Kind: "subscribe", Channel: authorizationChangedChannel, Count: 1}, &subscribed)
	assertTenantsPresent("after reconnect subscription", true, true, false, false)

	// Valid *redis.Message event evicts only target tenant.
	service.handleInvalidationEvent(&redis.Message{Channel: authorizationChangedChannel, Payload: `{"tenantId":"tenant-b","revision":5}`}, &subscribed)
	assertTenantsPresent("after valid tenant-b message", true, false, false, false)
}

type revisionCountingPolicyStore struct {
	*PostgresPolicyStore
	revisionCalls atomic.Int64
	snapshotCalls atomic.Int64
	loadCalls     atomic.Int64
	onRevision    func(tenantID string)
}

func (s *revisionCountingPolicyStore) CurrentRevision(ctx context.Context, tenantID string) (int64, error) {
	s.revisionCalls.Add(1)
	if s.onRevision != nil {
		s.onRevision(tenantID)
	}
	return s.PostgresPolicyStore.CurrentRevision(ctx, tenantID)
}

func (s *revisionCountingPolicyStore) LoadTenantPolicy(ctx context.Context, tenantID string) (TenantPolicyData, error) {
	s.loadCalls.Add(1)
	return s.PostgresPolicyStore.LoadTenantPolicy(ctx, tenantID)
}

func (s *revisionCountingPolicyStore) LoadTenantPolicySnapshot(ctx context.Context, tenantID string) (int64, TenantPolicyData, error) {
	s.snapshotCalls.Add(1)
	return s.PostgresPolicyStore.LoadTenantPolicySnapshot(ctx, tenantID)
}

func TestCurrentRevisionShortTTLCacheAndImmediateInvalidation(t *testing.T) {
	db := openAuthzDB(t)
	seedAuthz(t, db)
	stores := NewPostgresStores(db)
	counting := &revisionCountingPolicyStore{PostgresPolicyStore: NewPostgresPolicyStore(db)}
	stores.Policy = counting

	svc, err := NewService(stores)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }

	ctx := context.Background()
	owner := Principal{TenantID: "tenant-a", SubjectID: "owner-a"}

	// First Authorize misses revision cache and policy cache: 1 CurrentRevision + 1 LoadTenantPolicySnapshot.
	if ok, err := svc.Authorize(ctx, owner, "read", "/knowledge-bases/kb-a"); err != nil || !ok {
		t.Fatalf("initial Authorize = (%v, %v)", ok, err)
	}
	if counting.revisionCalls.Load() != 1 || counting.snapshotCalls.Load() != 1 || counting.loadCalls.Load() != 0 {
		t.Fatalf("initial counts: rev=%d snap=%d load=%d, want 1/1/0",
			counting.revisionCalls.Load(), counting.snapshotCalls.Load(), counting.loadCalls.Load())
	}

	// Repeated Authorize and BuildScope calls within the 2s TTL hit memory with ZERO DB revision queries.
	now = now.Add(1500 * time.Millisecond)
	for i := 0; i < 5; i++ {
		if ok, err := svc.Authorize(ctx, owner, "write", "/knowledge-bases/kb-a"); err != nil || !ok {
			t.Fatalf("cached Authorize #%d = (%v, %v)", i, ok, err)
		}
		if _, err := svc.BuildScope(ctx, owner, QueryTarget{KnowledgeBaseID: "kb-a"}); err != nil {
			t.Fatalf("cached BuildScope #%d: %v", i, err)
		}
	}
	if counting.revisionCalls.Load() != 1 || counting.snapshotCalls.Load() != 1 {
		t.Fatalf("within TTL must not query DB: rev=%d snap=%d, want 1/1",
			counting.revisionCalls.Load(), counting.snapshotCalls.Load())
	}

	// Advance clock past TTL (2s): next Authorize checks DB revision once, sees unchanged revision -> NO rebuild.
	now = now.Add(600 * time.Millisecond) // total +2.1s from initial cache fill
	if ok, err := svc.Authorize(ctx, owner, "read", "/knowledge-bases/kb-a"); err != nil || !ok {
		t.Fatalf("post-TTL Authorize = (%v, %v)", ok, err)
	}
	if counting.revisionCalls.Load() != 2 || counting.snapshotCalls.Load() != 1 {
		t.Fatalf("post-TTL unchanged revision should refresh rev only: rev=%d snap=%d, want 2/1",
			counting.revisionCalls.Load(), counting.snapshotCalls.Load())
	}

	// InvalidateTenant immediately clears revision + policy cache even with zero clock advancement.
	svc.InvalidateTenant("tenant-a")
	if ok, err := svc.Authorize(ctx, owner, "read", "/knowledge-bases/kb-a"); err != nil || !ok {
		t.Fatalf("post-invalidate Authorize = (%v, %v)", ok, err)
	}
	if counting.revisionCalls.Load() != 3 || counting.snapshotCalls.Load() != 2 {
		t.Fatalf("InvalidateTenant must force immediate reload: rev=%d snap=%d, want 3/2",
			counting.revisionCalls.Load(), counting.snapshotCalls.Load())
	}

	// BumpRevision immediately invalidates local revision + policy cache even with zero clock advancement.
	viewer := Principal{TenantID: "tenant-a", SubjectID: "viewer-a"}
	if ok, err := svc.Authorize(ctx, viewer, "read", "/knowledge-bases/kb-a"); err != nil || !ok {
		t.Fatalf("viewer before revoke = (%v, %v)", ok, err)
	}
	if err := db.Where("knowledge_base_id = ? AND user_id = ?", "kb-a", "viewer-a").Delete(&models.KnowledgeBaseMember{}).Error; err != nil {
		t.Fatalf("delete viewer membership: %v", err)
	}
	if err := svc.BumpRevision(ctx, "tenant-a"); err != nil {
		t.Fatalf("BumpRevision: %v", err)
	}
	if ok, err := svc.Authorize(ctx, viewer, "read", "/knowledge-bases/kb-a"); err != nil || ok {
		t.Fatalf("revoked viewer must be denied immediately (0ms TTL bypass), got (%v, %v)", ok, err)
	}
	if counting.revisionCalls.Load() != 4 || counting.snapshotCalls.Load() != 3 {
		t.Fatalf("BumpRevision must bypass TTL immediately: rev=%d snap=%d, want 4/3",
			counting.revisionCalls.Load(), counting.snapshotCalls.Load())
	}

	// Concurrent invalidation during an in-flight CurrentRevision must NOT poison the revision cache.
	svc.InvalidateTenant("tenant-a")
	counting.onRevision = func(tid string) {
		svc.InvalidateTenant(tid)
	}
	if _, err := svc.currentRevision(ctx, "tenant-a"); err != nil {
		t.Fatalf("currentRevision during concurrent invalidation: %v", err)
	}
	counting.onRevision = nil
	svc.mu.RLock()
	_, cached := svc.revisionByTenant["tenant-a"]
	svc.mu.RUnlock()
	if cached {
		t.Fatal("stale in-flight revision must not populate cache after concurrent invalidation")
	}
}

func openFullAuthzPolicyDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&models.Membership{},
		&models.KnowledgeBase{},
		&models.KnowledgeBaseMember{},
		&models.Folder{},
		&models.FolderACLEntry{},
		&models.Department{},
		&models.DepartmentMember{},
		&models.SCIMGroupMember{},
		&models.Document{},
		&models.DocumentSourceACL{},
		&models.AuthorizationRevision{},
		&models.AuditLog{},
	); err != nil {
		t.Fatalf("migrate full authz schema: %v", err)
	}
	return db
}

func TestSnapshotReloadChunkedKBsAndBulkBuildTenantPolicy(t *testing.T) {
	db := openFullAuthzPolicyDB(t)
	ctx := context.Background()
	tenantID := "tenant-large"

	// Seed memberships (including multiple owners to exercise Go-side policy deduplication).
	memberships := []models.Membership{
		{TenantID: tenantID, UserID: "u-owner-1", Role: "owner"},
		{TenantID: tenantID, UserID: "u-owner-2", Role: "owner"},
		{TenantID: tenantID, UserID: "u-admin", Role: "admin"},
		{TenantID: tenantID, UserID: "u-kb-editor", Role: "member"},
		{TenantID: tenantID, UserID: "u-dept-child", Role: "member"},
		{TenantID: tenantID, UserID: "u-group", Role: "member"},
		{TenantID: tenantID, UserID: "u-source-only", Role: "member"},
		{TenantID: tenantID, UserID: "u-none", Role: "viewer"},
	}
	if err := db.Create(&memberships).Error; err != nil {
		t.Fatalf("seed memberships: %v", err)
	}

	parentDeptID := "dept-root"
	if err := db.Create(&[]models.Department{
		{ID: parentDeptID, TenantID: tenantID, Name: "Root", Path: "/dept-root/", Depth: 1},
		{ID: "dept-child", TenantID: tenantID, ParentID: &parentDeptID, Name: "Child", Path: "/dept-root/dept-child/", Depth: 2},
	}).Error; err != nil {
		t.Fatalf("seed departments: %v", err)
	}
	if err := db.Create(&models.DepartmentMember{TenantID: tenantID, DepartmentID: "dept-child", UserID: "u-dept-child"}).Error; err != nil {
		t.Fatalf("seed dept member: %v", err)
	}
	if err := db.Create(&models.SCIMGroupMember{TenantID: tenantID, GroupID: "grp-1", UserID: "u-group"}).Error; err != nil {
		t.Fatalf("seed scim group member: %v", err)
	}

	// Seed 600 KBs (> authzInBatchSize=500) with folders, KB members, folder ACLs, and source ACL grants
	// crossing the 500-ID batch boundary in all 4 policy_store IN queries.
	const totalKBs = 600
	kbs := make([]models.KnowledgeBase, 0, totalKBs)
	kbMembers := make([]models.KnowledgeBaseMember, 0, totalKBs)
	folders := make([]models.Folder, 0, totalKBs)
	folderACLs := make([]models.FolderACLEntry, 0, totalKBs+4)
	docs := make([]models.Document, 0, totalKBs)
	sourceACLs := make([]models.DocumentSourceACL, 0, totalKBs)

	for i := 0; i < totalKBs; i++ {
		kbID := fmt.Sprintf("kb-%04d", i)
		fldID := fmt.Sprintf("fld-%04d", i)
		docID := fmt.Sprintf("doc-%04d", i)
		// Reverse path ordering across batches to verify post-merge Path sorting!
		path := fmt.Sprintf("/p-%04d/", totalKBs-1-i)

		kbs = append(kbs, models.KnowledgeBase{ID: kbID, TenantID: tenantID, OwnerID: "u-owner-1", Name: kbID})
		kbMembers = append(kbMembers, models.KnowledgeBaseMember{KnowledgeBaseID: kbID, UserID: "u-kb-editor", Role: "editor"})
		folders = append(folders, models.Folder{ID: fldID, TenantID: tenantID, KnowledgeBaseID: kbID, Name: fldID, Path: path, Depth: 1})

		if i == 0 || i == 550 {
			folderACLs = append(folderACLs,
				models.FolderACLEntry{TenantID: tenantID, KnowledgeBaseID: kbID, FolderID: fldID, PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: parentDeptID, Role: "editor"},
				models.FolderACLEntry{TenantID: tenantID, KnowledgeBaseID: kbID, FolderID: fldID, PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: "grp-1", Role: "viewer"},
			)
		}
		docs = append(docs, models.Document{
			ID: docID, TenantID: tenantID, KnowledgeBaseID: kbID, OwnerID: "u-owner-1",
			Filename: docID + ".txt", MimeType: "text/plain", Status: "ready", SourceACLEnforced: true,
		})
		sourceACLs = append(sourceACLs, models.DocumentSourceACL{
			TenantID: tenantID, KnowledgeBaseID: kbID, DocumentID: docID,
			PrincipalType: models.FolderACLPrincipalUser, PrincipalID: "u-source-only",
		})
	}
	if err := db.CreateInBatches(&kbs, 200).Error; err != nil {
		t.Fatalf("seed kbs: %v", err)
	}
	if err := db.CreateInBatches(&kbMembers, 200).Error; err != nil {
		t.Fatalf("seed kb members: %v", err)
	}
	if err := db.CreateInBatches(&folders, 200).Error; err != nil {
		t.Fatalf("seed folders: %v", err)
	}
	if err := db.CreateInBatches(&folderACLs, 200).Error; err != nil {
		t.Fatalf("seed folder acls: %v", err)
	}
	if err := db.CreateInBatches(&docs, 200).Error; err != nil {
		t.Fatalf("seed docs: %v", err)
	}
	if err := db.CreateInBatches(&sourceACLs, 200).Error; err != nil {
		t.Fatalf("seed source acls: %v", err)
	}

	store := NewPostgresPolicyStore(db)
	// First call on a brand-new tenant (no authorization_revisions row yet) must initialize revision=1
	// and load all 600 KBs cleanly inside SQLite SetMaxOpenConns(1) without deadlocking.
	rev, data, err := store.LoadTenantPolicySnapshot(ctx, tenantID)
	if err != nil {
		t.Fatalf("LoadTenantPolicySnapshot(initial): %v", err)
	}
	if rev != 1 {
		t.Fatalf("initial snapshot revision = %d, want 1", rev)
	}
	if len(data.KnowledgeBases) != totalKBs || len(data.KnowledgeBaseMembers) != totalKBs ||
		len(data.Folders) != totalKBs || len(data.FolderACLEntries) != 4 || len(data.SourceACLGrants) != totalKBs {
		t.Fatalf("snapshot counts = kbs:%d kbMembers:%d folders:%d folderACLs:%d sourceACLs:%d",
			len(data.KnowledgeBases), len(data.KnowledgeBaseMembers), len(data.Folders), len(data.FolderACLEntries), len(data.SourceACLGrants))
	}
	// Verify merged folders preserve global Order("path") across chunked batches.
	for i := 1; i < len(data.Folders); i++ {
		if data.Folders[i-1].Path > data.Folders[i].Path {
			t.Fatalf("folders out of path order at %d: %q > %q", i, data.Folders[i-1].Path, data.Folders[i].Path)
		}
	}

	// Deliberately inject duplicate policy inputs to confirm Go-side deduplication avoids Casbin duplicate rejection.
	data.Memberships = append(data.Memberships, data.Memberships[0])
	data.SourceACLGrants = append(data.SourceACLGrants, data.SourceACLGrants[0], data.SourceACLGrants[550])
	enforcer, folderPaths, err := buildTenantPolicy(tenantID, data)
	if err != nil {
		t.Fatalf("buildTenantPolicy(600 KBs): %v", err)
	}
	if len(folderPaths) != totalKBs {
		t.Fatalf("folderPaths = %d, want %d", len(folderPaths), totalKBs)
	}

	// Verify exact Enforce equivalence across first batch (kb-0000) and second batch (kb-0550).
	checks := []struct {
		sub  string
		obj  string
		act  string
		want bool
	}{
		{userPrincipal("u-owner-1"), "/knowledge-bases/kb-0550", "delete", true},
		{userPrincipal("u-admin"), "/knowledge-bases/kb-0599", "manage_members", true},
		{userPrincipal("u-kb-editor"), "/knowledge-bases/kb-0550", "write", true},
		{userPrincipal("u-kb-editor"), "/knowledge-bases/kb-0550", "delete", false},
		// Child department transitively inherits parent department editor folder grant in batch 2!
		{userPrincipal("u-dept-child"), "/knowledge-bases/kb-0550", "read", true},
		{userPrincipal("u-dept-child"), folderPathObject("kb-0550", folderPaths["fld-0550"].Path) + "sub/", "write", true},
		{userPrincipal("u-dept-child"), "/knowledge-bases/kb-0551", "read", false},
		// SCIM group viewer folder grant in batch 2!
		{userPrincipal("u-group"), folderPathObject("kb-0550", folderPaths["fld-0550"].Path), "read", true},
		{userPrincipal("u-group"), folderPathObject("kb-0550", folderPaths["fld-0550"].Path), "write", false},
		// Source ACL discovery grant across batch 2 (read discovery only, no write)!
		{userPrincipal("u-source-only"), "/knowledge-bases/kb-0599", "read", true},
		{userPrincipal("u-source-only"), "/knowledge-bases/kb-0599", "write", false},
		// Unrelated user denied!
		{userPrincipal("u-none"), "/knowledge-bases/kb-0550", "read", false},
	}
	for _, tc := range checks {
		got, err := enforcer.Enforce(tc.sub, tenantID, tc.obj, tc.act)
		if err != nil {
			t.Fatalf("Enforce(%s, %s, %s): %v", tc.sub, tc.obj, tc.act, err)
		}
		if got != tc.want {
			t.Fatalf("Enforce(%s, %s, %s) = %v, want %v", tc.sub, tc.obj, tc.act, got, tc.want)
		}
	}

	// BumpRevision increments revision and LoadTenantPolicySnapshot atomically observes the new revision.
	bumped, err := store.BumpRevision(ctx, tenantID)
	if err != nil || bumped != 2 {
		t.Fatalf("BumpRevision = (%d, %v), want (2, nil)", bumped, err)
	}
	rev2, data2, err := store.LoadTenantPolicySnapshot(ctx, tenantID)
	if err != nil {
		t.Fatalf("LoadTenantPolicySnapshot(after bump): %v", err)
	}
	if rev2 != 2 || len(data2.KnowledgeBases) != totalKBs {
		t.Fatalf("post-bump snapshot = (rev=%d, kbs=%d), want (2, %d)", rev2, len(data2.KnowledgeBases), totalKBs)
	}
}

func TestLoadTenantPolicySnapshotFailsClosedWhenRevisionStillMissingAfterInit(t *testing.T) {
	db := openFullAuthzPolicyDB(t)
	ctx := context.Background()
	tenantID := "tenant-missing-rev"
	if err := db.Create(&models.Membership{TenantID: tenantID, UserID: "u-owner", Role: "owner"}).Error; err != nil {
		t.Fatalf("seed membership: %v", err)
	}
	if err := db.Create(&models.KnowledgeBase{ID: "kb-1", TenantID: tenantID, OwnerID: "u-owner", Name: "KB"}).Error; err != nil {
		t.Fatalf("seed kb: %v", err)
	}

	// Simulate the authorization_revisions row disappearing (or remaining
	// invisible to the second snapshot) immediately after cold-start init.
	if err := db.Callback().Create().After("gorm:create").Register("test:drop_rev_after_init", func(tx *gorm.DB) {
		if tx.Error == nil && tx.Statement != nil && tx.Statement.Table == "authorization_revisions" {
			_, _ = tx.Statement.ConnPool.ExecContext(tx.Statement.Context, "DELETE FROM authorization_revisions WHERE tenant_id = ?", tenantID)
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}

	store := NewPostgresPolicyStore(db)
	rev, data, err := store.LoadTenantPolicySnapshot(ctx, tenantID)
	if !errors.Is(err, gorm.ErrRecordNotFound) || !strings.Contains(err.Error(), "load authorization revision after init") {
		t.Fatalf("LoadTenantPolicySnapshot = (rev=%d, err=%v), want wrapped gorm.ErrRecordNotFound after init", rev, err)
	}
	if rev != 0 || len(data.Memberships) != 0 || len(data.KnowledgeBases) != 0 {
		t.Fatalf("expected zero revision and empty data on error, got rev=%d data=%+v", rev, data)
	}

	// Service.Authorize must propagate the error and never cache an empty policy.
	svc, err := NewService(NewPostgresStores(db))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	allowed, authErr := svc.Authorize(ctx, Principal{TenantID: tenantID, SubjectID: "u-owner"}, "read", "/knowledge-bases/kb-1")
	if allowed || !errors.Is(authErr, gorm.ErrRecordNotFound) {
		t.Fatalf("Authorize = (%v, %v), want (false, ErrRecordNotFound)", allowed, authErr)
	}
	svc.mu.RLock()
	cachedPolicy := svc.tenants[tenantID]
	svc.mu.RUnlock()
	if cachedPolicy != nil {
		t.Fatalf("failed snapshot init must never cache an empty tenant policy, got %+v", cachedPolicy)
	}
}

func TestCurrentRevisionOnConflictDoNothingReturnsConcurrentRevision(t *testing.T) {
	db := openFullAuthzPolicyDB(t)
	ctx := context.Background()
	tenantID := "tenant-cold-race"

	var raced atomic.Bool
	if err := db.Callback().Create().Before("gorm:create").Register("test:race_rev_insert", func(tx *gorm.DB) {
		if tx.Error == nil && tx.Statement != nil && tx.Statement.Table == "authorization_revisions" && raced.CompareAndSwap(false, true) {
			_, err := tx.Statement.ConnPool.ExecContext(
				tx.Statement.Context,
				"INSERT INTO authorization_revisions (tenant_id, revision, updated_at) VALUES (?, ?, ?)",
				tenantID, 7, time.Now().UTC(),
			)
			if err != nil {
				_ = tx.AddError(err)
			}
		}
	}); err != nil {
		t.Fatalf("register race callback: %v", err)
	}

	// Run inside an explicit transaction to confirm ON CONFLICT DO NOTHING
	// succeeds cleanly without aborting the surrounding transaction.
	var gotRev int64
	err := db.Transaction(func(tx *gorm.DB) error {
		store := NewPostgresPolicyStore(tx)
		var revErr error
		gotRev, revErr = store.CurrentRevision(ctx, tenantID)
		return revErr
	})
	if err != nil {
		t.Fatalf("CurrentRevision during concurrent insert race failed: %v", err)
	}
	if gotRev != 7 {
		t.Fatalf("CurrentRevision = %d, want concurrent committed revision 7", gotRev)
	}
}

type stubRevisionPolicyStore struct {
	*PostgresPolicyStore
	fn func(ctx context.Context, tenantID string) (int64, error)
}

func (s *stubRevisionPolicyStore) CurrentRevision(ctx context.Context, tenantID string) (int64, error) {
	return s.fn(ctx, tenantID)
}

func TestPutRevisionLockedMonotonicAndObservedAtBoundedTTL(t *testing.T) {
	db := openAuthzDB(t)
	seedAuthz(t, db)
	stores := NewPostgresStores(db)

	var revCalls atomic.Int64
	var stubFn func(ctx context.Context, tenantID string) (int64, error)
	stores.Policy = &stubRevisionPolicyStore{
		PostgresPolicyStore: NewPostgresPolicyStore(db),
		fn: func(ctx context.Context, tenantID string) (int64, error) {
			revCalls.Add(1)
			return stubFn(ctx, tenantID)
		},
	}

	svc, err := NewService(stores)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	now := t0
	svc.now = func() time.Time { return now }
	ctx := context.Background()

	// 1. Direct monotonicity check: an unexpired higher revision in revisionByTenant
	// must never be overwritten by a lower revision.
	svc.mu.Lock()
	svc.putRevisionLocked("tenant-a", 5, t0)
	svc.putRevisionLocked("tenant-a", 3, t0.Add(500*time.Millisecond))
	entry := svc.revisionByTenant["tenant-a"]
	svc.mu.Unlock()
	if entry.revision != 5 {
		t.Fatalf("putRevisionLocked regressed cached revision to %d, want 5", entry.revision)
	}
	if !entry.expires.Equal(t0.Add(defaultRevisionCacheTTL)) {
		t.Fatalf("stale lower revision altered expiry to %v, want %v", entry.expires, t0.Add(defaultRevisionCacheTTL))
	}

	// 2. Concurrent out-of-order currentRevision: slow read returning rev=2 must not
	// overwrite a fresher rev=6 cached while the slow DB query was in flight.
	svc.InvalidateTenant("tenant-a")
	now = t0
	stubFn = func(ctx context.Context, tenantID string) (int64, error) {
		svc.mu.Lock()
		svc.putRevisionLocked(tenantID, 6, now.Add(200*time.Millisecond))
		svc.mu.Unlock()
		return 2, nil
	}
	if _, err := svc.currentRevision(ctx, "tenant-a"); err != nil {
		t.Fatalf("currentRevision out-of-order: %v", err)
	}
	svc.mu.RLock()
	cachedAfterRace := svc.revisionByTenant["tenant-a"]
	svc.mu.RUnlock()
	if cachedAfterRace.revision != 6 {
		t.Fatalf("out-of-order currentRevision regressed cache to %d, want 6", cachedAfterRace.revision)
	}

	// 3. Slow DB read: observedAt is captured BEFORE CurrentRevision, so a 1.5s DB
	// stall leaves only 0.5s remaining in the 2s TTL rather than extending to 3.5s.
	svc.InvalidateTenant("tenant-a")
	revCalls.Store(0)
	now = t0
	stubFn = func(ctx context.Context, tenantID string) (int64, error) {
		now = now.Add(1500 * time.Millisecond)
		return 10, nil
	}
	rev, err := svc.currentRevision(ctx, "tenant-a")
	if err != nil || rev != 10 {
		t.Fatalf("slow currentRevision = (%d, %v), want (10, nil)", rev, err)
	}
	svc.mu.RLock()
	slowEntry := svc.revisionByTenant["tenant-a"]
	svc.mu.RUnlock()
	if !slowEntry.expires.Equal(t0.Add(defaultRevisionCacheTTL)) {
		t.Fatalf("slow DB read extended cache expiry to %v, want %v (observedAt + TTL)", slowEntry.expires, t0.Add(defaultRevisionCacheTTL))
	}

	// Advancing only 600ms after the DB returned (total 2.1s since observedAt)
	// must expire the entry and issue a fresh DB query.
	now = now.Add(600 * time.Millisecond)
	stubFn = func(ctx context.Context, tenantID string) (int64, error) {
		return 11, nil
	}
	rev, err = svc.currentRevision(ctx, "tenant-a")
	if err != nil || rev != 11 {
		t.Fatalf("post-TTL currentRevision = (%d, %v), want (11, nil)", rev, err)
	}
	if revCalls.Load() != 2 {
		t.Fatalf("expected second DB query after observedAt+TTL expired, got %d calls", revCalls.Load())
	}
}
