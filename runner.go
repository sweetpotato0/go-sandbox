// Package sandbox 在隔离的子进程中执行预先配置的命令。
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	ErrArgsNotAllowed   = errors.New("profile does not accept additional arguments")
	ErrBusy             = errors.New("sandbox is busy")
	ErrQueueFull        = fmt.Errorf("%w: command queue is full", ErrBusy)
	ErrSessionCapacity  = fmt.Errorf("%w: session capacity exhausted", ErrBusy)
	ErrSessionBusy      = fmt.Errorf("%w: another session operation is active", ErrBusy)
	ErrClosed           = errors.New("sandbox runner is closed")
	ErrUnsupportedLimit = errors.New("sandbox resource limit is unsupported")
)

// Profile 由服务的受信配置提供，指定任务的可执行文件、固定参数和额外的只读路径。
// 可执行文件和只读路径均须使用绝对路径。工作区所有者可以看到任务对文件的修改。
type Profile struct {
	Program   string
	Args      []string
	ReadOnly  []string
	Network   NetworkPolicy // 允许出站访问的主机和端口。列表为空时禁用网络。
	AllowArgs bool          // 允许调用方在 Args 后追加参数，每个字符串作为一个独立参数传入。
}

// Limits 指定单个任务的资源硬上限。字段为零表示不设置该项上限。
type Limits struct {
	MemoryBytes int64
	CPUPercent  int // 100 表示一个 CPU 的算力。
	PIDs        int
}

type Config struct {
	Profiles       map[string]Profile
	MaxConcurrent  int           // 同时执行的任务数上限，默认为 1。
	MaxQueued      int           // 等待队列容量，默认为 4。设为 -1 时，并发名额用尽即拒绝新任务。
	MaxDuration    time.Duration // 从任务获得执行名额时开始计时，默认上限为 2 分钟。
	MaxOutputBytes int64         // 标准输出和标准错误共用的字节数上限，默认为 1 MiB。
	Limits         Limits
}

type Request struct {
	Workspace string // 调用方已授权的现有目录，须使用绝对路径。
	Profile   string
	Args      []string
}
type Streams struct{ Stdout, Stderr io.Writer }
type Result struct {
	ExitCode      int
	Signal        int // 操作系统确认的终止信号编号。正常退出和执行错误为零。
	Truncated     bool
	QueueDuration time.Duration // 命令实际在执行队列中的等待时间；立即准入或拒绝时为零。
}

type invocation struct {
	Workspace, Scratch string
	Profile            Profile
	Proxy              *egressProxy
}

// taskSignal 携带后端确认的进程终止事件。Runner 在公共 API 返回前将它转换为 Result.Signal。
type taskSignal int

func (s taskSignal) Error() string { return fmt.Sprintf("task terminated by signal %d", int(s)) }

type backend func(context.Context, invocation, io.Writer, io.Writer) (int, error)

type Runner struct {
	config Config
	exec   backend
	root   context.Context
	stop   context.CancelCauseFunc
	mu     sync.Mutex
	active int
	queue  []*waiter
	done   sync.WaitGroup
}
type waiter struct {
	ready    chan struct{}
	admitted bool
}

// New 创建可复用的 Runner。同一服务通常在请求之间共享一个实例。
func New(config Config) (*Runner, error) {
	return newRunner(config, nil)
}

func newRunner(config Config, run backend) (*Runner, error) {
	if len(config.Profiles) == 0 || config.MaxConcurrent < 0 || config.MaxQueued < -1 || config.MaxDuration < 0 || config.MaxOutputBytes < 0 || config.Limits.MemoryBytes < 0 || config.Limits.CPUPercent < 0 || config.Limits.PIDs < 0 {
		return nil, errors.New("invalid sandbox configuration")
	}
	profiles := make(map[string]Profile, len(config.Profiles))
	for name, p := range config.Profiles {
		if name == "" || !filepath.IsAbs(p.Program) || strings.IndexByte(p.Program, 0) >= 0 {
			return nil, fmt.Errorf("invalid sandbox profile %q", name)
		}
		for _, arg := range p.Args {
			if strings.IndexByte(arg, 0) >= 0 {
				return nil, fmt.Errorf("profile %q contains a NUL argument", name)
			}
		}
		for _, path := range p.ReadOnly {
			if !filepath.IsAbs(path) || filepath.Clean(path) == "/" || strings.IndexByte(path, 0) >= 0 {
				return nil, fmt.Errorf("invalid read-only path in profile %q", name)
			}
		}
		p.Args = slices.Clone(p.Args)
		p.ReadOnly = slices.Clone(p.ReadOnly)
		p.Network.Allow = slices.Clone(p.Network.Allow)
		for i, entry := range p.Network.Allow {
			addr, err := authority(entry)
			if err != nil {
				return nil, fmt.Errorf("network grant %q in profile %q: %w", entry, name, err)
			}
			p.Network.Allow[i] = addr
		}
		profiles[name] = p
	}
	config.Profiles = profiles
	if config.MaxConcurrent == 0 {
		config.MaxConcurrent = 1
	}
	if config.MaxQueued == 0 {
		config.MaxQueued = 4
	}
	if config.MaxDuration == 0 {
		config.MaxDuration = 2 * time.Minute
	}
	if config.MaxOutputBytes == 0 {
		config.MaxOutputBytes = 1 << 20
	}
	if run == nil {
		b, err := platformBackend(config.Limits)
		if err != nil {
			return nil, err
		}
		run = b
	}
	root, stop := context.WithCancelCause(context.Background())
	return &Runner{config: config, exec: run, root: root, stop: stop}, nil
}

