//go:build darwin || linux

// execution-host serves one explicitly selected, private execution endpoint.
package main

import (
	"context"
	"flag"
	"fmt"
	"github.com/ryanhelms/harness-router/internal/execution"
	"io"
	"os"
	"os/signal"
	"syscall"
)

func run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("execution-host", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts execution.LocalOptions
	fs.StringVar(&opts.Socket, "socket", "", "private Unix socket path")
	fs.StringVar(&opts.Profile, "profile", "", "private authority profile")
	fs.BoolVar(&opts.Locked, "locked", false, "health only")
	init := fs.Bool("initialize", false, "enroll a new store")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		return os.ErrInvalid
	}
	if *init {
		if opts.Locked || opts.Socket != "" || opts.Profile == "" {
			return os.ErrInvalid
		}
		return execution.ProvisionLocal(ctx, opts.Profile)
	}
	return execution.ServeLocal(ctx, opts)
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "execution-host: private startup denied or unavailable")
		os.Exit(1)
	}
}
