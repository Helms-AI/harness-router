package main

import (
	"context"
	"errors"
	"io"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ops"
)

func runRules(args []string, in io.Reader, out io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: harness-router rules get|schema|preview|apply|reset")
	}
	return ops.RunRules(context.Background(), config.Home(), "", args[0], in, out)
}
