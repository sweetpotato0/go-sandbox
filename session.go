package sandbox

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ErrNotFound means there is no live session with this ID in this manager.
var ErrNotFound = errors.New("sandbox session was not found")

// ManagerOptions bounds live workspaces independently of the runner's process limits.
type ManagerOptions struct {
	BaseDir      string        // Existing, trusted absolute parent. Empty uses the OS temporary directory.
	MaxSessions  int           // Default 8. An idle session occupies one slot.
	MaxLifetime  time.Duration // Absolute lifetime from creation. Default 15 minutes.
	MaxFileBytes int64         // Per transfer. Default 8 MiB. Deployments provide filesystem quotas.
}

// Manager owns ephemeral workspaces and borrows the caller's Runner.
type Manager struct {
	runner   *Runner
	opts     ManagerOptions
	dir      string
	mu       sync.Mutex
	closed   bool
	sessions map[string]*Session
	closing  sync.Mutex
}

// NewManager creates a private instance directory under BaseDir. Call Close
// before closing the shared Runner. One manager can serve concurrent callers.
func NewManager(r *Runner, opts ManagerOptions) (*Manager, error) {
	if r == nil || opts.MaxSessions < 0 || opts.MaxLifetime < 0 || opts.MaxFileBytes < 0 {
		return nil, errors.New("invalid sandbox manager configuration")
	}
	if r.root.Err() != nil {
		return nil, ErrClosed
	}
	if opts.MaxSessions == 0 {
		opts.MaxSessions = 8
	}
	if opts.MaxLifetime == 0 {
		opts.MaxLifetime = 15 * time.Minute
	}
	if opts.MaxFileBytes == 0 {
		opts.MaxFileBytes = 8 << 20
	}
	if opts.BaseDir != "" && !filepath.IsAbs(opts.BaseDir) {
		return nil, errors.New("base directory must be absolute")
	}
	dir, err := os.MkdirTemp(opts.BaseDir, "go-sandbox-sessions-")
	if err != nil {
		return nil, err
	}
	return &Manager{runner: r, opts: opts, dir: dir, sessions: make(map[string]*Session)}, nil
}

// Create returns a private empty workspace with a fresh identity and filesystem.
func (m *Manager) Create(ctx context.Context) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.runner.root.Err() != nil {
		return nil, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(m.sessions) >= m.opts.MaxSessions {
		return nil, ErrBusy
	}
	id := rand.Text()
	path := filepath.Join(m.dir, id)
	if err := os.Mkdir(path, 0700); err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancelCause(context.Background())
	s := &Session{manager: m, id: id, path: path, maxFileBytes: m.opts.MaxFileBytes, expires: time.Now().Add(m.opts.MaxLifetime), ctx: lifetime, cancel: cancel}
	m.sessions[id] = s
	s.timer = time.AfterFunc(time.Until(s.expires), func() { _ = s.Close() })
	return s, nil
}

// Lookup identifies a live session. IDs are scoped to this manager.
func (m *Manager) Lookup(id string) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.runner.root.Err() != nil {
		return nil, ErrClosed
	}
	s := m.sessions[id]
	if s == nil || s.ctx.Err() != nil || !time.Now().Before(s.expires) {
		return nil, ErrNotFound
	}
	return s, nil
}

// Close cancels all sessions before waiting for their operations and removing
// the instance directory. It can be retried after a filesystem cleanup error.
func (m *Manager) Close() error {
	m.closing.Lock()
	defer m.closing.Unlock()
	m.mu.Lock()
	m.closed = true
	remaining := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		s.cancel(ErrClosed)
		remaining = append(remaining, s)
	}
	m.mu.Unlock()
	var err error
	for _, s := range remaining {
		err = errors.Join(err, s.Close())
	}
	if err != nil {
		return err
	}
	err = os.Remove(m.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Session retains workspace files across commands. At most one operation
// executes at once per session. The shared runner also applies global limits.
type Session struct {
	manager      *Manager
	id, path     string
	maxFileBytes int64
	expires      time.Time
	ctx          context.Context
	cancel       context.CancelCauseFunc
	timer        *time.Timer
	mu           sync.Mutex
	active       chan struct{}
	closing      sync.Mutex
	removed      bool
}

func (s *Session) ID() string           { return s.id }
func (s *Session) ExpiresAt() time.Time { return s.expires }

// Done closes when expiry, session close or manager shutdown begins.
func (s *Session) Done() <-chan struct{} { return s.ctx.Done() }

// begin also serializes host-side transfers with untrusted command execution.
func (s *Session) begin(ctx context.Context) (context.Context, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil || s.manager.runner.root.Err() != nil || !time.Now().Before(s.expires) {
		return nil, nil, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if s.active != nil {
		return nil, nil, ErrBusy
	}
	s.active = make(chan struct{})
	op, cancel := context.WithCancelCause(ctx)
	remove := context.AfterFunc(s.ctx, func() { cancel(ErrClosed) })
	return op, func() {
		remove()
		cancel(nil)
		s.mu.Lock()
		close(s.active)
		s.active = nil
		s.mu.Unlock()
	}, nil
}

// Run uses the same profiles, limits and global admission queue as Runner.Run.
func (s *Session) Run(ctx context.Context, profile string, args []string, streams Streams) (Result, error) {
	op, end, err := s.begin(ctx)
	if err != nil {
		return Result{ExitCode: -1}, err
	}
	defer end()
	result, err := s.manager.runner.Run(op, Request{Workspace: s.path, Profile: profile, Args: args}, streams)
	if cause := context.Cause(op); cause != nil {
		return result, cause
	}
	return result, err
}

// Close cancels the active operation, waits for its cleanup, and removes only
// this session's workspace. Failure to remove files keeps the slot reserved.
func (s *Session) Close() error {
	s.closing.Lock()
	defer s.closing.Unlock()
	if s.removed {
		return nil
	}
	s.mu.Lock()
	s.cancel(ErrClosed)
	// Synchronize with Create, which publishes the timer under the manager lock.
	s.manager.mu.Lock()
	s.timer.Stop()
	s.manager.mu.Unlock()
	active := s.active
	s.mu.Unlock()
	if active != nil {
		<-active
	}
	if err := removeManagedDir(s.path); err != nil {
		return fmt.Errorf("remove session workspace: %w", err)
	}
	s.manager.mu.Lock()
	delete(s.manager.sessions, s.id)
	s.manager.mu.Unlock()
	s.removed = true
	return nil
}
