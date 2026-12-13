package telemetry

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"time"
)

type Counts struct {
	Total            int64  `json:"total"`
	Provider         int64  `json:"provider"`
	Local            int64  `json:"local"`
	Blocked          int64  `json:"blocked"`
	Errors           int64  `json:"errors"`
	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CacheReadTokens  *int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens *int64 `json:"cache_write_tokens,omitempty"`
	ThinkingTokens   *int64 `json:"thinking_tokens,omitempty"`
}
type Bucket struct {
	Time time.Time `json:"time"`
	Counts
}
type Series struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
}
type Latency struct {
	P50 float64 `json:"p50_ms"`
	P95 float64 `json:"p95_ms"`
}
type Summary struct {
	Counts
	Dashboard Dashboard `json:"dashboard"`
	Latency   Latency   `json:"latency"`
	Buckets   []Bucket  `json:"buckets"`
	Models    []Series  `json:"top_models"`
	Harnesses []Series  `json:"harnesses"`
	WorkTypes []Series  `json:"work_types"`
}
type TracePage struct {
	Events []Event `json:"events"`
	Next   string  `json:"next,omitempty"`
}

func exactWhere(f Filter) (string, []any) {
	w, args := f.where()
	if f.Exact && f.Root != "" {
		w += " AND cwd = ?"
		args = append(args, f.Root)
	}
	return w, args
}
func appendPredicate(w, condition string) string {
	if w == "" {
		return " WHERE " + condition
	}
	return w + " AND " + condition
}
func encodeCursor(n, row int64) string {
	var data [16]byte
	binary.BigEndian.PutUint64(data[:8], uint64(n))
	binary.BigEndian.PutUint64(data[8:], uint64(row))
	return base64.RawURLEncoding.EncodeToString(data[:])
}
func decodeCursor(s string) (int64, int64, error) {
	b, e := base64.RawURLEncoding.DecodeString(s)
	if e != nil || len(b) != 16 {
		return 0, 0, errors.New("invalid trace cursor")
	}
	row := int64(binary.BigEndian.Uint64(b[8:]))
	if row <= 0 {
		return 0, 0, errors.New("invalid trace cursor")
	}
	return int64(binary.BigEndian.Uint64(b[:8])), row, nil
}

func (s *Store) Page(ctx context.Context, f Filter, after string, limit int) (TracePage, error) {
	page := TracePage{Events: []Event{}}
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 250 {
		return page, errors.New("trace limit must be 1 to 250")
	}
	w, args := exactWhere(f)
	if after != "" {
		n, row, e := decodeCursor(after)
		if e != nil {
			return page, e
		}
		w = appendPredicate(w, "(timestamp,rowid) < (?,?)")
		args = append(args, n, row)
	}
	if err := s.ready(); err != nil {
		return page, err
	}
	// Limit the indexed read before joining receipt metadata.
	q := "SELECT p.timestamp,p.pos,CASE WHEN n.metadata IS NULL THEN p.metadata ELSE json_set(CAST(p.metadata AS TEXT),'$.native',json(n.metadata)) END FROM (SELECT timestamp,rowid AS pos,id,cwd,metadata FROM events" + w + " ORDER BY timestamp DESC,rowid DESC LIMIT ?) AS p LEFT JOIN native_receipts AS n ON n.id=p.id AND n.cwd=p.cwd ORDER BY p.timestamp DESC,p.pos DESC"
	rows, e := s.db.QueryContext(ctx, q, append(args, limit+1)...)
	if e != nil {
		return page, e
	}
	defer rows.Close()
	var lastTime, lastRow int64
	for rows.Next() {
		var ts, row int64
		var data []byte
		if e = rows.Scan(&ts, &row, &data); e != nil {
			return page, e
		}
		if len(page.Events) == limit {
			page.Next = encodeCursor(lastTime, lastRow)
			break
		}
		var ev Event
		if e = json.Unmarshal(data, &ev); e != nil {
			return page, e
		}
		if f.Exact {
			ev.RepoRoot = ""
		}
		page.Events = append(page.Events, ev)
		lastTime, lastRow = ts, row
	}
	return page, rows.Err()
}

