package windbgremote

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NozomiNetworks/ntpilot/internal/shared/bootstrap"
	"github.com/NozomiNetworks/ntpilot/internal/shared/httpauth"
	"github.com/NozomiNetworks/ntpilot/internal/shared/httpjson"
	"github.com/NozomiNetworks/ntpilot/internal/shared/httplog"
	"github.com/NozomiNetworks/ntpilot/internal/shared/httpmw"
)

type Server struct {
	httpServer       *http.Server
	backend          Backend
	helper           *helper
	helperCfg        Config
	helperMu         sync.Mutex
	lifecycleMu      sync.Mutex
	shuttingDown     atomic.Bool
	wasAttached      atomic.Bool
	recoveryInFlight atomic.Bool
	// lastBugcheckAt is when a bugcheck stop was last seen, in unix nanos.
	lastBugcheckAt  atomic.Int64
	shutdownTimeout time.Duration
	startedAt       time.Time
	basicUser       string
	basicPass       string
}

func NewServer(cfg Config) (*Server, error) {
	authMaterial, err := bootstrap.ResolveBasicAuth(cfg.BasicUser, cfg.BasicPass)
	if err != nil {
		return nil, err
	}
	tlsConfig, err := bootstrap.BuildTLSConfig(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, err
	}

	// When windbgremote supervises the helper it launches dbgeng-rest and
	// proxies to its local address, overriding any external backend URL.
	var managed *helper
	if cfg.ManageHelper {
		managed, err = startHelper(context.Background(), cfg)
		if err != nil {
			return nil, err
		}
		cfg.BackendURL = managed.baseURLString()
		cfg.BackendBasicUser = ""
		cfg.BackendBasicPass = ""
	}

	backend, err := NewBackend(cfg)
	if err != nil {
		if managed != nil {
			_ = managed.stop(2 * time.Second)
		}
		return nil, err
	}

	s := &Server{
		backend:         backend,
		helper:          managed,
		helperCfg:       cfg,
		shutdownTimeout: cfg.ShutdownTimeout,
		startedAt:       time.Now().UTC(),
		basicUser:       authMaterial.User,
		basicPass:       authMaterial.Pass,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST "+RouteAttach, s.handleAttach)
	mux.HandleFunc("POST "+RouteDetach, s.handleDetach)
	mux.HandleFunc("POST "+RouteReset, s.handleReset)
	mux.HandleFunc("GET "+RouteTargetStatus, s.handleTargetStatus)
	mux.HandleFunc("POST "+RouteTargetInterrupt, s.handleTargetInterrupt)
	mux.HandleFunc("POST "+RouteTargetResume, s.handleTargetResume)
	mux.HandleFunc("POST "+RouteCommand, s.handleCommand)
	mux.HandleFunc("POST "+RouteStep, s.handleStepCommand)
	mux.HandleFunc("GET "+RouteHealth, s.handleHealth)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		httpjson.WriteError(w, http.StatusNotFound, "NOT_FOUND", "route not found")
	})

	logger := log.New(os.Stdout, "windbgremote ", log.LstdFlags|log.LUTC)
	handler := httpmw.Chain(
		mux,
		httplog.Middleware(logger),
		httpauth.Middleware(authMaterial.User, authMaterial.Pass),
	)

	s.httpServer = &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig:         tlsConfig,
	}

	if s.helper != nil {
		go s.watchSession(90*time.Second, 5*time.Second)
	}

	return s, nil
}

func (s *Server) ListenAndServeTLS() error {
	return s.httpServer.ListenAndServeTLS("", "")
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.shuttingDown.Store(true)
	err := s.httpServer.Shutdown(ctx)
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.helperMu.Lock()
	defer s.helperMu.Unlock()
	if s.helper != nil {
		// Detach the kernel target cleanly before terminating the helper so
		// the debug transport is released, then stop the process. The budget
		// covers the detach's interrupt-first break-in on a running target.
		stopCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_, _ = s.backend.Detach(stopCtx)
		cancel()
		_ = s.helper.stop(s.shutdownTimeout)
	}
	_ = s.backend.Close()
	return err
}

