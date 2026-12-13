package ingress_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ingress"
	"github.com/Helms-AI/harness-router/internal/telemetry"
)

// Each wave keeps every upstream stream open until all fifty clients have read
// actual SSE data. The clock includes auth, routing, both network hops and the
// client reading its first body byte. It excludes only the synthetic SSE tail.
const streamFanout = 50

type waveControl struct{ release chan struct{} }
type sample struct {
	latency time.Duration
	err     error
	reused  bool
}

func ttftWave(b *testing.B, client *http.Client, target string, current *atomic.Pointer[waveControl], expectReuse bool) []time.Duration {
	b.Helper()
	gate := waveControl{make(chan struct{})}
	current.Store(&gate)
	const payload = `{"model":"coding","stream":true,"messages":[{"role":"user","content":"Implement a stable sort."}]}`
	start := make(chan struct{})
	read := make(chan sample, streamFanout)
	var finished sync.WaitGroup
	finished.Add(streamFanout)
	for range streamFanout {
		go func() {
			defer finished.Done()
			req, err := http.NewRequest("POST", target+"/v1/chat/completions", strings.NewReader(payload))
			if err != nil {
				read <- sample{err: err}
				return
			}
			req.Header.Set("Authorization", "Bearer ttft-benchmark")
			req.Header.Set("Content-Type", "application/json")
			var reused bool
			trace := &httptrace.ClientTrace{GotConn: func(c httptrace.GotConnInfo) { reused = c.Reused }}
			req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
			<-start
			t := time.Now()
			res, err := client.Do(req)
			if err != nil {
				read <- sample{err: err}
				return
			}
			defer res.Body.Close()
			var lead [1]byte
			_, err = io.ReadFull(res.Body, lead[:])
			elapsed := time.Since(t)
			if err == nil && (res.StatusCode != 200 || lead[0] != 'd') {
				err = fmt.Errorf("expected first SSE data byte, received %q (HTTP %d)", lead, res.StatusCode)
			}
			read <- sample{latency: elapsed, reused: reused, err: err}
			io.Copy(io.Discard, res.Body)
		}()
	}
	close(start)
	samples := make([]time.Duration, 0, streamFanout)
	var failure error
	for range streamFanout {
		x := <-read
		if x.err != nil {
			failure = x.err
		}
		if expectReuse && !x.reused {
			failure = fmt.Errorf("client opened a connection during a warmed wave")
		}
		samples = append(samples, x.latency)
	}
	close(gate.release)
	finished.Wait()
	if failure != nil {
		b.Fatal(failure)
	}
	return samples
}

// BenchmarkTTFT50 runs the production gateway against the same HTTP server and
// warm client pools as its direct baseline. Alternate order to control drift.
// The p95 gate is deliberately run on the optimized binary during -bench.
func BenchmarkTTFT50(b *testing.B) {
	var wave atomic.Pointer[waveControl]
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, e := io.Copy(io.Discard, r.Body); e != nil {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"id\":\"bench\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-wave.Load().release:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()
	c := config.Defaults()
	c.RoutingMode = "tier_first"
	for id, m := range c.Models {
		m.URL = upstream.URL
		m.Protocol = "chat"
		c.Models[id] = m
	}
	home := b.TempDir()
	cfg := fixtureConfig(b, home, c)
	s, err := telemetry.Open(b.TempDir(), false)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	gateway := ingress.New(cfg, home, "ttft-benchmark", s)
	host := httptest.NewServer(gateway)
	defer host.Close()
	defer gateway.Client.HTTP.CloseIdleConnections()
	tr := &http.Transport{MaxIdleConns: 256, MaxIdleConnsPerHost: streamFanout + 8}
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	for _, url := range []string{upstream.URL, host.URL} {
		ttftWave(b, client, url, &wave, false)
	}
	b.ResetTimer()
	var direct, proxy []time.Duration
	for i := 0; i < b.N; i++ {
		for j := 0; j < 12; j++ {
			if j%2 == 0 {
				direct = append(direct, ttftWave(b, client, upstream.URL, &wave, true)...)
			}
			proxy = append(proxy, ttftWave(b, client, host.URL, &wave, true)...)
			if j%2 != 0 {
				direct = append(direct, ttftWave(b, client, upstream.URL, &wave, true)...)
			}
		}
	}
	b.StopTimer()
	slices.Sort(direct)
	slices.Sort(proxy)
	for _, p := range []int{50, 95} {
		idx := (len(direct)*p - 1) / 100
		added := proxy[idx] - direct[idx]
		b.ReportMetric(float64(direct[idx].Nanoseconds())/1e6, fmt.Sprintf("ms/direct-p%d", p))
		b.ReportMetric(float64(proxy[idx].Nanoseconds())/1e6, fmt.Sprintf("ms/proxy-p%d", p))
		b.ReportMetric(float64(added.Nanoseconds())/1e6, fmt.Sprintf("ms/added-p%d", p))
		if added >= 2*time.Millisecond {
			b.Errorf("p%d added TTFT %s at 50 concurrent SSE streams exceeds 2 ms", p, added)
		}
	}
}
