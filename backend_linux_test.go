//go:build linux

package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLinuxIsolationConfiguration(t *testing.T) {
	in := invocation{Workspace: t.TempDir(), Scratch: t.TempDir(), Profile: Profile{Program: "/bin/true"}}
	grant := filepath.Join(t.TempDir(), "a quoted \"grant\"")
	if err := os.WriteFile(grant, []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	in.Profile.ReadOnly = []string{grant}
	cfg, err := localLinuxHost().jailConfig(in, Limits{MemoryBytes: 16777216, CPUPercent: 25, PIDs: 12}, "/control")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"mode: ONCE", "clone_newnet: true", "clone_newpid: true", "keep_caps: false", "mount_proc: false", "keep_env: false", "socket, socketpair, SYSCALL[425]", "use_cgroupv2: true", "cgroup_cpu_ms_per_sec: 250", "cgroup_mem_max: 16777216", "cgroup_pids_max: 12", `dst: "/workspace" is_bind: true rw: true`, `dst: "/tmp" is_bind: true rw: true`, "dst: " + strconv.Quote(grant) + " is_bind: true rw: false"} {
		if !strings.Contains(cfg, want) {
			t.Errorf("config missing %s", want)
		}
	}
	for _, unwanted := range []string{`src: "/"`, `src: "/etc"`, `src: "/usr"`, `src: "/usr/local"`, `src: "/run"`, "pass_fd:", "keep_env: true"} {
		if strings.Contains(cfg, unwanted) {
			t.Errorf("unexpected setting %s", unwanted)
		}
	}
	in.Profile.ReadOnly = []string{"/workspace/nested"}
	if _, err := localLinuxHost().jailConfig(in, Limits{}, ""); err == nil {
		t.Fatal("expected reserved mount path to be rejected")
	}
}

func TestLinuxDistinguishesTaskExitFromIsolationFailure(t *testing.T) {
	diag := "[I][now] pid=234 ([STANDALONE MODE]) exited with status: 255, (PIDs left: 0)\n"
	for _, tc := range []struct {
		name, supervisor string
		wantRun          bool
	}{
		{"task exit 255", "printf '%s' '" + diag + "' >&3\nexit 255", true},
		{"failed setup", "printf '%s' '[E][now] startup failed' >&3\nexit 255", false},
		{"failed child reaped", "printf '%s' '[F][now] child failed\n" + diag + "' >&3\nexit 255", false},
		{"workload stderr", "printf '%s' '" + diag + "' >&2\nexit 255", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := filepath.Join(t.TempDir(), "supervisor")
			if err := os.WriteFile(tool, []byte("#!/bin/sh\n"+tc.supervisor+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			code, err := localLinuxHost().runJail(t.Context(), tool, Profile{Program: "/bin/true"}, "", io.Discard, io.Discard, nil)
			if tc.wantRun && (err != nil || code != 255) || !tc.wantRun && (err == nil || code != -1) {
				t.Fatalf("code=%d error=%v", code, err)
			}
		})
	}
	if signal, ok := jailReportedExit("[I][now] pid=267 (task) terminated with signal: SIGKILL (9), (PIDs left: 0)", 137); !ok || signal != 9 {
		t.Error("expected task signal to be reported")
	}
}

func TestLinuxMissingRuntime(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := platformBackend(Limits{}); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("missing nsjail: %v", err)
	}
}

func TestLinuxNsJailEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("nsjail"); err != nil {
		t.Skip("requires nsjail and enabled user namespaces")
	}
	workspace := t.TempDir()
	secret := filepath.Join(t.TempDir(), "ungranted")
	if err := os.WriteFile(secret, []byte("ungranted"), 0600); err != nil {
		t.Fatal(err)
	}
	grant := filepath.Join(t.TempDir(), "grant")
	if err := os.WriteFile(grant, []byte("readable"), 0600); err != nil {
		t.Fatal(err)
	}
	script := `set -eu; test "$PWD" = /workspace; test ! -e "$1"; test ! -e /etc/passwd; test "$(cat "$2")" = readable; if (printf changed >> "$2") 2>/dev/null; then exit 23; fi; printf ok > result; printf temp > "$TMPDIR/file"; printf stdout; printf stderr >&2; exit 255`
	r, err := New(Config{Profiles: map[string]Profile{"job": {Program: "/bin/sh", Args: []string{"-c", script, "task", secret, grant}, ReadOnly: []string{grant}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var out, diag bytes.Buffer
	result, err := r.Run(t.Context(), Request{Workspace: workspace, Profile: "job"}, Streams{&out, &diag})
	if err != nil || result.ExitCode != 255 || out.String() != "stdout" || diag.String() != "stderr" {
		t.Fatalf("run: %+v %v, stdout=%q stderr=%q", result, err, out.String(), diag.String())
	}
	got, err := os.ReadFile(filepath.Join(workspace, "result"))
	if err != nil || string(got) != "ok" {
		t.Fatalf("workspace: %q %v", got, err)
	}
}

func TestLinuxNsJailCancellation(t *testing.T) {
	if _, err := exec.LookPath("nsjail"); err != nil {
		t.Skip("requires nsjail and enabled user namespaces")
	}
	workspace := t.TempDir()
	marker := filepath.Join(workspace, "orphan")
	script := `(sleep 1; touch orphan) & printf started; wait`
	r, err := New(Config{Profiles: map[string]Profile{"job": {Program: "/bin/sh", Args: []string{"-c", script}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	started := make(chan struct{}, 1)
	go func() {
		_, err := r.Run(ctx, Request{Workspace: workspace, Profile: "job"}, Streams{Stdout: readyWriter{started}})
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("no start marker: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("waited for start marker")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	time.Sleep(1100 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("orphan was not cleaned up: %v", err)
	}
}

type readyWriter struct{ c chan struct{} }

func (w readyWriter) Write(p []byte) (int, error) {
	select {
	case w.c <- struct{}{}:
	default:
	}
	return len(p), nil
}

// This subprocess runs as the test workload. An explicit socket creation
// checks the kernel's policy without depending on an external server.
func TestLinuxSocketProbe(t *testing.T) {
	dir, _ := os.Getwd()
	if dir != "/workspace" {
		t.Skip("called inside the sandbox")
	}
	for _, family := range []int{syscall.AF_INET, syscall.AF_INET6, syscall.AF_UNIX} {
		fd, err := syscall.Socket(family, syscall.SOCK_STREAM, 0)
		if fd >= 0 {
			syscall.Close(fd)
		}
		if !errors.Is(err, syscall.EPERM) {
			t.Fatalf("socket family %d: %v", family, err)
		}
	}
}

func TestLinuxNsJailNetwork(t *testing.T) {
	if _, err := exec.LookPath("nsjail"); err != nil {
		t.Skip("requires nsjail and enabled user namespaces")
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(Config{Profiles: map[string]Profile{"net": {Program: program, Args: []string{"-test.run=^TestLinuxSocketProbe$"}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var output bytes.Buffer
	result, err := r.Run(t.Context(), Request{Workspace: t.TempDir(), Profile: "net"}, Streams{Stdout: &output, Stderr: &output})
	if err != nil || result.ExitCode != 0 || !strings.Contains(output.String(), "PASS") {
		t.Fatalf("network probe %+v %v: %s", result, err, &output)
	}
}

func TestLinuxUnavailableCgroup(t *testing.T) {
	t.Setenv("SANDBOX_CGROUP_ROOT", t.TempDir())
	if _, err := localLinuxHost().delegatedCgroup(Limits{PIDs: 8}); err == nil {
		t.Fatal("expected quota error on a regular filesystem")
	}
}

func TestLinuxNsJailDelegatedQuotas(t *testing.T) {
	// This test needs its own delegated cgroup to identify the task's
	// newly-created subgroup without observing other sandbox workers.
	root := os.Getenv("SANDBOX_TEST_CGROUP_ROOT")
	if root == "" {
		t.Skip("requires a dedicated delegated cgroup v2 subtree")
	}
	t.Setenv("SANDBOX_CGROUP_ROOT", root)
	r, err := New(Config{Profiles: map[string]Profile{"job": {Program: "/bin/sh", Args: []string{"-c", "printf started; exec sleep 30"}}}, Limits: Limits{MemoryBytes: 64 << 20, CPUPercent: 25, PIDs: 16}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	workspace := t.TempDir()
	started := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		_, err := r.Run(ctx, Request{Workspace: workspace, Profile: "job"}, Streams{Stdout: readyWriter{started}})
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("no task start: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no task start")
	}
	groups, err := filepath.Glob(filepath.Join(root, "NSJAIL.*"))
	if err != nil || len(groups) != 1 {
		t.Fatalf("expected one task cgroup: %v %v", groups, err)
	}
	d := groups[0]
	for file, want := range map[string]string{"pids.max": "16", "memory.max": "67108864", "cpu.max": "250000 1000000"} {
		data, err := os.ReadFile(filepath.Join(d, file))
		if err != nil || strings.TrimSpace(string(data)) != want {
			t.Errorf("%s = %q, want %s: %v", file, data, want, err)
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := os.Stat(d); !os.IsNotExist(err) {
		t.Fatalf("finished task's cgroup: %v", err)
	}
}

func TestLinuxMountVisibility(t *testing.T) {
	info := "24 0 0:13 / / ro,relatime - tmpfs x ro\n25 24 0:14 / /mnt/with\\040space rw,nosuid - tmpfs y rw\n"
	if got := writableMounts(info); !slices.Equal(got, []string{"/mnt/with space"}) {
		t.Errorf("writable mount paths %q", got)
	}
	if _, err := localLinuxHost().delegatedCgroup(Limits{CPUPercent: math.MaxUint32/10000 + 1}); err == nil || !strings.Contains(err.Error(), "range") {
		t.Fatalf("CPU quota overflow: %v", err)
	}
}