const chartBuckets = 24

type DashboardTotals struct {
	Total        int64 `json:"total"`
	WithStatus   int64 `json:"with_status"`
	OK           int64 `json:"ok"`
	ClientErrors int64 `json:"client_errors"`
	ServerErrors int64 `json:"server_errors"`
	NoStatus     int64 `json:"no_status"`
	Handoffs     int64 `json:"handoffs"`
	Reported     int64 `json:"reported"`
	Input        int64 `json:"input"`
	Cached       int64 `json:"cached"`
	Output       int64 `json:"output"`
	Failovers    int64 `json:"failovers"`
	Fallbacks    int64 `json:"fallbacks"`
	Privacy      int64 `json:"privacy"`
}

type DashboardBucket struct {
	DashboardTotals
	TTFTP95     *float64 `json:"ttft_p95_ms"`
	DurationP95 *float64 `json:"duration_p95_ms"`
}

type Quantiles struct {
	Samples int64    `json:"samples"`
	P50     *float64 `json:"p50_ms"`
	P95     *float64 `json:"p95_ms"`
}

type DashboardLatency struct {
	Decision Quantiles `json:"decision"`
	TTFT     Quantiles `json:"ttft"`
	Duration Quantiles `json:"duration"`
}

type BreakdownRow struct {
	Name     string `json:"name"`
	Total    int64  `json:"total"`
	Errors   int64  `json:"errors"`
	Handoffs int64  `json:"handoffs"`
}

type Breakdown struct {
	TotalGroups int            `json:"total_groups"`
	Rows        []BreakdownRow `json:"rows"`
}

type DashboardGroups struct {
	Harness Breakdown `json:"harness"`
	Backend Breakdown `json:"backend"`
	Status  []Series  `json:"status"`
	Tier    []Series  `json:"tier"`
	Stage   []Series  `json:"stage"`
}

type TokenSeries struct {
	Name   string              `json:"name"`
	Other  bool                `json:"other"`
	Values [chartBuckets]int64 `json:"values"`
}

type Dashboard struct {
	StartMS     int64                               `json:"start_ms"`
	EndMS       int64                               `json:"end_ms"`
	Totals      DashboardTotals                     `json:"totals"`
	Latency     DashboardLatency                    `json:"latency"`
	Buckets     [chartBuckets]DashboardBucket       `json:"buckets"`
	Groups      DashboardGroups                     `json:"groups"`
	TokenSeries map[string]map[string][]TokenSeries `json:"token_series"`
}

func emptySummary() Summary {
	out := Summary{Buckets: []Bucket{}, Models: []Series{}, Harnesses: []Series{}, WorkTypes: []Series{}}
	d := &out.Dashboard
	d.Groups = DashboardGroups{
		Harness: Breakdown{Rows: []BreakdownRow{}}, Backend: Breakdown{Rows: []BreakdownRow{}},
		Status: []Series{}, Tier: []Series{}, Stage: []Series{},
	}
	d.TokenSeries = make(map[string]map[string][]TokenSeries, 2)
	for _, group := range []string{"model", "tier"} {
		d.TokenSeries[group] = map[string][]TokenSeries{"total": {}, "cached": {}, "uncached": {}, "output": {}}
	}
	return out
}

