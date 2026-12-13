package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
	"gopkg.in/yaml.v3"

	"github.com/Helms-AI/harness-router/internal/service"
)

func rig(t *testing.T) (string, Starter) {
	t.Helper()
	h := t.TempDir()
	cfg := config.Defaults()
	cfg.RoutingMode = "tier_first"
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h, "config.yaml"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HARNESS_ROUTER_TOKEN", "adapter-test-token")
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/_router/context" || r.Header.Get("Authorization") != "Bearer adapter-test-token" {
			w.WriteHeader(401)
			return
		}
		var v map[string]string
		if json.NewDecoder(r.Body).Decode(&v) != nil || v["harness"] == "" || !filepath.IsAbs(v["cwd"]) {
			w.WriteHeader(400)
			return
		}
		fmt.Fprint(w, `{"id":"ctx-1"}`)
	}))
	t.Cleanup(fake.Close)
	return h, func(context.Context) (service.Runtime, error) {
		return service.Runtime{URL: fake.URL, Host: "127.0.0.1", Port: fake.Listener.Addr().(*net.TCPAddr).Port}, nil
	}
}
func TestAttachDoctorDetachAll(t *testing.T) {
	h, ensure := rig(t)
	ctx := context.Background()
	configDir := t.TempDir()
	t.Setenv("CODEX_HOME", configDir)
	t.Setenv("PI_CODING_AGENT_DIR", configDir)
	original := []byte("# keep my comments\nmodel = \"personal\"\n")
	modelFile := filepath.Join(configDir, "config.toml")
	if e := os.WriteFile(modelFile, original, 0640); e != nil {
		t.Fatal(e)
	}
	var output bytes.Buffer
	envdir := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX helper executable")
	}
	for _, exe := range []string{"claude", "codex", "pi", "copilot"} {
		os.WriteFile(filepath.Join(envdir, exe), []byte("#!/bin/sh\nexit 0\n"), 0700)
	}
	t.Setenv("PATH", envdir)
	run := func(args ...string) {
		t.Helper()
		output.Reset()
		if e := Command(ctx, args, h, ensure, &output); e != nil {
			t.Fatalf("%v: %s", args, e)
		}
	}
	run("detect")
	for _, s := range []string{"claude-code", "codex", "pi", "copilot"} {
		if !strings.Contains(output.String(), s) {
			t.Fatal(output.String())
		}
	}
	run("attach", "all")
	run("attach", "all")
	run("doctor")
	b, _ := os.ReadFile(modelFile)
	if !bytes.Equal(b, original) {
		t.Fatal("native defaults altered")
	}
	profile := filepath.Join(configDir, "harness_router.config.toml")
	b, _ = os.ReadFile(profile)
	if !bytes.Contains(b, []byte("[model_providers.harness_router]")) || !bytes.Contains(b, []byte("model_provider = 'harness_router'")) {
		t.Fatal(string(b))
	}
	pi := filepath.Join(configDir, "models.json")
	b, _ = os.ReadFile(pi)
	if !json.Valid(b) || !bytes.Contains(b, []byte("HARNESS_ROUTER_TOKEN")) || bytes.Contains(b, []byte("adapter-test-token")) {
		t.Fatal(string(b))
	}
	if _, e := os.Stat(filepath.Join(h, "bin", "hr-claude-code")); e != nil {
		t.Fatal(e)
	}
	for _, s := range []string{"copilot", "claude-code", "pi", "codex"} {
		run("detach", s)
	}
	restored, _ := os.ReadFile(modelFile)
	if !bytes.Equal(restored, original) {
		t.Fatal("original TOML not restored byte for byte")
	}
	if _, e := os.Stat(pi); !os.IsNotExist(e) {
		t.Fatal("Pi config was created and not removed")
	}
	run("doctor")
}
func TestDetachPreservesConcurrentEdits(t *testing.T) {
	h, ensure := rig(t)
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	m, _ := Load(h)
	a := m["pi"]
	p, _ := a.path()
	os.WriteFile(p, []byte(`{"before":"yes"}`), 0600)
	rt, _ := ensure(context.Background())
	if e := attach(a, h, "/tmp/router", rt.URL+"/h/pi"); e != nil {
		t.Fatal(e)
	}
	b, _ := os.ReadFile(p)
	var obj map[string]any
	json.Unmarshal(b, &obj)
	obj["after"] = "retained"
	edited, _ := json.Marshal(obj)
	os.WriteFile(p, edited, 0600)
	if e := detach(h, "pi"); e != nil {
		t.Fatal(e)
	}
	b, _ = os.ReadFile(p)
	if !bytes.Contains(b, []byte("retained")) || bytes.Contains(b, []byte("harness-router")) {
		t.Fatal(string(b))
	}
}
func TestUnknownAdapterAndContextInjection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX script fixture")
	}
	h, ensure := rig(t)
	dir := filepath.Join(h, "adapters")
	os.MkdirAll(dir, 0700)
	manifest := "name: mycli\ndetect: {executables: [mycli]}\nprotocol: chat\nconfig_strategy: wrapper\nworkspace_context: path\nattach: {wrapper: true}\nrun:\n  args: [route]\n  env: {MY_URL: '{{context_url}}/v1', MY_TOKEN: '{{token}}'}\ndetach: {restore: true}\n"
	os.WriteFile(filepath.Join(dir, "mycli.yaml"), []byte(manifest), 0600)
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "mycli"), []byte("#!/bin/sh\nprintf '%s|%s|%s|%s' \"$MY_URL\" \"$MY_TOKEN\" \"$1\" \"$2\"\n"), 0700)
	t.Setenv("PATH", bin)
	var out bytes.Buffer
	ctx := context.Background()
	if e := Command(ctx, []string{"run", "mycli", "--", "one arg"}, h, ensure, &out); e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(out.String(), "/h/mycli/w/ctx-1/v1|adapter-test-token|route|one arg") {
		t.Fatal(out.String())
	}
	for _, proto := range []string{"anthropic", "chat", "responses", "gemini"} {
		out.Reset()
		if e := Command(ctx, []string{"print-env", proto, "--harness", "unknown", "--cwd", h}, h, ensure, &out); e != nil {
			t.Fatal(e)
		}
		if !strings.Contains(out.String(), "/h/unknown/w/ctx-1") {
			t.Fatal(out.String())
		}
	}
}
func TestUserProviderCollision(t *testing.T) {
	h, _ := rig(t)
	t.Setenv("CODEX_HOME", t.TempDir())
	ms, _ := Load(h)
	m := ms["codex"]
	p, _ := m.path()
	p = filepath.Join(filepath.Dir(p), m.Attach.File)
	orig := []byte("model = 'mine'\n")
	os.WriteFile(p, orig, 0600)
	if e := attach(m, h, "/tmp/hr", "http://localhost"); e == nil {
		t.Fatal("overwrote user's profile")
	}
	b, _ := os.ReadFile(p)
	if !bytes.Equal(b, orig) {
		t.Fatal(string(b))
	}
}