func (s *Server) BasicCredentials() (string, string) {
	return s.basicUser, s.basicPass
}

const (
	// A recovery attach proves nothing about the target. /attach is
	// non-breaking: it opens the kernel transport and reports attached without
	// exchanging anything with the target, so it succeeds identically against a
	// live target and against one parked unreachable behind a transport that
	// dropped. Verify liveness explicitly, and keep retrying while it cannot be
	// proven.
	recoveryVerifyBudget = 20 * time.Second
	// Delay before re-running a recovery whose session never answered. Long
	// enough for a rebooting guest to finish re-initialising KD.
	recoveryRetryDelay = 30 * time.Second
	// Cap the retries so a permanently dead target produces a bounded, visible
	// failure instead of an endless restart loop.
	maxUnverifiedRecoveries = 4

	// bugcheckRebootGrace is how long after a bugcheck stop a dropped session is
	// read as the expected reboot rather than a failed session.
	bugcheckRebootGrace = 3 * time.Minute

	// Budget for the transport-releasing detach issued before a helper
	// restart. Matches Shutdown's.
	helperDetachBudget = 15 * time.Second
)

// recoveryState tracks recoveries that reattached but could not prove the
// target answers, so the watcher retries them. It is owned by watchSession and
// only touched under lifecycleMu.
type recoveryState struct {
	unverified bool
	retryAt    time.Time
	attempts   int
	// failedAt is when the last unverified recovery gave up. Wire evidence
	// newer than this proves the target answers after all.
	failedAt time.Time
}

func (r *recoveryState) verified() {
	*r = recoveryState{}
}

func (r *recoveryState) failed() {
	r.unverified = true
	r.attempts++
	r.failedAt = time.Now()
	r.retryAt = r.failedAt.Add(recoveryRetryDelay)
}

// answeredSince reports whether the target has answered on the wire since this
// recovery gave up. A delivered stop or any other wire event is the very proof
// the retry exists to obtain, so observing one settles it without spending a
// helper restart.
func (r *recoveryState) answeredSince(st Status) bool {
	if st.LastWireEventAt == nil || r.failedAt.IsZero() {
		return false
	}
	if reachable, known := st.Reachable(); known && !reachable {
		return false
	}
	return st.LastWireEventAt.After(r.failedAt)
}

// watchSession auto-recovers a stranded debug session. During explicit attach
// the helper can answer /health while the DbgEng acquisition thread is stuck
// in a transport wait, leaving the session in starting forever. After a KDNET
// transport drop (Windows re-inits KD as boot completes, and after real
// reboots) the helper's engine can end up parked in a stale WaitForEvent and
// stay disconnected after the target later stops. Once this process has owned
// an attached session, a disconnected transition means the active session was
// lost; relaunch the helper and re-attach immediately. A failed managed session
// also recovers promptly. Starting sessions retain the stuck-session window.
// status reads the backend status and records a bugcheck stop as it passes.
// Every observation goes through here on purpose: the session watcher polls
// every few seconds, but a bugcheck stop can come and go between two polls
// (the caller resumes almost immediately), and missing it leaves the disconnect
// that follows looking like an ordinary session failure.
func (s *Server) status() Status {
	st := s.backend.Status()
	if st.TargetState == TargetStopped && st.LastStopReason == "bugcheck" {
		s.lastBugcheckAt.Store(time.Now().UnixNano())
	}
	return st
}

// bugcheckRebootExpected reports whether a dropped session should be read as
// the reboot a recent bugcheck implies rather than as a failure.
func (s *Server) bugcheckRebootExpected() bool {
	at := s.lastBugcheckAt.Load()
	return at != 0 && time.Since(time.Unix(0, at)) < bugcheckRebootGrace
}

