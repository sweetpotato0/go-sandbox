package sandbox

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSeatbeltExecution(t *testing.T) {
	work, read, other := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{read, other} {
		if err := os.WriteFile(filepath.Join(dir, "input"), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Use a responsive local endpoint so a network refusal has a positive control.
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	control, err := net.DialTimeout("tcp4", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	control.Close()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	t.Setenv("SANDBOX_HOST_SECRET", "hidden")
	r, err := New(Config{Profiles: map[string]Profile{"demo": {
		Program: "/bin/sh", ReadOnly: []string{read},
		Args: []string{"-c", `
			set -e
			test -z "${SANDBOX_HOST_SECRET:-}"
			cat "$1/input"
			printf yes > allowed
			printf ok > "$TMPDIR/scratch"
			if (printf bad > "$1/input") 2>/dev/null; then exit 1; fi
			if (printf bad > "$2/new") 2>/dev/null; then exit 2; fi
			if cat "$2/input" >/dev/null 2>&1; then exit 3; fi
			if /usr/bin/nc -G 1 -z 127.0.0.1 "$3" 2>/dev/null; then exit 4; fi
			printf problem >&2
			exit 23`, "profile", read, other, port},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var out, diag bytes.Buffer
	got, err := r.Run(context.Background(), Request{Workspace: work, Profile: "demo"}, Streams{&out, &diag})
	if err != nil || got.ExitCode != 23 || out.String() != "fixture" || diag.String() != "problem" {
		t.Fatalf("result=%+v error=%v stdout=%q stderr=%q", got, err, out.String(), diag.String())
	}
	data, err := os.ReadFile(filepath.Join(work, "allowed"))
	if err != nil || string(data) != "yes" {
		t.Fatalf("workspace=%q err=%v", data, err)
	}
}

func TestSeatbeltLimits(t *testing.T) {
	for _, limits := range []Limits{{CPUPercent: 10}, {MemoryBytes: 4096}, {PIDs: 2}} {
		if _, err := platformBackend(limits); !errors.Is(err, ErrUnsupportedLimit) {
			t.Errorf("%+v: %v", limits, err)
		}
	}
}

func TestSeatbeltCancelGroup(t *testing.T) {
	work := t.TempDir()
	r, err := New(Config{Profiles: map[string]Profile{"child": {Program: "/bin/sh", Args: []string{"-c", "sleep 60 & echo $! > child; wait"}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	result := make(chan error, 1)
	go func() { _, err := r.Run(ctx, Request{Workspace: work, Profile: "child"}, Streams{}); result <- err }()
	deadline := time.Now().Add(5 * time.Second)
	var pid int
	for time.Now().Before(deadline) && pid == 0 {
		if b, _ := os.ReadFile(filepath.Join(work, "child")); len(b) > 0 {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if pid == 0 {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if pid <= 0 {
		t.Fatal("child did not start")
	}
	stop()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("group cancellation did not finish")
	}
	for i := 0; i < 100; i++ {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("child %d is still present", pid)
}

func TestSeatbeltSetupFailure(t *testing.T) {
	work := t.TempDir()
	plain := filepath.Join(work, "plain")
	if err := os.WriteFile(plain, []byte("plain"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []Profile{
		{Program: plain},
		{Program: filepath.Join(work, "missing")},
		{Program: "/usr/bin/true", ReadOnly: []string{filepath.Join(work, "missing")}},
		{Program: "/usr/bin/true", ReadOnly: []string{work}},
	} {
		r, err := New(Config{Profiles: map[string]Profile{"job": p}})
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.Run(context.Background(), Request{Workspace: work, Profile: "job"}, Streams{})
		r.Close()
		if err == nil || got.ExitCode != -1 {
			t.Fatalf("profile=%+v result=%+v error=%v", p, got, err)
		}
	}
}
