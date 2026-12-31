package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
)

// tailTimeoutCode is a transport error, not an answer outcome: the job may
// still be running and the client can reconnect to the events route.
const tailTimeoutCode = "tail_timeout"

// activeAnswerTails feeds the sse_tails_active gauge. D7 (replacing the
// per-connection poll with LISTEN/NOTIFY or Redis Streams) is triggered when
// this stays above 100.
var activeAnswerTails atomic.Int64

func enterAnswerTail(registry *observability.Registry) func() {
	current := activeAnswerTails.Add(1)
	if registry != nil {
		registry.SetGauge("sse_tails_active", nil, float64(current))
	}
	return func() {
		current := activeAnswerTails.Add(-1)
		if registry != nil {
			registry.SetGauge("sse_tails_active", nil, float64(current))
		}
	}
}

// tailAnswerStream replays persisted events until a terminal event arrives or
// the tail budget is spent. Every event is already durable, so a reconnect
// resumes from the last sequence without re-running the answer. When
// subscribeLive is true (fresh POST, requeued retry, or stream=1 from after=0)
// and Redis Pub/Sub live deltas are available, ephemeral EventDelta frames are
// streamed immediately for low time-to-first-token while DB delta rows are
// deduplicated and any lagged/dropped trailing suffix is reconciled seamlessly.
func tailAnswerStream(ctx context.Context, service *conversation.Service, principal authz.Principal, requestID string, after int, subscribeLive bool, cfg config.Config, stream *sseStream, registry *observability.Registry) {
	defer enterAnswerTail(registry)()
	poll := time.Duration(cfg.Answer.PollIntervalMS) * time.Millisecond
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	tailTimeout := time.Duration(cfg.Answer.TailTimeoutSec) * time.Second
	if tailTimeout <= 0 {
		tailTimeout = 180 * time.Second
	}
	var (
		liveDeltas         <-chan string
		stopLive           func()
		receivedLiveDeltas bool
		emittedDBDeltas    bool
		reconciledLive     bool
		dbEmittedLen       int
		lastDeltaEvent     conversation.Event
		streamedLiveText   strings.Builder
		dbDeltaText        strings.Builder
	)
	if subscribeLive {
		var ok bool
		liveDeltas, stopLive, ok = service.SubscribeLiveDeltas(ctx, principal.TenantID, requestID)
		if ok {
			defer stopLive()
		}
	}
	emitLiveChunk := func(chunk string) error {
		if chunk == "" || emittedDBDeltas {
			return nil
		}
		receivedLiveDeltas = true
		streamedLiveText.WriteString(chunk)
		return stream.emit(conversation.Event{
			EventID:   fmt.Sprintf("%s:%d", requestID, after),
			RequestID: requestID,
			Sequence:  0,
			Type:      conversation.EventDelta,
			Data:      map[string]any{"delta": chunk},
		})
	}
	drainLiveDeltas := func() bool {
		for liveDeltas != nil && !emittedDBDeltas {
			select {
			case chunk, ok := <-liveDeltas:
				if !ok {
					liveDeltas = nil
					return true
				}
				if err := emitLiveChunk(chunk); err != nil {
					return false
				}
			default:
				return true
			}
		}
		return true
	}
	emitDBDeltaChunk := func(ev conversation.Event, delta string) error {
		if delta == "" {
			return nil
		}
		return stream.emit(conversation.Event{
			EventID:   ev.EventID,
			RequestID: ev.RequestID,
			Sequence:  ev.Sequence,
			Type:      conversation.EventDelta,
			Data:      map[string]any{"delta": delta},
		})
	}
	flushUnreconciledDBDeltas := func() bool {
		if !receivedLiveDeltas || reconciledLive || dbDeltaText.Len() == 0 {
			return true
		}
		dbAll := dbDeltaText.String()
		liveAll := streamedLiveText.String()
		reconciledLive = true
		emittedDBDeltas = true
		if idx := strings.Index(dbAll, liveAll); idx >= 0 {
			matchedEnd := idx + len(liveAll)
			dbEmittedLen = len(dbAll)
			if matchedEnd < len(dbAll) {
				if err := emitDBDeltaChunk(lastDeltaEvent, dbAll[matchedEnd:]); err != nil {
					return false
				}
			}
			return true
		}
		if strings.HasPrefix(liveAll, dbAll) {
			dbEmittedLen = len(dbAll)
			return true
		}
		// If a suffix of dbAll matches a prefix of liveAll, live Pub/Sub
		// already delivered from that overlap onward; otherwise emit dbAll so
		// diverged/non-overlapping durable deltas are never silently dropped.
		if hasSuffixPrefixOverlap(dbAll, liveAll) {
			dbEmittedLen = len(dbAll)
			return true
		}
		dbEmittedLen = len(dbAll)
		return emitDBDeltaChunk(lastDeltaEvent, dbAll) == nil
	}
	deadline := time.Now().Add(tailTimeout)
	for {
		if ctx.Err() != nil {
			return
		}
		events, err := service.ReplayEvents(ctx, principal, requestID, after)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				return
			}
			_ = stream.emit(conversation.Event{RequestID: requestID, Type: conversation.EventError, Data: sseErrorData(err)})
			return
		}
		if len(events) > 0 && !drainLiveDeltas() {
			return
		}
		for _, event := range events {
			if event.Type == conversation.EventDelta {
				if !drainLiveDeltas() {
					return
				}
				chunk, _ := event.Data["delta"].(string)
				dbDeltaText.WriteString(chunk)
				lastDeltaEvent = event
				if receivedLiveDeltas {
					dbAll := dbDeltaText.String()
					if reconciledLive {
						if len(dbAll) > dbEmittedLen {
							suffix := dbAll[dbEmittedLen:]
							if err := emitDBDeltaChunk(event, suffix); err != nil {
								return
							}
							streamedLiveText.WriteString(suffix)
							dbEmittedLen = len(dbAll)
						}
						emittedDBDeltas = true
						after = event.Sequence
						continue
					}
					liveAll := streamedLiveText.String()
					switch {
					case strings.HasPrefix(dbAll, liveAll):
						if len(dbAll) > len(liveAll) {
							reconciledLive = true
							emittedDBDeltas = true
							suffix := dbAll[len(liveAll):]
							if err := emitDBDeltaChunk(event, suffix); err != nil {
								return
							}
							streamedLiveText.WriteString(suffix)
							dbEmittedLen = len(dbAll)
						}
					case strings.HasPrefix(liveAll, dbAll):
						// DB delta replay is still catching up to the live stream.
					default:
						// Pub/Sub late-subscribe missed a prefix of dbAll:
						// locate liveAll inside dbAll and switch to DB deltas
						// only once dbAll actually pulls ahead of liveAll.
						if idx := strings.Index(dbAll, liveAll); idx >= 0 {
							matchedEnd := idx + len(liveAll)
							if len(dbAll) > matchedEnd {
								reconciledLive = true
								emittedDBDeltas = true
								suffix := dbAll[matchedEnd:]
								if err := emitDBDeltaChunk(event, suffix); err != nil {
									return
								}
								streamedLiveText.WriteString(suffix)
								dbEmittedLen = len(dbAll)
							}
						}
					}
					after = event.Sequence
					continue
				}
				emittedDBDeltas = true
			} else if event.Type == conversation.EventAnswer || event.Type == conversation.EventComplete || event.Type == conversation.EventError {
				if !drainLiveDeltas() {
					return
				}
				if !flushUnreconciledDBDeltas() {
					return
				}
			}
			if err := stream.emit(event); err != nil {
				return
			}
			after = event.Sequence
			if event.Type == conversation.EventComplete || event.Type == conversation.EventError {
				return
			}
		}
		if !time.Now().Before(deadline) {
			_ = stream.emit(conversation.Event{RequestID: requestID, Type: conversation.EventError, Data: map[string]any{
				"code":    tailTimeoutCode,
				"message": "the answer is still running; reconnect to /api/v1/requests/" + requestID + "/events",
			}})
			return
		}
		timer := time.NewTimer(poll)
	waitPoll:
		for {
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			case chunk, ok := <-liveDeltas:
				if !ok {
					liveDeltas = nil
					continue
				}
				if err := emitLiveChunk(chunk); err != nil {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					return
				}
			case <-timer.C:
				break waitPoll
			}
		}
	}
}