func (s *Server) watchSession(stuckAfter, interval time.Duration) {
	var stuckSince time.Time
	var lastState SessionState
	var recovery recoveryState
	for {
		time.Sleep(interval)
		s.lifecycleMu.Lock()
		if s.shuttingDown.Load() {
			s.lifecycleMu.Unlock()
			return
		}
		s.watchSessionOnce(stuckAfter, &stuckSince, &lastState, &recovery)
		s.lifecycleMu.Unlock()
	}
}

// Called under lifecycleMu: both the observation and recovery belong to the
// same lifecycle, so a stale poll cannot undo detach or replace a fresh helper.
func (s *Server) watchSessionOnce(stuckAfter time.Duration, stuckSince *time.Time, lastState *SessionState, recovery *recoveryState) {
	if s.managesHelper() && s.helperStopped() {
		*stuckSince = time.Time{}
		// A deliberate /detach ends the session the recovery bookkeeping
		// describes. Carrying it across the gap lets a retry that the old
		// session earned fire against the next /attach, destroying a healthy,
		// user-established session on its first poll, because the watcher
		// returns here every tick while detached and never re-evaluates.
		recovery.verified()
		return
	}
	if s.helperExited() {
		*stuckSince = time.Time{}
		if s.wasAttached.Load() {
			s.recoverSession(errors.New("helper process exited unexpectedly"))
		} else if _, err := s.restartHelperProcess(errors.New("helper process exited unexpectedly")); err != nil {
			log.Printf("windbgremote session watch: helper relaunch failed: %v", err)
		}
		return
	}
	st := s.status()
	if st.SessionState == SessionAttached {
		s.wasAttached.Store(true)
	}

	// A session that drops just after a bugcheck is the expected reboot, not a
	// failure: the kernel takes KDNET down on its way out and handshakes again
	// when it comes back. Replacing the helper inside that window arms a fresh
	// KDNET listener, and a kernel parked at the post-dump break never answers
	// it: the engine that could have reported "parked, power-cycle to recover"
	// is gone, so the target reads merely "unreachable" and stays stranded.
	// Let the reboot have the ordinary stuck grace;
	// a disconnect with any other history still recovers immediately.
	rebootExpected := s.bugcheckRebootExpected()
	immediate := s.wasAttached.Load() && ((st.SessionState == SessionFailed && s.managesHelper()) ||
		(st.SessionState == SessionDisconnected && *lastState != SessionDisconnected))
	*lastState = st.SessionState
	if immediate {
		*stuckSince = time.Time{}
		s.recoverSessionTracked(fmt.Errorf("attached session became %s", st.SessionState), recovery)
		return
	}
	// A previous recovery reattached but never proved the target answers. The
	// session reads attached, so no state-based rule below can fire again:
	// retry here or the target stays parked and unreachable forever.
	// The retry below exists to prove the target answers. If it has since
	// answered on its own (a delivered stop, a break-in that landed) that
	// proof is already in hand, and replacing a working helper to re-obtain it
	// would discard whatever state the session is holding.
	if recovery.unverified && recovery.answeredSince(st) {
		recovery.verified()
	}
	if recovery.unverified && !recovery.retryAt.IsZero() && time.Now().After(recovery.retryAt) {
		// Giving up here is what strands a debuggee. Across a bugcheck reboot
		// the guest stalls at its boot break until a reacquired session
		// delivers and resumes it, and the engine reads attached/running from
		// cache the whole time it is stalled, so "reattached but the target
		// did not answer" is the normal state of a guest that is still coming
		// back, not proof that it is gone. Abandoning it leaves nothing to
		// unstick it and only a power cycle recovers. While a bugcheck reboot is
		// plausibly in flight, keep reacquiring; the reboot window bounds it.
		if recovery.attempts >= maxUnverifiedRecoveries && !rebootExpected {
			log.Printf("windbgremote session watch: giving up after %d recoveries that could not reach the target; "+
				"the session reads %s but the target never answered — an explicit reset or VM-level recovery is needed",
				recovery.attempts, st.SessionState)
			recovery.retryAt = time.Time{}
			return
		}
		s.recoverSessionTracked(fmt.Errorf("recovered session never answered on the wire (attempt %d)", recovery.attempts+1), recovery)
		return
	}
	if !needsSessionRecovery(st.SessionState) {
		*stuckSince = time.Time{}
		return
	}
	if stuckSince.IsZero() {
		*stuckSince = time.Now()
		return
	}
	if time.Since(*stuckSince) < stuckAfter {
		return
	}
	*stuckSince = time.Time{}
	s.recoverSessionTracked(fmt.Errorf("session %s for over %s", st.SessionState, stuckAfter), recovery)
}

