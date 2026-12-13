package egress

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/Helms-AI/harness-router/internal/config"
)

// A loopback Ollama server can front cloud-only models. Inspect the installed
// manifest without sending any prompt before routing a private inference.
func (c *Client) VerifyLocal(ctx context.Context, m config.Model) error {
	if !m.Local || !config.IsLoopback(m.URL) {
		return errors.New("private inference requires direct local endpoint")
	}
	if m.Protocol != "ollama" && !m.DecisionOnly() {
		return nil
	}
	// A System One base URL may already end in /v1. Ollama's manifest
	// endpoint is its native /api/show route on the same server.
	if m.DecisionOnly() {
		m.URL = strings.TrimSuffix(strings.TrimRight(m.URL, "/"), "/v1")
	}
	resp, e := c.Post(ctx, m, "/api/show", O{"model": m.Model})
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New("cannot verify installed Ollama model")
	}
	var v struct {
		Error        json.RawMessage `json:"error"`
		RemoteHost   string          `json:"remote_host"`
		RemoteModel  string          `json:"remote_model"`
		ModelInfo    map[string]any  `json:"model_info"`
		Modelfile    string          `json:"modelfile"`
		Capabilities []string        `json:"capabilities"`
	}
	const maxManifest = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxManifest+1))
	if err != nil {
		return err
	}
	if len(raw) > maxManifest || json.Unmarshal(raw, &v) != nil || v.Error != nil {
		return errors.New("invalid Ollama model manifest")
	}
	if v.RemoteHost != "" || v.RemoteModel != "" || len(v.ModelInfo) == 0 || strings.Contains("\n"+strings.ToLower(v.Modelfile), "\nremotehost ") {
		return errors.New("Ollama model is remote or not installed locally")
	}
	if m.DecisionOnly() && !slices.Contains(v.Capabilities, "decision") {
		return errors.New("installed Ollama model does not advertise the decision capability")
	}
	return nil
}
