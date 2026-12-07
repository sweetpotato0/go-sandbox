package script

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/sweetpotato0/go-sandbox"
)

// Session 在同一工作区中连续执行源码和传输文件。每段源码在新进程中运行。
// 同一会话的重叠操作返回 sandbox.ErrBusy。请使用 NewSession 返回的指针。
type Session struct {
	e                *Executor
	workspace        *sandbox.Session
	mu               sync.Mutex
	installAttempted bool
	installErr       error
}

// NewSession 创建私有工作区。工作区从创建起计算有效期，空闲时占用一个会话名额。
func (e *Executor) NewSession(ctx context.Context) (*Session, error) {
	workspace, err := e.manager.Create(ctx)
	if err != nil {
		return nil, err
	}
	return &Session{e: e, workspace: workspace}, nil
}

// Run 在本会话中执行一段源码，每次覆盖工作区中的 script 文件。
// python-project 在首次执行时安装至 deps 子目录。安装失败后可读回产物，在新会话重试。
func (s *Session) Run(ctx context.Context, profile, source string, streams sandbox.Streams) (sandbox.Result, error) {
	if !s.mu.TryLock() {
		return sandbox.Result{ExitCode: -1}, sandbox.ErrSessionBusy
	}
	defer s.mu.Unlock()
	if err := s.e.checkScript(profile, source); err != nil {
		return sandbox.Result{ExitCode: -1}, err
	}
	return s.run(ctx, profile, source, streams)
}

// 调用方持有会话锁，或独占尚未发布的一次性会话。
func (s *Session) run(ctx context.Context, profile, source string, streams sandbox.Streams) (sandbox.Result, error) {
	if err := s.workspace.WriteScript(ctx, source); err != nil {
		return sandbox.Result{ExitCode: -1}, err
	}
	var installWait time.Duration
	if profile == "python-project" {
		if !s.installAttempted {
			installWait, s.installErr = installProject(ctx, s.workspace)
			// 取消可能发生在排队或启动途中。下次尝试先独占创建 deps，
			// 已经开始安装的会话因此不会使用或覆盖部分安装的依赖。
			s.installAttempted = !errors.Is(s.installErr, sandbox.ErrBusy) &&
				!errors.Is(s.installErr, context.Canceled) && !errors.Is(s.installErr, context.DeadlineExceeded)
		}
		if s.installErr != nil {
			return sandbox.Result{ExitCode: -1, QueueDuration: installWait}, s.installErr
		}
	}
	result, err := s.workspace.Run(ctx, profile, nil, streams)
	result.QueueDuration += installWait
	return result, err
}

// WriteFile 从 src 上传工作区相对路径，按需创建父目录。失败时保留已有文件。
func (s *Session) WriteFile(ctx context.Context, name string, src io.Reader) (int64, error) {
	if !s.mu.TryLock() {
		return 0, sandbox.ErrSessionBusy
	}
	defer s.mu.Unlock()
	return s.workspace.WriteFile(ctx, name, src)
}

// ReadFile 将工作区内的普通文件写至 dst。单次传输上限由 Config.MaxFileBytes 控制。
func (s *Session) ReadFile(ctx context.Context, name string, dst io.Writer) (int64, error) {
	if !s.mu.TryLock() {
		return 0, sandbox.ErrSessionBusy
	}
	defer s.mu.Unlock()
	return s.workspace.ReadFile(ctx, name, dst)
}

// Done 在会话到期、会话关闭或执行器关闭时通知调用方。
func (s *Session) Done() <-chan struct{} {
	return s.workspace.Done()
}

// Close 取消运行中的操作并删除工作区，可多次调用。
func (s *Session) Close() error {
	return s.workspace.Close()
}
