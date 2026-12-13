// Package sessions supervises native harness processes independently of their observers.
package sessions

import (
	"context"
	"errors"
	"time"
)

var (
	ErrInvalid     = errors.New("invalid session request")
	ErrNotFound    = errors.New("session or group not found in this workspace")
	ErrConflict    = errors.New("session operation conflicts with the current state")
	ErrControl     = errors.New("session controller required")
	ErrDenied      = errors.New("native dispatch denied by workspace policy")
	ErrUnavailable = errors.New("native harness is unavailable")
	ErrClosed      = errors.New("session supervisor closed")
)

type Target struct {
	Kind       string
	Executable string
	Model      string
	ProfileDir string
}

type Options struct {
	Ensure    func(ctx context.Context, cwd, target string, install, signIn bool) (Target, error)
	Authorize func(ctx context.Context, cwd, target, prompt string) error
	Resolve   func(ctx context.Context, cwd, target string) (Target, error)
	Outcome   func(Outcome)
	// Driver is injectable for protocol conformance tests and trusted native integrations.
	Driver Driver
	// RetainReplay opts into encrypted, time-limited transcript storage.
	RetainReplay time.Duration
	ReplayLimit  int
}

type Outcome struct {
	Workspace, Target, Model, SessionID, TurnID, GroupID, Status string
	ElapsedMS                                                    int64
	Usage                                                        *Usage
}

type Request struct {
	InstallIfMissing bool     `json:"install_if_missing,omitempty"`
	SignIn           bool     `json:"sign_in,omitempty"`
	Op               string   `json:"op"`
	ID               string   `json:"id,omitempty"`
	Target           string   `json:"target,omitempty"`
	ExpectedKind     string   `json:"expected_kind,omitempty"`
	ExpectedModel    string   `json:"expected_model,omitempty"`
	Targets          []string `json:"targets,omitempty"`
	Prompt           string   `json:"prompt,omitempty"`
	After            uint64   `json:"after,omitempty"`
	WaitMS           int      `json:"wait_ms,omitempty"`
	Limit            int      `json:"limit,omitempty"`
	Key              string   `json:"key,omitempty"`
	Controller       string   `json:"controller,omitempty"`
	Approval         string   `json:"approval,omitempty"`
	Allow            bool     `json:"allow,omitempty"`
	Mode             string   `json:"mode,omitempty"`
}

type Usage struct {
	InputTokens      *int64 `json:"input_tokens,omitempty"`
	OutputTokens     *int64 `json:"output_tokens,omitempty"`
	CacheReadTokens  *int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens *int64 `json:"cache_write_tokens,omitempty"`
	ThinkingTokens   *int64 `json:"thinking_tokens,omitempty"`
}

type Session struct {
	ID       string    `json:"id"`
	Target   string    `json:"target"`
	Mode     string    `json:"mode"`
	Status   string    `json:"status"`
	Model    string    `json:"model,omitempty"`
	NativeID string    `json:"native_id,omitempty"`
	TurnID   string    `json:"turn_id,omitempty"`
	Worktree string    `json:"worktree,omitempty"`
	Error    string    `json:"error,omitempty"`
	Created  time.Time `json:"created"`
}

type Turn struct {
	RetryOf         string   `json:"retry_of,omitempty"`
	ID              string   `json:"id"`
	SessionID       string   `json:"session_id"`
	GroupID         string   `json:"group_id,omitempty"`
	Target          string   `json:"target"`
	Status          string   `json:"status"`
	Model           string   `json:"model,omitempty"`
	Final           string   `json:"final,omitempty"`
	OutputAvailable bool     `json:"output_available"`
	Truncated       bool     `json:"truncated,omitempty"`
	Error           string   `json:"error,omitempty"`
	ElapsedMS       int64    `json:"elapsed_ms,omitempty"`
	Usage           *Usage   `json:"usage,omitempty"`
	Artifacts       []string `json:"artifacts,omitempty"`
}

type Group struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Children []Turn `json:"children"`
}

type Event struct {
	Seq       uint64    `json:"seq"`
	At        time.Time `json:"at"`
	SessionID string    `json:"session_id"`
	TurnID    string    `json:"turn_id,omitempty"`
	GroupID   string    `json:"group_id,omitempty"`
	Target    string    `json:"target"`
	Type      string    `json:"type"`
	Text      string    `json:"text,omitempty"`
	Approval  string    `json:"approval,omitempty"`
	Status    string    `json:"status,omitempty"`
}

type Response struct {
	Diff       string    `json:"diff,omitempty"`
	Truncated  bool      `json:"truncated,omitempty"`
	Session    *Session  `json:"session,omitempty"`
	Sessions   []Session `json:"sessions,omitempty"`
	Turn       *Turn     `json:"turn,omitempty"`
	Group      *Group    `json:"group,omitempty"`
	Events     []Event   `json:"events,omitempty"`
	Next       uint64    `json:"next"`
	Gap        bool      `json:"gap,omitempty"`
	Done       bool      `json:"done,omitempty"`
	Controller string    `json:"controller,omitempty"`
}

type Spec struct {
	Target                                                                              Target
	Workspace, Directory, Mode, NativeID, SessionID, DispatchToken, RouterHome, TempDir string
}

type Hooks struct {
	Emit    func(kind, text string)
	Approve func(ctx context.Context, description string) bool
}

type Completion struct {
	Final, Model string
	Usage        *Usage
}

type Driver interface {
	Open(context.Context, Spec) (Conversation, error)
}

type Conversation interface {
	ID() string
	Run(context.Context, string, Hooks) (Completion, error)
	Close()
}
