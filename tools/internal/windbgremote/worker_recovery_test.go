package windbgremote

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWorkerErrorPreservedByAllControlHandlers(t *testing.T) {
	for _, path := range []string{RouteCommand, RouteStep, RouteTargetResume, RouteTargetInterrupt} {
		t.Run(path, func(t *testing.T) {
			helper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeTestJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": ErrCodeWorkerUnresponsive, "message": "inner worker expired"}})
			}))
			defer helper.Close()
			backend, err := NewProxyBackend(Config{BackendURL: helper.URL})
			if err != nil {
				t.Fatal(err)
			}
			s := &Server{backend: backend}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("POST", path, strings.NewReader(`{"command":"r","timeout_ms":20}`))
			switch path {
			case RouteCommand:
				s.handleCommand(rec, req)
			case RouteStep:
				s.handleStepCommand(rec, req)
			case RouteTargetResume:
				s.handleTargetResume(rec, req)
			case RouteTargetInterrupt:
				s.handleTargetInterrupt(rec, req)
			}
			if rec.Code != 409 || !strings.Contains(rec.Body.String(), ErrCodeWorkerUnresponsive) {
				t.Fatalf("response: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
	if errors.Is(translateProxyError(&proxyErrorBody{Code: ErrCodeCommandFailed, Message: "ordinary failure"}), errWorkerUnresponsive) {
		t.Fatal("ordinary failure classified as worker expiry")
	}
}

func TestResumeWaitsForManagedRecovery(t *testing.T) {
	var resumes atomic.Int32
	helper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == RouteTargetResume {
			resumes.Add(1)
		}
		writeTestJSON(w, map[string]any{"ok": true, "result": Status{SessionState: SessionAttached, TargetState: TargetRunning}})
	}))
	defer helper.Close()
	backend, err := NewProxyBackend(Config{BackendURL: helper.URL})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{backend: backend, helperCfg: Config{ManageHelper: true}}
	s.recoveryInFlight.Store(true)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		s.handleTargetResume(rec, httptest.NewRequest("POST", RouteTargetResume, strings.NewReader(`{}`)))
		done <- rec
	}()
	select {
	case <-done:
		t.Fatal("resume returned before recovery completed")
	case <-time.After(50 * time.Millisecond):
	}
	if resumes.Load() != 0 {
		t.Fatal("resume reached the old helper during recovery")
	}
	s.recoveryInFlight.Store(false)
	select {
	case rec := <-done:
		if rec.Code != http.StatusOK || resumes.Load() != 1 {
			t.Fatalf("resume after recovery: %d %s, calls=%d", rec.Code, rec.Body.String(), resumes.Load())
		}
	case <-time.After(time.Second):
		t.Fatal("resume did not proceed after recovery")
	}
}

