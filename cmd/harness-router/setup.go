package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ryanhelms/harness-router/internal/config"
	"github.com/ryanhelms/harness-router/internal/egress"
	"github.com/ryanhelms/harness-router/internal/router"
	"github.com/ryanhelms/harness-router/internal/spi"
)

const subqModel = config.SubQDecisionModel

type setupChoice struct {
	provider, model, id, localURL, remoteURL, keyEnv string
	current                                          bool
}

func initialize(ctx context.Context, home string, args []string) error {
	return setupDecision(ctx, home, args, os.Stdin, os.Stdout, egress.NewForHome(home))
}

func setupDecision(ctx context.Context, home string, args []string, in io.Reader, out io.Writer, client *egress.Client) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(out)
	var choice setupChoice
	fs.StringVar(&choice.provider, "provider", "", "local, subq or systemone")
	fs.StringVar(&choice.model, "model", "", "provider's decision model ID")
	fs.StringVar(&choice.id, "id", "", "configuration ID to select or assign")
	fs.StringVar(&choice.localURL, "local-url", "", "direct loopback Ollama endpoint")
	fs.StringVar(&choice.remoteURL, "url", "", "System One base URL; HTTPS or literal loopback HTTP (generic services handle ordinary prompts only)")
	fs.StringVar(&choice.keyEnv, "key-env", "", "name of an environment variable containing a bearer key")
	fs.BoolVar(&choice.current, "current", false, "verify every currently configured decision model")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected setup arguments")
	}
	if choice == (setupChoice{}) {
		if err := choice.prompt(in, out); err != nil {
			return err
		}
	}
	id, chosen, err := choice.selection(home)
	if err != nil {
		return err
	}
	if err := config.LoadEnv(home); err != nil {
		return err
	}
	if err := config.CompleteSetup(home, id, chosen, func(c *config.Config) error {
		if err := router.VerifyDecisionModels(ctx, c, client); err != nil {
			return err
		}
		return ensureRouterToken(home)
	}); err != nil {
		return err
	}
	fmt.Fprintln(out, "Decision model setup verified.")
	store, err := load(home)
	if err != nil {
		return err
	}
	state := activateSaved(ctx, home, store.Load().Revision())
	fmt.Fprintf(out, "Configuration activation %s (saved revision %s).\n", state.Status, state.SavedRevision)
	exe, registerErr := os.Executable()
	if registerErr == nil {
		_, registerErr = RegisterSPIProviders(exe, version, spi.RegisterOptions{})
	}
	if registerErr != nil {
		fmt.Fprintf(out, "SPI registration failed (%v). Retry with harness-router spi-register.\n", registerErr)
	}
	return nil
}

func (s *setupChoice) prompt(in io.Reader, out io.Writer) error {
	fmt.Fprintln(out, "Choose a System One decision model. Local choices require an installed Ollama decision model.")
	fmt.Fprintln(out, "1. Local Tev1 4B (recommended)\n2. Local Tev1 0.8B\n3. Another installed Ollama decision model\n4. Remote SubQ Snap 1.3 (SUBQ_API_KEY)\n5. Custom remote System One service\n6. Verify the current configuration")
	reader := bufio.NewReader(in)
	read := func(label string) string {
		fmt.Fprint(out, label)
		line, _ := reader.ReadString('\n')
		return strings.TrimSpace(line)
	}
	switch read("Selection: ") {
	case "1":
		s.provider, s.model = "local", "tev1:4b"
	case "2":
		s.provider, s.model = "local", "tev1:0.8b"
	case "3":
		s.provider, s.model = "local", read("Installed decision model ID: ")
	case "4":
		s.provider = "subq"
	case "5":
		s.provider = "systemone"
		s.remoteURL = read("System One base URL (HTTPS, or literal loopback HTTP for ordinary prompts): ")
		s.model = read("Decision model ID: ")
		s.keyEnv = read("Bearer key environment variable name (blank for none): ")
	case "6":
		s.current = true
	default:
		return errors.New("choose a decision model, or supply --provider and --model")
	}
	return nil
}

func (s setupChoice) selection(home string) (string, config.Model, error) {
	if s.current {
		if s != (setupChoice{current: true}) {
			return "", config.Model{}, errors.New("--current cannot be combined with other setup options")
		}
		return "", config.Model{}, nil
	}
	if s.provider != "systemone" && (s.remoteURL != "" || s.keyEnv != "") {
		return "", config.Model{}, errors.New("--url and --key-env require --provider systemone")
	}
	if s.provider != "local" && s.localURL != "" {
		return "", config.Model{}, errors.New("--local-url requires --provider local")
	}
	choice := config.DecisionChoice{Provider: s.provider, ID: s.id, Model: s.model, URL: s.remoteURL}
	if s.provider == "local" {
		choice.URL = s.localURL
	}
	if s.provider == "" && s.id != "" {
		choice.Provider = "saved"
	}
	var active *config.Config
	if s.provider == "local" || s.provider == "systemone" {
		if store, err := load(home); err == nil {
			active = store.Load()
		}
	}
	return choice.ResolveForCLI(active, s.keyEnv)
}

func ensureRouterToken(home string) error {
	if config.Token() != "" {
		return nil
	}
	if _, set := os.LookupEnv("HARNESS_ROUTER_TOKEN"); set {
		return errors.New("HARNESS_ROUTER_TOKEN is explicitly empty; remove its empty assignment or supply a nonempty token")
	}
	path := filepath.Join(home, ".env")
	key := "HARNESS_ROUTER_TOKEN=" + config.Random() + "\n"
	if err := newExclusive(path, []byte(key)); err != nil {
		if !os.IsExist(err) {
			return err
		}
		if err := config.SecretFile(path); err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return err
		}
		_, writeErr := io.WriteString(f, "\n"+key)
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return err
		}
	}
	if err := config.LoadEnv(home); err != nil {
		return err
	}
	if config.Token() == "" {
		return errors.New("set HARNESS_ROUTER_TOKEN in the existing private environment file")
	}
	return nil
}
