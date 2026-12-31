package observability

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestLabelsProducesStableMetricKeys(t *testing.T) {
	registry := New()
	registry.Inc("http_requests_total", Labels("status", "200", "method", "GET"))
	registry.Inc("http_requests_total", Labels("method", "GET", "status", "200"))
	registry.Inc("http_requests_total", Labels("method", "POST", "status", "500"))

	snapshot := registry.Snapshot()
	counters := snapshot["counters"].(map[string]int64)
	if counters["http_requests_total{method=GET,status=200}"] != 2 {
		t.Fatalf("label order must not split a metric: %#v", counters)
	}
	if counters["http_requests_total{method=POST,status=500}"] != 1 {
		t.Fatalf("distinct labels must stay distinct: %#v", counters)
	}
}

func TestObserveAggregatesCountSumMaxAndAverage(t *testing.T) {
	registry := New()
	registry.Observe("retrieval_duration_ms", 10*time.Millisecond, nil)
	registry.Observe("retrieval_duration_ms", 30*time.Millisecond, nil)

	raw, err := json.Marshal(registry.Snapshot()["timings"])
	if err != nil {
		t.Fatalf("snapshot must be JSON encodable: %v", err)
	}
	var timings map[string]Timing
	if err := json.Unmarshal(raw, &timings); err != nil {
		t.Fatalf("decode timings: %v", err)
	}
	timing := timings["retrieval_duration_ms"]
	if timing.Count != 2 || timing.SumMS != 40 || timing.MaxMS != 30 {
		t.Fatalf("timing = %+v, want count=2 sum=40 max=30", timing)
	}
	// Cumulative fixed buckets: 1,5,10,25,50,100,250,500,1000,2500,5000,10000.
	for index, want := range map[int]int64{2: 1, 3: 1, 4: 2, 11: 2} {
		if timing.Buckets[index] != want {
			t.Fatalf("bucket %d = %d, want %d (buckets: %v)", index, timing.Buckets[index], want, timing.Buckets)
		}
	}
	if _, ok := registry.Snapshot()["startedAt"]; !ok {
		t.Fatal("snapshot must expose the collection start time")
	}
}

func TestWritePrometheusRendersCountersAndTimings(t *testing.T) {
	registry := New()
	registry.Inc("ingestion_stage_total", Labels("stage", "embed", "result", "success"))
	registry.Observe("retrieval_duration_ms", 10*time.Millisecond, nil)
	registry.Observe("retrieval_duration_ms", 30*time.Millisecond, nil)

	var buffer bytes.Buffer
	if err := registry.WritePrometheus(&buffer); err != nil {
		t.Fatalf("write prometheus: %v", err)
	}
	output := buffer.String()
	for _, fragment := range []string{
		"# TYPE ingestion_stage_total counter",
		`ingestion_stage_total{result="success",stage="embed"} 1`,
		"# TYPE retrieval_duration_ms histogram",
		`retrieval_duration_ms_bucket{le="25"} 1`,
		`retrieval_duration_ms_bucket{le="50"} 2`,
		`retrieval_duration_ms_bucket{le="+Inf"} 2`,
		"retrieval_duration_ms_count 2",
		"retrieval_duration_ms_sum 40",
		"# TYPE retrieval_duration_ms_max gauge",
		"retrieval_duration_ms_max 30",
	} {
		if !strings.Contains(output, fragment) {
			t.Fatalf("prometheus output is missing %q:\n%s", fragment, output)
		}
	}
	if strings.Contains(output, "# TYPE retrieval_duration_ms summary") {
		t.Fatalf("timings must no longer be exported as summaries:\n%s", output)
	}
}

func TestGaugesRenderLatestValue(t *testing.T) {
	registry := New()
	labels := Labels("queue", "ingestion", "state", "pending")
	registry.SetGauge("queue_depth", labels, 3)
	registry.SetGauge("queue_depth", labels, 1)
	registry.SetGauge("projection_lag_seconds", nil, 42.5)

	gauges := registry.Snapshot()["gauges"].(map[string]float64)
	if gauges["queue_depth{queue=ingestion,state=pending}"] != 1 {
		t.Fatalf("gauges must keep the latest value: %#v", gauges)
	}

	var buffer bytes.Buffer
	if err := registry.WritePrometheus(&buffer); err != nil {
		t.Fatalf("write prometheus: %v", err)
	}
	output := buffer.String()
	for _, fragment := range []string{
		"# TYPE queue_depth gauge",
		`queue_depth{queue="ingestion",state="pending"} 1`,
		"# TYPE projection_lag_seconds gauge",
		"projection_lag_seconds 42.5",
	} {
		if !strings.Contains(output, fragment) {
			t.Fatalf("prometheus output is missing %q:\n%s", fragment, output)
		}
	}
}

