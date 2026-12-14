package windbgremote

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type handlerTestBackend struct {
	err         error
	attachCalls int
	status      Status
}

func (b *handlerTestBackend) Attach(context.Context) (Status, error) {
	b.attachCalls++
	return b.status, nil
}
func (b *handlerTestBackend) Detach(context.Context) (Status, error) { return Status{}, nil }
func (b *handlerTestBackend) Reset(context.Context) (Status, error)  { return Status{}, nil }
func (b handlerTestBackend) Interrupt(context.Context, time.Duration) (Status, error) {
	return Status{}, b.err
}
func (b handlerTestBackend) Resume(context.Context, time.Duration) (Status, error) {
	return Status{}, b.err
}
func (b handlerTestBackend) ExecuteCommand(context.Context, string, time.Duration) (CommandResult, error) {
	return CommandResult{}, nil
}
func (b handlerTestBackend) StepCommand(context.Context, string, time.Duration) (CommandResult, error) {
	return CommandResult{}, nil
}
func (b handlerTestBackend) Status() Status { return Status{} }
func (b handlerTestBackend) Close() error   { return nil }

func TestAttachHandlerIgnoresBodyAndAttaches(t *testing.T) {
	t.Parallel()

	backend := &handlerTestBackend{status: Status{SessionState: SessionAttached, TargetState: TargetRunning}}
	srv := &Server{backend: backend}
	// A stale/legacy body must be ignored; attach is always non-breaking.
	req := httptest.NewRequest(http.MethodPost, "/attach", strings.NewReader(`{"initial_break":true}`))
	rec := httptest.NewRecorder()

	srv.handleAttach(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if backend.attachCalls != 1 {
		t.Fatalf("attach calls = %d, want 1", backend.attachCalls)
	}
	if !srv.wasAttached.Load() {
		t.Fatal("successful attached status should mark the session as previously attached")
	}
}

func TestTargetControlHandlersPreserveSessionNotReadyCode(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		handler func(*Server, http.ResponseWriter, *http.Request)
	}{
		{name: "interrupt", handler: (*Server).handleTargetInterrupt},
		{name: "resume", handler: (*Server).handleTargetResume},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := &Server{backend: &handlerTestBackend{err: fmtWrappedSessionNotReady()}}
			req := httptest.NewRequest(http.MethodPost, "/target/"+tc.name, strings.NewReader(`{"timeout_ms":1000}`))
			rec := httptest.NewRecorder()

			tc.handler(srv, rec, req)

			if rec.Code != http.StatusConflict {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusConflict)
			}
			if body := rec.Body.String(); !strings.Contains(body, ErrCodeSessionNotReady) {
				t.Fatalf("body = %s, want %s", body, ErrCodeSessionNotReady)
			}
		})
	}
}

func fmtWrappedSessionNotReady() error {
	return errors.Join(errSessionNotReady, errors.New("session not ready: target acquisition in progress"))
}
