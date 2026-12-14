package main

import (
	"context"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ops"
)

type activation = config.Activation

func activateSaved(ctx context.Context, home, revision string) activation {
	return ops.ActivateSaved(ctx, home, revision)
}

func acknowledgeRevision(ctx context.Context, base, token, revision string) activation {
	return ops.AcknowledgeRevision(ctx, base, token, revision)
}