func TestDefaultRegistryIsProcessWide(t *testing.T) {
	Default().Inc("m4_test_counter", nil)
	Default().Inc("m4_test_counter", nil)
	if Default().Snapshot()["counters"].(map[string]int64)["m4_test_counter"] != 2 {
		t.Fatal("Default must return the shared registry")
	}
}

func TestWritePrometheusExpositionValidWithMultiLabelHistogramsAndEscaping(t *testing.T) {
	registry := New()
	// Multiple label sets on the same histogram family, plus overlapping metric
	// prefix names (api_latency_ms vs api_latency_ms_extra) and special label chars.
	registry.Observe("api_latency_ms", 12*time.Millisecond, Labels("route", "/v1/search"))
	registry.Observe("api_latency_ms", 45*time.Millisecond, Labels("route", "/v1/chat"))
	registry.Observe("api_latency_ms", 80*time.Millisecond, Labels("route", "a,b\"c\\d\ne"))
	registry.Observe("api_latency_ms_extra", 5*time.Millisecond, nil)
	registry.Inc("req_total", nil)
	registry.Inc("req_total", Labels("status", "200"))
	registry.Inc("req_total_extra", nil)

	var buf bytes.Buffer
	if err := registry.WritePrometheus(&buf); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	output := buf.String()

	// Validate Prometheus text exposition invariants:
	// 1. Each # TYPE <family> appears at most once.
	// 2. All samples for a family appear contiguously with no other # TYPE or
	//    family interleaved between them (especially _max gauges must not
	//    interleave mid-histogram).
	// 3. Special characters in label values are properly escaped and never break lines.
	seenTypes := map[string]string{}
	closedFamilies := map[string]bool{}
	currentFamily := ""

	sampleFamily := func(metricName string) string {
		for _, suffix := range []string{"_bucket", "_count", "_sum"} {
			if base, ok := strings.CutSuffix(metricName, suffix); ok {
				if seenTypes[base] == "histogram" {
					return base
				}
			}
		}
		return metricName
	}

	for lineNo, rawLine := range strings.Split(strings.TrimRight(output, "\n"), "\n") {
		if rawLine == "" {
			continue
		}
		if strings.HasPrefix(rawLine, "# TYPE ") {
			parts := strings.Fields(rawLine)
			if len(parts) != 4 {
				t.Fatalf("line %d: malformed TYPE line: %q", lineNo+1, rawLine)
			}
			family, typ := parts[2], parts[3]
			if prev, dup := seenTypes[family]; dup {
				t.Fatalf("line %d: duplicate # TYPE for %s (prev=%s):\n%s", lineNo+1, family, prev, output)
			}
			if currentFamily != "" && currentFamily != family {
				closedFamilies[currentFamily] = true
			}
			seenTypes[family] = typ
			currentFamily = family
			continue
		}
		nameEnd := strings.IndexAny(rawLine, "{ ")
		if nameEnd <= 0 {
			t.Fatalf("line %d: malformed sample line: %q", lineNo+1, rawLine)
		}
		metricName := rawLine[:nameEnd]
		family := sampleFamily(metricName)
		if closedFamilies[family] {
			t.Fatalf("line %d: sample %q interleaved after family %q was closed:\n%s", lineNo+1, rawLine, family, output)
		}
		if currentFamily != "" && family != currentFamily {
			t.Fatalf("line %d: sample %q belongs to family %q while inside %q:\n%s", lineNo+1, rawLine, family, currentFamily, output)
		}
	}

	// Verify escaped special characters rendered cleanly in one label value.
	wantEscaped := `api_latency_ms_count{route="a,b\"c\\d\ne"} 1`
	if !strings.Contains(output, wantEscaped) {
		t.Fatalf("missing properly escaped label line %q in:\n%s", wantEscaped, output)
	}
	// Verify all three _max samples appear after the histogram family.
	if idxHist, idxMax := strings.Index(output, "# TYPE api_latency_ms histogram"), strings.Index(output, "# TYPE api_latency_ms_max gauge"); idxHist < 0 || idxMax <= idxHist {
		t.Fatalf("expected histogram before _max gauge, idxHist=%d idxMax=%d", idxHist, idxMax)
	}
	lastHistSum := strings.LastIndex(output, "api_latency_ms_sum{")
	firstMaxType := strings.Index(output, "# TYPE api_latency_ms_max gauge")
	if lastHistSum > firstMaxType {
		t.Fatalf("histogram samples were interleaved after # TYPE api_latency_ms_max gauge:\n%s", output)
	}
}