func TestManagedWorkerRecoveryNoReplayAndDetachWins(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX lifeline child")
	}
	var mu sync.Mutex
	state := Status{SessionState: SessionAttached, TargetState: TargetStopped}
	var commands, attaches, interrupts, resumes atomic.Int32
	helperHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case RouteCommand:
			commands.Add(1)
			state = Status{SessionState: SessionFailed, TargetState: TargetUnknown}
			writeTestJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": ErrCodeWorkerUnresponsive, "message": "inner worker expired"}})
			return
		case RouteAttach:
			attaches.Add(1)
			state = Status{SessionState: SessionAttached, TargetState: TargetRunning}
		case RouteDetach:
			state = Status{SessionState: SessionDetached, TargetState: TargetUnknown}
		case RouteTargetInterrupt:
			interrupts.Add(1)
			state = Status{SessionState: SessionAttached, TargetState: TargetStopped, LastStopReason: "interrupt"}
		case RouteTargetResume:
			resumes.Add(1)
			state = Status{SessionState: SessionAttached, TargetState: TargetRunning}
		}
		writeTestJSON(w, map[string]any{"ok": true, "result": state})
	}))
	defer helperHTTP.Close()
	script := filepath.Join(t.TempDir(), "helper")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec cat >/dev/null\n"), 0700); err != nil {
		t.Fatal(err)
	}
	backend, err := NewProxyBackend(Config{BackendURL: helperHTTP.URL})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{backend: backend, helper: startFakeHelper(t, "cat"), shutdownTimeout: time.Second, helperCfg: Config{ManageHelper: true, HelperExe: script, HelperListen: strings.TrimPrefix(helperHTTP.URL, "http://")}}
	s.wasAttached.Store(true)
	defer func() {
		s.shuttingDown.Store(true)
		s.lifecycleMu.Lock()
		defer s.lifecycleMu.Unlock()
		_ = s.stopHelperProcess()
	}()
	old := s.helper.cmd.Process.Pid
	rec := httptest.NewRecorder()
	s.handleCommand(rec, httptest.NewRequest("POST", RouteCommand, strings.NewReader(`{"command":".reload /f","timeout_ms":2}`)))
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), ErrCodeWorkerUnresponsive) {
		t.Fatalf("failed command: %d %s", rec.Code, rec.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	for attaches.Load() == 0 || s.recoveryInFlight.Load() {
		if time.Now().After(deadline) {
			t.Fatal("helper recovery did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	s.helperMu.Lock()
	fresh := s.helper.cmd.Process.Pid
	s.helperMu.Unlock()
	if fresh == old || commands.Load() != 1 || attaches.Load() != 1 || interrupts.Load() != 1 || resumes.Load() != 1 {
		t.Fatalf("replacement/replay/verification: old=%d new=%d commands=%d attaches=%d interrupts=%d resumes=%d", old, fresh, commands.Load(), attaches.Load(), interrupts.Load(), resumes.Load())
	}
	if st, err := backend.Resume(context.Background(), time.Second); err != nil || st.TargetState != TargetRunning {
		t.Fatalf("follow-up resume: %#v %v", st, err)
	}
	// Queue concurrent observations while detach takes ownership of lifecycle.
	s.lifecycleMu.Lock()
	mu.Lock()
	state = Status{SessionState: SessionFailed, TargetState: TargetUnknown}
	mu.Unlock()
	for i := 0; i < 10; i++ {
		s.scheduleManagedRecovery(errWorkerUnresponsive)
	}
	s.noteDetached()
	if err := s.stopHelperProcess(); err != nil {
		t.Fatal(err)
	}
	s.lifecycleMu.Unlock()
	deadline = time.Now().Add(time.Second)
	for s.recoveryInFlight.Load() {
		if time.Now().After(deadline) {
			t.Fatal("cancelled recovery stuck")
		}
		time.Sleep(time.Millisecond)
	}
	if !s.helperStopped() || attaches.Load() != 1 {
		t.Fatal("queued recovery undid detach")
	}
}

func TestWatcherStillRecoversUnmanagedFailedSession(t *testing.T) {
	backend := &watchTestBackend{status: Status{SessionState: SessionFailed, TargetState: TargetUnknown}, resetCh: make(chan struct{})}
	s := &Server{backend: backend}
	s.wasAttached.Store(true)
	since := time.Now().Add(-time.Second)
	var last SessionState
	s.watchSessionOnce(time.Millisecond, &since, &last, &recoveryState{})
	select {
	case <-backend.resetCh:
	default:
		t.Fatal("unmanaged recovery suppressed")
	}
}

func TestOldHelperResponseCannotOverwriteReplacementState(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	helper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		writeTestJSON(w, map[string]any{"ok": true, "result": Status{SessionState: SessionFailed, TargetState: TargetStopped}})
	}))
	defer helper.Close()
	generic, err := NewProxyBackend(Config{BackendURL: helper.URL})
	if err != nil {
		t.Fatal(err)
	}
	b := generic.(*proxyBackend)
	done := make(chan struct{})
	go func() { b.refreshStatus(context.Background()); close(done) }()
	<-entered
	b.invalidateStatus()
	b.storeStatusForGeneration(Status{SessionState: SessionAttached, TargetState: TargetRunning}, b.statusGeneration())
	close(release)
	<-done
	b.mu.RLock()
	st := b.status
	b.mu.RUnlock()
	if st.SessionState != SessionAttached || st.TargetState != TargetRunning {
		t.Fatalf("old lifecycle corrupted status: %#v", st)
	}
}

// verifyBackend models the wedge that makes verification necessary:
// reattaching always "succeeds" (a non-breaking attach only opens the
// transport), while the target answers a break-in only once it is reachable.
type verifyBackend struct {
	mu             sync.Mutex
	status         Status
	targetAnswers  bool
	resets         int
	interrupts     int
	resumes        int
	interruptErr   error
	stoppedOnBreak bool
	// breakInReason is the stop reason the verification break-in lands on.
	// Empty means the plain "interrupt" a live target produces; set it to
	// model a break-in that instead reveals a real event.
	breakInReason string
	resumeErr     error
}

func (b *verifyBackend) Attach(context.Context) (Status, error) { return b.snapshot(), nil }
func (b *verifyBackend) Detach(context.Context) (Status, error) { return Status{}, nil }

// Reset models a successful reattach: it reports attached, which is exactly
// what makes an unverified recovery look like a success.
func (b *verifyBackend) Reset(context.Context) (Status, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.resets++
	b.status = Status{SessionState: SessionAttached, TargetState: TargetRunning}
	return b.status, nil
}

func (b *verifyBackend) Interrupt(context.Context, time.Duration) (Status, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.interrupts++
	if !b.targetAnswers {
		if b.interruptErr != nil {
			return Status{}, b.interruptErr
		}
		return Status{}, errTargetUnresponsive
	}
	b.stoppedOnBreak = true
	reason := b.breakInReason
	if reason == "" {
		reason = "interrupt"
	}
	b.status = Status{SessionState: SessionAttached, TargetState: TargetStopped, LastStopReason: reason}
	return b.status, nil
}

func (b *verifyBackend) Resume(context.Context, time.Duration) (Status, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.resumes++
	if b.resumeErr != nil {
		return Status{}, b.resumeErr
	}
	b.status = Status{SessionState: SessionAttached, TargetState: TargetRunning}
	return b.status, nil
}

func (b *verifyBackend) resumeCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.resumes
}

