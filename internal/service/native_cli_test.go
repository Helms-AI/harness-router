package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/Helms-AI/harness-router/internal/adapters"
	"github.com/Helms-AI/harness-router/internal/egress"
	"github.com/Helms-AI/harness-router/internal/service"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
	"gopkg.in/yaml.v3"
	"time"
)

// This opt-in integration uses installed native clients. All state lives in
// temporary homes and the only configured inference backend is a test fixture.
func TestNativeProfilesSurviveDaemonPortChange(t *testing.T) {
	if os.Getenv("HARNESS_ROUTER_TEST_NATIVE_CLI") != "1" {
		t.Skip("set HARNESS_ROUTER_TEST_NATIVE_CLI=1 with all four bundled harness CLIs installed")
	}
	bins := map[string]string{}
	for _, name := range []string{"codex", "pi"} {
		path, e := exec.LookPath(name)
		if e != nil {
			t.Fatal(e)
		}
		bins[name] = path
	}
	profile := t.TempDir()
	home := t.TempDir()
	cfg := config.Defaults()
	cfg.RoutingMode = "tier_first"
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	for k, v := range map[string]string{"HOME": profile, "CODEX_HOME": filepath.Join(profile, ".codex"), "PI_CODING_AGENT_DIR": filepath.Join(profile, ".pi", "agent"), "HARNESS_ROUTER_TOKEN": "native-fixture-key", "PI_OFFLINE": "1", "OTEL_SDK_DISABLED": "true", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "COPILOT_OFFLINE": "true", "COPILOT_HOME": filepath.Join(profile, ".copilot"), "CLAUDE_CONFIG_DIR": filepath.Join(profile, ".claude")} {
		t.Setenv(k, v)
	}
	oldDir, e := os.Getwd()
	if e != nil {
		t.Fatal(e)
	}
	if e = os.Chdir(work); e != nil {
		t.Fatal(e)
	}
	defer os.Chdir(oldDir)
	probe, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	coord := probe.Addr().String()
	probe.Close()
	var previousPort int
	for generation := 1; generation <= 2; generation++ {
		func() {
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			lease, rt, e := service.TestAcquireAt(ctx, home, "fixture", false, coord)
			if e != nil || lease == nil {
				t.Fatalf("acquire: %v", e)
			}
			defer lease.Close()
			if previousPort == rt.Port {
				t.Fatal("ephemeral port did not change")
			}
			previousPort = rt.Port
			var requests atomic.Int32
			answer := fmt.Sprintf("native-ok-%d", generation)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/health" {
					lease.Health(w, r)
					return
				}
				if r.Header.Get("Authorization") != "Bearer native-fixture-key" {
					http.Error(w, "auth required", 401)
					return
				}
				if r.URL.Path == "/_router/context" {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"id":"testctx"}`)
					return
				}
				if strings.HasSuffix(r.URL.Path, "/count_tokens") {
					fmt.Fprint(w, `{"input_tokens":13}`)
					return
				}
				if !strings.HasSuffix(r.URL.Path, "/responses") && !strings.HasSuffix(r.URL.Path, "/chat/completions") && !strings.HasSuffix(r.URL.Path, "/messages") {
					http.NotFound(w, r)
					return
				}
				if strings.Contains(r.URL.Path, "/h/copilot/") {
					var input struct {
						Model string `json:"model"`
					}
					if e := json.NewDecoder(r.Body).Decode(&input); e != nil || input.Model != "auto" {
						http.Error(w, "wrong Copilot wire model", 400)
						t.Errorf("Copilot sent model %q", input.Model)
						return
					}
				}
				requests.Add(1)
				data := fmt.Sprintf("data: {\"id\":\"reply\",\"object\":\"chat.completion.chunk\",\"model\":\"auto\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%q},\"finish_reason\":null}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", answer)
				w.Header().Set("Content-Type", "text/event-stream")
				target := "chat"
				if strings.HasSuffix(r.URL.Path, "/responses") {
					target = "responses"
				}
				if strings.HasSuffix(r.URL.Path, "/messages") {
					target = "anthropic"
				}
				if _, _, err := egress.Relay(w, strings.NewReader(data), "chat", target, "auto"); err != nil {
					t.Errorf("fixture stream: %v", err)
				}
			})
			lease.SetHandler(handler)
			server := &http.Server{Handler: handler}
			go server.Serve(lease.Listener)
			defer server.Close()
			ensure := func(context.Context) (service.Runtime, error) { return rt, nil }
			for _, name := range []string{"pi", "codex"} {
				if generation == 1 {
					if e := adapters.Command(ctx, []string{"attach", name}, home, ensure, io.Discard); e != nil {
						t.Fatal(e)
					}
				}
				args := []string{"--offline", "--provider", "harness-router", "--model", "auto", "--no-tools", "--no-context-files", "--no-session", "-p", "Reply with the fixture marker."}
				if name == "codex" {
					args = []string{"exec", "--profile", "harness_router", "--skip-git-repo-check", "--ephemeral", "--sandbox", "read-only", "--json", "Reply with the fixture marker."}
				}
				cmd := exec.CommandContext(ctx, bins[name], args...)
				cmd.Dir = work
				out, e := cmd.CombinedOutput()
				if e != nil || !bytes.Contains(out, []byte(answer)) {
					t.Fatalf("native %s, generation %d: %v: %.1800s", name, generation, e, out)
				}
			}
			for _, entry := range []struct {
				name string
				args []string
			}{
				{"claude-code", []string{"-p", "Reply with the fixture marker.", "--bare", "--no-session-persistence", "--strict-mcp-config", "--tools", ""}},
				{"copilot", []string{"--disable-builtin-mcps", "--no-ask-user", "--no-auto-update", "--no-custom-instructions", "-p", "Reply with the fixture marker."}},
			} {
				var captured bytes.Buffer
				if generation == 1 {
					if e := adapters.Command(ctx, []string{"attach", entry.name}, home, ensure, io.Discard); e != nil {
						t.Fatal(e)
					}
				}
				args := append([]string{"run", entry.name, "--"}, entry.args...)
				if e := adapters.Command(ctx, args, home, ensure, &captured); e != nil || !strings.Contains(captured.String(), answer) {
					t.Fatalf("launched %s generation %d: %v %.1600s", entry.name, generation, e, captured.String())
				}
			}
			if requests.Load() < 4 {
				t.Fatal("native clients did not use the service handler")
			}
		}()
	}
}
