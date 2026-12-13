package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/media"
)

// The explicit install command seeds one editable work type. Re-running it
// preserves the operator's examples, ordering and enabled/disabled choice.
func enableImages(home string, args []string) error {
	flags := flag.NewFlagSet("enable-images", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flagModel := flags.String("model", "", "Global image worker to select (ming or flux3). Omit to preserve the current selection.")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	selected := *flagModel
	if flags.NArg() != 0 || flags.NFlag() > 0 && selected != "ming" && selected != "flux3" {
		return errors.New("usage: harness-router enable-images [--model ming|flux3]")
	}

	worker := media.New(home)
	defer worker.Close()
	return selectImageWorker(home, selected, worker.ReadyFor)
}

func selectImageWorker(home, selection string, ready func(string) bool) error {
	store, err := load(home)
	if err != nil {
		return err
	}
	if !store.Load().SetupVerified() {
		return config.ErrSetupRequired
	}
	if store.Load().TierFirst() {
		return errors.New("image work types require provider_first routing")
	}
	snapshot, err := store.WorkTypesFor(home, "")
	if err != nil {
		return err
	}
	types := snapshot.WorkTypes
	id := config.MingModelID
	if selection == "flux3" {
		id = config.Flux3ModelID
	}
	i := slices.IndexFunc(types, func(w config.WorkType) bool { return w.ID == imageWorkTypeID })
	if i < 0 {
		i = len(types)
		image := imageWorkType()
		image.Candidates = []config.WorkCandidate{{Model: id}}
		types = append(types, image)
	} else {
		image := &types[i]
		if image.Capability != config.ImageGeneration {
			return errors.New("image-generation already names a different work type")
		}
		if selection != "" {
			candidate := config.WorkCandidate{Model: id}
			for _, c := range image.Candidates {
				if c.Model == id {
					candidate = c
					break
				}
			}
			image.Candidates = []config.WorkCandidate{candidate}
		} else if len(image.Candidates) > 0 {
			id = image.Candidates[0].Model
		}
	}
	if !ready(id) {
		worker, _ := config.ImageModel(id)
		return fmt.Errorf("install and verify the local %s worker with scripts/install-%s.py first", id, worker.Protocol)
	}
	if _, err = store.RegisterImageModel(home, snapshot.Revision, id, types); err != nil {
		return err
	}
	state := "disabled"
	if types[i].Enabled {
		state = "enabled"
	}
	fmt.Printf("Registered %s. Global Image generation is %s.\n", id, state)
	return nil
}

const imageWorkTypeID = "image-generation"

func imageWorkType() config.WorkType {
	return config.WorkType{
		ID: imageWorkTypeID, Name: "Image generation", Enabled: true, Capability: config.ImageGeneration,
		Description:      "The user wants a new standalone picture as the finished deliverable. Draw, illustrate, paint, render, or generate the image from their supplied text. Exclude requests for code, explanations, prompt-writing, edits to existing images, or a task that also requires modifying project files.",
		PositiveExamples: []string{"Draw a fox reading a book.", "Create a square poster for our launch with OPEN STUDIO across the top.", "Generate an image of a snowy cabin.", "Illustrate a lighthouse on the coast.", "Paint a watercolor of a mountain lake."},
		NegativeExamples: []string{"Write code to generate thumbnails.", "Explain how image generation works.", "Write a prompt for an image generator.", "Edit this photo.", "Generate a report about image compression."},
		Candidates:       []config.WorkCandidate{{Model: config.MingModelID}},
	}
}