func (b *verifyBackend) ExecuteCommand(context.Context, string, time.Duration) (CommandResult, error) {
	return CommandResult{}, errors.New("recovery must not run commands")
}

func (b *verifyBackend) StepCommand(context.Context, string, time.Duration) (CommandResult, error) {
	return CommandResult{}, errors.New("recovery must not replay commands")
}
func (b *verifyBackend) Status() Status { return b.snapshot() }
func (b *verifyBackend) Close() error   { return nil }

func (b *verifyBackend) snapshot() Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.status
}

func (b *verifyBackend) counts() (resets, interrupts int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.resets, b.interrupts
}

// A recovery that reattaches but cannot reach the target must not be taken for
// success: the session reads attached, so nothing else can ever re-fire.
func TestUnverifiedRecoveryRetriesUntilTargetAnswers(t *testing.T) {
	backend := &verifyBackend{status: Status{SessionState: SessionAttached, TargetState: TargetRunning}}
	s := &Server{backend: backend}
	s.wasAttached.Store(true)

	var (
		since      time.Time
		last       = SessionAttached
		recovery   recoveryState
		stuckAfter = time.Millisecond
	)

	// The session drops; recovery reattaches but the target stays unreachable.
	backend.status = Status{SessionState: SessionDisconnected, TargetState: TargetUnknown}
	s.watchSessionOnce(stuckAfter, &since, &last, &recovery)
	if !recovery.unverified {
		t.Fatal("a recovery whose target never answered was recorded as verified")
	}
	if _, interrupts := backend.counts(); interrupts != 1 {
		t.Fatalf("liveness was not verified: interrupts=%d", interrupts)
	}

	// The session now reads attached (the reattach set it). Without the retry
	// nothing would fire again and the target would stay parked forever.
	recovery.retryAt = time.Now().Add(-time.Second)
	s.watchSessionOnce(stuckAfter, &since, &last, &recovery)
	if _, interrupts := backend.counts(); interrupts != 2 {
		t.Fatalf("watcher did not retry an unverified recovery: interrupts=%d", interrupts)
	}

	// Once the target answers, the recovery is verified and retries stop.
	backend.mu.Lock()
	backend.targetAnswers = true
	backend.mu.Unlock()
	recovery.retryAt = time.Now().Add(-time.Second)
	s.watchSessionOnce(stuckAfter, &since, &last, &recovery)
	if recovery.unverified {
		t.Fatal("recovery stayed unverified after the target answered")
	}
	before, _ := backend.counts()
	recovery.retryAt = time.Now().Add(-time.Second)
	s.watchSessionOnce(stuckAfter, &since, &last, &recovery)
	if after, _ := backend.counts(); after != before {
		t.Fatalf("verified recovery kept retrying: resets %d -> %d", before, after)
	}
}

