package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	bundle "github.com/Helms-AI/harness-router"
	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/egress"
	"github.com/Helms-AI/harness-router/internal/router"
)

func runEvaluation(ctx context.Context, home string, args []string) error {
	fs := flag.NewFlagSet("eval-router", flag.ContinueOnError)
	path := fs.String("fixture", "", "JSONL fixture inside the current workspace")
	voter := fs.String("decision-model", "", "Evaluate only this configured decision-model alias")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: eval-router [--fixture FILE] [--decision-model ID]")
	}
	store, err := load(home)
	if err != nil {
		return err
	}
	c := store.Load()
	if !c.SetupVerified() {
		return config.ErrSetupRequired
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return err
	}
	scoped := *c.ForWorkspace(cwd)
	if *voter != "" {
		if _, ok := scoped.Models[*voter]; !ok {
			return fmt.Errorf("unknown decision model %q", *voter)
		}
		scoped.Decision = []string{*voter}
		if err = scoped.ValidateDecisionSelection(); err != nil {
			return err
		}
	}
	var raw []byte
	if *path != "" {
		actual, err := filepath.Abs(*path)
		if err != nil {
			return err
		}
		actual, err = filepath.EvalSymlinks(actual)
		if err != nil {
			return err
		}
		if !config.Within(cwd, actual) {
			return errors.New("fixture must be inside the current workspace")
		}
		f, err := os.Open(actual)
		if err != nil {
			return err
		}
		defer f.Close()
		raw, err = io.ReadAll(io.LimitReader(f, (4<<20)+1))
		if err != nil {
			return err
		}
		if len(raw) == 0 || len(raw) > 4<<20 {
			return errors.New("fixture must be between 1 byte and 4 MiB")
		}
	} else if scoped.TierFirst() {
		raw = bundle.Eval
	}
	client := egress.NewForHome(home)
	defer client.HTTP.CloseIdleConnections()
	var score router.Score
	if *path != "" && !scoped.TierFirst() {
		score, err = router.EvaluateProviderFixture(ctx, &scoped, client, raw, cwd)
	} else {
		router.Warm(ctx, &scoped, client)
		score, err = router.Evaluate(ctx, &scoped, client, raw)
	}
	if err != nil {
		return err
	}
	if err = printJSON(score); err != nil {
		return err
	}
	if !score.Passed {
		return errors.New("routing evaluation gate failed; inspect the scorecard")
	}
	return nil
}