// Materialize compact scalar columns once in SQLite's connection-local temporary database.
// The read transaction pins one WAL snapshot. Rolling it back removes the temporary table,
// including on cancellation. Native receipts enrich the overview; gateway charts use only
// measurements observed at the gateway.
func (s *Store) Summary(ctx context.Context, f Filter) (Summary, error) {
	out := emptySummary()
	if err := s.ready(); err != nil {
		return out, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	where, args := exactWhere(f)
	var low, high sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT min(timestamp),max(timestamp) FROM events"+where, args...).Scan(&low, &high); err != nil {
		return out, err
	}
	d := &out.Dashboard
	if low.Valid {
		d.StartMS = time.Unix(0, low.Int64).UnixMilli()
		d.EndMS = time.Unix(0, high.Int64).UnixMilli()
	}
	if !f.Since.IsZero() {
		d.StartMS = f.Since.UnixMilli()
		if !high.Valid {
			d.EndMS = d.StartMS
		}
	}
	if !f.Until.IsZero() {
		d.EndMS = f.Until.UnixMilli()
		if !low.Valid && f.Since.IsZero() {
			d.StartMS = d.EndMS
		}
	}
	if !low.Valid {
		return out, nil
	}

	// rowid order resolves tied rank totals the way the newest-first trace list does.
	q := `CREATE TEMP TABLE hr_dashboard_scope AS
	WITH matching AS (
		SELECT id,cwd,rowid AS occurrence,timestamp,harness,tier,stage,backend,status,metadata FROM events` + where + `
	), source AS MATERIALIZED (
		SELECT e.timestamp,e.occurrence,e.harness,e.tier,e.stage,e.backend,e.status,
			jsonb(CAST(e.metadata AS TEXT)) AS j,n.metadata AS receipt
		FROM matching e LEFT JOIN native_receipts n ON n.id=e.id AND n.cwd=e.cwd
	), fields AS (
		SELECT *, coalesce(j->>'$.destination','') AS dest,
			coalesce(j->>'$.input_tokens',0) AS input,
			coalesce(j->>'$.cache_read_tokens',0) AS raw_cache,
			coalesce(j->>'$.output_tokens',0) AS output,
			j->>'$.decision_ms' AS dec, j->>'$.ttft_ms' AS ttft_raw, j->>'$.duration_ms' AS duration_raw
		FROM source
	)
	SELECT timestamp,row_number() OVER(ORDER BY timestamp DESC,occurrence DESC) AS ord,
		min(23,max(0,((timestamp/1000000-(timestamp<0 AND timestamp%1000000<>0))-?)*24/?)) AS bucket,
		harness,tier,stage,backend,status,dest,
		coalesce(nullif(backend,''),j->>'$.selected_model','') AS selected,
		coalesce(j->>'$.work_type','') AS work_type,
		CASE WHEN dest='provider' THEN 'native provider' WHEN dest='block' AND backend='' THEN 'blocked by policy'
			ELSE coalesce(nullif(backend,''),'unrouted') END AS backend_label,
		CASE WHEN dest='provider' THEN 'handoff' WHEN status BETWEEN 100 AND 599 THEN CAST(status AS TEXT) ELSE 'none' END AS status_label,
		CASE WHEN dest='provider' THEN 4 WHEN status BETWEEN 200 AND 299 THEN 0 WHEN status BETWEEN 400 AND 499 THEN 1
			WHEN status BETWEEN 500 AND 599 THEN 2 ELSE 3 END AS outcome,
		dest<>'provider' AND status BETWEEN 100 AND 599 AS observed,
		input, min(input,raw_cache) AS cached, output, input+raw_cache+output>0 AS reported,
		coalesce(receipt->>'$.input_tokens',j->>'$.native.input_tokens',input) AS all_input,
		coalesce(receipt->>'$.output_tokens',j->>'$.native.output_tokens',output) AS all_output,
        coalesce(receipt->>'$.cache_read_tokens',j->>'$.native.cache_read_tokens',CASE WHEN raw_cache>0 THEN min(input,raw_cache) END) AS all_reads,
        coalesce(receipt->>'$.cache_write_tokens',j->>'$.native.cache_write_tokens') AS all_writes,
        coalesce(receipt->>'$.thinking_tokens',j->>'$.native.thinking_tokens') AS all_thinking,
		coalesce(j->>'$.failovers',0) AS failovers, coalesce(j->>'$.decision_fallback',0) AS fallbacks,
		coalesce(j->>'$.privacy_blocked',0) AS privacy,
		CASE WHEN typeof(dec) IN ('integer','real') AND dec>=0 THEN dec END AS decision,
		CASE WHEN dest<>'provider' AND backend<>'' AND typeof(ttft_raw) IN ('integer','real') AND ttft_raw>0 THEN ttft_raw END AS ttft,
		CASE WHEN dest<>'provider' AND backend<>'' AND typeof(duration_raw) IN ('integer','real') AND duration_raw>0 THEN duration_raw END AS duration
	FROM fields`
	if _, err = tx.ExecContext(ctx, q, append(args, d.StartMS, max(int64(1), d.EndMS-d.StartMS))...); err != nil {
		return out, err
	}

	if err = totalsAndBuckets(ctx, tx, &out, low.Int64, high.Int64); err != nil {
		return out, err
	}
	if err = latencySummary(ctx, tx, d); err != nil {
		return out, err
	}
	if d.Latency.Duration.Samples > 0 {
		out.Latency = Latency{P50: *d.Latency.Duration.P50, P95: *d.Latency.Duration.P95}
	}
	if err = dashboardGroups(ctx, tx, &out); err != nil {
		return out, err
	}
	if d.Totals.Reported > 0 {
		for _, group := range []string{"model", "tier"} {
			if err = tokenGroups(ctx, tx, d.TokenSeries[group], group); err != nil {
				return out, err
			}
		}
	}
	return out, nil
}

