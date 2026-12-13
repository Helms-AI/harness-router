package spi

const ContractAgentInvocation = "agent-invocation@0.1"

// SpiPingResult is the standard response payload for the spi.ping health check op.
type SpiPingResult struct {
	Pong bool `json:"pong"`
}

// --- agent-invocation@0.1 ---

type AgentTargetInfo struct {
	ID           string   `json:"id"`
	Harness      string   `json:"harness"`
	Status       string   `json:"status"`
	Name         string   `json:"name,omitempty"`
	Model        string   `json:"model,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
}

type AgentInvocationListTargetsParams struct {
	Harness            *string `json:"harness,omitempty"`
	IncludeUnavailable bool    `json:"includeUnavailable,omitempty"`
}

type AgentInvocationListTargetsResult struct {
	Targets       []AgentTargetInfo `json:"targets"`
	DefaultTarget *string           `json:"defaultTarget,omitempty"`
}

type AgentInvocationInvokeTurnParams struct {
	Prompt    string  `json:"prompt"`
	Target    *string `json:"target,omitempty"`
	Cwd       *string `json:"cwd,omitempty"`
	SessionID *string `json:"sessionId,omitempty"`
	Model     *string `json:"model,omitempty"`
	TimeoutMs int64   `json:"timeoutMs,omitempty"`
	ReadOnly  bool    `json:"readOnly,omitempty"`
}

type AgentInvocationInvokeTurnResult struct {
	OK         bool   `json:"ok"`
	Target     string `json:"target"`
	Output     string `json:"output"`
	SessionID  string `json:"sessionId,omitempty"`
	ExitCode   *int   `json:"exitCode,omitempty"`
	DurationMs *int64 `json:"durationMs,omitempty"`
	Model      string `json:"model,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
}

type AgentInvocationFanoutParams struct {
	Targets        []string `json:"targets"`
	Prompt         string   `json:"prompt"`
	Cwd            string   `json:"cwd,omitempty"`
	TimeoutMs      int64    `json:"timeoutMs,omitempty"`
	MaxConcurrency int      `json:"maxConcurrency,omitempty"`
	ReadOnly       bool     `json:"readOnly,omitempty"`
}

type AgentInvocationFanoutChildResult struct {
	Target     string `json:"target"`
	OK         bool   `json:"ok"`
	SessionID  string `json:"sessionId,omitempty"`
	Output     string `json:"output,omitempty"`
	Error      string `json:"error,omitempty"`
	DurationMs int64  `json:"durationMs,omitempty"`
}

type AgentInvocationFanoutResult struct {
	Results    []AgentInvocationFanoutChildResult `json:"results"`
	Succeeded  int                                `json:"succeeded"`
	Failed     int                                `json:"failed"`
	DurationMs int64                              `json:"durationMs,omitempty"`
}

type AgentInvocationListSessionsParams struct {
	Target string `json:"target,omitempty"`
	Status string `json:"status,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

type AgentInvocationSessionInfo struct {
	SessionID string `json:"sessionId"`
	Target    string `json:"target"`
	Harness   string `json:"harness"`
	Status    string `json:"status"`
	Cwd       string `json:"cwd,omitempty"`
	StartedAt string `json:"startedAt,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

type AgentInvocationListSessionsResult struct {
	Sessions []AgentInvocationSessionInfo `json:"sessions"`
}
