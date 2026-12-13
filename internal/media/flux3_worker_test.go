package media

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
)

func TestFlux3ReadinessAndCommandUseOnlySelectedWorker(t *testing.T) {
	home := t.TempDir()
	base := filepath.Join(home, "media")
	snapshot := filepath.Join("flux3", flux3Revision)
	for _, dir := range []string{"flux3-venv/bin", "flux3-tmp", filepath.Join(snapshot, "transformer"), filepath.Join(snapshot, "text_encoder"), filepath.Join(snapshot, "vae")} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(base, "flux3.ready")
	for _, file := range []string{"flux3.sb", "flux3-worker.py", "flux3-venv/bin/python", filepath.Join(snapshot, "config.json")} {
		if err := os.WriteFile(filepath.Join(base, file), []byte("fixture"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	flux := localWorkers[config.Flux3ModelID]
	if flux.installed(base) {
		t.Fatal("snapshot without marker accepted")
	}
	if err := os.WriteFile(marker, []byte(mingRevision+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if flux.installed(base) {
		t.Fatal("wrong worker attestation accepted")
	}
	if err := os.WriteFile(marker, []byte(flux3Revision+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if !flux.installed(base) || localWorkers[config.MingModelID].installed(base) {
		t.Fatal("workers did not have independent readiness")
	}
	m := New(home)
	defer m.Close()
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		if !m.Available(config.Flux3ModelID, config.Flux3Model()) || m.Available(config.MingModelID, config.MingModel()) {
			t.Fatal("routing treated the wrong worker as installed")
		}
		prompt := "/private/literal prompt"
		cmd, err := m.command(context.Background(), Request{Model: config.Flux3ModelID, Prompt: prompt, Size: 2048, Seed: 12})
		if err != nil {
			t.Fatal(err)
		}
		for _, arg := range []string{"/usr/bin/sandbox-exec", filepath.Join(base, "flux3.sb"), filepath.Join(base, "flux3-venv/bin/python"), "-I", "-B", filepath.Join(base, "flux3-worker.py")} {
			if !slices.Contains(cmd.Args, arg) {
				t.Fatalf("missing fixed worker argument %v", arg)
			}
		}
		b, err := io.ReadAll(cmd.Stdin)
		if err != nil || !strings.Contains(string(b), prompt) || strings.Contains(strings.Join(cmd.Args, " "), prompt) || cmd.Dir != base || !slices.Contains(cmd.Env, "TMPDIR="+filepath.Join(base, "flux3-tmp")) || !slices.Contains(cmd.Env, "HF_HUB_OFFLINE=1") {
			t.Fatal("wrong subprocess I/O")
		}
	}
	if err := os.Remove(filepath.Join(base, "flux3-worker.py")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "flux3.sb"), filepath.Join(base, "flux3-worker.py")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if flux.installed(base) {
		t.Fatal("linked entry point accepted")
	}
}

func TestImageWorkerRenderDeadlines(t *testing.T) {
	m := New(t.TempDir())
	defer m.Close()
	for _, tc := range []struct {
		model string
		size  int
		want  time.Duration
	}{
		{config.MingModelID, 1024, 5 * time.Minute},
		{config.MingModelID, 2048, 5 * time.Minute},
		{config.Flux3ModelID, 1024, 5 * time.Minute},
		{config.Flux3ModelID, 2048, 15 * time.Minute},
	} {
		if got := m.renderTimeout(Request{Model: tc.model, Size: tc.size}); got != tc.want {
			t.Fatalf("%s at %d: timeout %v, want %v", tc.model, tc.size, got, tc.want)
		}
	}
	m.timeout = 15 * time.Millisecond
	if m.renderTimeout(Request{Model: config.Flux3ModelID, Size: 2048}) != m.timeout {
		t.Fatal("test override was ignored")
	}
}
