package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWorkerHealthHandler(t *testing.T) {
	handler := newWorkerHealthHandler(workerReadinessChecks{
		DatabaseObjects: func(context.Context) (string, string) { return "ok", "ok" },
		Redis:           func(context.Context) string { return "ok" },
	})

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/readyz healthy status = %d, want 200", rec.Code)
	}

	degraded := newWorkerHealthHandler(workerReadinessChecks{
		DatabaseObjects: func(context.Context) (string, string) { return "read_only", "ok" },
		Redis:           func(context.Context) string { return "unreachable" },
	})
	rec = httptest.NewRecorder()
	degraded.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz degraded status = %d, want 503", rec.Code)
	}
	var body struct {
		Status string            `json:"status"`
		Checks map[string]string `json:"checks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /readyz body: %v", err)
	}
	if body.Status != "not_ready" || body.Checks["postgres"] != "read_only" || body.Checks["redis"] != "unreachable" {
		t.Fatalf("unexpected /readyz body: %+v", body)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/healthz", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz status = %d, want 405", rec.Code)
	}
}