// streamRecordedAnswer synthesizes the two terminal events when the replay
// buffer has already been purged but the answer itself is durable. Sequences
// continue after whatever the replay already emitted.
func streamRecordedAnswer(stream *sseStream, result conversation.AnswerResult, after int) {
	citations := result.Citations
	if citations == nil {
		citations = []conversation.CitationView{}
	}
	_ = stream.emit(conversation.Event{
		RequestID: result.RequestID, Sequence: after + 1, Type: conversation.EventAnswer,
		Data: map[string]any{
			"content": result.Content, "citations": citations, "status": result.Status,
			"validation": result.Validation, "evidenceChunkIds": evidenceIDs(result),
		},
	})
	_ = stream.emit(conversation.Event{
		RequestID: result.RequestID, Sequence: after + 2, Type: conversation.EventComplete,
		Data: map[string]any{
			"status": result.Status, "code": result.ErrorCode, "latencyMs": result.LatencyMS,
			"promptTokens": result.PromptTokens, "completionTokens": result.CompletionTokens,
		},
	})
}

func evidenceIDs(result conversation.AnswerResult) []string {
	ids := make([]string, 0, len(result.EvidenceSet.Items))
	for _, item := range result.EvidenceSet.Items {
		ids = append(ids, item.ChunkID)
	}
	return ids
}

// logAnswerStream keeps one summary line per tail, matching the synchronous
// handler's answer_completed log without needing the result value.
func logAnswerStream(logger *slog.Logger, requestID string, started time.Time) {
	logger.Info("answer_stream_finished", "request_id", requestID, "duration_ms", time.Since(started).Milliseconds())
}

const minSuffixPrefixOverlapRunes = 8

// hasSuffixPrefixOverlap reports whether a meaningful suffix of a equals a
// prefix of b on valid UTF-8 rune boundaries using linear-time KMP prefix
// matching. Requires at least minSuffixPrefixOverlapRunes runes of overlap (or
// exact full containment when either string is shorter) so single-character
// coincidences between disjoint attempts never drop durable DB deltas.
func hasSuffixPrefixOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ra := []rune(a)
	rb := []rune(b)
	maxLen := len(ra)
	if len(rb) < maxLen {
		maxLen = len(rb)
	}
	if maxLen == 0 {
		return false
	}
	pat := rb[:maxLen]
	txt := ra[len(ra)-maxLen:]

	pi := make([]int, maxLen)
	for i, j := 1, 0; i < maxLen; i++ {
		for j > 0 && pat[i] != pat[j] {
			j = pi[j-1]
		}
		if pat[i] == pat[j] {
			j++
		}
		pi[i] = j
	}

	j := 0
	for i := 0; i < maxLen; i++ {
		for j > 0 && txt[i] != pat[j] {
			j = pi[j-1]
		}
		if txt[i] == pat[j] {
			j++
		}
	}
	if j == 0 {
		return false
	}
	if j < minSuffixPrefixOverlapRunes && j < len(ra) && j < len(rb) {
		return false
	}
	overlap := string(pat[:j])
	return strings.HasSuffix(a, overlap) && strings.HasPrefix(b, overlap)
}
