package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type fakeSeedConnector struct {
	hangUntilAttempt int32
	attempts         atomic.Int32
}

func (c *fakeSeedConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakeSeedConn{parent: c}, nil
}

func (c *fakeSeedConnector) Driver() driver.Driver { return nil }

type fakeSeedConn struct {
	parent *fakeSeedConnector
}

func (c *fakeSeedConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not implemented")
}
func (c *fakeSeedConn) Close() error              { return nil }
func (c *fakeSeedConn) Begin() (driver.Tx, error) { return nil, errors.New("not implemented") }

func (c *fakeSeedConn) Ping(ctx context.Context) error {
	attempt := c.parent.attempts.Add(1)
	if attempt <= c.parent.hangUntilAttempt {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func TestPingWithRetryBoundsHungPingAndRecovers(t *testing.T) {
	// Always-hanging ping must time out cleanly instead of hanging forever.
	hanging := &fakeSeedConnector{hangUntilAttempt: 100}
	dbHang := sql.OpenDB(hanging)
	defer dbHang.Close()

	started := time.Now()
	err := pingWithRetry(context.Background(), dbHang, 2, 40*time.Millisecond, 10*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on hung ping, got %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("pingWithRetry did not bound hung ping promptly: %v", elapsed)
	}
	if got := hanging.attempts.Load(); got != 2 {
		t.Fatalf("expected 2 bounded ping attempts, got %d", got)
	}

	// Recovers when attempt 2 succeeds after attempt 1 times out.
	flaky := &fakeSeedConnector{hangUntilAttempt: 1}
	dbFlaky := sql.OpenDB(flaky)
	defer dbFlaky.Close()
	if err := pingWithRetry(context.Background(), dbFlaky, 3, 40*time.Millisecond, 5*time.Millisecond); err != nil {
		t.Fatalf("expected pingWithRetry to succeed on attempt 2, got %v", err)
	}
	if got := flaky.attempts.Load(); got != 2 {
		t.Fatalf("expected 2 attempts for flaky ping, got %d", got)
	}
}