// Run 等待执行名额，然后在调用方的工作区中启动预先配置的命令。
// 程序的非零退出码通过 Result 返回。上下文取消或建立隔离环境失败时返回错误。
// 调用方提供的输出流须能及时完成写入。
func (r *Runner) Run(ctx context.Context, req Request, streams Streams) (result Result, err error) {
	return r.run(ctx, req, streams, "")
}

func (r *Runner) run(ctx context.Context, req Request, streams Streams, scratchBase string) (result Result, err error) {
	result.ExitCode = -1
	p, ok := r.config.Profiles[req.Profile]
	if !ok {
		return result, fmt.Errorf("unknown sandbox profile %q", req.Profile)
	}
	if len(req.Args) > 0 {
		if !p.AllowArgs {
			return result, ErrArgsNotAllowed
		}
		for _, arg := range req.Args {
			if strings.IndexByte(arg, 0) >= 0 {
				return result, errors.New("argument contains NUL")
			}
		}
		p.Args = slices.Concat(p.Args, req.Args)
	}
	if !filepath.IsAbs(req.Workspace) {
		return result, errors.New("workspace must be an absolute path")
	}
	if result.QueueDuration, err = r.acquire(ctx); err != nil {
		return result, err
	}
	defer r.release()
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	remove := context.AfterFunc(r.root, func() { cancel(ErrClosed) })
	defer remove()
	timed, stopTimer := context.WithTimeout(runCtx, r.config.MaxDuration)
	defer stopTimer()
	if cause := context.Cause(r.root); cause != nil {
		return result, cause
	}
	work, err := filepath.EvalSymlinks(req.Workspace)
	if err != nil {
		return result, err
	}
	info, err := os.Stat(work)
	if err != nil {
		return result, err
	}
	if !info.IsDir() || work == "/" {
		return result, errors.New("workspace must be a directory below the filesystem root")
	}
	scratch, err := os.MkdirTemp(scratchBase, "sandbox-run-")
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, removeManagedDir(scratch)) }()
	if cause := context.Cause(timed); cause != nil {
		return result, cause
	}
	output := &outputBudget{left: r.config.MaxOutputBytes, cancel: cancel}
	job := invocation{Workspace: work, Scratch: scratch, Profile: p}
	if len(p.Network.Allow) > 0 {
		job.Proxy = newEgressProxy(timed, p.Network.Allow)
		defer job.Proxy.close()
	}
	result.ExitCode, err = r.exec(timed, job, output.writer(streams.Stdout), output.writer(streams.Stderr))
	result.Truncated = output.truncated
	if cause := context.Cause(timed); cause != nil {
		return result, cause
	}
	if signal, ok := err.(taskSignal); ok {
		result.Signal = int(signal)
		err = nil
	}
	return result, err
}

func (r *Runner) acquire(ctx context.Context) (time.Duration, error) {
	r.mu.Lock()
	if r.root.Err() != nil {
		r.mu.Unlock()
		return 0, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return 0, err
	}
	if r.active < r.config.MaxConcurrent {
		r.active++
		r.done.Add(1)
		r.mu.Unlock()
		return 0, nil
	}
	if len(r.queue) >= r.config.MaxQueued {
		r.mu.Unlock()
		return 0, ErrQueueFull
	}
	w := &waiter{ready: make(chan struct{})}
	start := time.Now()
	r.queue = append(r.queue, w)
	r.mu.Unlock()
	select {
	case <-w.ready:
	case <-ctx.Done():
	case <-r.root.Done():
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	elapsed := time.Since(start)
	if w.admitted {
		return elapsed, nil
	}
	i := slices.Index(r.queue, w)
	r.queue = slices.Delete(r.queue, i, i+1)
	if err := ctx.Err(); err != nil {
		return elapsed, err
	}
	return elapsed, ErrClosed
}

func (r *Runner) release() {
	r.mu.Lock()
	if len(r.queue) > 0 && r.root.Err() == nil {
		// Transfer the existing reservation. Its WaitGroup count remains one.
		w := r.queue[0]
		r.queue = slices.Delete(r.queue, 0, 1)
		w.admitted = true
		close(w.ready)
	} else {
		r.active--
		r.done.Done()
	}
	r.mu.Unlock()
}

// Close 取消排队和执行中的调用，并等待已获得执行名额的任务结束。
func (r *Runner) Close() {
	r.mu.Lock()
	r.stop(ErrClosed)
	r.mu.Unlock()
	r.done.Wait()
}

type outputBudget struct {
	mu        sync.Mutex
	left      int64
	truncated bool
	cancel    context.CancelCauseFunc
}
type limitedStream struct {
	budget *outputBudget
	dest   io.Writer
}

func (b *outputBudget) writer(w io.Writer) io.Writer {
	if w == nil {
		w = io.Discard
	}
	return limitedStream{b, w}
}
func (s limitedStream) Write(data []byte) (int, error) {
	b := s.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	n := int(min(int64(len(data)), b.left))
	if n < len(data) {
		b.truncated = true
	}
	if n > 0 {
		written, err := s.dest.Write(data[:n])
		if written != n && err == nil {
			err = io.ErrShortWrite
		}
		if err != nil {
			b.cancel(err)
			return written, err
		}
		b.left -= int64(n)
	}
	return len(data), nil
}
