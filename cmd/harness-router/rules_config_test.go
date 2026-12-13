package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
)

func TestRulesCLIReadValidateApplyReset(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HARNESS_ROUTER_HOME", home)
	call := func(verb, input string) (map[string]any, error) {
		t.Helper()
		var out bytes.Buffer
		err := runRules([]string{verb}, strings.NewReader(input), &out)
		if err != nil {
			return nil, err
		}
		var result map[string]any
		if err := json.Unmarshal(out.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result, nil
	}
	schema, err := call("schema", "")
	if err != nil || schema["schema_version"] != float64(1) || schema["rule"] == nil || schema["commands"] == nil {
		t.Fatalf("schema: %v", err)
	}
	fresh, err := call("get", "")
	if err != nil || fresh["revision"] != config.UnconfiguredRevision {
		t.Fatalf("fresh get %v %v", fresh, err)
	}
	if _, err := call("apply", `{"revision":"unconfigured","rules":[]}`); !errors.Is(err, config.ErrSetupRequired) {
		t.Fatalf("fresh edit: %v", err)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatal("an unconfigured read or declined save wrote to disk")
	}
	const fixture = `routing_mode: tier_first
models:
  writer: {model: local-writer, protocol: ollama, url: "http://127.0.0.1:1", local: true, max_context: 2048}
decision_models: [writer]
tiers: {default: [writer], private: [writer]}
`
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	if err := config.CompleteSetup(home, "", config.Model{}, func(*config.Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	v, err := call("get", `{"scope":"workspace"}`)
	if err != nil {
		t.Fatal(err)
	}
	draft := `{"scope":"workspace","revision":"` + v["revision"].(string) + `","rules":[{"name":"Draft","enabled":true,"workspace":".","keywords":["draft"],"target":"writer"}]}`
	preview, err := call("preview", strings.TrimSuffix(draft, "}")+`,"prompt":"please DRAFT this","harness":"codex"}`)
	if err != nil || preview["decision"].(map[string]any)["matched_rule"] != "Draft" {
		t.Fatalf("preview %v %v", preview, err)
	}
	onDisk, err := os.ReadFile(filepath.Join(home, "config.yaml"))
	if err != nil || string(onDisk) != fixture {
		t.Fatal("preview mutated YAML")
	}
	saved, err := call("apply", draft)
	if err != nil || saved["has_override"] != true {
		t.Fatalf("save %v %v", saved, err)
	}
	if _, err := call("apply", draft); !errors.Is(err, config.ErrRoutingConflict) {
		t.Fatalf("stale draft: %v", err)
	}
	reset, err := call("reset", `{"scope":"workspace","revision":"`+saved["revision"].(string)+`"}`)
	if err != nil || reset["has_override"] != false || len(reset["rules"].([]any)) != 0 {
		t.Fatalf("reset %v %v", reset, err)
	}
}
