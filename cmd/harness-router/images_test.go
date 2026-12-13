package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
)

func TestSelectImageWorkerAtomicallyPreservesScopedPolicy(t *testing.T) {
	home, ws := t.TempDir(), t.TempDir()
	voter := config.Model{Model: "test-decision", Protocol: "systemone", URL: "http://127.0.0.1:1"}
	if err := config.CompleteSetup(home, "judge", voter, func(c *config.Config) error { return c.Validate() }); err != nil {
		t.Fatal(err)
	}
	ready := func(string) bool { return true }
	if err := selectImageWorker(home, "", ready); err != nil {
		t.Fatal(err)
	}
	read := func() *config.Store {
		t.Helper()
		s, err := load(home)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := read()
	before, err := s.WorkTypesFor(home, "")
	if err != nil || len(before.WorkTypes) != 1 || before.WorkTypes[0].Candidates[0].Model != config.MingModelID {
		t.Fatalf("missing Ming default: %v %v", before, err)
	}
	w := before.WorkTypes[0]
	w.Description = "A customized image generator."
	w.PositiveExamples = []string{"Draw the moon."}
	w.Enabled = false
	global, err := s.SaveWorkTypesFor(home, "", before.Revision, []config.WorkType{w})
	if err != nil {
		t.Fatal(err)
	}
	scoped := w
	scoped.Description = "This workspace uses Ming."
	scoped.Enabled = true
	if _, err = s.SaveWorkTypesFor(home, ws, global.Revision, []config.WorkType{scoped}); err != nil {
		t.Fatal(err)
	}
	raw := func() []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(home, "config.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	initial := raw()
	if err := enableImages(home, []string{"--model", "flux3"}); err == nil || !bytes.Equal(initial, raw()) {
		t.Fatal("an uninstalled worker changed configuration")
	}
	if err := enableImages(home, []string{"--model", "unregistered"}); err == nil || !bytes.Equal(initial, raw()) {
		t.Fatal("unknown worker accepted")
	}
	if err := selectImageWorker(home, "flux3", func(id string) bool { return id == config.Flux3ModelID }); err != nil {
		t.Fatal(err)
	}
	check := read().Load()
	if !check.SetupVerified() || check.Models[config.MingModelID] != config.MingModel() || check.Models[config.Flux3ModelID] != config.Flux3Model() {
		t.Fatal("worker registration or setup changed")
	}
	expected := w
	expected.Candidates = []config.WorkCandidate{{Model: config.Flux3ModelID}}
	if !reflect.DeepEqual(*check.WorkType(imageWorkTypeID), expected) || !reflect.DeepEqual(*check.ForWorkspace(ws).WorkType(imageWorkTypeID), scoped) {
		t.Fatalf("affected work types %+v, %+v", check.WorkType(imageWorkTypeID), check.ForWorkspace(ws).WorkType(imageWorkTypeID))
	}
	active := raw()
	if err := selectImageWorker(home, "", func(id string) bool { return id == config.Flux3ModelID }); err != nil || !bytes.Equal(active, raw()) {
		t.Fatalf("unqualified enable changed FLUX selection: %v", err)
	}
	conflicting := append(append([]byte{}, active...), []byte("\n# concurrent editor\n")...)
	if err := selectImageWorker(home, "ming", func(string) bool {
		if err := os.WriteFile(filepath.Join(home, "config.yaml"), conflicting, 0600); err != nil {
			t.Fatal(err)
		}
		return true
	}); !errors.Is(err, config.ErrRoutingConflict) || !bytes.Equal(conflicting, raw()) {
		t.Fatalf("concurrent change overwritten: %v", err)
	}
	if err := selectImageWorker(home, "ming", ready); err != nil {
		t.Fatal(err)
	}
	final := read().Load()
	if !reflect.DeepEqual(*final.WorkType(imageWorkTypeID), w) || !reflect.DeepEqual(*final.ForWorkspace(ws).WorkType(imageWorkTypeID), scoped) || final.Models[config.Flux3ModelID] != config.Flux3Model() {
		t.Fatal("switching back lost scoped policy or registration")
	}
}