func TestCollisionFreeMetricKeyAndSafeRounding(t *testing.T) {
	// 1. Distinct label maps with embedded commas and equals signs must never collide.
	reg := New()
	reg.Inc("collision_test_total", Labels("a", "1,b=2"))
	reg.Add("collision_test_total", 4, Labels("a", "1", "b", "2"))
	reg.SetGauge("collision_gauge", Labels("a", "1,b=2"), -1.2346)
	reg.SetGauge("collision_gauge", Labels("a", "1", "b", "2"), 1e18)

	var buf bytes.Buffer
	if err := reg.WritePrometheus(&buf); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		`collision_test_total{a="1,b=2"} 1`,
		`collision_test_total{a="1",b="2"} 4`,
		`collision_gauge{a="1,b=2"} -1.235`,
		`collision_gauge{a="1",b="2"} 1e+18`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("prometheus output missing %q:\n%s", want, out)
		}
	}

	// Snapshot must keep both series distinct as well.
	snap := reg.Snapshot()
	counters := snap["counters"].(map[string]int64)
	if len(counters) != 2 {
		t.Fatalf("expected 2 distinct counter series in Snapshot, got %#v", counters)
	}

	// 2. round() handles negative values, huge magnitudes (no int64 overflow), NaN, and Inf safely.
	if got := round(-1.2346); got != -1.235 {
		t.Fatalf("round(-1.2346) = %v, want -1.235", got)
	}
	if got := round(-1.2344); got != -1.234 {
		t.Fatalf("round(-1.2344) = %v, want -1.234", got)
	}
	if got := round(-0.0001); got != 0 || math.Signbit(got) {
		t.Fatalf("round(-0.0001) = %v (signbit=%t), want +0", got, math.Signbit(got))
	}
	if got := round(1e18); got != 1e18 || got < 0 {
		t.Fatalf("round(1e18) overflowed: got %v", got)
	}
	if !math.IsNaN(round(math.NaN())) {
		t.Fatal("round(NaN) must remain NaN")
	}
	if !math.IsInf(round(math.Inf(1)), 1) {
		t.Fatal("round(+Inf) must remain +Inf")
	}

	// 3. Add ignores negative increments and saturates without signed overflow.
	reg.Add("overflow_counter", -5, nil)
	reg.Add("overflow_counter", math.MaxInt64-2, nil)
	reg.Add("overflow_counter", 10, nil)
	if got := reg.Snapshot()["counters"].(map[string]int64)["overflow_counter"]; got != math.MaxInt64 {
		t.Fatalf("expected saturated MaxInt64 counter, got %d", got)
	}
}

func TestRegistryCardinalityCapBoundsMemoryAndExposesOverflow(t *testing.T) {
	reg := NewWithMaxSeries(5)
	for i := 0; i < 5; i++ {
		reg.Inc("req_total", Labels("route", string(rune('a'+i))))
	}
	if reg.DroppedSeries() != 0 {
		t.Fatalf("expected 0 dropped series at cap, got %d", reg.DroppedSeries())
	}

	// Existing series continues updating without incrementing dropped count.
	reg.Inc("req_total", Labels("route", "a"))
	if reg.DroppedSeries() != 0 {
		t.Fatalf("existing series must not count as dropped, got %d", reg.DroppedSeries())
	}

	// High-cardinality labels on a known metric fold into {_overflow="true"}.
	for i := 0; i < 50; i++ {
		reg.Inc("req_total", Labels("route", "extra-"+string(rune('0'+i%10))+"-"+strings.Repeat("x", i%7+1)+string(rune('a'+i%26))))
	}
	if reg.DroppedSeries() != 50 {
		t.Fatalf("expected 50 dropped series for label explosion, got %d", reg.DroppedSeries())
	}

	// High-cardinality brand-new metric names are dropped completely with zero map growth.
	for i := 0; i < 50; i++ {
		reg.Inc("unbounded_metric_"+strings.Repeat("z", i+1), nil)
	}
	if reg.DroppedSeries() != 100 {
		t.Fatalf("expected 100 dropped series total, got %d", reg.DroppedSeries())
	}

	reg.mu.Lock()
	seriesCount := len(reg.series)
	reg.mu.Unlock()
	if seriesCount > 6 {
		t.Fatalf("registry series map grew beyond cap + 1 overflow bucket: len=%d", seriesCount)
	}

	snapCounters := reg.Snapshot()["counters"].(map[string]int64)
	if snapCounters[`req_total{_overflow=true}`] != 50 {
		t.Fatalf("expected req_total overflow bucket = 50, got %#v", snapCounters)
	}
	if snapCounters[overflowDroppedMetric] != 100 {
		t.Fatalf("expected %s = 100, got %#v", overflowDroppedMetric, snapCounters)
	}

	var buf bytes.Buffer
	if err := reg.WritePrometheus(&buf); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		`req_total{_overflow="true"} 50`,
		"# TYPE observability_series_dropped_total counter",
		"observability_series_dropped_total 100",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("prometheus output missing %q:\n%s", want, out)
		}
	}
}
