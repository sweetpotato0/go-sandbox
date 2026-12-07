package script

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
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
	return s.RunWithTrace(ctx, profile, source, streams, nil)
}

// RunWithTrace 将本次使用的工作区、安装或复用依赖及脚本执行状态同步写入 trace。
// 会话可供后续调用复用，调用方负责 Close。trace 为 nil 时关闭跟踪。
func (s *Session) RunWithTrace(ctx context.Context, profile, source string, streams sandbox.Streams, trace io.Writer) (sandbox.Result, error) {
	if !s.mu.TryLock() {
		return sandbox.Result{ExitCode: -1}, sandbox.ErrSessionBusy
	}
	defer s.mu.Unlock()
	if err := s.e.checkScript(profile, source); err != nil {
		return sandbox.Result{ExitCode: -1}, err
	}
	return s.run(ctx, profile, source, streams, trace)
}

// 调用方持有会话锁，或独占尚未发布的一次性会话。
func (s *Session) run(ctx context.Context, profile, source string, streams sandbox.Streams, trace io.Writer) (sandbox.Result, error) {
	work := s.workspace.WorkspacePath()
	if err := tracef(trace, "[sandbox] 工作区 %s\n", work); err != nil {
		return sandbox.Result{ExitCode: -1}, err
	}
	if err := s.workspace.WriteScript(ctx, source); err != nil {
		return sandbox.Result{ExitCode: -1}, err
	}
	var installWait time.Duration
	if profile == "python-project" {
		deps := filepath.Join(work, "deps")
		if !s.installAttempted {
			if err := tracef(trace, "[pip] 安装目录 %s\n", deps); err != nil {
				return sandbox.Result{ExitCode: -1}, err
			}
			installWait, s.installErr = installProject(ctx, s.workspace, trace)
			// 取消可能发生在排队或启动途中。下次尝试先独占创建 deps，
			// 已经开始安装的会话因此不会使用或覆盖部分安装的依赖。
			s.installAttempted = !errors.Is(s.installErr, sandbox.ErrBusy) &&
				!errors.Is(s.installErr, context.Canceled) && !errors.Is(s.installErr, context.DeadlineExceeded)
		} else if s.installErr == nil {
			if err := tracef(trace, "[pip] 复用依赖 %s\n", deps); err != nil {
				return sandbox.Result{ExitCode: -1}, err
			}
		}
		if s.installErr != nil {
			return sandbox.Result{ExitCode: -1, QueueDuration: installWait}, traceFailure(trace, "[pip] 安装失败\n", s.installErr)
		}
	}
	if err := tracef(trace, "[sandbox] 执行 %s\n", profile); err != nil {
		return sandbox.Result{ExitCode: -1, QueueDuration: installWait}, err
	}
	result, err := s.workspace.Run(ctx, profile, nil, streams)
	result.QueueDuration += installWait
	if err != nil {
		return result, traceFailure(trace, "[sandbox] 执行失败\n", err)
	}
	return result, tracef(trace, "[sandbox] 脚本退出码 %d\n", result.ExitCode)
}

func tracef(trace io.Writer, format string, args ...any) error {
	if trace == nil {
		return nil
	}
	_, err := fmt.Fprintf(trace, format, args...)
	return err
}

func traceFailure(trace io.Writer, message string, cause error) error {
	if err := tracef(trace, "%s", message); err != nil {
		return errors.Join(cause, err)
	}
	return cause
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
