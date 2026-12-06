package sandbox

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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

func TestSeatbeltNetworkProfile(t *testing.T) {
	fixture := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "fixture") })
	plain := httptest.NewServer(fixture)
	defer plain.Close()
	tls := httptest.NewUnstartedServer(fixture)
	tls.Config.ErrorLog = log.New(io.Discard, "", 0)
	tls.StartTLS()
	defer tls.Close()
	private := httptest.NewServer(fixture)
	defer private.Close()
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tls.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	network := Profile{Program: "/usr/bin/curl", AllowArgs: true, Args: []string{"--disable", "--fail", "--silent", "--show-error", "--max-time", "4"}}
	offline := network
	network.Network.Allow = []string{plain.Listener.Addr().String(), tls.Listener.Addr().String()}
	r, err := New(Config{Profiles: map[string]Profile{"online": network, "offline": offline}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, tc := range []struct {
		name, profile string
		args          []string
		allowed       bool
	}{
		{"http", "online", []string{plain.URL}, true},
		{"https-valid", "online", []string{"--cacert", "ca.pem", tls.URL}, true},
		{"https-untrusted", "online", []string{tls.URL}, false},
		{"other-port", "online", []string{private.URL}, false},
		{"direct", "online", []string{"--noproxy", "*", plain.URL}, false},
		{"offline", "offline", []string{plain.URL}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, diag bytes.Buffer
			res, err := r.Run(t.Context(), Request{Workspace: work, Profile: tc.profile, Args: tc.args}, Streams{&out, &diag})
			if err != nil || (res.ExitCode == 0) != tc.allowed || tc.allowed && out.String() != "fixture" {
				t.Fatalf("exit=%d, err=%v, stdout=%q, stderr=%q", res.ExitCode, err, out.String(), diag.String())
			}
		})
	}
}

func TestSeatbeltProxySetupFailure(t *testing.T) {
	proxy := newEgressProxy(t.Context(), []string{"example.com:443"})
	proxy.close()
	job := invocation{Workspace: t.TempDir(), Scratch: t.TempDir(), Profile: Profile{Program: "/usr/bin/true"}, Proxy: proxy}
	got, err := defaultSeatbeltHost().run(t.Context(), job, io.Discard, io.Discard)
	if got != -1 || !errors.Is(err, net.ErrClosed) {
		t.Fatalf("exit=%d err=%v", got, err)
	}
}

