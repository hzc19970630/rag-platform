package authz

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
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
