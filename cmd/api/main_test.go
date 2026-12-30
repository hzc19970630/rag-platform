package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestRunAPIReturnsValidationErrorWithoutExiting(t *testing.T) {
	t.Setenv("APP_ENV", "invalid-env-for-test")
	if err := runAPI(); err == nil {
		t.Fatal("expected runAPI to return validation error instead of calling os.Exit")
	}
}

func TestShutdownMetricsServerUsesIndependentTimeout(t *testing.T) {
	// nil server must be a clean no-op.
	shutdownMetricsServer(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 50*time.Millisecond)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
		}),
	}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(ln)
	}()

	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		resp, err := http.Get("http://" + ln.Addr().String() + "/metrics")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-started

	begin := time.Now()
	shutdownMetricsServer(srv, slog.New(slog.NewTextHandler(io.Discard, nil)), 60*time.Millisecond)
	elapsed := time.Since(begin)
	close(release)
	<-serveDone
	<-reqDone

	if elapsed > time.Second {
		t.Fatalf("metrics shutdown took %v, expected bounded short timeout + forced Close", elapsed)
	}
}

func TestWatchDBPoolExitsBeforeDBCloseWhenTrackedByWaitGroup(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql.DB: %v", err)
	}

	registry := observability.New()
	poolCtx, cancelPool := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		watchDBPool(registry, db, poolCtx.Done())
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		gauges := registry.Snapshot()["gauges"].(map[string]float64)
		if _, ok := gauges["db_pool_in_use"]; ok {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancelPool()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("watchDBPool did not exit promptly after cancellation")
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("close sqlDB after watchDBPool exit: %v", err)
	}
}