func scanRows(ctx context.Context, tx *sql.Tx, q string, args []any, scan func(*sql.Rows) error) error {
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err = scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Preserve absence for windows with no measured breakdown.
func addReported(total **int64, n *int64) {
	if n == nil {
		return
	}
	if *total == nil {
		*total = new(int64)
	}
	**total += *n
}

func totalsAndBuckets(ctx context.Context, tx *sql.Tx, out *Summary, low, high int64) error {
	step := max(int64(time.Second), (high-low)/96+1)
	q := `SELECT (timestamp-?)/? AS b,count(*),sum(dest='provider'),sum(dest='local'),sum(privacy),sum(outcome IN (1,2)),
		sum(all_input),sum(all_output),sum(all_reads),sum(all_writes),sum(all_thinking) FROM hr_dashboard_scope GROUP BY b ORDER BY b`
	err := scanRows(ctx, tx, q, []any{low, step}, func(rows *sql.Rows) error {
		var idx int64
		var b Bucket
		if err := rows.Scan(&idx, &b.Total, &b.Provider, &b.Local, &b.Blocked, &b.Errors, &b.InputTokens, &b.OutputTokens, &b.CacheReadTokens, &b.CacheWriteTokens, &b.ThinkingTokens); err != nil {
			return err
		}
		b.Time = time.Unix(0, low+idx*step).UTC()
		out.Buckets = append(out.Buckets, b)
		out.Total += b.Total
		out.Provider += b.Provider
		out.Local += b.Local
		out.Blocked += b.Blocked
		out.Errors += b.Errors
		out.InputTokens += b.InputTokens
		out.OutputTokens += b.OutputTokens
		addReported(&out.CacheReadTokens, b.CacheReadTokens)
		addReported(&out.CacheWriteTokens, b.CacheWriteTokens)
		addReported(&out.ThinkingTokens, b.ThinkingTokens)
		return nil
	})
	if err != nil {
		return err
	}
	q = `WITH counts AS (
		SELECT bucket,count(*) AS n,sum(observed) AS code,sum(outcome=0) AS ok,sum(outcome=1) AS client,sum(outcome=2) AS server,
			sum(outcome=3) AS none,sum(outcome=4) AS handoff,sum(reported) AS reported,sum(input) AS input,sum(cached) AS cached,
			sum(output) AS output,sum(failovers) AS failovers,sum(fallbacks) AS fallbacks,sum(privacy) AS privacy
		FROM hr_dashboard_scope GROUP BY bucket
	) SELECT * FROM counts UNION ALL
		SELECT -1,sum(n),sum(code),sum(ok),sum(client),sum(server),sum(none),sum(handoff),sum(reported),sum(input),
			sum(cached),sum(output),sum(failovers),sum(fallbacks),sum(privacy) FROM counts`
	return scanRows(ctx, tx, q, nil, func(rows *sql.Rows) error {
		var i int
		var x DashboardTotals
		err := rows.Scan(&i, &x.Total, &x.WithStatus, &x.OK, &x.ClientErrors, &x.ServerErrors, &x.NoStatus, &x.Handoffs, &x.Reported,
			&x.Input, &x.Cached, &x.Output, &x.Failovers, &x.Fallbacks, &x.Privacy)
		if err != nil {
			return err
		}
		if i < 0 {
			out.Dashboard.Totals = x
		} else {
			out.Dashboard.Buckets[i].DashboardTotals = x
		}
		return nil
	})
}

// SQL selects only the bounding ordered samples. Linear interpolation uses rank
// (n-1)*q, including for two samples, empty intervals and a genuine 0 ms decision.
func latencySummary(ctx context.Context, tx *sql.Tx, d *Dashboard) error {
	q := `WITH samples AS (
		SELECT 'decision' AS field,-1 AS bucket,decision AS v FROM hr_dashboard_scope WHERE decision IS NOT NULL
		UNION ALL SELECT 'ttft',-1,ttft FROM hr_dashboard_scope WHERE ttft IS NOT NULL
		UNION ALL SELECT 'duration',-1,duration FROM hr_dashboard_scope WHERE duration IS NOT NULL
		UNION ALL SELECT 'ttft',bucket,ttft FROM hr_dashboard_scope WHERE ttft IS NOT NULL
		UNION ALL SELECT 'duration',bucket,duration FROM hr_dashboard_scope WHERE duration IS NOT NULL
	), histogram AS (
		SELECT field,bucket,v,count(*) AS frequency FROM samples GROUP BY field,bucket,v
	), ranks AS (
		SELECT *,sum(frequency) OVER ordered AS hi,sum(frequency) OVER entire AS n FROM histogram
		WINDOW ordered AS (PARTITION BY field,bucket ORDER BY v ROWS UNBOUNDED PRECEDING),
			entire AS (PARTITION BY field,bucket ORDER BY v ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING)
	), bounds AS (SELECT *,hi-frequency AS first,hi-1 AS last FROM ranks)
	SELECT field,bucket,max(n),
		max(CASE WHEN (n-1)*50/100 BETWEEN first AND last THEN v END),max(CASE WHEN ((n-1)*50+99)/100 BETWEEN first AND last THEN v END),
		max(CASE WHEN (n-1)*95/100 BETWEEN first AND last THEN v END),max(CASE WHEN ((n-1)*95+99)/100 BETWEEN first AND last THEN v END)
	FROM bounds GROUP BY field,bucket`
	return scanRows(ctx, tx, q, nil, func(rows *sql.Rows) error {
		var field string
		var bucket int
		var n int64
		var lo50, hi50, lo95, hi95 float64
		if err := rows.Scan(&field, &bucket, &n, &lo50, &hi50, &lo95, &hi95); err != nil {
			return err
		}
		p50 := lo50 + (hi50-lo50)*float64((n-1)*50%100)/100
		p95 := lo95 + (hi95-lo95)*float64((n-1)*95%100)/100
		if bucket >= 0 {
			if field == "ttft" {
				d.Buckets[bucket].TTFTP95 = &p95
			} else {
				d.Buckets[bucket].DurationP95 = &p95
			}
			return nil
		}
		v := Quantiles{Samples: n, P50: &p50, P95: &p95}
		switch field {
		case "decision":
			d.Latency.Decision = v
		case "ttft":
			d.Latency.TTFT = v
		case "duration":
			d.Latency.Duration = v
		}
		return nil
	})
}

func dashboardGroups(ctx context.Context, tx *sql.Tx, out *Summary) error {
	g := &out.Dashboard.Groups
	for _, dim := range []struct {
		col  string
		dest *Breakdown
	}{
		{"coalesce(nullif(harness,''),'unlabeled')", &g.Harness}, {"backend_label", &g.Backend},
	} {
		q := "SELECT " + dim.col + " AS label,count(*) AS n,sum(outcome IN (1,2)),sum(outcome=4),count(*) OVER () FROM hr_dashboard_scope GROUP BY label ORDER BY n DESC,min(ord) LIMIT 8"
		err := scanRows(ctx, tx, q, nil, func(rows *sql.Rows) error {
			var r BreakdownRow
			if err := rows.Scan(&r.Name, &r.Total, &r.Errors, &r.Handoffs, &dim.dest.TotalGroups); err != nil {
				return err
			}
			dim.dest.Rows = append(dim.dest.Rows, r)
			return nil
		})
		if err != nil {
			return err
		}
	}
	for _, dim := range []struct {
		col, order string
		limit      int
		dest       *[]Series
	}{
		{"selected", "n DESC,label", 30, &out.Models}, {"harness", "n DESC,label", 30, &out.Harnesses}, {"work_type", "n DESC,label", 30, &out.WorkTypes},
		{"status_label", "n DESC,min(ord)", 502, &g.Status}, {"coalesce(nullif(tier,''),'unlabeled')", "n DESC,min(ord)", 6, &g.Tier},
		{"coalesce(nullif(stage,''),'unlabeled')", "CASE label WHEN 'A' THEN 0 WHEN 'B' THEN 1 WHEN 'sticky' THEN 2 ELSE 3 END,min(ord)", 6, &g.Stage},
	} {
		q := "SELECT " + dim.col + " AS label,count(*) AS n FROM hr_dashboard_scope GROUP BY label HAVING label<>'' ORDER BY " + dim.order + " LIMIT ?"
		err := scanRows(ctx, tx, q, []any{dim.limit}, func(rows *sql.Rows) error {
			var r Series
			if err := rows.Scan(&r.Name, &r.Count); err != nil {
				return err
			}
			*dim.dest = append(*dim.dest, r)
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Rank each selectable token metric independently. SQLite folds all remaining
// labels into "other" before handing any series to the application.
func tokenGroups(ctx context.Context, tx *sql.Tx, out map[string][]TokenSeries, group string) error {
	col := "coalesce(nullif(tier,''),'unlabeled')"
	if group == "model" {
		col = "coalesce(nullif(backend,''),'unrouted')"
	}
	q := `WITH bins AS MATERIALIZED (
		SELECT ` + col + ` AS label,bucket,min(ord) AS first,
			sum(input+output) AS total,sum(input-cached) AS uncached,sum(cached) AS cached,sum(output) AS output
		FROM hr_dashboard_scope WHERE reported GROUP BY label,bucket
	), metric AS MATERIALIZED (
		SELECT 'total' AS metric,label,bucket,first,total AS v FROM bins
		UNION ALL SELECT 'uncached',label,bucket,first,uncached FROM bins
		UNION ALL SELECT 'cached',label,bucket,first,cached FROM bins
		UNION ALL SELECT 'output',label,bucket,first,output FROM bins
	), ranked AS (
		SELECT metric,label,row_number() OVER(PARTITION BY metric ORDER BY sum(v) DESC,min(first)) AS pos
		FROM metric GROUP BY metric,label
	), combined AS (
		SELECT m.metric,m.bucket,min(r.pos,6) AS pos,CASE WHEN r.pos>5 THEN 'other' ELSE m.label END AS name,m.v
		FROM metric m JOIN ranked r ON r.metric=m.metric AND r.label=m.label
	)
	SELECT metric,pos,name,bucket,sum(v) FROM combined GROUP BY metric,pos,name,bucket ORDER BY metric,pos,bucket`
	return scanRows(ctx, tx, q, nil, func(rows *sql.Rows) error {
		var metric, label string
		var pos, bucket int
		var v int64
		if err := rows.Scan(&metric, &pos, &label, &bucket, &v); err != nil {
			return err
		}
		if len(out[metric]) < pos {
			out[metric] = append(out[metric], TokenSeries{Name: label, Other: pos == 6})
		}
		out[metric][pos-1].Values[bucket] = v
		return nil
	})
}

// A receipt is keyed to a workspace and original handoff ID. Retries cannot
// double-count a completion. A matching ingress event may still be in the write batch.
func (s *Store) RecordReceipt(ctx context.Context, cwd, id string, n NativeOutcome) error {
	if len(id) != 32 || cwd == "" {
		return errors.New("invalid native receipt")
	}
	if err := s.ready(); err != nil {
		return err
	}
	b, e := json.Marshal(n)
	if e != nil {
		return e
	}
	_, e = s.writerDB.ExecContext(ctx, "INSERT INTO native_receipts(id,cwd,metadata,observed_at) VALUES(?,?,?,?) ON CONFLICT(id,cwd) DO NOTHING", id, cwd, string(b), time.Now().UnixNano())
	return e
}
