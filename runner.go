// Package sandbox runs configured commands in an isolated child process.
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
	ErrBusy             = errors.New("sandbox queue is full")
	ErrClosed           = errors.New("sandbox runner is closed")
	ErrUnsupportedLimit = errors.New("sandbox resource limit is unsupported")
)

// Profile fixes the program, arguments and extra read-only paths for a task.
// Paths and the program must be absolute. Only trusted service configuration
// should supply profiles. Changes in the workspace are visible to its owner.
type Profile struct {
	Program   string
	Args      []string
	ReadOnly  []string
	Network   NetworkPolicy // Outbound host:port grants; empty keeps network access disabled.
	AllowArgs bool          // Allow the caller to append literal argv entries after Args.
}

// Limits are optional hard limits for each task. Zero leaves a limit unset.
type Limits struct {
	MemoryBytes int64
	CPUPercent  int // 100 means one CPU.
	PIDs        int
}

type Config struct {
	Profiles       map[string]Profile
	MaxConcurrent  int           // Default 1.
	MaxQueued      int           // Default 4. Use -1 to decline work immediately when busy.
	MaxDuration    time.Duration // Default two minutes, starting when admitted.
	MaxOutputBytes int64         // Shared by stdout and stderr, default one MiB.
	Limits         Limits
}

type Request struct {
	Workspace string // Existing absolute directory the caller has authorized.
	Profile   string
	Args      []string
}
type Streams struct{ Stdout, Stderr io.Writer }
type Result struct {
	ExitCode  int
	Truncated bool
}

type invocation struct {
	Workspace, Scratch string
	Profile            Profile
	Proxy              *egressProxy
}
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

// New prepares a reusable runner. Services normally share one instance.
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

// Run waits for capacity, then starts the fixed command in the caller's workspace.
// A nonzero program exit is returned in Result. A canceled context or failure to
// establish isolation is an error. Stream writers must return promptly.
func (r *Runner) Run(ctx context.Context, req Request, streams Streams) (result Result, err error) {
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
	if err = r.acquire(ctx); err != nil {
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
	scratch, err := os.MkdirTemp("", "sandbox-run-")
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
	return result, err
}

func (r *Runner) acquire(ctx context.Context) error {
	r.mu.Lock()
	if r.root.Err() != nil {
		r.mu.Unlock()
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return err
	}
	if r.active < r.config.MaxConcurrent {
		r.active++
		r.done.Add(1)
		r.mu.Unlock()
		return nil
	}
	if len(r.queue) >= r.config.MaxQueued {
		r.mu.Unlock()
		return ErrBusy
	}
	w := &waiter{ready: make(chan struct{})}
	r.queue = append(r.queue, w)
	r.mu.Unlock()
	select {
	case <-w.ready:
	case <-ctx.Done():
	case <-r.root.Done():
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if w.admitted {
		return nil
	}
	i := slices.Index(r.queue, w)
	r.queue = slices.Delete(r.queue, i, i+1)
	if err := ctx.Err(); err != nil {
		return err
	}
	return ErrClosed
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

// Close cancels queued and active calls and waits for admitted tasks to finish.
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
