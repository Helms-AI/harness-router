//go:build darwin || linux

package media_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ingress"
	"github.com/Helms-AI/harness-router/internal/media"
	"github.com/Helms-AI/harness-router/internal/telemetry"
	"gopkg.in/yaml.v3"
)

func TestNativeImageSubmissionReplayAndScopedReceipt(t *testing.T) {
	t.Run("Ming", func(t *testing.T) { nativeImageReceipt(t, config.MingModelID, false) })
	t.Run("FLUX3Klein", func(t *testing.T) { nativeImageReceipt(t, config.Flux3ModelID, false) })
	t.Run("FLUX3KleinFailure", func(t *testing.T) { nativeImageReceipt(t, config.Flux3ModelID, true) })
}

func nativeImageReceipt(t *testing.T, modelID string, failRender bool) {
	home := t.TempDir()
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	voter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/systemone" {
			t.Errorf("unexpected model call %s", r.URL.Path)
			http.Error(w, "bad operation", 400)
			return
		}
		fmt.Fprint(w, `{"answers":{"work_0":{"type":"noul","noul":0.99}}}`)
	}))
	defer voter.Close()
	cfg := config.Unconfigured()
	cfg.Models["voter"] = config.Model{URL: voter.URL, Model: "fake-voter", Protocol: "systemone"}
	cfg.Models[modelID], _ = config.ImageModel(modelID)
	cfg.Decision = []string{"voter"}
	cfg.WorkTypes = []config.WorkType{{ID: "draw", Name: "Drawing", Description: "Draw an image.", Enabled: true, Capability: config.ImageGeneration, Candidates: []config.WorkCandidate{{Model: modelID}}}}
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(home, "config.yaml"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = config.CompleteSetup(home, "", config.Model{}, func(c *config.Config) error { return c.Validate() }); err != nil {
		t.Fatal(err)
	}
	policy := new(config.Store)
	if err = policy.Reload(home); err != nil {
		t.Fatal(err)
	}
	log, err := telemetry.Open(home, false)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	var renders atomic.Int32
	queue := media.NewFixtureManager(t, func(ctx context.Context, r media.Request, out io.Writer) error {
		if r.Model != modelID {
			t.Errorf("wrong renderer: %s", r.Model)
		}
		if renders.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
		}
		if failRender {
			return errors.New("local worker failed with private runtime diagnostics")
		}
		return png.Encode(out, image.NewGray(image.Rect(0, 0, r.Size, r.Size)))
	})
	api := ingress.New(policy, home, "scoped-bearer", log)
	api.Media.Close()
	api.Media = queue
	api.Engine.Available = queue.Available
	api.UI.WithExecution(api.Engine, queue, api.Token)
	defer api.Close()
	defer finish()
	host := httptest.NewServer(api)
	defer host.Close()
	api.DashboardURL = host.URL
	submit := func(prompt string) ingress.NativeResult {
		t.Helper()
		data, _ := json.Marshal(ingress.NativeTurn{Version: 1, Harness: "codex", Cwd: workspace, Prompt: prompt, RequestID: "stable-harness-submission"})
		req, err := http.NewRequest(http.MethodPost, host.URL+"/_router/native-turn", bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+api.Token)
		res, err := host.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var result ingress.NativeResult
		if err = json.NewDecoder(res.Body).Decode(&result); err != nil || res.StatusCode != 200 || result.Version != 1 {
			t.Fatal("invalid native response", res.StatusCode, err)
		}
		return result
	}
	const prompt = "Draw a blue fox."
	first := submit(prompt)
	if first.Action != "local" || len(first.JobID) != 32 || first.JobURL == "" {
		t.Fatal("missing local job receipt", first)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker was not started")
	}
	again := submit(prompt)
	if again.Action != "local" || again.JobID != first.JobID {
		t.Fatal("duplicate submission failed to reuse the accepted job")
	}
	conflict := submit("Draw a green fox.")
	if conflict.Action != "block" || conflict.JobID != "" || renders.Load() != 1 {
		t.Fatal("conflicting replay did not block", conflict)
	}
	list, err := queue.List(workspace)
	if err != nil || len(list) != 1 || list[0].Model != modelID || list[0].WorkType != "draw" {
		t.Fatal("wrong queued records", list, err)
	}
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = queue.Get(other, first.JobID); !errors.Is(err, media.ErrNotFound) {
		t.Fatal("receipt discoverable in another workspace", err)
	}
	link, err := url.Parse(first.JobURL)
	if err != nil || link.Path != "/job.html" {
		t.Fatal("invalid dashboard link", err)
	}
	keys, err := url.ParseQuery(link.Fragment)
	if err != nil {
		t.Fatal(err)
	}
	receipt := keys.Get("receipt")
	if receipt == "" {
		t.Fatal("missing scoped credential")
	}
	get := func(path string, want int) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, host.URL+path, nil)
		req.Header.Set("X-Harness-Router-Receipt", receipt)
		res, err := host.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		if res.StatusCode != want || bytes.Contains(raw, []byte(prompt)) {
			t.Fatal("invalid receipt access or prompt disclosure", path, res.StatusCode)
		}
	}
	get("/api/jobs/"+first.JobID, 200)
	get("/api/jobs/"+strings.Repeat("a", 32), 401)
	get("/api/work-types", 401)
	finish()
	deadline := time.Now().Add(5 * time.Second)
	for {
		j, err := queue.Get(workspace, first.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if failRender && j.Status == "failed" {
			if j.Error != "Local image generation failed." || j.Artifact != "" {
				t.Fatal("incorrect failed job receipt", j)
			}
			if _, err := queue.OpenArtifact(workspace, j.ID); !errors.Is(err, media.ErrNotFound) {
				t.Fatal("failed job exposed output")
			}
			// A queue failure after the local vote must block the turn. This
			// fake upstream fails the test on any endpoint other than a vote.
			queue.Close()
			if result := submit(prompt); result.Action != "block" || result.JobID != "" {
				t.Fatal("queue refusal did not block", result)
			}
			return
		}
		if j.Status == "succeeded" {
			if failRender {
				t.Fatal("worker failure produced an artifact")
			}
			break
		}
		if j.Status == "failed" || time.Now().After(deadline) {
			t.Fatal("PNG job did not complete", j.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if third := submit(prompt); third.Action != "local" || third.JobID != first.JobID || renders.Load() != 1 {
		t.Fatal("completed replay regenerated the image")
	}
	f, err := queue.OpenArtifact(workspace, first.JobID)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	spec, err := png.DecodeConfig(f)
	if err != nil || spec.Width != 1024 || spec.Height != 1024 {
		t.Fatal("invalid PNG", spec, err)
	}
}
