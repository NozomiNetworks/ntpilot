package winexecutor

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"time"
)

type JobState string

const (
	JobPending  JobState = "pending"
	JobStarting JobState = "starting"
	JobRunning  JobState = "running"
	JobExited   JobState = "exited"
	JobFailed   JobState = "failed"
	JobKilled   JobState = "killed"
	JobLost     JobState = "lost"
)

type Job struct {
	ID              string     `json:"job_id"`
	RequestID       string     `json:"request_id,omitempty"`
	State           JobState   `json:"state"`
	TimedOut        bool       `json:"timed_out,omitempty"`
	PID             *int       `json:"pid,omitempty"`
	ExitCode        *int       `json:"exit_code,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	EndedAt         *time.Time `json:"ended_at,omitempty"`
	Stdout          string     `json:"stdout"`
	Stderr          string     `json:"stderr"`
	StdoutTruncated bool       `json:"stdout_truncated"`
	StderrTruncated bool       `json:"stderr_truncated"`

	command      []string
	cwd          string
	env          map[string]string
	timeoutMS    int
	timeoutTimer *time.Timer
	cmd          *exec.Cmd
	cancel       context.CancelFunc
	stdout       *limitedBuffer
	stderr       *limitedBuffer
}

type JobManager struct {
	mu          sync.RWMutex
	jobs        map[string]*Job
	requests    map[string]string
	nextID      uint64
	outputLimit int
}

func NewJobManager(outputLimit int) *JobManager {
	return &JobManager{
		jobs:        make(map[string]*Job),
		requests:    make(map[string]string),
		outputLimit: outputLimit,
	}
}

func (m *JobManager) Start(command []string, cwd string, env map[string]string) (*Job, error) {
	return m.StartWithOptions(command, cwd, env, "", 0)
}

var ErrRequestConflict = errors.New("request_id already belongs to a different command")

func (m *JobManager) StartWithOptions(command []string, cwd string, env map[string]string, requestID string, timeoutMS int) (*Job, error) {
	if len(command) == 0 {
		return nil, errors.New("command is required")
	}
	if timeoutMS < 0 {
		return nil, errors.New("timeout_ms must be non-negative")
	}

	stdoutBuf := newLimitedBuffer(m.outputLimit)
	stderrBuf := newLimitedBuffer(m.outputLimit)

	m.mu.Lock()
	if requestID != "" {
		if existingID := m.requests[requestID]; existingID != "" {
			existing := m.jobs[existingID]
			if !slices.Equal(existing.command, command) || existing.cwd != cwd || !maps.Equal(existing.env, env) || existing.timeoutMS != timeoutMS {
				m.mu.Unlock()
				return nil, ErrRequestConflict
			}
			result := cloneJob(existing)
			m.mu.Unlock()
			return result, nil
		}
	}
	m.nextID++
	id := m.nextID
	job := &Job{
		ID:        jobID(id),
		RequestID: requestID,
		State:     JobStarting,
		CreatedAt: time.Now().UTC(),
		command:   append([]string(nil), command...),
		cwd:       cwd,
		env:       maps.Clone(env),
		timeoutMS: timeoutMS,
		stdout:    stdoutBuf,
		stderr:    stderrBuf,
	}
	m.jobs[job.ID] = job
	if requestID != "" {
		m.requests[requestID] = job.ID
	}
	m.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	cmd := commandContext(ctx, command)
	cmd.Dir = cwd

	if len(env) > 0 {
		cmd.Env = append(cmd.Environ(), envPairs(env)...)
	}

	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		now := time.Now().UTC()
		m.mu.Lock()
		job.State = JobFailed
		job.EndedAt = &now
		job.Stdout, job.StdoutTruncated = stdoutBuf.Snapshot()
		job.Stderr, job.StderrTruncated = stderrBuf.Snapshot()
		job.stdout = nil
		job.stderr = nil
		m.mu.Unlock()
		cancel()
		return m.Clone(job.ID), err
	}

	startedAt := time.Now().UTC()
	pid := cmd.Process.Pid

	m.mu.Lock()
	job.State = JobRunning
	job.StartedAt = &startedAt
	job.PID = &pid
	job.cmd = cmd
	job.cancel = cancel
	if timeoutMS > 0 {
		job.timeoutTimer = time.AfterFunc(time.Duration(timeoutMS)*time.Millisecond, func() { m.expire(job.ID) })
	}
	m.mu.Unlock()

	go m.wait(job.ID, cmd, stdoutBuf, stderrBuf)

	return m.Clone(job.ID), nil
}

func (m *JobManager) ByRequestID(requestID string) *Job {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if id := m.requests[requestID]; id != "" {
		if job := m.jobs[id]; job != nil {
			return cloneJob(job)
		}
	}
	return nil
}

func (m *JobManager) expire(jobID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	job := m.jobs[jobID]
	if job == nil || job.State != JobRunning || job.cmd == nil || job.cmd.Process == nil {
		return
	}
	if err := job.cmd.Process.Kill(); err == nil {
		job.TimedOut = true
	}
}

func (m *JobManager) Status(jobID string) (*Job, bool) {
	job := m.Clone(jobID)
	return job, job != nil
}

func (m *JobManager) Stop(jobID string, timeout time.Duration) (*Job, error) {
	job := m.get(jobID)
	if job == nil {
		return nil, errors.New("job not found")
	}
	if job.State != JobRunning || job.cmd == nil || job.cmd.Process == nil {
		return m.Clone(jobID), nil
	}

	if err := job.cmd.Process.Kill(); err != nil {
		return nil, err
	}

	if timeout > 0 {
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			clone := m.Clone(jobID)
			if clone == nil || clone.State != JobRunning {
				return clone, nil
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	return m.Clone(jobID), nil
}

func (m *JobManager) Kill(jobID string) (*Job, error) {
	job := m.get(jobID)
	if job == nil {
		return nil, errors.New("job not found")
	}
	if job.State != JobRunning || job.cmd == nil || job.cmd.Process == nil {
		return m.Clone(jobID), nil
	}

	if err := job.cmd.Process.Kill(); err != nil {
		return nil, err
	}

	return m.Clone(jobID), nil
}

func (m *JobManager) ResetRunning() []string {
	killed := make([]string, 0)
	seen := make(map[string]struct{})
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		m.mu.RLock()
		jobs := make([]*Job, 0, len(m.jobs))
		for _, job := range m.jobs {
			jobs = append(jobs, job)
		}
		m.mu.RUnlock()

		pendingStart := false
		for _, job := range jobs {
			if job == nil || (job.State != JobStarting && job.State != JobRunning) {
				continue
			}
			if job.cmd == nil || job.cmd.Process == nil {
				if job.State == JobStarting {
					pendingStart = true
				}
				continue
			}
			if _, ok := seen[job.ID]; ok {
				continue
			}
			if err := job.cmd.Process.Kill(); err == nil {
				killed = append(killed, job.ID)
				seen[job.ID] = struct{}{}
			}
		}
		if !pendingStart || time.Now().After(deadline) {
			return killed
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (m *JobManager) ListActive() []*Job {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]*Job, 0, len(m.jobs))
	for _, job := range m.jobs {
		if job.State != JobStarting && job.State != JobRunning {
			continue
		}
		out = append(out, cloneJob(job))
	}
	slices.SortFunc(out, func(a, b *Job) int {
		switch {
		case a.CreatedAt.Before(b.CreatedAt):
			return -1
		case a.CreatedAt.After(b.CreatedAt):
			return 1
		default:
			if a.ID < b.ID {
				return -1
			}
			if a.ID > b.ID {
				return 1
			}
			return 0
		}
	})
	return out
}

func (m *JobManager) Clone(jobID string) *Job {
	m.mu.RLock()
	defer m.mu.RUnlock()

	job := m.jobs[jobID]
	if job == nil {
		return nil
	}

	return cloneJob(job)
}

// cloneJob returns a point-in-time view of a job. Running jobs keep their
// capture buffers separately from the serialized fields, so status and list
// requests can expose output written before the process exits.
func cloneJob(job *Job) *Job {
	clone := *job
	if job.stdout != nil {
		clone.Stdout, clone.StdoutTruncated = job.stdout.Snapshot()
	}
	if job.stderr != nil {
		clone.Stderr, clone.StderrTruncated = job.stderr.Snapshot()
	}
	return &clone
}

func (m *JobManager) get(jobID string) *Job {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.jobs[jobID]
}

func (m *JobManager) wait(jobID string, cmd *exec.Cmd, stdoutBuf, stderrBuf *limitedBuffer) {
	err := cmd.Wait()
	now := time.Now().UTC()

	m.mu.Lock()
	defer m.mu.Unlock()

	job := m.jobs[jobID]
	if job == nil {
		return
	}
	if job.timeoutTimer != nil {
		job.timeoutTimer.Stop()
		job.timeoutTimer = nil
	}

	job.EndedAt = &now
	job.Stdout, job.StdoutTruncated = stdoutBuf.Snapshot()
	job.Stderr, job.StderrTruncated = stderrBuf.Snapshot()
	job.stdout = nil
	job.stderr = nil

	if err == nil {
		exitCode := 0
		job.ExitCode = &exitCode
		job.State = JobExited
		return
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exitCode := exitErr.ExitCode()
		job.ExitCode = &exitCode
		if exitCode == -1 {
			job.State = JobKilled
		} else {
			job.State = JobExited
		}
		return
	}

	job.State = JobLost
}

func jobID(id uint64) string {
	return "job-" + strconv.FormatUint(id, 10)
}

func envPairs(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for key, value := range env {
		out = append(out, key+"="+value)
	}
	return out
}

type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	return &limitedBuffer{limit: limit}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	written := len(p)
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return written, nil
	}
	if len(p) > remaining {
		p = p[:remaining]
		b.truncated = true
	}
	_, _ = b.buf.Write(p)
	return written, nil
}

func (b *limitedBuffer) String() string {
	contents, _ := b.Snapshot()
	return contents
}

func (b *limitedBuffer) Truncated() bool {
	_, truncated := b.Snapshot()
	return truncated
}

func (b *limitedBuffer) Snapshot() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String(), b.truncated
}
