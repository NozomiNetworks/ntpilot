package windbgremote

import (
	"context"
	"time"
)

// Backend is the interface for debugger backends.
type Backend interface {
	Attach(ctx context.Context) (Status, error)
	Detach(ctx context.Context) (Status, error)
	Reset(ctx context.Context) (Status, error)
	Interrupt(ctx context.Context, timeout time.Duration) (Status, error)
	Resume(ctx context.Context, timeout time.Duration) (Status, error)
	ExecuteCommand(ctx context.Context, command string, timeout time.Duration) (CommandResult, error)
	StepCommand(ctx context.Context, command string, timeout time.Duration) (CommandResult, error)
	Status() Status
	Close() error
}

// NewBackend constructs the debugger backend. windbgremote acts purely as a
// TLS terminator in front of the local dbgeng-rest helper, so the only backend
// is the DbgEng proxy.
func NewBackend(cfg Config) (Backend, error) {
	return NewProxyBackend(cfg)
}
