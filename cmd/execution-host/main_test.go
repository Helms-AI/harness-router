//go:build darwin || linux

package main

import (
	"context"
	"testing"
)

func TestExplicitMode(t *testing.T) {
	for _, args := range [][]string{nil, {"--socket", "absent"}, {"--profile", "absent", "--locked"}, {"--initialize", "--locked"}, {"--initialize", "--profile", "absent", "--socket", "absent"}} {
		if run(context.Background(), args) == nil {
			t.Fatal("unexpected host startup")
		}
	}
}
