package bgjob

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const MaxOutputBytes = 64 * 1024

// Status describes the lifecycle state of a background job.
type Status string

const (
	StatusRunning   Status = "running"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
)

// Job is an immutable snapshot of a background bash command.
type Job struct {
	ID         string
	Command    string
	PID        int
	LogPath    string
	StartedAt  time.Time
	FinishedAt time.Time
	Duration   time.Duration
	ExitCode   int
	Output     string
	Truncated  bool
	Status     Status
	Notified   bool
}

// FormatStartForLLM returns the immediate tool response when a background job launches.
func (j Job) FormatStartForLLM() string {
	var b strings.Builder
	fmt.Fprintf(&b, "status: started_in_background\n")
	fmt.Fprintf(&b, "job_id: %s\n", j.ID)
	if j.PID > 0 {
		fmt.Fprintf(&b, "pid: %d\n", j.PID)
	}
	if j.LogPath != "" {
		fmt.Fprintf(&b, "log_file: %s\n", j.LogPath)
	}
	b.WriteString("note: Command is running in the background. You will be automatically woken up with its exit code and output once it finishes — do not sleep or busy-wait for it.")
	return b.String()
}

// FormatResultForLLM formats a completed background job's outcome for the automatic wake-up turn.
func (j Job) FormatResultForLLM() string {
	var b strings.Builder
	fmt.Fprintf(&b, "job_id: %s\n", j.ID)
	fmt.Fprintf(&b, "command: %s\n", OneLineCommand(j.Command))
	fmt.Fprintf(&b, "exit_code: %d\n", j.ExitCode)
	fmt.Fprintf(&b, "duration: %s\n", j.Duration.Round(time.Millisecond))
	if j.Truncated {
		b.WriteString("note: output truncated to 64KB (full log at " + j.LogPath + ")\n")
	}
	out := strings.TrimRight(j.Output, "\n")
	if strings.TrimSpace(out) == "" {
		b.WriteString("output: (no output)")
	} else {
		b.WriteString("output:\n")
		b.WriteString(out)
	}
	return b.String()
}

// OneLineCommand collapses whitespace/newlines into a single clean line.
func OneLineCommand(cmd string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(cmd)), " ")
}

type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	origLen := len(p)
	remaining := l.limit - l.buf.Len()
	if remaining <= 0 {
		l.truncated = true
		return origLen, nil
	}
	if len(p) > remaining {
		l.buf.Write(p[:remaining])
		l.truncated = true
		return origLen, nil
	}
	l.buf.Write(p)
	return origLen, nil
}

func (l *limitedBuffer) snapshot() (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String(), l.truncated
}

type jobRecord struct {
	job    Job
	cmd    *exec.Cmd
	doneCh chan struct{}
	killed bool
}

// StartOptions configures working directory and environment for a background bash command.
type StartOptions struct {
	Dir string
	Env []string
}

// Manager launches, tracks, and notifies completion of background bash jobs.
type Manager struct {
	mu          sync.Mutex
	nextID      int
	logDir      string
	jobs        map[string]*jobRecord
	order       []string
	completedCh chan Job
	closed      bool
	wg          sync.WaitGroup
}

// NewManager creates a Manager storing job logs in logDir (or an ephemeral temp dir if empty).
func NewManager(logDir string) *Manager {
	if strings.TrimSpace(logDir) == "" {
		dir, err := os.MkdirTemp("", "euler-bg-*")
		if err == nil {
			logDir = dir
		}
	}
	return &Manager{
		logDir:      logDir,
		jobs:        make(map[string]*jobRecord),
		completedCh: make(chan Job, 64),
	}
}

// CompletedCh emits a Job snapshot every time a background command finishes.
func (m *Manager) CompletedCh() <-chan Job {
	return m.completedCh
}

// Start launches command via `bash -c` in its own process group and returns immediately.
func (m *Manager) Start(command string) (Job, error) {
	return m.StartWithOptions(command, StartOptions{})
}

