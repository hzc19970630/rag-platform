package httpapi

import (
	"bytes"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// remoteSessionGuard enforces bounded global/per-tenant remote MCP session
// capacity and pins every session ID to its creating tenant + credential so a
// second tenant or API key can never hijack an open Streamable HTTP or SSE
// session. All operations are O(1) except bounded expired-session sweeping
// (capped at maxSessions).
type remoteSessionGuard struct {
	mu           sync.Mutex
	maxGlobal    int
	maxPerTenant int
	timeout      time.Duration
	sessions     map[string]remoteSessionEntry
	tenantCount  map[string]int
	reserved     int
	now          func() time.Time
}

type remoteSessionEntry struct {
	tenantID string
	ownerKey string
	lastSeen time.Time
	slotHeld bool
}

func newRemoteSessionGuard(maxGlobal, maxPerTenant int, timeout time.Duration) *remoteSessionGuard {
	return &remoteSessionGuard{
		maxGlobal:    maxGlobal,
		maxPerTenant: maxPerTenant,
		timeout:      timeout,
		sessions:     make(map[string]remoteSessionEntry),
		tenantCount:  make(map[string]int),
		now:          time.Now,
	}
}

func (g *remoteSessionGuard) sweepLocked(now time.Time) {
	if g.timeout <= 0 {
		return
	}
	for id, entry := range g.sessions {
		if entry.slotHeld {
			// Active SSE stream; released explicitly when the GET exits.
			continue
		}
		if now.Sub(entry.lastSeen) > g.timeout {
			delete(g.sessions, id)
			g.decrementTenantLocked(entry.tenantID)
		}
	}
}

func (g *remoteSessionGuard) decrementTenantLocked(tenantID string) {
	if count := g.tenantCount[tenantID]; count <= 1 {
		delete(g.tenantCount, tenantID)
	} else {
		g.tenantCount[tenantID] = count - 1
	}
}

// checkOwner fails closed and returns true when sessionID is unknown or
// registered to a different owner.
func (g *remoteSessionGuard) checkOwner(sessionID, ownerKey string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	g.sweepLocked(now)
	entry, ok := g.sessions[sessionID]
	if !ok {
		return true
	}
	if entry.ownerKey != ownerKey {
		return true
	}
	entry.lastSeen = now
	g.sessions[sessionID] = entry
	return false
}

func (g *remoteSessionGuard) remove(sessionID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if entry, ok := g.sessions[sessionID]; ok {
		delete(g.sessions, sessionID)
		g.decrementTenantLocked(entry.tenantID)
	}
}

func (g *remoteSessionGuard) reserveSlot(tenantID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sweepLocked(g.now())
	if len(g.sessions)+g.reserved >= g.maxGlobal {
		return false
	}
	if g.tenantCount[tenantID] >= g.maxPerTenant {
		return false
	}
	g.reserved++
	g.tenantCount[tenantID]++
	return true
}

func (g *remoteSessionGuard) bindReservedSlot(sessionID, tenantID, ownerKey string) {
	if sessionID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reserved > 0 {
		g.reserved--
	}
	g.sessions[sessionID] = remoteSessionEntry{
		tenantID: tenantID,
		ownerKey: ownerKey,
		lastSeen: g.now(),
		slotHeld: true,
	}
}

func (g *remoteSessionGuard) bindStreamableSlot(sessionID, tenantID, ownerKey string) {
	if sessionID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reserved > 0 {
		g.reserved--
	}
	g.sessions[sessionID] = remoteSessionEntry{
		tenantID: tenantID,
		ownerKey: ownerKey,
		lastSeen: g.now(),
		slotHeld: false,
	}
}

func (g *remoteSessionGuard) releaseSlot(tenantID, sessionID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if sessionID != "" {
		if entry, exists := g.sessions[sessionID]; exists {
			delete(g.sessions, sessionID)
			g.decrementTenantLocked(entry.tenantID)
		}
		return
	}
	if g.reserved > 0 {
		g.reserved--
	}
	g.decrementTenantLocked(tenantID)
}

// streamableSessionCaptureWriter binds the issued Mcp-Session-Id to its owner
// before flushing response headers to the client so an immediate follow-up
// request can never race session ownership enforcement.
type streamableSessionCaptureWriter struct {
	http.ResponseWriter
	onSessionID func(string)
	mu          sync.Mutex
	captured    bool
}

func (w *streamableSessionCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *streamableSessionCaptureWriter) Flush() {
	w.captureHeader()
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *streamableSessionCaptureWriter) captureHeader() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.captured {
		return
	}
	if sid := strings.TrimSpace(w.ResponseWriter.Header().Get(mcpHeaderSessionID)); sid != "" {
		w.captured = true
		if w.onSessionID != nil {
			w.onSessionID(sid)
		}
	}
}

func (w *streamableSessionCaptureWriter) WriteHeader(statusCode int) {
	w.captureHeader()
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *streamableSessionCaptureWriter) Write(p []byte) (int, error) {
	w.captureHeader()
	return w.ResponseWriter.Write(p)
}

// sseSessionCaptureWriter wraps Gin's ResponseWriter to capture the sessionid
// emitted in the initial SSE `endpoint` event while preserving streaming flush
// behavior via Unwrap/Flush.
type sseSessionCaptureWriter struct {
	http.ResponseWriter
	onSessionID func(string)
	captured    atomic.Bool
	mu          sync.Mutex
	buf         bytes.Buffer
}

func (w *sseSessionCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *sseSessionCaptureWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *sseSessionCaptureWriter) Write(p []byte) (int, error) {
	if !w.captured.Load() {
		w.mu.Lock()
		if !w.captured.Load() && w.buf.Len() < 1024 {
			w.buf.Write(p)
			if id := extractSSESessionID(w.buf.String()); id != "" {
				w.captured.Store(true)
				w.mu.Unlock()
				if w.onSessionID != nil {
					w.onSessionID(id)
				}
				return w.ResponseWriter.Write(p)
			}
		}
		w.mu.Unlock()
	}
	return w.ResponseWriter.Write(p)
}

func extractSSESessionID(chunk string) string {
	idx := strings.Index(chunk, "sessionid=")
	if idx < 0 {
		return ""
	}
	rest := chunk[idx+len("sessionid="):]
	end := strings.IndexAny(rest, "\r\n& ")
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:end])
}