func TestSeatbeltProxyEnvironment(t *testing.T) {
	p := Profile{Program: "/bin/sh", Network: NetworkPolicy{Allow: []string{"example.com:443"}}}
	p.Args = []string{"-c", `
		set -eu
		test -n "$http_proxy"
		for url in "$HTTP_PROXY" "$https_proxy" "$HTTPS_PROXY" "$ALL_PROXY" "$all_proxy"; do
			test "$url" = "$http_proxy"
		done
		test -z "$NO_PROXY$no_proxy"
		test -r "$CURL_CA_BUNDLE"
		test -r "$SSL_CERT_FILE"
	`}
	r, err := New(Config{Profiles: map[string]Profile{"env": p}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	result, err := r.Run(t.Context(), Request{Workspace: t.TempDir(), Profile: "env"}, Streams{})
	if result.ExitCode != 0 || err != nil {
		t.Fatalf("exit=%d err=%v", result.ExitCode, err)
	}
}

func TestSeatbeltNetworkProcessLifetime(t *testing.T) {
	// The shell needs a child to run the external printf and then continue.
	// The offline control establishes that the same argv normally creates it.
	p := Profile{Program: "/bin/sh", Args: []string{"-c", "/usr/bin/printf child; exit 0"}}
	online := p
	online.Network.Allow = []string{"example.com:443"}
	replace := online
	replace.Args = []string{"-c", "exec /usr/bin/printf replacement"}
	r, err := New(Config{Profiles: map[string]Profile{"offline": p, "online": online, "replace": replace}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, tc := range []struct {
		profile, output string
		succeeds        bool
	}{{"offline", "child", true}, {"online", "", false}, {"replace", "replacement", true}} {
		var out, diag bytes.Buffer
		res, err := r.Run(t.Context(), Request{Workspace: t.TempDir(), Profile: tc.profile}, Streams{&out, &diag})
		if err != nil || (res.ExitCode == 0) != tc.succeeds || out.String() != tc.output {
			t.Errorf("%s: exit=%d stdout=%q stderr=%q err=%v", tc.profile, res.ExitCode, out.String(), diag.String(), err)
		}
	}
}

func TestSeatbeltCancelNetworkCommand(t *testing.T) {
	contacted := make(chan struct{})
	aborted := make(chan struct{})
	giveUp := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(contacted)
		select {
		case <-r.Context().Done():
			close(aborted)
		case <-giveUp:
		}
	}))
	defer upstream.Close()
	defer close(giveUp)
	p := Profile{Program: "/usr/bin/curl", Args: []string{"--disable", "--fail", "--max-time", "5", upstream.URL}, Network: NetworkPolicy{Allow: []string{upstream.Listener.Addr().String()}}}
	r, err := New(Config{Profiles: map[string]Profile{"fetch": p}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	work := t.TempDir()
	go func() { _, err := r.Run(ctx, Request{Workspace: work, Profile: "fetch"}, Streams{}); result <- err }()
	select {
	case <-contacted:
	case err := <-result:
		t.Fatalf("curl returned before contacting upstream: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("curl did not contact upstream")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("connected command did not stop")
	}
	select {
	case <-aborted:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream request was not canceled")
	}
}

func TestSeatbeltNetworkPosixSpawn(t *testing.T) {
	clang, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("requires clang to compile the native posix_spawn fixture")
	}
	build := t.TempDir()
	source := filepath.Join(build, "spawn.c")
	program := filepath.Join(build, "spawn")
	const fixture = `
#include <errno.h>
#include <spawn.h>
#include <sys/wait.h>
#include <unistd.h>
extern char **environ;
int main(void) {
	char *const args[] = {"/usr/bin/true", NULL};
	pid_t child;
	int rc = posix_spawn(&child, args[0], NULL, NULL, args, environ);
	if (rc == EPERM || rc == EACCES) return 77;
	if (rc != 0) return 1;
	int status;
	return waitpid(child, &status, 0) == child && WIFEXITED(status) ? WEXITSTATUS(status) : 2;
}
`
	if err := os.WriteFile(source, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(clang, source, "-o", program).CombinedOutput(); err != nil {
		t.Fatalf("compile posix_spawn fixture: %s: %v", output, err)
	}
	offline := Profile{Program: program}
	online := offline
	online.Network.Allow = []string{"example.com:443"}
	r, err := New(Config{Profiles: map[string]Profile{"offline": offline, "online": online}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, tc := range []struct {
		profile string
		exit    int
	}{{"offline", 0}, {"online", 77}} {
		var diag bytes.Buffer
		res, err := r.Run(t.Context(), Request{Workspace: t.TempDir(), Profile: tc.profile}, Streams{Stderr: &diag})
		if err != nil || res.ExitCode != tc.exit {
			t.Errorf("%s: exit=%d want=%d err=%v stderr=%q", tc.profile, res.ExitCode, tc.exit, err, diag.String())
		}
	}
}

func TestSeatbeltHostFailures(t *testing.T) {
	h := defaultSeatbeltHost()
	dir := t.TempDir()
	job := invocation{Workspace: dir, Scratch: t.TempDir(), Profile: Profile{Program: "/bin/sh", Args: []string{"-c", "exit 0"}}}
	run := func(h seatbeltHost, job invocation) error {
		t.Helper()
		code, err := h.run(t.Context(), job, io.Discard, io.Discard)
		if code != -1 || err == nil {
			t.Fatalf("code=%d err=%v", code, err)
		}
		return err
	}
	h.path = filepath.Join(dir, "absent")
	if _, err := h.backend(Limits{}); err == nil {
		t.Fatal("missing Seatbelt accepted")
	}
	run(h, job) // launcher cannot start
	h.path = "/usr/bin/false"
	if err := run(h, job); !strings.Contains(err.Error(), "could not launch") {
		t.Fatal(err)
	}
	h = defaultSeatbeltHost()
	job.Scratch = filepath.Join(dir, "missing")
	run(h, job)
	job.Scratch = t.TempDir()
	h.stat = func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	if err := run(h, job); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	h = defaultSeatbeltHost()
	h.pipe = func() (*os.File, *os.File, error) { return nil, nil, syscall.EMFILE }
	if err := run(h, job); !errors.Is(err, syscall.EMFILE) {
		t.Fatal(err)
	}
	h = defaultSeatbeltHost()
	h.listen = func(context.Context, string, string) (net.Listener, error) { return nil, syscall.EADDRNOTAVAIL }
	job.Proxy = newEgressProxy(t.Context(), nil)
	defer job.Proxy.close()
	if err := run(h, job); !errors.Is(err, syscall.EADDRNOTAVAIL) {
		t.Fatal(err)
	}
}

type refusedOutput struct{}

func (refusedOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestSeatbeltWaitAndOutput(t *testing.T) {
	h := defaultSeatbeltHost()
	job := invocation{Workspace: t.TempDir(), Scratch: t.TempDir(), Profile: Profile{Program: "/bin/sh", Args: []string{"-c", "printf output"}}}
	if code, err := h.run(t.Context(), job, refusedOutput{}, io.Discard); code != -1 || !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(code, err)
	}
	job.Profile.Args = []string{"-c", "sleep 3 & exit 0"}
	if code, err := h.run(t.Context(), job, io.Discard, io.Discard); code != 0 || err != nil {
		t.Fatal(code, err)
	}
}