// recoverSession is serialized with explicit lifecycle requests. It never
// retries the command whose outcome is unknown.
func (s *Server) recoverSession(cause error) {
	s.recoverSessionTracked(cause, nil)
}

// recoverSessionTracked recovers the session and records, in recovery, whether
// the recovered session could actually reach the target. recovery may be nil
// for callers that do not retry.
func (s *Server) recoverSessionTracked(cause error, recovery *recoveryState) {
	if s.shuttingDown.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.helperCfg.StartupTimeout+2*time.Minute)
	defer cancel()
	var (
		status Status
		err    error
	)
	if s.managesHelper() {
		if s.helperStopped() {
			return
		}
		status, err = s.restartAndAttach(ctx, cause)
	} else {
		status, err = s.backend.Reset(ctx)
	}
	if err != nil {
		log.Printf("windbgremote session recovery (%v) failed: %v", cause, err)
		if recovery != nil {
			recovery.failed()
		}
		return
	}
	if verifyErr := s.verifyRecoveredSession(ctx, status); verifyErr != nil {
		log.Printf("windbgremote session recovery (%v): reattached but the target did not answer: %v", cause, verifyErr)
		if recovery != nil {
			recovery.failed()
		}
		return
	}
	if recovery != nil {
		recovery.verified()
	}
}

// verifyRecoveredSession proves a recovered session can reach the target.
//
// This exists because a reattach is not evidence. A bugchecked debuggee can
// finish its dump and park at the post-dump break with its transport dropped.
// The watcher relaunches the helper and reattaches, the session reports
// attached, and the target never answers again; every break-in times out and
// every resync is a no-op. Because attached is not a recovery state, nothing
// retries, and the guest sits at its bluescreen until a human intervenes.
//
// A delivered stop proves the wire answered. Otherwise a bounded break-in is
// the only local action that can tell a live target from a parked one, so this
// spends one. That is acceptable here and only here: this path runs solely
// after an attached session was already lost.
//
// A target that was already stopped is never broken into and never resumed: a
// parked bugcheck must stay available for analysis, and resuming it would
// reboot the guest and destroy the crash.
//
// When this function does break in, the resulting stop is its own artifact and
// it releases it again. Leaving it in place freezes a debuggee that is booting
// after a VM reset: the reset drops KDNET, the watcher recovers the session,
// this break-in stops the guest mid-boot, and nothing else is going to
// resume it, so the reconcile waits out its whole window for a WinExecutor
// that can never answer. Only an ordinary
// interrupt stop is released. If the break-in instead revealed a bugcheck, a
// breakpoint or an exception, that is a real event and it stays stopped.
func (s *Server) verifyRecoveredSession(ctx context.Context, status Status) error {
	if status.SessionState != SessionAttached {
		return fmt.Errorf("session is %s after recovery", status.SessionState)
	}
	if status.TargetState == TargetStopped {
		return nil
	}
	verifyCtx, cancel := context.WithTimeout(ctx, recoveryVerifyBudget)
	defer cancel()
	stopped, err := s.backend.Interrupt(verifyCtx, recoveryVerifyBudget)
	if err != nil {
		return err
	}
	if !isOwnVerificationStop(stopped) {
		return nil
	}
	releaseCtx, releaseCancel := context.WithTimeout(ctx, recoveryVerifyBudget)
	defer releaseCancel()
	if _, err := s.backend.Resume(releaseCtx, recoveryVerifyBudget); err != nil {
		// The target answered, which is what this function set out to prove.
		// Report the stop it is left at rather than failing the verification.
		log.Printf("windbgremote session recovery: target answered the verification break-in but could not be released: %v", err)
	}
	return nil
}

