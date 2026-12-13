package ingress

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/Helms-AI/harness-router/internal/config"
	"os"
	"path/filepath"
	"time"
)

// Explicit diagnostic captures are isolated from telemetry. The queue and
// retained bytes are bounded even when a filesystem stalls.
type payload struct {
	Timestamp time.Time `json:"timestamp"`
	Protocol  string    `json:"protocol"`
	Prefix    string    `json:"request_prefix"`
	Truncated bool      `json:"truncated"`
}

func (s *Server) EnablePayloadDebug(ctx context.Context) error {
	path := filepath.Join(s.Home, "debug-payloads.jsonl")
	if err := config.SecretFile(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	f, e := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	s.debug = make(chan payload, 16)
	go func() {
		defer f.Close()
		enc := json.NewEncoder(f)
		for {
			select {
			case <-ctx.Done():
				return
			case v := <-s.debug:
				if err := enc.Encode(v); err != nil {
					fmt.Fprintln(os.Stderr, "debug capture:", err)
					return
				}
			}
		}
	}()
	return nil
}
func (s *Server) capture(protocol string, raw []byte) {
	if s.debug == nil {
		return
	}
	n := min(len(raw), 64<<10)
	v := payload{time.Now().UTC(), protocol, string(raw[:n]), n < len(raw)}
	select {
	case s.debug <- v:
	default:
	}
}
