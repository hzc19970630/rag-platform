package queue

import (
	"errors"
	"fmt"
	"testing"

	"github.com/hibiken/asynq"
	"github.com/hzc19970630/rag-platform/contracts/tasks"
)

func TestPoolForIsolatesOperatorAndBulkWork(t *testing.T) {
	tests := map[string]string{
		"":            QueueIngestion,
		"unexpected":  QueueIngestion,
		"ingestion":   QueueIngestion,
		"interactive": QueueInteractive,
		"maintenance": QueueMaintenance,
	}
	for declared, want := range tests {
		if got := poolFor(tasks.Ingestion{Queue: declared}); got != want {
			t.Fatalf("poolFor(%q) = %q, want %q", declared, got, want)
		}
	}
}

func TestIsUncreatedQueue(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"wrapped sentinel", fmt.Errorf("asynq: %w", asynq.ErrQueueNotFound), true},
		{"stats not found", errors.New(`NOT_FOUND: queue "maintenance" does not exist`), true},
		{"other redis error", errors.New("connection refused"), false},
	}
	for _, test := range tests {
		if got := isUncreatedQueue(test.err); got != test.want {
			t.Fatalf("isUncreatedQueue(%s) = %v, want %v", test.name, got, test.want)
		}
	}
}

func TestAsynqConnOptSelectsDirectOrSentinel(t *testing.T) {
	direct, ok := AsynqConnOpt(RedisOptions{
		Addr:     "redis:6379",
		Password: "secret",
	}).(asynq.RedisClientOpt)
	if !ok {
		t.Fatalf("expected asynq.RedisClientOpt for direct mode")
	}
	if direct.Addr != "redis:6379" || direct.Password != "secret" {
		t.Fatalf("unexpected direct opts: %+v", direct)
	}

	failover, ok := AsynqConnOpt(RedisOptions{
		Addr:             "redis:6379",
		Password:         "redis-pass",
		SentinelAddrs:    []string{" valkey-sentinel-1:26379 ", "", "valkey-sentinel-2:26379"},
		SentinelMaster:   "rag-primary",
		SentinelPassword: "sentinel-pass",
	}).(asynq.RedisFailoverClientOpt)
	if !ok {
		t.Fatalf("expected asynq.RedisFailoverClientOpt when Sentinel is configured")
	}
	if failover.MasterName != "rag-primary" || failover.Password != "redis-pass" || failover.SentinelPassword != "sentinel-pass" {
		t.Fatalf("unexpected failover opts: %+v", failover)
	}
	if len(failover.SentinelAddrs) != 2 || failover.SentinelAddrs[0] != "valkey-sentinel-1:26379" || failover.SentinelAddrs[1] != "valkey-sentinel-2:26379" {
		t.Fatalf("unexpected failover SentinelAddrs: %#v", failover.SentinelAddrs)
	}
}
