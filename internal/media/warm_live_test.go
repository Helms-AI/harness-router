//go:build darwin && arm64

package media

import (
	"image/png"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
)

// Run opt-in against already installed snapshots. Job metadata and generated
// PNGs are confined to temporary directories. Only the existing GPU lease
// and read-only model/worker installation are used from the real router home.
func TestWarmImageSamples(t *testing.T) {
	if os.Getenv("HARNESS_ROUTER_WARM_IMAGE_LIVE") != "1" {
		t.Skip("set HARNESS_ROUTER_WARM_IMAGE_LIVE=1 on an equipped Mac")
	}
	home := config.Home()
	installed := New(home)
	defer installed.Close()
	const id = config.Flux3ModelID
	if !installed.ReadyFor(id) {
		t.Fatal("FLUX 3 Klein is absent from the selected router home")
	}
	lease, err := lockManager(home)
	if err != nil {
		t.Fatalf("existing GPU lease is busy: %v", err)
	}
	defer lease.Close()
	installed.lock = lease
	workspace := testDir(t)
	m := New(testDir(t))
	m.check = installed.installed
	m.pool.start = installed.newProcess
	defer m.Close()
	var elapsed []time.Duration
	for i := range 5 {
		start := time.Now()
		j, err := m.Submit(workspace, Request{Prompt: "A simple geometric cobalt blue and orange branching symbol centered on an ivory background.", Size: 1024, Seed: int64(515 + i), Model: id})
		if err != nil {
			t.Fatal(err)
		}
		m.wg.Wait()
		j, err = m.Get(workspace, j.ID)
		if err != nil || j.Status != "succeeded" || j.Model != id || j.Attempts != 1 {
			t.Fatal(j, err)
		}
		f, err := m.OpenArtifact(workspace, j.ID)
		if err != nil {
			t.Fatal(err)
		}
		dims, err := png.DecodeConfig(f)
		f.Close()
		if err != nil || dims.Width != 1024 || dims.Height != 1024 {
			t.Fatal(dims, err)
		}
		elapsed = append(elapsed, time.Since(start))
		t.Logf("sample=%d queue_to_verified_png=%.3fs peak_mlx=%.3fGiB", i+1, elapsed[i].Seconds(), float64(m.pool.last.PeakBytes)/(1<<30))
	}
	if m.pool.starts != 1 {
		t.Fatal("expected one native model process", m.pool.starts)
	}
	page, err := m.Page(workspace, "", 50)
	if err != nil || len(page.Jobs) != 5 {
		t.Fatal(page, err)
	}
	slices.Sort(elapsed)
	t.Logf("five renders, one process, median end-to-end %.3fs", elapsed[2].Seconds())
}