// The retry is bounded: a permanently dead target must produce a visible,
// finite failure rather than an endless restart loop.
func TestUnverifiedRecoveryStopsAfterCap(t *testing.T) {
	backend := &verifyBackend{status: Status{SessionState: SessionAttached, TargetState: TargetRunning}}
	s := &Server{backend: backend}
	s.wasAttached.Store(true)

	recovery := recoveryState{unverified: true, attempts: maxUnverifiedRecoveries, retryAt: time.Now().Add(-time.Second)}
	var since time.Time
	last := SessionAttached
	s.watchSessionOnce(time.Millisecond, &since, &last, &recovery)

	if _, interrupts := backend.counts(); interrupts != 0 {
		t.Fatalf("recovery continued past the cap: interrupts=%d", interrupts)
	}
	if !recovery.retryAt.IsZero() {
		t.Fatal("capped recovery left a retry armed")
	}
}

// A recovery that lands on an already-delivered stop is proof enough: the wire
// answered, so it must not spend a break-in (which on a parked bugcheck would
// be pointless work) and must never resume the target.
func TestRecoveryAcceptsDeliveredStopWithoutBreakIn(t *testing.T) {
	backend := &verifyBackend{status: Status{SessionState: SessionAttached, TargetState: TargetStopped}}
	s := &Server{backend: backend}

	if err := s.verifyRecoveredSession(context.Background(), backend.Status()); err != nil {
		t.Fatalf("a delivered stop must count as a live target: %v", err)
	}
	if _, interrupts := backend.counts(); interrupts != 0 {
		t.Fatalf("verification broke into an already-stopped target: interrupts=%d", interrupts)
	}
	if got := backend.resumeCount(); got != 0 {
		t.Fatalf("verification resumed a stop it did not create: resumes=%d", got)
	}
}

// The verification break-in is this function's own artifact, so it releases it.
// Leaving it in place freezes a guest that is booting after a VM reset: nothing
// else resumes that stop, so the reconcile waits out its window for a
// WinExecutor that can never answer.
func TestRecoveryReleasesItsOwnVerificationBreakIn(t *testing.T) {
	backend := &verifyBackend{
		status:        Status{SessionState: SessionAttached, TargetState: TargetRunning},
		targetAnswers: true,
	}
	s := &Server{backend: backend}

	if err := s.verifyRecoveredSession(context.Background(), backend.Status()); err != nil {
		t.Fatalf("verification should succeed against a live target: %v", err)
	}
	if _, interrupts := backend.counts(); interrupts != 1 {
		t.Fatalf("verification should spend exactly one break-in, got %d", interrupts)
	}
	if got := backend.resumeCount(); got != 1 {
		t.Fatalf("verification must release its own break-in, resumes=%d", got)
	}
	if st := backend.Status(); st.TargetState != TargetRunning {
		t.Fatalf("the target must be left running, got %#v", st)
	}
}

