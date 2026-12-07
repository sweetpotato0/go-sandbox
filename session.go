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

// ErrNotFound 表示当前 Manager 找不到该 ID 对应的有效会话。
var ErrNotFound = errors.New("sandbox session was not found")

// ManagerOptions 指定会话工作区的限制，独立于 Runner 的进程限制。
type ManagerOptions struct {
	BaseDir        string        // 已存在的受信父目录，须使用绝对路径。留空时使用系统临时目录。
	MaxSessions    int           // 会话数上限，默认为 8。空闲会话也占用一个名额。
	MaxLifetime    time.Duration // 自会话创建起计算的最长存续时间，默认为 15 分钟。
	MaxFileBytes   int64         // 单次文件传输的字节数上限，默认为 8 MiB。文件系统配额由部署方设置。
	MaxSourceBytes int64         // WriteScript 和 RunScript 的源码上限，默认等于 MaxFileBytes。
}

// Manager 管理临时工作区，借用由调用方负责关闭的 Runner。
type Manager struct {
	runner   *Runner
	opts     ManagerOptions
	storage  *sessionStorage
	mu       sync.Mutex
	closed   bool
	sessions map[string]*Session
	closing  sync.Mutex
}

// NewManager 在 BaseDir 下创建实例专属的私有目录。同一个 Manager 可供多个调用方并发使用。
// 请先关闭 Manager，再关闭共享的 Runner。
func NewManager(r *Runner, opts ManagerOptions) (*Manager, error) {
	if r == nil || opts.MaxSessions < 0 || opts.MaxLifetime < 0 || opts.MaxFileBytes < 0 || opts.MaxSourceBytes < 0 {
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
	if opts.MaxSourceBytes == 0 {
		opts.MaxSourceBytes = opts.MaxFileBytes
	}
	if opts.BaseDir != "" && !filepath.IsAbs(opts.BaseDir) {
		return nil, errors.New("base directory must be absolute")
	}
	storage, err := openSessionStorage(opts.BaseDir)
	if err != nil {
		return nil, err
	}
	return &Manager{runner: r, opts: opts, storage: storage, sessions: make(map[string]*Session)}, nil
}

// Create 创建会话，为其分配新的 ID 和私有的空工作区。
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
		return nil, ErrSessionCapacity
	}
	id := rand.Text()
	path := filepath.Join(m.storage.path, id)
	if err := os.Mkdir(path, 0700); err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancelCause(context.Background())
	s := &Session{manager: m, id: id, path: path, maxFileBytes: m.opts.MaxFileBytes, expires: time.Now().Add(m.opts.MaxLifetime), ctx: lifetime, cancel: cancel}
	m.sessions[id] = s
	s.timer = time.AfterFunc(time.Until(s.expires), func() { _ = s.Close() })
	return s, nil
}

// Lookup 按 ID 查找有效会话。ID 只在创建该会话的 Manager 中有效。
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

// Close 取消所有会话，等待进行中的操作结束，然后删除实例目录。
// 清理文件失败时，可再次调用 Close。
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
	return m.storage.close()
}

// Session 在多次命令执行之间保留工作区文件。同一会话每次只能执行一个操作。
// 共享 Runner 的全局限制同样适用。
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
	cleanup      CleanupFailure // 由 manager.mu 保护。
}

// WorkspacePath 返回会话工作区在宿主上的绝对路径，供宿主诊断使用。
func (s *Session) WorkspacePath() string { return s.path }

func (s *Session) ID() string           { return s.id }
func (s *Session) ExpiresAt() time.Time { return s.expires }

// Done 返回一个通道。会话到期、会话开始关闭或 Manager 开始关闭时，该通道随之关闭。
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
		return nil, nil, ErrSessionBusy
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

// Run 在会话工作区中执行命令，与 Runner.Run 共用执行配置、资源限制和全局等待队列。
func (s *Session) Run(ctx context.Context, profile string, args []string, streams Streams) (Result, error) {
	op, end, err := s.begin(ctx)
	if err != nil {
		return Result{ExitCode: -1}, err
	}
	defer end()
	result, err := s.manager.runner.run(op, Request{Workspace: s.path, Profile: profile, Args: args}, streams, s.manager.storage.path)
	if cause := context.Cause(op); cause != nil {
		return result, cause
	}
	return result, err
}

// Close 取消当前操作，等待其清理完毕，然后删除本会话的工作区。
// 文件删除失败时，该会话仍占用一个名额。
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
		return s.recordCleanupFailure(fmt.Errorf("remove session workspace: %w", err))
	}
	s.manager.mu.Lock()
	delete(s.manager.sessions, s.id)
	s.manager.mu.Unlock()
	s.removed = true
	return nil
}
