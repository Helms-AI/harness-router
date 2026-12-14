package main

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/Helms-AI/harness-router/internal/ops"
)

func configCommand(ctx context.Context, home string, args []string, in io.Reader, out io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: harness-router config get|preview|apply|try|verify")
	}
	return ops.RunConfig(ctx, home, "", args[0], in, out)
}

// Emit bounded, structured diagnostics for terminal callers.
func configCLIResult(err error) error {
	return ops.WriteConfigError(os.Stdout, err)
}
