package main

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/egress"
	"github.com/Helms-AI/harness-router/internal/ir"
	"github.com/Helms-AI/harness-router/internal/router"
)

// Exercise the same starter policy used by enable-images with real System One
// scores. Only the proposed image worker's availability is simulated here.
func TestLiveImageWorkType(t *testing.T) {
	url := os.Getenv("HARNESS_ROUTER_LIVE_SYSTEMONE_URL")
	if url == "" {
		t.Skip("requires local Ollama with Tev1 4B")
	}
	c := config.Defaults()
	c.Models["voter"] = config.Model{Model: "tev1:4b", Protocol: "systemone", Local: true, URL: url}
	c.Models[config.MingModelID] = config.MingModel()
	c.Decision = []string{"voter"}
	c.WorkTypes = []config.WorkType{imageWorkType()}
	client := egress.NewForHome(t.TempDir())
	defer client.HTTP.CloseIdleConnections()
	if err := router.VerifyDecisionModels(context.Background(), c, client); err != nil {
		t.Fatal(err)
	}
	e := router.New(client)
	e.Available = func(id string, _ config.Model) bool { return id == config.MingModelID }
	for _, tc := range []struct{ prompt, action string }{
		{"Draw a fox reading a book.", router.Local},
		{"Create a square launch poster with OPEN STUDIO in bold lettering.", router.Local},
		{"Generate an image of a snowy cabin.", router.Local},
		{"What is image generation?", router.Provider},
		{"Write a Python script that generates thumbnail images.", router.Provider},
		{"Write me a prompt to generate an image of a snowy cabin.", router.Provider},
		{"Draw a widescreen 16:9 landscape.", router.Provider},
	} {
		raw, _ := json.Marshal(ir.Object{"model": "auto", "messages": []ir.Object{{"role": "user", "content": tc.prompt}}})
		req, err := ir.Parse("chat", raw, "test", t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		d := e.Route(context.Background(), c, req)
		t.Logf("%q -> %s %s (%.3f, %.0f ms)", tc.prompt, d.Destination, d.SelectedCandidate, d.Confidence, d.DecisionMS)
		if d.Destination != tc.action || tc.action == router.Local && (d.SelectedCandidate != config.MingModelID || d.ImageSize != 1024) {
			t.Errorf("unexpected decision: %+v", d)
		}
	}
}
