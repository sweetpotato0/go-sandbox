package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func testConfig() Config {
	return Config{Profiles: map[string]Profile{"task": {Program: "/bin/sh"}}}
}

func testRunner(t *testing.T, cfg Config, back backend) *Runner {
	t.Helper()
	r, err := newRunner(cfg, back)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r
}

func TestOutputAndCleanup(t *testing.T) {
	cfg := testConfig()
	cfg.MaxOutputBytes = 5
	var scratch string
	r := testRunner(t, cfg, func(ctx context.Context, job invocation, out, errOut io.Writer) (int, error) {
		scratch = job.Scratch
		if fi, err := os.Stat(scratch); err != nil || !fi.IsDir() {
			t.Fatal("scratch missing")
		}
		if n, err := io.WriteString(out, "abcd"); n != 4 || err != nil {
			t.Fatal(n, err)
		}
		if n, err := io.WriteString(errOut, "xyz"); n != 3 || err != nil {
			t.Fatal(n, err)
		}
		return 7, nil
	})
	var out, stderr bytes.Buffer
	result, err := r.Run(t.Context(), Request{Workspace: t.TempDir(), Profile: "task"}, Streams{&out, &stderr})
	if err != nil || result.ExitCode != 7 || !result.Truncated || out.String() != "abcd" || stderr.String() != "x" {
		t.Fatal(result, err, out.String(), stderr.String())
	}
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestAdmissionFIFOAndCancellation(t *testing.T) {
	cfg := testConfig()
	cfg.MaxQueued = 2
	started := make(chan string, 3)
	release := make(chan struct{}, 3)
	r := testRunner(t, cfg, func(ctx context.Context, job invocation, _, _ io.Writer) (int, error) {
		started <- filepath.Base(job.Workspace)
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-release:
			return 0, nil
		}
	})
	parent := t.TempDir()
	submit := func(ctx context.Context, name string) <-chan error {
		path := filepath.Join(parent, name)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, err := r.Run(ctx, Request{Workspace: path, Profile: "task"}, Streams{}); done <- err }()
		return done
	}
	waitQueue := func(n int) {
		t.Helper()
		until := time.Now().Add(2 * time.Second)
		for {
			r.mu.Lock()
			size := len(r.queue)
			r.mu.Unlock()
			if size == n {
				return
			}
			if time.Now().After(until) {
				t.Fatalf("queue size %d, want %d", size, n)
			}
			time.Sleep(time.Millisecond)
		}
	}
	first := submit(t.Context(), "first")
	if <-started != "first" {
		t.Fatal("first task")
	}
	cancelled, cancel := context.WithCancel(t.Context())
	second := submit(cancelled, "second")
	waitQueue(1)
	third := submit(t.Context(), "third")
	waitQueue(2)
	if err := <-submit(t.Context(), "full"); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	cancel()
	if err := <-second; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	fourth := submit(t.Context(), "fourth")
	waitQueue(2)
	release <- struct{}{}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if <-started != "third" {
		t.Fatal("admitted out of order")
	}
	release <- struct{}{}
	if err := <-third; err != nil {
		t.Fatal(err)
	}
	if <-started != "fourth" {
		t.Fatal("fourth did not run")
	}
	r.Close()
	if err := <-fourth; !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if err := <-submit(t.Context(), "closed"); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

func TestTimeoutAndOutputFailure(t *testing.T) {
	cfg := testConfig()
	cfg.MaxDuration = 20 * time.Millisecond
	r := testRunner(t, cfg, func(ctx context.Context, job invocation, out, stderr io.Writer) (int, error) {
		<-ctx.Done()
		return -1, nil
	})
	req := Request{Workspace: t.TempDir(), Profile: "task"}
	if _, err := r.Run(t.Context(), req, Streams{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	r2 := testRunner(t, testConfig(), func(ctx context.Context, job invocation, out, stderr io.Writer) (int, error) {
		_, _ = io.WriteString(out, "a")
		return 0, nil
	})
	if _, err := r2.Run(t.Context(), req, Streams{Stdout: badWriter{}}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(err)
	}
}

type badWriter struct{}

func (badWriter) Write([]byte) (int, error) { return 0, nil }

func TestSharedWriterAndProfileSnapshot(t *testing.T) {
	cfg := testConfig()
	cfg.Profiles["task"] = Profile{Program: "/bin/sh", Args: []string{"before"}}
	var b bytes.Buffer
	r := testRunner(t, cfg, func(ctx context.Context, j invocation, out, errOut io.Writer) (int, error) {
		if j.Profile.Args[0] != "before" {
			t.Error("mutable profile")
		}
		var wg sync.WaitGroup
		for _, w := range []io.Writer{out, errOut} {
			wg.Add(1)
			go func() { defer wg.Done(); _, _ = io.WriteString(w, "x") }()
		}
		wg.Wait()
		return 0, nil
	})
	cfg.Profiles["task"].Args[0] = "after"
	if _, err := r.Run(t.Context(), Request{Workspace: t.TempDir(), Profile: "task"}, Streams{&b, &b}); err != nil || b.Len() != 2 {
		t.Fatal(err, b.String())
	}
}
