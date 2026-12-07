// Package script 在独立的沙箱会话中执行调用方提供的 Python 或 POSIX Shell 源码。
package script

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/sweetpotato0/go-sandbox"
)

// Config 由宿主服务在启动时设置。零值配置适合运行短脚本。
type Config struct {
	BaseDir        string                           // 工作区与命令临时目录使用的受信卷。留空使用系统临时目录。
	Network        map[string]sandbox.NetworkPolicy // 每个脚本模式的出口白名单，默认断网。
	Python         PythonConfig
	Limits         sandbox.Limits // 任务的 CPU、内存和进程数硬上限，需后端支持。
	MaxSourceBytes int64          // 每次调用的源码上限，默认 64 KiB。
	MaxFileBytes   int64          // 单次上传或下载的文件上限，默认 8 MiB。
	MaxSessions    int            // 同时存在的私有工作区数，默认等于并发数加等待名额。
	MaxLifetime    time.Duration  // 工作区从创建起的存续时长，默认 15 分钟。
	MaxOutputBytes int64          // 单个命令的两路输出共享额度，默认 64 KiB。
	MaxDuration    time.Duration  // 命令获准执行后的时限，默认 15 秒。
	MaxConcurrent  int            // 同时运行的命令数，默认 1。
	MaxQueued      int            // 最多等待的命令数，默认 2，设为 -1 时不排队。
}

// Executor 在多次调用间共用执行队列，每次 Run 使用一个新的私有工作区。
type Executor struct {
	runner     *sandbox.Runner
	manager    *sandbox.Manager
	maxSource  int64
	pythonErr  error
	projectErr error
	builtins   *pythonBuiltins
}

// New 创建可复用的执行器。Python 环境不可用时，对应配置在 Run 时返回错误，Shell 仍可使用。
func New(cfg Config) (*Executor, error) {
	if cfg.MaxConcurrent == 0 {
		cfg.MaxConcurrent = 1
	}
	if cfg.MaxQueued == 0 {
		cfg.MaxQueued = 2
	}
	waiting := max(0, cfg.MaxQueued)
	if cfg.MaxConcurrent > math.MaxInt-waiting || cfg.MaxSourceBytes < 0 {
		return nil, errors.New("沙箱容量设置无效")
	}
	if cfg.MaxSessions == 0 {
		cfg.MaxSessions = cfg.MaxConcurrent + waiting
	}
	if cfg.MaxDuration == 0 {
		cfg.MaxDuration = 15 * time.Second
	}
	if cfg.MaxOutputBytes == 0 {
		cfg.MaxOutputBytes = 64 << 10
	}
	if cfg.MaxSourceBytes == 0 {
		cfg.MaxSourceBytes = 64 << 10
	}
	profiles := map[string]sandbox.Profile{"shell": {Program: "/bin/sh", Args: []string{sandbox.ScriptFile}}}
	bundle, pythonErr, projectErr := pythonProfiles(cfg.Python, profiles)
	for mode, policy := range cfg.Network {
		p, ok := profiles[mode]
		if !ok || mode == "install-project" {
			return nil, errors.Join(fmt.Errorf("无法为执行配置 %q 设置网络策略", mode), bundle.close())
		}
		p.Network = policy
		profiles[mode] = p
	}
	r, err := sandbox.New(sandbox.Config{
		Profiles: profiles, Limits: cfg.Limits,
		MaxConcurrent: cfg.MaxConcurrent, MaxQueued: cfg.MaxQueued,
		MaxDuration: cfg.MaxDuration, MaxOutputBytes: cfg.MaxOutputBytes,
	})
	if err != nil {
		return nil, errors.Join(err, bundle.close())
	}
	// 单次调用包括排队和可选的安装阶段。调用方的 context 可为整个流程设置更短的期限。
	m, err := sandbox.NewManager(r, sandbox.ManagerOptions{
		BaseDir: cfg.BaseDir, MaxSessions: cfg.MaxSessions, MaxLifetime: cfg.MaxLifetime,
		MaxFileBytes: cfg.MaxFileBytes, MaxSourceBytes: cfg.MaxSourceBytes,
	})
	if err != nil {
		r.Close()
		return nil, errors.Join(err, bundle.close())
	}
	return &Executor{
		runner: r, manager: m, maxSource: cfg.MaxSourceBytes,
		pythonErr: pythonErr, projectErr: projectErr, builtins: bundle,
	}, nil
}

// Run 按 shell、python 或 python-project 配置执行原始源码。
// 调用方从 streams 接收标准输出和标准错误，脚本的非零退出码保存在 Result 中。
func (e *Executor) Run(ctx context.Context, profile, source string, streams sandbox.Streams) (sandbox.Result, error) {
	return e.RunWithTrace(ctx, profile, source, streams, nil)
}

// RunWithTrace 将本次执行的工作区、pip 输出、脚本状态和最终清理结果同步写入 trace。
// trace 为 nil 时关闭跟踪。并发调用共享同一日志目标时，调用方需提供并发安全的 writer。
func (e *Executor) RunWithTrace(ctx context.Context, profile, source string, streams sandbox.Streams, trace io.Writer) (result sandbox.Result, err error) {
	result.ExitCode = -1
	if err := e.checkScript(profile, source); err != nil {
		return result, err
	}
	s, err := e.NewSession(ctx)
	if err != nil {
		return result, err
	}
	defer func() {
		closeErr := s.Close()
		message := "[sandbox] 已删除工作区 %s\n"
		if closeErr != nil {
			message = "[sandbox] 工作区清理失败 %s\n"
		}
		err = errors.Join(err, closeErr, tracef(trace, message, s.workspace.WorkspacePath()))
	}()
	return s.run(ctx, profile, source, streams, trace)
}

func (e *Executor) checkScript(profile, source string) error {
	if int64(len(source)) > e.maxSource {
		return sandbox.ErrFileTooLarge
	}
	switch profile {
	case "shell":
		return nil
	case "python":
		return e.pythonErr
	case "python-project":
		return e.projectErr
	default:
		return fmt.Errorf("未知脚本执行配置 %q", profile)
	}
}

// Close 取消任务，等待执行结束并回收工作区。
func (e *Executor) Close() error {
	err := e.manager.Close()
	e.runner.Close()
	return errors.Join(err, e.builtins.close())
}
