package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/egress"
	"github.com/Helms-AI/harness-router/internal/ir"
	"github.com/Helms-AI/harness-router/internal/router"
)

type decisionProbeTransport struct {
	http.RoundTripper
	votes int
}

func (p *decisionProbeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/tags":
	case r.Method == http.MethodPost && r.URL.Path == "/api/show":
	case r.Method == http.MethodPost && r.URL.Path == "/v1/systemone":
		p.votes++
	default:
		return nil, fmt.Errorf("unexpected operation in decision-only test: %s %s", r.Method, r.URL.Path)
	}
	return p.RoundTripper.RoundTrip(r)
}

func liveTextCandidates(t *testing.T, cli *http.Client, base string) []string {
	t.Helper()
	read := func(method, path string, body []byte, out any) {
		t.Helper()
		req, err := http.NewRequest(method, base+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("Ollama %s returned %d", path, resp.StatusCode)
		}
		if err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
	var tags struct{ Models []struct{ Name string } }
	read(http.MethodGet, "/api/tags", nil, &tags)
	var candidates []string
	for _, tag := range tags.Models {
		if tag.Name == "" || strings.HasSuffix(tag.Name, ":cloud") || strings.HasSuffix(tag.Name, "-cloud") {
			continue
		}
		var show struct {
			Capabilities []string
			RemoteHost   string `json:"remote_host"`
			RemoteModel  string `json:"remote_model"`
		}
		b, _ := json.Marshal(map[string]string{"model": tag.Name})
		read(http.MethodPost, "/api/show", b, &show)
		if show.RemoteHost == "" && show.RemoteModel == "" && slices.Contains(show.Capabilities, "completion") && !slices.Contains(show.Capabilities, "decision") {
			candidates = append(candidates, tag.Name)
		}
	}
	slices.Sort(candidates)
	return candidates
}

func TestLiveTextWorkTypePreferredModel(t *testing.T) {
	base := strings.TrimSuffix(strings.TrimRight(os.Getenv("HARNESS_ROUTER_LIVE_SYSTEMONE_URL"), "/"), "/v1")
	if base == "" {
		t.Skip("requires a local Ollama Tev1 4B and two installed text generators")
	}
	if !config.IsLoopback(base) {
		t.Fatal("live preference test requires a loopback Ollama")
	}
	home := t.TempDir()
	cli := egress.NewForHome(home)
	guard := &decisionProbeTransport{RoundTripper: cli.HTTP.Transport}
	if closer, ok := guard.RoundTripper.(interface{ CloseIdleConnections() }); ok {
		defer closer.CloseIdleConnections()
	}
	cli.HTTP.Timeout = 30 * time.Second
	cli.HTTP.Transport = guard
	models := liveTextCandidates(t, cli.HTTP, base)
	if len(models) < 2 {
		t.Skip("requires two installed local models advertising text completion")
	}
	c := config.Unconfigured()
	c.Models["voter"] = config.Model{Model: "tev1:4b", URL: base, Local: true, Protocol: "systemone"}
	c.Decision = []string{"voter"}
	ids := []string{"ollama/" + models[0], "ollama/" + models[1]}
	for i, id := range ids {
		c.Models[id] = config.Model{Model: models[i], Protocol: "ollama", URL: base, Local: true, MaxContext: 4096}
	}
	c.WorkTypes = []config.WorkType{{ID: "translation", Name: "Translation", Description: "Translate text supplied by the user into a requested language.", Enabled: true, Capability: config.TextGeneration,
		Candidates: []config.WorkCandidate{{Model: ids[0], Preference: "The requested target language is French."}, {Model: ids[1], Preference: "The requested target language is Spanish."}}}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := router.VerifyDecisionModels(context.Background(), c, cli); err != nil {
		t.Fatal(err)
	}
	engine := router.New(cli)
	for i, lang := range []string{"French", "Spanish"} {
		prompt := "Translate this sentence into " + lang + ": The concert begins tonight."
		raw, _ := json.Marshal(ir.Object{"model": "auto", "messages": []ir.Object{{"role": "user", "content": prompt}}})
		req, err := ir.Parse("chat", raw, "test", home, "")
		if err != nil {
			t.Fatal(err)
		}
		before := guard.votes
		d := engine.Route(context.Background(), c, req)
		t.Logf("%s -> %s, work confidence %.3f, fallback %v, %s", lang, d.SelectedCandidate, d.Confidence, d.Chain, d.MetadataReason())
		if d.Destination != router.Local || d.WorkType != "translation" || d.SelectedCandidate != ids[i] || !slices.Equal(d.Chain, []string{ids[i], ids[1-i]}) || !strings.Contains(d.MetadataReason(), "preference matched") || guard.votes-before != 1 {
			t.Fatalf("Tev1 did not select the language-specific model: %+v", d)
		}
	}
}