// If the break-in instead lands on a real event, that is not this function's
// artifact and must stay stopped; resuming a bugcheck would reboot the guest
// and destroy the crash.
func TestRecoveryLeavesRealEventStopped(t *testing.T) {
	for _, reason := range []string{"bugcheck", "breakpoint", "exception"} {
		t.Run(reason, func(t *testing.T) {
			backend := &verifyBackend{
				status:        Status{SessionState: SessionAttached, TargetState: TargetRunning},
				targetAnswers: true,
				breakInReason: reason,
			}
			s := &Server{backend: backend}

			if err := s.verifyRecoveredSession(context.Background(), backend.Status()); err != nil {
				t.Fatalf("the target answered, so verification should succeed: %v", err)
			}
			if got := backend.resumeCount(); got != 0 {
				t.Fatalf("a %s stop must never be resumed by the verification, resumes=%d", reason, got)
			}
			if st := backend.Status(); st.TargetState != TargetStopped {
				t.Fatalf("a %s stop must stay available for analysis, got %#v", reason, st)
			}
		})
	}
}

// A release that fails does not fail the verification: the target answered,
// which is what was being proven.
func TestRecoveryVerificationSurvivesFailedRelease(t *testing.T) {
	backend := &verifyBackend{
		status:        Status{SessionState: SessionAttached, TargetState: TargetRunning},
		targetAnswers: true,
		resumeErr:     errors.New("resume refused"),
	}
	s := &Server{backend: backend}

	if err := s.verifyRecoveredSession(context.Background(), backend.Status()); err != nil {
		t.Fatalf("a failed release must not fail a verification the target answered: %v", err)
	}
	if got := backend.resumeCount(); got != 1 {
		t.Fatalf("the release should be attempted exactly once, got %d", got)
	}
}

// A helper restart must release the kernel transport before killing the
// helper, or the replacement attaches onto a transport the target no longer
// answers on.
func TestHelperRestartDetachesBeforeStopping(t *testing.T) {
	backend := &orderedBackend{}
	s := &Server{backend: backend, helper: &helper{}, shutdownTimeout: time.Millisecond}

	_, _ = s.restartHelperProcess(errors.New("test"))

	if len(backend.calls) == 0 || backend.calls[0] != "detach" {
		t.Fatalf("restart did not release the transport first: calls=%v", backend.calls)
	}
}

// orderedBackend records the order of lifecycle calls.
type orderedBackend struct {
	mu    sync.Mutex
	calls []string
}

func (b *orderedBackend) note(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, name)
}

func (b *orderedBackend) Attach(context.Context) (Status, error) {
	b.note("attach")
	return Status{SessionState: SessionAttached}, nil
}

func (b *orderedBackend) Detach(context.Context) (Status, error) {
	b.note("detach")
	return Status{}, nil
}
func (b *orderedBackend) Reset(context.Context) (Status, error) {
	b.note("reset")
	return Status{}, nil
}
func (b *orderedBackend) Interrupt(context.Context, time.Duration) (Status, error) {
	b.note("interrupt")
	return Status{}, nil
}

func (b *orderedBackend) Resume(context.Context, time.Duration) (Status, error) {
	b.note("resume")
	return Status{}, nil
}

func (b *orderedBackend) ExecuteCommand(context.Context, string, time.Duration) (CommandResult, error) {
	return CommandResult{}, nil
}

func (b *orderedBackend) StepCommand(context.Context, string, time.Duration) (CommandResult, error) {
	return CommandResult{}, nil
}
func (b *orderedBackend) Status() Status { return Status{} }
func (b *orderedBackend) Close() error   { return nil }

