package ops

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ingress"
	"github.com/Helms-AI/harness-router/internal/service"
)

// ActivateSaved notifies the running daemon for home to reload the saved
// configuration revision and returns the resulting activation status.
func ActivateSaved(ctx context.Context, home, revision string) config.Activation {
	result := config.Activation{Status: "pending", SavedRevision: revision}
	// A machine may host other profiles. Only reload the daemon advertised by
	// this state directory after verifying its signed runtime identity.
	b, err := os.ReadFile(filepath.Join(home, "runtime.json"))
	if err != nil {
		return result
	}
	var advertised service.Runtime
	if json.Unmarshal(b, &advertised) != nil || advertised.Port <= 0 {
		return result
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rt, err := service.Status(ctx, home)
	if err != nil || rt.PID != advertised.PID || rt.Port != advertised.Port {
		return result
	}
	return AcknowledgeRevision(ctx, "http://127.0.0.1:"+strconv.Itoa(rt.Port), config.Token(), revision)
}

// AcknowledgeRevision requests a daemon reload at base and compares the active
// revision against the saved revision.
func AcknowledgeRevision(ctx context.Context, base, token, revision string) config.Activation {
	result := config.Activation{Status: "pending", SavedRevision: revision}
	var ack struct {
		ActiveRevision string `json:"active_revision"`
		SetupVerified  bool   `json:"setup_verified"`
	}
	if ingress.Control(ctx, base, token, "/_router/reload", nil, &ack) == nil {
		result = config.ActivationFor(revision, ack.ActiveRevision, ack.SetupVerified)
		if ack.ActiveRevision != "" && ack.ActiveRevision != revision {
			result.Status = "superseded"
		}
	}
	return result
}
