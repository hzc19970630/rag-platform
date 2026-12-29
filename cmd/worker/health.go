package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

type workerReadinessChecks struct {
	DatabaseObjects func(ctx context.Context) (database, objects string)
	Redis           func(ctx context.Context) string
}

func newWorkerHealthHandler(checks workerReadinessChecks) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeHealthJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		results := map[string]string{
			"postgres": "ok",
			"minio":    "ok",
			"redis":    "ok",
		}
		if checks.DatabaseObjects != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 800*time.Millisecond)
			dbStatus, objStatus := checks.DatabaseObjects(ctx)
			cancel()
			results["postgres"] = normalizeWorkerProbeStatus(dbStatus)
			results["minio"] = normalizeWorkerProbeStatus(objStatus)
		}
		if checks.Redis != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 800*time.Millisecond)
			redisStatus := checks.Redis(ctx)
			cancel()
			results["redis"] = normalizeWorkerProbeStatus(redisStatus)
		}
		ready := results["postgres"] == "ok" && results["minio"] == "ok" && results["redis"] == "ok"
		code := http.StatusOK
		status := "ok"
		if !ready {
			code = http.StatusServiceUnavailable
			status = "not_ready"
		}
		writeHealthJSON(w, code, map[string]any{
			"status": status,
			"checks": results,
		})
	})
	return mux
}

func normalizeWorkerProbeStatus(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "unreachable"
	}
	return trimmed
}

func writeHealthJSON(w http.ResponseWriter, statusCode int, payload map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(payload)
}