// A deliberate /detach ends the session that the recovery bookkeeping
// describes. The watcher returns early for the whole detached gap, so stale
// unverified state is never re-evaluated there, and the next /attach used to
// be torn down on its first poll, discarding a session the user had just
// established and resuming a target they had deliberately stopped.
func TestDetachClearsRecoveryStateSoTheNextAttachSurvives(t *testing.T) {
	backend := &verifyBackend{status: Status{SessionState: SessionAttached, TargetState: TargetRunning}}
	s := &Server{backend: backend}
	s.helperCfg.ManageHelper = true
	s.wasAttached.Store(true)

	// A recovery that could not prove the target answers, left over from the
	// session that has since been detached.
	recovery := recoveryState{unverified: true, attempts: 1, retryAt: time.Now().Add(-time.Second)}

	var (
		since time.Time
		last  = SessionAttached
	)

	// Detached: s.helper is nil, so the watcher takes its early return.
	s.watchSessionOnce(time.Millisecond, &since, &last, &recovery)
	if recovery.unverified {
		t.Fatal("recovery bookkeeping from the detached session was carried across /detach; " +
			"it will fire against the next attach")
	}

	// The next attach is healthy and must be left alone.
	s.watchSessionOnce(time.Millisecond, &since, &last, &recovery)
	if _, interrupts := backend.counts(); interrupts != 0 {
		t.Fatalf("a freshly attached session was recovered out from under the user: interrupts=%d", interrupts)
	}
}

// The retry exists to prove the target answers. Once it has answered on its
// own, that proof is in hand: replacing a working helper to re-obtain it
// discards the stop the caller is holding.
func TestWireEventSettlesUnverifiedRecoveryWithoutRestarting(t *testing.T) {
	answeredAt := time.Now()
	reachable := true
	backend := &verifyBackend{status: Status{
		SessionState:    SessionAttached,
		TargetState:     TargetStopped,
		LastStopReason:  "interrupt",
		TargetReachable: &reachable,
		LastWireEventAt: &answeredAt,
	}}
	s := &Server{backend: backend}
	s.wasAttached.Store(true)

	recovery := recoveryState{
		unverified: true,
		attempts:   1,
		failedAt:   answeredAt.Add(-time.Minute),
		retryAt:    time.Now().Add(-time.Second),
	}

	var (
		since time.Time
		last  = SessionAttached
	)
	s.watchSessionOnce(time.Millisecond, &since, &last, &recovery)

	if recovery.unverified {
		t.Fatal("a target that answered on the wire after the failed recovery was still treated as unproven")
	}
	if _, interrupts := backend.counts(); interrupts != 0 {
		t.Fatalf("watcher spent a recovery although the target had already answered: interrupts=%d", interrupts)
	}
}

// Wire evidence older than the failed recovery proves nothing: it is exactly
// the cached claim the retry exists to get past, so the retry must still fire.
func TestStaleWireEventDoesNotSettleUnverifiedRecovery(t *testing.T) {
	staleAt := time.Now().Add(-5 * time.Minute)
	reachable := true
	backend := &verifyBackend{status: Status{
		SessionState:    SessionAttached,
		TargetState:     TargetRunning,
		TargetReachable: &reachable,
		LastWireEventAt: &staleAt,
	}}
	s := &Server{backend: backend}
	s.wasAttached.Store(true)

	recovery := recoveryState{
		unverified: true,
		attempts:   1,
		failedAt:   time.Now().Add(-time.Minute),
		retryAt:    time.Now().Add(-time.Second),
	}

	var (
		since time.Time
		last  = SessionAttached
	)
	s.watchSessionOnce(time.Millisecond, &since, &last, &recovery)

	if _, interrupts := backend.counts(); interrupts != 1 {
		t.Fatalf("a stale wire event suppressed the retry that strands a parked debuggee: interrupts=%d", interrupts)
	}
}
