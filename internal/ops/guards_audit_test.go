package ops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Helms-AI/mcp-kit-go/audit"
)

func TestIsWriteAndReadOnlyEnv(t *testing.T) {
	if !IsWrite("config", "apply") || !IsWrite("rules", "apply") || !IsWrite("rules", "reset") || !IsWrite("jobs", "cancel") {
		t.Fatal("expected mutating operations to be marked write")
	}
	if IsWrite("config", "get") || IsWrite("rules", "get") || IsWrite("stats", "get") || IsWrite("harness", "list") {
		t.Fatal("expected read-only operations to be marked non-write")
	}
	for _, truthy := range []string{"1", "true", "TRUE", " yes "} {
		if !IsReadOnlyEnv(truthy) {
			t.Fatalf("expected %q to enable read-only mode", truthy)
		}
	}
	for _, falsy := range []string{"", "0", "false", "no"} {
		if IsReadOnlyEnv(falsy) {
			t.Fatalf("expected %q to leave read-only mode disabled", falsy)
		}
	}
	if IsReadOnlyFromEnv(nil) {
		t.Fatal("nil getenv should return false")
	}
	if !IsReadOnlyFromEnv(func(k string) string {
		if k == ReadOnlyEnv {
			return "true"
		}
		return ""
	}) {
		t.Fatal("expected ReadOnlyEnv=true to be detected")
	}
}

func TestDispatcherReadOnlyAndAudit(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	mem := audit.NewMemoryWriter()
	d := &Dispatcher{
		Home:     home,
		ReadOnly: true,
		Audit:    mem,
		Caller:   "mcp",
	}

	// Read operation succeeds in read-only mode without emitting a write audit entry.
	var getOut bytes.Buffer
	if err := d.Execute(context.Background(), Request{Group: "config", Verb: "get", Cwd: cwd}, &getOut); err != nil {
		t.Fatalf("config get failed in read-only mode: %v (%s)", err, getOut.String())
	}

	// Mutating config operation is blocked with read_only_mode error envelope and audited.
	var cfgOut bytes.Buffer
	err := d.Execute(context.Background(), Request{
		Group:     "config",
		Verb:      "apply",
		Cwd:       cwd,
		Tool:      "apply_changes",
		RequestID: "req-ops-1",
		Arguments: json.RawMessage(`{"revision":"` + strings.Repeat("a", 64) + `","reset_work_types":true}`),
	}, &cfgOut)
	if err == nil {
		t.Fatal("expected config apply to be blocked in read-only mode")
	}
	if !strings.Contains(cfgOut.String(), `"read_only_mode"`) {
		t.Fatalf("expected read_only_mode error envelope, got %s", cfgOut.String())
	}

	// Mutating operation group action is blocked and audited.
	var opOut bytes.Buffer
	err = d.Execute(context.Background(), Request{
		Group:     "jobs",
		Verb:      "cancel",
		Cwd:       cwd,
		Tool:      "cancel_job",
		Arguments: json.RawMessage(`{"id":"job-1"}`),
	}, &opOut)
	if !errors.Is(err, ErrReadOnlyMode) {
		t.Fatalf("expected ErrReadOnlyMode for jobs cancel, got %v", err)
	}

	// Non-read-only mutating call that fails records StatusError.
	d.ReadOnly = false
	var errOut bytes.Buffer
	err = d.Execute(context.Background(), Request{
		Group:     "rules",
		Verb:      "reset",
		Cwd:       cwd,
		Tool:      "reset_rules",
		Arguments: json.RawMessage(`{"revision":"bad"}`),
	}, &errOut)
	if err == nil {
		t.Fatal("expected invalid revision to fail")
	}

	entries := mem.Entries()
	if len(entries) != 3 {
		t.Fatalf("expected 3 audit entries, got %d: %+v", len(entries), entries)
	}
	if entries[0].Status != audit.StatusBlocked || entries[0].RequestID != "req-ops-1" || entries[0].Tool != "apply_changes" || !entries[0].ReadOnly {
		t.Fatalf("unexpected first audit entry: %+v", entries[0])
	}
	if entries[1].Status != audit.StatusBlocked || entries[1].Operation != "jobs.cancel" {
		t.Fatalf("unexpected second audit entry: %+v", entries[1])
	}
	if entries[2].Status != audit.StatusError || entries[2].Operation != "rules.reset" || entries[2].Error == "" {
		t.Fatalf("unexpected third audit entry: %+v", entries[2])
	}
}