// isOwnVerificationStop reports whether a stop is the plain break-in this
// verification just issued, as opposed to a real target event the break-in
// happened to land on.
func isOwnVerificationStop(status Status) bool {
	return status.TargetState == TargetStopped && status.LastStopReason == "interrupt"
}

func needsSessionRecovery(state SessionState) bool {
	return state == SessionStarting || state == SessionDisconnected || state == SessionFailed
}

func (s *Server) noteAttached(status Status) {
	if status.SessionState == SessionAttached {
		s.wasAttached.Store(true)
	}
}

func (s *Server) noteDetached() {
	s.wasAttached.Store(false)
}

// scheduleManagedRecovery replaces a failed helper asynchronously so the
// request that observed an unknown command outcome can return promptly. The
// lifecycle lock serializes replacement with attach, detach, reset, and
// shutdown; the atomic prevents duplicate replacements from concurrent
// handlers and the polling watcher.
func (s *Server) scheduleManagedRecovery(cause error) {
	if !errors.Is(cause, errWorkerUnresponsive) {
		return
	}
	s.scheduleSessionRecovery(cause)
}

func (s *Server) scheduleSessionRecovery(cause error) {
	if !s.managesHelper() || !s.wasAttached.Load() || s.shuttingDown.Load() {
		return
	}
	if !s.recoveryInFlight.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer s.recoveryInFlight.Store(false)
		s.lifecycleMu.Lock()
		defer s.lifecycleMu.Unlock()
		if s.shuttingDown.Load() || !s.wasAttached.Load() || s.helperStopped() {
			return
		}
		st := s.status()
		if st.SessionState != SessionFailed && !s.helperExited() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), s.helperCfg.StartupTimeout+2*time.Minute)
		defer cancel()
		status, err := s.restartAndAttach(ctx, cause)
		if err != nil {
			log.Printf("windbgremote session recovery failed: %v", err)
			return
		}
		if err := s.verifyRecoveredSession(ctx, status); err != nil {
			log.Printf("windbgremote session recovery reattached but target verification failed: %v", err)
		}
	}()
}