// StartWithOptions launches command via `bash -c` in its own process group with
// optional working directory and environment overrides, returning immediately.
func (m *Manager) StartWithOptions(command string, opts StartOptions) (Job, error) {
	if strings.TrimSpace(command) == "" {
		return Job{}, errors.New("background bash command is empty")
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Job{}, errors.New("background job manager is closed")
	}
	m.nextID++
	id := fmt.Sprintf("bg-%d", m.nextID)
	logDir := m.logDir
	m.mu.Unlock()

	var logPath string
	var logFile *os.File
	if logDir != "" {
		if err := os.MkdirAll(logDir, 0o700); err == nil {
			logPath = filepath.Join(logDir, id+".log")
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600); err == nil {
				logFile = f
			} else {
				logPath = ""
			}
		}
	}

	cmd := exec.Command("bash", "-c", command)
	if strings.TrimSpace(opts.Dir) != "" {
		cmd.Dir = opts.Dir
	}
	if opts.Env != nil {
		cmd.Env = opts.Env
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	outBuf := &limitedBuffer{limit: MaxOutputBytes}
	var writer io.Writer = outBuf
	if logFile != nil {
		writer = io.MultiWriter(outBuf, logFile)
	}
	cmd.Stdout = writer
	cmd.Stderr = writer

	startedAt := time.Now()
	if err := cmd.Start(); err != nil {
		if logFile != nil {
			_ = logFile.Close()
		}
		return Job{}, fmt.Errorf("start background command: %w", err)
	}

	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}

	rec := &jobRecord{
		job: Job{
			ID:        id,
			Command:   command,
			PID:       pid,
			LogPath:   logPath,
			StartedAt: startedAt,
			Status:    StatusRunning,
		},
		cmd:    cmd,
		doneCh: make(chan struct{}),
	}

	m.mu.Lock()
	m.jobs[id] = rec
	m.order = append(m.order, id)
	m.wg.Add(1)
	snapshot := rec.job
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		defer close(rec.doneCh)
		err := cmd.Wait()
		finishedAt := time.Now()
		if logFile != nil {
			_ = logFile.Close()
		}

		exitCode := 0
		status := StatusCompleted
		output, truncated := outBuf.snapshot()
		if err != nil {
			status = StatusFailed
			if exitErr, ok := err.(*exec.ExitError); ok {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = 1
				if output == "" {
					output = err.Error()
				}
			}
		}

		m.mu.Lock()
		rec.job.FinishedAt = finishedAt
		rec.job.Duration = finishedAt.Sub(startedAt)
		rec.job.ExitCode = exitCode
		rec.job.Output = output
		rec.job.Truncated = truncated
		rec.job.Status = status
		doneSnap := rec.job
		closed := m.closed
		killed := rec.killed
		if killed {
			rec.job.Notified = true
		}
		m.mu.Unlock()

		if !closed && !killed {
			select {
			case m.completedCh <- doneSnap:
			default:
			}
		}
	}()

	return snapshot, nil
}

// Kill terminates a single running background job's process group cleanly and
// suppresses its completion notification. Returns true if the job existed and
// was still running.
func (m *Manager) Kill(id string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	rec := m.jobs[id]
	if rec == nil || rec.job.Status != StatusRunning {
		m.mu.Unlock()
		return false
	}
	rec.killed = true
	rec.job.Notified = true
	pid := rec.job.PID
	doneCh := rec.doneCh
	m.mu.Unlock()

	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		select {
		case <-doneCh:
		case <-time.After(500 * time.Millisecond):
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			select {
			case <-doneCh:
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	return true
}

// Running returns snapshots of currently running background jobs ordered oldest-first.
func (m *Manager) Running() []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Job
	for _, id := range m.order {
		if rec := m.jobs[id]; rec != nil && rec.job.Status == StatusRunning {
			out = append(out, rec.job)
		}
	}
	return out
}

// HasRunning reports whether at least one background job is still executing.
func (m *Manager) HasRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range m.order {
		if rec := m.jobs[id]; rec != nil && rec.job.Status == StatusRunning {
			return true
		}
	}
	return false
}

// DrainUnnotifiedFinished marks all finished-but-unnotified jobs as notified and
// returns them sorted by completion time so callers can batch them into one wake-up turn.
func (m *Manager) DrainUnnotifiedFinished() []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	var done []Job
	for _, id := range m.order {
		rec := m.jobs[id]
		if rec == nil || rec.job.Status == StatusRunning || rec.job.Notified {
			continue
		}
		rec.job.Notified = true
		done = append(done, rec.job)
	}
	sort.Slice(done, func(i, j int) bool {
		return done[i].FinishedAt.Before(done[j].FinishedAt)
	})
	return done
}

// Close terminates any still-running background process groups and waits for cleanup.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	var pids []int
	for _, id := range m.order {
		if rec := m.jobs[id]; rec != nil && rec.job.Status == StatusRunning && rec.job.PID > 0 {
			pids = append(pids, rec.job.PID)
		}
	}
	logDir := m.logDir
	m.mu.Unlock()

	for _, pid := range pids {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
	}

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(1500 * time.Millisecond):
		for _, pid := range pids {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		<-done
	}

	if logDir != "" && strings.Contains(filepath.Base(logDir), "euler-bg-") {
		_ = os.RemoveAll(logDir)
	}
}
