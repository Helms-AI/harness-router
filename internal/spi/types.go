// Package spi defines Harness SPI v0.2 wire envelopes and exec provider registration.
package spi

import "fmt"

// Version is the Harness SPI wire protocol version implemented by this package.
const Version = "0.2"

// ErrorCode identifies a structured Harness SPI error returned on the wire.
type ErrorCode string

const (
	ErrInvalidRequest   ErrorCode = "INVALID_REQUEST"
	ErrInvalidParams    ErrorCode = "INVALID_PARAMS"
	ErrUnsupportedOp    ErrorCode = "UNSUPPORTED_OP"
	ErrTimeout          ErrorCode = "TIMEOUT"
	ErrUnavailable      ErrorCode = "UNAVAILABLE"
	ErrPermissionDenied ErrorCode = "PERMISSION_DENIED"
	ErrSchemaMismatch   ErrorCode = "SCHEMA_MISMATCH"
	ErrInternal         ErrorCode = "INTERNAL"
)

// TransportKind identifies a supported Harness SPI provider transport.
type TransportKind string

const TransportExec TransportKind = "exec"

// WireError represents a structured SPI error envelope payload.
type WireError struct {
	Code      ErrorCode `json:"code"`
	Message   string    `json:"message"`
	Retryable bool      `json:"retryable,omitempty"`
}

func (e *WireError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("spi %s: %s", e.Code, e.Message)
}

// WireRequestContext carries caller, workspace, and deadline metadata across transports.
type WireRequestContext struct {
	Caller        string `json:"caller,omitempty"`
	Workspace     string `json:"workspace,omitempty"`
	TraceID       string `json:"traceId,omitempty"`
	DeadlineMs    int64  `json:"deadlineMs,omitempty"`
	ContractRange string `json:"contractRange,omitempty"`
}

// WireRequestEnvelope is the typed Envelope Wrapper sent over exec/ipc transports.
type WireRequestEnvelope[TParams any] struct {
	SPI             string             `json:"spi"`
	ID              string             `json:"id"`
	Contract        string             `json:"contract"`
	ContractVersion string             `json:"contractVersion,omitempty"`
	Op              string             `json:"op"`
	Params          TParams            `json:"params"`
	Context         WireRequestContext `json:"context,omitempty"`
}

// WireResponseMetadata captures transport-level timing and staleness diagnostics.
type WireResponseMetadata struct {
	DurationMs int64 `json:"durationMs,omitempty"`
	Stale      bool  `json:"stale,omitempty"`
}

// WireResponseEnvelope is the typed Envelope Wrapper received from exec/ipc providers.
type WireResponseEnvelope[TResult any] struct {
	SPI             string                `json:"spi"`
	ID              string                `json:"id"`
	OK              bool                  `json:"ok"`
	Provider        string                `json:"provider"`
	ContractVersion string                `json:"contractVersion,omitempty"`
	Result          *TResult              `json:"result,omitempty"`
	Error           *WireError            `json:"error,omitempty"`
	Meta            *WireResponseMetadata `json:"meta,omitempty"`
}

// ExecTransportConfig configures an NDJSON stdio subprocess provider.
type ExecTransportConfig struct {
	Command   string            `json:"command"`
	Args      []string          `json:"args,omitempty"`
	TimeoutMs int64             `json:"timeoutMs,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
}

// ProviderMetadata holds structured provenance fields on a provider descriptor.
type ProviderMetadata struct {
	RegisteredBy string `json:"registeredBy,omitempty"`
	RegisteredAt string `json:"registeredAt,omitempty"`
}

// ProviderDescriptor models a provider JSON file under <spiHome>/contracts/<contract>/providers/.
type ProviderDescriptor struct {
	SPIVersion      string               `json:"spiVersion"`
	Contract        string               `json:"contract"`
	ContractVersion string               `json:"contractVersion,omitempty"`
	ContractURI     string               `json:"contractUri,omitempty"`
	ID              string               `json:"id"`
	Name            string               `json:"name,omitempty"`
	Version         string               `json:"version,omitempty"`
	Enabled         *bool                `json:"enabled,omitempty"`
	Priority        int                  `json:"priority,omitempty"`
	Stage           string               `json:"stage,omitempty"`
	Features        []string             `json:"features,omitempty"`
	Transport       TransportKind        `json:"transport"`
	Exec            *ExecTransportConfig `json:"exec,omitempty"`
	Metadata        *ProviderMetadata    `json:"metadata,omitempty"`
}

// RegisterResult reports the outcome of registering a provider descriptor.
type RegisterResult struct {
	OK      bool   `json:"ok"`
	File    string `json:"file,omitempty"`
	Skipped bool   `json:"skipped,omitempty"`
	Reason  string `json:"reason,omitempty"`
}
