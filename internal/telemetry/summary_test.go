package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"
)

func TestDashboardLatencyOutcomesReceiptsAndEmptyWindows(t *testing.T) {
	s, err := Open(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	start := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	scope := Filter{Root: "/project", Exact: true, Since: start, Until: start.Add(24 * time.Hour)}
	events := []Event{
		{Cwd: scope.Root, Timestamp: start, ID: "first", Harness: "codex", Backend: "m", Tier: "t", Stage: "B", Status: 200, DecisionMS: 0, TTFTMS: 10, DurationMS: 100, InputTokens: 10, CacheReadTokens: 12, OutputTokens: 3},
		{Cwd: scope.Root, Timestamp: start.Add(time.Hour), ID: "second", Harness: "codex", Backend: "m", Tier: "t", Stage: "A", Status: 404, DecisionMS: 3, TTFTMS: 20, DurationMS: 200, InputTokens: 5, Failovers: 2, DecisionFallback: true},
		{Cwd: scope.Root, Timestamp: start.Add(2 * time.Hour), ID: "00000000000000000000000000000001", Harness: "claude", Destination: "provider", Status: 503, TTFTMS: 999, DurationMS: 888},
		{Cwd: scope.Root, Timestamp: start.Add(3 * time.Hour), ID: "block", Destination: "block", Status: 403, TTFTMS: 777, DurationMS: 666, PrivacyBlocked: true},
		{Cwd: scope.Root, Timestamp: start.Add(3 * time.Hour), ID: "no-upstream-timing", Backend: "x", Stage: "sticky", Status: 302},
		{Cwd: "/project/nested", Timestamp: start, ID: "sibling", TTFTMS: 10000, DurationMS: 10000, Status: 500},
	}
	if _, err := s.persist(events); err != nil {
		t.Fatal(err)
	}
	input := int64(25)
	reads, writes, thinking := int64(11), int64(3), int64(2)
	if err = s.RecordReceipt(ctx, scope.Root, events[2].ID, NativeOutcome{Status: "complete", InputTokens: &input, CacheReadTokens: &reads, CacheWriteTokens: &writes, ThinkingTokens: &thinking, OutputTokens: &thinking}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Summary(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	d := got.Dashboard
	want := DashboardTotals{Total: 5, WithStatus: 4, OK: 1, ClientErrors: 2, NoStatus: 1, Handoffs: 1, Reported: 2, Input: 15, Cached: 10, Output: 3, Failovers: 2, Fallbacks: 1, Privacy: 1}
	if d.Totals != want {
		t.Fatalf("window counts %+v want %+v", d.Totals, want)
	}
	if got.CacheReadTokens == nil || *got.CacheReadTokens != 21 || got.CacheWriteTokens == nil || *got.CacheWriteTokens != 3 || got.ThinkingTokens == nil || *got.ThinkingTokens != 2 || got.OutputTokens != 5 {
		t.Fatalf("overview token accounting %+v", got.Counts)
	}
	if got.InputTokens != 40 || got.Errors != 2 || got.Provider != 1 {
		t.Fatalf("overview %+v", got.Counts)
	}
	if d.Latency.TTFT.Samples != 2 || *d.Latency.TTFT.P50 != 15 || *d.Latency.TTFT.P95 != 19.5 || *d.Latency.Duration.P95 != 195 {
		t.Fatalf("invalid routed latency %+v", d.Latency)
	}
	if d.Latency.Decision.Samples != 5 || *d.Latency.Decision.P50 != 0 || math.Abs(*d.Latency.Decision.P95-2.4) > 1e-10 {
		t.Fatalf("zero decision sample lost: %+v", d.Latency.Decision)
	}
	if d.Buckets[1].TTFTP95 == nil || *d.Buckets[1].TTFTP95 != 20 || d.Buckets[2].TTFTP95 != nil || d.Buckets[23].Total != 0 || d.StartMS != start.UnixMilli() || d.EndMS != scope.Until.UnixMilli() {
		t.Fatal("sparse hour bucket or window boundaries changed", d.Buckets)
	}
	if d.Groups.Backend.TotalGroups != 4 || d.Groups.Backend.Rows[0] != (BreakdownRow{Name: "m", Total: 2, Errors: 1}) {
		t.Fatalf("breakdown %+v", d.Groups.Backend)
	}
	if !slices.Contains(d.Groups.Status, Series{"handoff", 1}) || !slices.Contains(d.Groups.Stage, Series{"unlabeled", 2}) {
		t.Fatalf("missing labels %+v", d.Groups)
	}
	for k, n := range map[string]int64{"total": 18, "uncached": 5, "cached": 10, "output": 3} {
		trace := d.TokenSeries["model"][k]
		if len(trace) != 1 || trace[0].Name != "m" || trace[0].Values[0]+trace[0].Values[1] != n {
			t.Fatalf("metric %s: %+v", k, trace)
		}
	}
	empty, err := s.Summary(ctx, Filter{Root: "/empty", Exact: true, Since: scope.Since, Until: scope.Until})
	if err != nil {
		t.Fatal(err)
	}
	if empty.Dashboard.Latency.Duration.P95 != nil || empty.Dashboard.StartMS != scope.Since.UnixMilli() ||
		empty.Dashboard.EndMS != scope.Until.UnixMilli() || empty.Dashboard.TokenSeries["tier"]["cached"] == nil {
		t.Fatalf("empty window %+v", empty.Dashboard)
	}
}

func TestDashboardHistoricalMissingMeasurements(t *testing.T) {
	s, err := Open(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.ready(); err != nil {
		t.Fatal(err)
	}
	meta := `{"duration_ms":"123","decision_ms":null,"ttft_ms":0}`
	_, err = s.writerDB.Exec("INSERT INTO events(id,cwd,cwd_key,repo_root,harness,tier,stage,backend,status,timestamp,metadata) VALUES('missing','/p','/p','','','','','backend',200,1000000,?)", meta)
	if err != nil {
		t.Fatal(err)
	}
	overview, err := s.Summary(context.Background(), Filter{Root: "/p", Exact: true})
	if err != nil {
		t.Fatal(err)
	}
	d := overview.Dashboard
	if d.Latency.Decision.P50 != nil || d.Latency.Duration.P95 != nil || d.Latency.TTFT.P50 != nil || d.Totals.Reported != 0 || d.Buckets[0].OK != 1 {
		t.Fatalf("missing historical data became a sample: %+v", d)
	}
}

// A deliberately high-cardinality fixture exercises every chart over the full window.
// Reference results are calculated from the fixture generator, independently of the SQL.
func TestDashboardHundredThousandEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("large telemetry acceptance fixture")
	}
	s, err := Open(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.ready(); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	const count = 100000
	const populate = `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i+1<?)
	INSERT INTO events(id,timestamp,cwd,cwd_key,repo_root,harness,tier,stage,backend,status,metadata)
	SELECT printf('%032x',i+1),?+i*1000000,'/work','/work','','h'||(i%11),'t'||(i%9),
		CASE i%3 WHEN 0 THEN 'A' WHEN 1 THEN 'B' ELSE 'sticky' END,
		CASE WHEN i%10 IN (0,3) THEN '' ELSE 'm'||(i%31) END,
		CASE i%10 WHEN 0 THEN 0 WHEN 1 THEN 503 WHEN 2 THEN 429 WHEN 3 THEN 403 ELSE 200 END,
		json_object('id',printf('%032x',i+1),'decision_ms',i%40,'duration_ms',i%200+1,'ttft_ms',i%77+1,
			'input_tokens',CASE WHEN i%10 IN (0,3) THEN 0 ELSE i%62+2 END,
			'cache_read_tokens',CASE WHEN i%10 IN (0,3) THEN 0 ELSE i%23 END,
			'output_tokens',CASE WHEN i%10 IN (0,3) THEN 0 ELSE i%17 END,
			'destination',CASE i%10 WHEN 0 THEN 'provider' WHEN 3 THEN 'block' ELSE 'local' END,
			'failovers',CASE WHEN i%15=0 THEN 2 ELSE 0 END,'decision_fallback',json(CASE WHEN i%11=0 THEN 'true' ELSE 'false' END),
			'privacy_blocked',json(CASE WHEN i%10=3 THEN 'true' ELSE 'false' END))
	FROM n`
	if _, err = s.writerDB.Exec(populate, count, start.UnixNano()); err != nil {
		t.Fatal(err)
	}
	scope := Filter{Root: "/work", Exact: true, Since: start, Until: start.Add(count * time.Millisecond)}
	began := time.Now()
	got, err := s.Summary(context.Background(), scope)
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(began)
	page, err := s.Page(context.Background(), scope, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 50 || page.Next == "" {
		t.Fatal("first trace page did not stop at 50")
	}
	d := got.Dashboard
	if d.Totals.Total != count || d.Totals.Handoffs != 10000 || d.Totals.WithStatus != 90000 || d.Totals.ClientErrors != 20000 || d.Totals.ServerErrors != 10000 || d.Totals.OK != 60000 {
		t.Fatalf("outcomes %+v", d.Totals)
	}
	if d.Groups.Harness.TotalGroups != 11 || len(d.Groups.Harness.Rows) != 8 || d.Groups.Backend.TotalGroups != 33 || len(d.Groups.Backend.Rows) != 8 || len(d.Groups.Tier) != 6 || len(d.Groups.Stage) != 3 {
		t.Fatalf("unbounded or missing breakdown %+v", d.Groups)
	}
	var totals [chartBuckets]DashboardTotals
	var duration [chartBuckets][]float64
	var allDur []float64
	for i := 0; i < count; i++ {
		idx := i * chartBuckets / count
		b := &totals[idx]
		b.Total++
		if i%15 == 0 {
			b.Failovers += 2
		}
		if i%11 == 0 {
			b.Fallbacks++
		}
		if i%10 == 0 {
			b.Handoffs++
			continue
		}
		b.WithStatus++
		switch i % 10 {
		case 1:
			b.ServerErrors++
		case 2, 3:
			b.ClientErrors++
		default:
			b.OK++
		}
		if i%10 == 3 {
			b.Privacy++
			continue
		}
		b.Reported++
		b.Input += int64(i%62 + 2)
		b.Cached += int64(min(i%62+2, i%23))
		b.Output += int64(i % 17)
		v := float64(i%200 + 1)
		duration[idx] = append(duration[idx], v)
		allDur = append(allDur, v)
	}
	percentile := func(data []float64, p float64) float64 {
		slices.Sort(data)
		idx := float64(len(data)-1) * p
		lo := int(idx)
		hi := int(math.Ceil(idx))
		return data[lo] + (data[hi]-data[lo])*(idx-float64(lo))
	}
	for i, want := range totals {
		b := d.Buckets[i]
		if b.DashboardTotals != want || b.DurationP95 == nil || math.Abs(*b.DurationP95-percentile(duration[i], .95)) > 1e-7 {
			t.Fatalf("bucket %d %+v want counts %+v and p95 %v", i, b, want, percentile(duration[i], .95))
		}
		for _, group := range []string{"tier", "model"} {
			for metric, wanted := range map[string]int64{"total": want.Input + want.Output, "uncached": want.Input - want.Cached, "cached": want.Cached, "output": want.Output} {
				series := d.TokenSeries[group][metric]
				if len(series) != 6 || !series[5].Other {
					t.Fatalf("unbounded groups for %s/%s", group, metric)
				}
				var sum int64
				for _, line := range series {
					sum += line.Values[i]
				}
				if sum != wanted {
					t.Fatalf("bucket %d %s/%s got %d want %d", i, group, metric, sum, wanted)
				}
			}
		}
	}
	if d.Latency.Duration.Samples != 80000 || math.Abs(*d.Latency.Duration.P95-percentile(allDur, .95)) > 1e-7 {
		t.Fatalf("wrong global latency %+v", d.Latency.Duration)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > 80000 {
		t.Fatalf("window response grew to %d bytes", len(data))
	}
	t.Logf("100,000 events, 50-row trace page, %d-byte chart summary, aggregation %v", len(data), elapsed)
}

func TestTokenRankChangesWithMetricAndRetainsNamedOther(t *testing.T) {
	s, err := Open(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Now().UTC()
	var data []Event
	for i := 0; i < 8; i++ {
		name := fmt.Sprintf("m%d", i)
		if i == 0 {
			name = "other"
		}
		data = append(data, Event{Cwd: "/w", Timestamp: start, ID: name, Backend: name, Tier: name, Status: 200, InputTokens: 10 - i, CacheReadTokens: i, OutputTokens: i, DurationMS: float64(i)})
	}
	if _, err = s.persist(data); err != nil {
		t.Fatal(err)
	}
	res, err := s.Summary(context.Background(), Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{"model", "tier"} {
		m := res.Dashboard.TokenSeries[g]
		if len(m["uncached"]) != 6 || m["uncached"][0].Name != "other" || m["uncached"][0].Other || m["uncached"][5].Name != "other" || !m["uncached"][5].Other || m["output"][0].Name != "m7" {
			t.Fatalf("wrong named/ranked group %+v", m)
		}
	}
}

func TestConcurrentDashboardReadersAndSnapshotCleanup(t *testing.T) {
	s, err := Open(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	stamp := time.Now().UTC()
	var fixtures []Event
	for i := 0; i < 60; i++ {
		fixtures = append(fixtures, Event{ID: fmt.Sprint(i), Cwd: fmt.Sprintf("/work/%d", i%3), Timestamp: stamp, Status: 200, Backend: "m", DurationMS: float64(i + 1)})
	}
	if _, err = s.persist(fixtures); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		scope := Filter{Root: fmt.Sprintf("/work/%d", i%3), Exact: true}
		go func() {
			res, e := s.Summary(ctx, scope)
			if e == nil && (res.Total != 20 || res.Dashboard.Totals.Total != 20) {
				e = fmt.Errorf("unexpected totals %d/%d", res.Total, res.Dashboard.Totals.Total)
			}
			results <- e
		}()
	}
	if _, err = s.persist([]Event{{ID: "concurrent", Cwd: "/other", Timestamp: stamp, Status: 200}}); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		if e := <-results; e != nil {
			t.Fatal(e)
		}
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if _, e := s.Summary(canceled, Filter{}); e == nil {
		t.Fatal("ignored cancellation")
	}
	res, e := s.Summary(ctx, Filter{})
	if e != nil || res.Total != 61 {
		t.Fatalf("read connection left in a stale snapshot: %d %v", res.Total, e)
	}
}
