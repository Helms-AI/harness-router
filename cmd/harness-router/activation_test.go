package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
)

func TestConfigCLIValidatesCombinedDraftAndAcknowledgesServingRevision(t *testing.T) {
	home := t.TempDir()
	raw := `models:
  voter: {model: tev1, protocol: systemone, url: http://127.0.0.1:1, local: true}
  writer: {model: fixture, protocol: chat, url: http://127.0.0.1:1, local: true, max_context: 1024}
decision_models: [voter]
tiers: {default: [writer], private: [writer]}
`
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	if err := config.CompleteSetup(home, "", config.Model{}, func(*config.Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	persisted, err := load(home)
	if err != nil {
		t.Fatal(err)
	}
	rev := persisted.Load().Revision()
	draft := `{"scope":"global","revision":"` + rev + `","rules":[{"name":"Editing","enabled":true,"harness":"codex","target":"edit"}],"work_types":[{"id":"edit","name":"Editing","description":"Edit one phrase.","capability":"text.generate","enabled":true,"candidates":[{"model":"writer"}]}]}`
	for _, bad := range []string{strings.Replace(draft, `"name":"Editing","enabled":true,"harness"`, `"name":"Editing","harness"`, 1), strings.Replace(draft, `"enabled":true`, `"enabled":true,"enabled":false`, 1)} {
		if configCommand(context.Background(), home, []string{"apply"}, strings.NewReader(bad), new(bytes.Buffer)) == nil {
			t.Fatal("embedded rule did not use the command schema")
		}
	}
	var out bytes.Buffer
	if e := configCommand(context.Background(), home, []string{"apply"}, strings.NewReader(draft), &out); e != nil {
		t.Fatal(e)
	}
	var saved struct {
		Revision   string
		Activation activation
	}
	if err = json.Unmarshal(out.Bytes(), &saved); err != nil || saved.Revision == rev || saved.Activation.Status != "pending" || persisted.Load().WorkType("edit") != nil {
		t.Fatal(out.String(), err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_router/reload" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer private-test" {
			t.Fatal("unexpected control request")
		}
		if err := persisted.Reload(home); err != nil {
			t.Error(err)
			w.WriteHeader(500)
			return
		}
		cfg := persisted.Load()
		json.NewEncoder(w).Encode(map[string]any{"setup_verified": cfg.SetupVerified(), "active_revision": cfg.Revision()})
	}))
	defer server.Close()
	ack := acknowledgeRevision(context.Background(), server.URL, "private-test", saved.Revision)
	if ack.Status != "applied" || ack.ActiveRevision != saved.Revision || persisted.Load().MatchRule("codex", "", "fix this").Target != "edit" {
		t.Fatal(ack)
	}
}
