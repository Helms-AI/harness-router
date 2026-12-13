package ui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/egress"
	"github.com/Helms-AI/harness-router/internal/router"
	"gopkg.in/yaml.v3"
)

func TestWorkTypesHTTPScopedRevisionsAndGenerationFreeTry(t *testing.T) {
	s, _, host, client := testDashboard(t)
	home := t.TempDir()
	var votes atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/systemone" {
			t.Errorf("dry run attempted an operation other than voting: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected operation", 400)
			return
		}
		votes.Add(1)
		fmt.Fprint(w, `{"answers":{"work_0":{"type":"noul","noul":0.98}}}`)
	}))
	defer up.Close()
	c := config.Unconfigured()
	c.Models["typed"] = config.Model{Model: "test-voter", URL: up.URL, Protocol: "systemone"}
	c.Models["writer"] = config.Model{Model: "test-text", URL: up.URL, Protocol: "chat", Local: true, MaxContext: 32768}
	c.Decision = []string{"typed"}
	raw, err := yaml.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(home, "config.yaml"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	store := new(config.Store)
	if err = store.Reload(home); err != nil {
		t.Fatal(err)
	}
	engineClient := egress.NewForHome(home)
	defer engineClient.HTTP.CloseIdleConnections()
	s.WithRouting(store, home).WithExecution(router.New(engineClient), nil, "test-token")
	a, b := t.TempDir(), t.TempDir()
	viewA, viewB := login(t, s, host, client, a), login(t, s, host, client, b)
	path := "/api/work-types"
	read := func(view, scope string) config.WorkTypeSnapshot {
		t.Helper()
		var snap config.WorkTypeSnapshot
		if err := json.Unmarshal(readView(t, client, host.URL+path+"?scope="+scope, view, 200), &snap); err != nil {
			t.Fatal(err)
		}
		return snap
	}
	request := func(method, endpoint, view, origin string, payload any, want int) []byte {
		t.Helper()
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		r, err := http.NewRequest(method, host.URL+endpoint, bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Harness-Router-View", view)
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s %s returned %d, want %d: %s, %v", method, endpoint, resp.StatusCode, want, out, err)
		}
		return out
	}
	readView(t, client, host.URL+path, "", 401)
	readView(t, client, host.URL+path+"?scope=workspace&cwd=elsewhere", viewA, 400)
	readView(t, client, host.URL+path+"?scope=workspace&scope=global", viewA, 400)
	base := read(viewA, "global")
	work := config.WorkType{ID: "rewrite", Name: "Rewrite", Description: "Rewrite submitted text.", Capability: config.TextGeneration, Enabled: true, Candidates: []config.WorkCandidate{{Model: "writer"}}}
	first := workTypeDraft{Revision: base.Revision, WorkTypes: []config.WorkType{work}}
	request("PUT", path, viewA, "https://different.invalid", first, 403)
	request("PUT", path, viewA, host.URL, first, 412)
	if err = config.CompleteSetup(home, "", config.Model{}, func(c *config.Config) error { return c.Validate() }); err != nil {
		t.Fatal(err)
	}
	if err = store.Reload(home); err != nil {
		t.Fatal(err)
	}
	request("PUT", path, viewA, host.URL, first, 200)
	request("PUT", path, viewA, host.URL, first, 409)
	inherited := read(viewA, "workspace")
	if inherited.HasOverride || len(inherited.WorkTypes) != 1 {
		t.Fatal("global definition was not inherited")
	}
	custom := work
	custom.Description = "Workspace A revision."
	change := workTypeDraft{Revision: inherited.Revision, WorkTypes: []config.WorkType{custom}}
	request("PUT", path+"?scope=workspace", viewA, host.URL, change, 200)
	saved := read(viewA, "workspace")
	if !saved.HasOverride || saved.WorkTypes[0].Description != custom.Description || read(viewB, "workspace").WorkTypes[0].Description != work.Description || read(viewB, "global").WorkTypes[0].Description != work.Description {
		t.Fatal("a scoped save escaped its workspace")
	}
	proposed := custom
	proposed.ID, proposed.Name = "draft", "Unpublished draft"
	try := map[string]any{"revision": saved.Revision, "prompt": "Rewrite a sentence.", "work_types": []config.WorkType{proposed}}
	request("POST", path+"/try?scope=workspace", viewA, "https://different.invalid", try, 403)
	badTry := map[string]any{"revision": base.Revision, "prompt": "Rewrite a sentence.", "work_types": []config.WorkType{proposed}}
	request("POST", path+"/try?scope=workspace", viewA, host.URL, badTry, 409)
	if votes.Load() != 0 {
		t.Fatal("invalid preview reached voter")
	}
	out := request("POST", path+"/try?scope=workspace", viewA, host.URL, try, 200)
	var preview struct {
		Destination, Model string
		WorkType           string `json:"work_type"`
	}
	if err := json.Unmarshal(out, &preview); err != nil || preview.Destination != "local" || preview.Model != "writer" || preview.WorkType != "draft" || votes.Load() != 1 {
		t.Fatal("bad preview", preview, err)
	}
	if after := read(viewA, "workspace"); after.Revision != saved.Revision || after.WorkTypes[0].ID != work.ID {
		t.Fatal("try published the draft")
	}
	request("DELETE", path+"?scope=workspace", viewA, host.URL, map[string]string{"revision": base.Revision}, 409)
	request("DELETE", path+"?scope=global", viewA, host.URL, map[string]string{"revision": saved.Revision}, 400)
	request("DELETE", path+"?scope=workspace", viewA, host.URL, map[string]string{"revision": saved.Revision}, 200)
	if reset := read(viewA, "workspace"); reset.HasOverride || reset.WorkTypes[0].Description != work.Description {
		t.Fatal("reset did not restore inheritance")
	}
}