// A control request made immediately after WORKER_UNRESPONSIVE must wait for
// the replacement helper to attach and deliver any pending target stop. Without
// this, resume can see the old failed session or a cached GO from the new one.
func (s *Server) waitForManagedRecovery(ctx context.Context) error {
	if !s.managesHelper() {
		return nil
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for s.recoveryInFlight.Load() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

// helperExited reports whether the currently supervised helper process has
// terminated. Intentional replacements happen under helperMu, so a helper
// observed here with a closed done channel died on its own (crash or external
// kill), or its relaunch failed, in which case retrying is what we want.
func (s *Server) helperExited() bool {
	s.helperMu.Lock()
	h := s.helper
	s.helperMu.Unlock()
	if h == nil {
		return false
	}
	select {
	case <-h.done:
		return true
	default:
		return false
	}
}

// managesHelper reports whether this server supervises its own dbgeng-rest
// process (as opposed to proxying to an externally managed helper).
func (s *Server) managesHelper() bool {
	return s.helperCfg.ManageHelper
}

// helperStopped reports whether a managed helper is deliberately down
// (after /detach and before the next /attach).
func (s *Server) helperStopped() bool {
	s.helperMu.Lock()
	defer s.helperMu.Unlock()
	return s.helper == nil
}

// launchHelperProcess spawns the supervised dbgeng-rest after a /detach. The
// fresh helper starts detached; /attach is the only operation that starts the
// kernel debugging session.
func (s *Server) launchHelperProcess() error {
	s.helperMu.Lock()
	defer s.helperMu.Unlock()
	if s.shuttingDown.Load() {
		return errors.New("server shutting down")
	}
	if s.helper != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.helperCfg.healthWaitTimeout()+10*time.Second)
	defer cancel()
	launched, err := startHelper(ctx, s.helperCfg)
	if err != nil {
		return fmt.Errorf("attach: helper launch failed: %w", err)
	}
	s.helper = launched
	log.Printf("windbgremote attach: helper launched at %s", launched.baseURLString())
	return nil
}

// stopHelperProcess detaches-and-kills the supervised dbgeng-rest and leaves
// it down until the next /attach (the session watcher skips a deliberately
// stopped helper).
func (s *Server) stopHelperProcess() error {
	s.helperMu.Lock()
	defer s.helperMu.Unlock()
	if s.helper == nil {
		return nil
	}
	if b, ok := s.backend.(*proxyBackend); ok {
		b.invalidateStatus()
	}
	err := s.helper.stop(s.shutdownTimeout)
	s.helper = nil
	log.Printf("windbgremote detach: helper stopped")
	return err
}

// restartHelperProcess kills and relaunches the supervised dbgeng-rest helper.
// Deliberately uses a fresh context rather than the request's: the caller may
// already have given up, but the relaunch must still complete or the stack
// stays dead. The relaunched helper starts detached; callers that need an
// active debugger session must call /attach afterward.
func (s *Server) restartHelperProcess(cause error) (Status, error) {
	s.helperMu.Lock()
	defer s.helperMu.Unlock()
	if s.helper == nil || s.shuttingDown.Load() {
		return Status{}, cause
	}
	if b, ok := s.backend.(*proxyBackend); ok {
		b.invalidateStatus()
	}
	log.Printf("windbgremote helper restart (%v): relaunching dbgeng-rest helper process", cause)
	// Release the kernel transport before killing the helper, exactly as
	// Shutdown does. helper.stop only closes the lifeline (or kills the
	// process), which leaves the target still associated with the dead
	// session: the replacement then attaches onto a transport the guest does
	// not answer on, and the "recovered" session is dead on arrival, while an
	// explicit /detach followed by /attach recovers it. Best effort and
	// bounded: a wedged helper must not block the restart that is meant to
	// replace it.
	detachCtx, cancelDetach := context.WithTimeout(context.Background(), helperDetachBudget)
	if _, err := s.backend.Detach(detachCtx); err != nil {
		log.Printf("windbgremote helper restart: pre-stop detach reported: %v", err)
	}
	cancelDetach()
	if err := s.helper.stop(s.shutdownTimeout); err != nil {
		log.Printf("windbgremote helper restart: helper stop reported: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.helperCfg.healthWaitTimeout()+10*time.Second)
	defer cancel()
	replacement, err := startHelper(ctx, s.helperCfg)
	if err != nil {
		return Status{}, fmt.Errorf("helper restart (%v): relaunch failed: %w", cause, err)
	}
	s.helper = replacement
	log.Printf("windbgremote helper restart: helper relaunched at %s", replacement.baseURLString())
	return s.status(), nil
}

func (s *Server) restartAndAttach(ctx context.Context, cause error) (Status, error) {
	if _, err := s.restartHelperProcess(cause); err != nil {
		return Status{}, err
	}
	if s.shuttingDown.Load() {
		return Status{}, context.Canceled
	}
	status, err := s.backend.Attach(ctx)
	if err == nil {
		s.noteAttached(status)
	}
	return status, err
}
