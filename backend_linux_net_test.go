//go:build linux

package sandbox

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func requireLinuxNetwork(t *testing.T) {
	t.Helper()
	for _, bin := range []string{"nsjail", "sandbox-net"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("requires %s on the service PATH", bin)
		}
	}
}

// Curl performs HTTP and TLS requests against local fixtures owned by this
// test. An isolated client can reach these listening ports only via the proxy.
func TestLinuxNetworkHTTPAndTLS(t *testing.T) {
	requireLinuxNetwork(t)
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("requires curl")
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("upstream received proxy credentials")
		}
		fmt.Fprint(w, "from fixture")
	})
	httpSite := httptest.NewServer(handler)
	defer httpSite.Close()
	tlsSite := httptest.NewTLSServer(handler)
	defer tlsSite.Close()
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("blocked upstream received a request") }))
	defer blocked.Close()
	ca := filepath.Join(t.TempDir(), "test-ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSite.Certificate().Raw}), 0644); err != nil {
		t.Fatal(err)
	}
	profile := Profile{Program: curl, Args: []string{"--silent", "--show-error", "--max-time", "4", "--fail"}, AllowArgs: true, ReadOnly: []string{ca}, Network: NetworkPolicy{Allow: []string{httpSite.Listener.Addr().String(), tlsSite.Listener.Addr().String()}}}
	r, err := New(Config{Profiles: map[string]Profile{"fetch": profile}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cases := []struct {
		name    string
		args    []string
		success bool
	}{
		{"http", []string{httpSite.URL}, true}, {"tls", []string{"--cacert", ca, tlsSite.URL}, true},
		{"unlisted", []string{blocked.URL}, false}, {"direct", []string{"--noproxy", "*", httpSite.URL}, false},
		{"untrusted certificate", []string{tlsSite.URL}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, diag bytes.Buffer
			res, err := r.Run(t.Context(), Request{Workspace: t.TempDir(), Profile: "fetch", Args: tc.args}, Streams{Stdout: &out, Stderr: &diag})
			if err != nil || (res.ExitCode == 0) != tc.success || tc.success && out.String() != "from fixture" || !tc.success && out.Len() > 0 {
				t.Fatalf("exit=%d err=%v stdout=%q stderr=%q", res.ExitCode, err, &out, &diag)
			}
		})
	}
}

func TestLinuxAllowedNetworkChild(t *testing.T) {
	if os.Getenv("HTTP_PROXY") == "" || os.Getenv("HOME") != "/tmp" {
		t.Skip("runs inside the egress-enabled test task")
	}
	for _, name := range []string{"HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if os.Getenv(name) != os.Getenv("HTTP_PROXY") {
			t.Fatal("inconsistent proxy environment")
		}
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		if v, ok := os.LookupEnv(name); !ok || v != "" {
			t.Fatalf("unexpected %s", name)
		}
	}
	if st, err := os.Stat(os.Getenv("SSL_CERT_FILE")); err != nil || st.Size() == 0 || !st.Mode().IsRegular() {
		t.Fatalf("missing Linux CA certificate file: %v", err)
	}
	for _, sc := range []struct{ family, kind, proto int }{
		{syscall.AF_UNIX, syscall.SOCK_STREAM, 0}, {syscall.AF_PACKET, syscall.SOCK_RAW, 0},
		{syscall.AF_INET, syscall.SOCK_RAW, syscall.IPPROTO_ICMP}, {syscall.AF_INET, syscall.SOCK_DGRAM, 0},
	} {
		fd, err := syscall.Socket(sc.family, sc.kind, sc.proto)
		if fd >= 0 {
			syscall.Close(fd)
		}
		if !errors.Is(err, syscall.EPERM) {
			t.Fatalf("socket(%d,%d): %v", sc.family, sc.kind, err)
		}
	}
	for fd := 3; fd <= 32; fd++ {
		if _, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_TYPE); err == nil {
			t.Fatalf("unexpected inherited socket fd %d", fd)
		}
	}
}

func TestLinuxNetworkDescriptorIsolation(t *testing.T) {
	requireLinuxNetwork(t)
	prog, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	profile := Profile{Program: prog, Args: []string{"-test.run=^TestLinuxAllowedNetworkChild$"}, Network: NetworkPolicy{Allow: []string{"upstream.example:443"}}}
	r, err := New(Config{Profiles: map[string]Profile{"probe": profile}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var out bytes.Buffer
	result, err := r.Run(t.Context(), Request{Workspace: t.TempDir(), Profile: "probe"}, Streams{Stdout: &out, Stderr: &out})
	if err != nil || result.ExitCode != 0 || !strings.Contains(out.String(), "PASS") {
		t.Fatalf("result=%+v err=%v output=%s", result, err, &out)
	}
}

func TestLinuxNetworkMissingOrFailedLauncher(t *testing.T) {
	requireLinuxNetwork(t)
	jail, err := exec.LookPath("nsjail")
	if err != nil {
		t.Fatal(err)
	}
	bindir := t.TempDir()
	if err := os.Symlink(jail, filepath.Join(bindir, "nsjail")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bindir)
	work := t.TempDir()
	r, err := New(Config{Profiles: map[string]Profile{"probe": {Program: "/bin/sh", Args: []string{"-c", "touch marker"}, Network: NetworkPolicy{Allow: []string{"upstream.example:443"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	_, err = r.Run(t.Context(), Request{Workspace: work, Profile: "probe"}, Streams{})
	if err == nil {
		t.Fatal("started network task without the launcher")
	}
	if err := os.WriteFile(filepath.Join(bindir, "sandbox-net"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(t.Context(), Request{Workspace: work, Profile: "probe"}, Streams{}); err == nil {
		t.Fatal("accepted shell script as trusted launcher")
	}
	if _, err := os.Stat(filepath.Join(work, "marker")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("started target despite setup error")
	}
}

func TestLinuxNetworkHandoffRejectsInvalidRights(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "data")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4zero})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	wide, err := listener.File()
	if err != nil {
		t.Fatal(err)
	}
	defer wide.Close()
	for _, tc := range []struct {
		name string
		fds  []int
	}{
		{"missing", nil}, {"regular", []int{int(file.Fd())}}, {"many", []int{int(file.Fd()), int(wide.Fd())}}, {"wildcard", []int{int(wide.Fd())}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, peer, err := localProxySockets().newProxyLink()
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			defer peer.Close()
			if err := c.SetDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			var rights []byte
			if len(tc.fds) > 0 {
				rights = syscall.UnixRights(tc.fds...)
			}
			if err := syscall.Sendmsg(int(peer.Fd()), []byte{'L'}, rights, nil, 0); err != nil {
				t.Fatal(err)
			}
			err = localProxySockets().serveJailedProxy(c, func(net.Listener) error { t.Fatal("invalid listener accepted"); return nil }, func(string) string { t.Fatal("invalid listener acknowledged"); return "" })
			if err == nil {
				t.Fatal("invalid handoff succeeded")
			}
		})
	}
}

func TestLinuxNetworkExecFailureIsPrivate(t *testing.T) {
	requireLinuxNetwork(t)
	bad := filepath.Join(t.TempDir(), "program")
	if err := os.WriteFile(bad, []byte("invalid executable"), 0755); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Profiles: map[string]Profile{
		"invalid": {Program: bad, Network: NetworkPolicy{Allow: []string{"example.com:80"}}},
		"exit125": {Program: "/bin/sh", Args: []string{"-c", "exit 125"}, Network: NetworkPolicy{Allow: []string{"example.com:80"}}},
	}}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, name := range []string{"invalid", "exit125"} {
		res, err := r.Run(t.Context(), Request{Workspace: t.TempDir(), Profile: name}, Streams{Stderr: io.Discard})
		if name == "invalid" && (err == nil || res.ExitCode != -1) || name == "exit125" && (err != nil || res.ExitCode != 125) {
			t.Fatalf("%s: %+v %v", name, res, err)
		}
	}
}

func TestLinuxNetworkLauncherNeedsAcknowledgement(t *testing.T) {
	requireLinuxNetwork(t)
	for _, ack := range []string{"", "http://user:secret@127.0.0.1:0"} {
		host, child, err := localProxySockets().newProxyLink()
		if err != nil {
			t.Fatal(err)
		}
		work := t.TempDir()
		cmd := exec.CommandContext(t.Context(), "sandbox-net", "/bin/touch", filepath.Join(work, "ran"))
		null, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		cmd.ExtraFiles = []*os.File{null, null, child}
		err = cmd.Start()
		child.Close()
		null.Close()
		if err != nil {
			host.Close()
			t.Fatal(err)
		}
		host.SetDeadline(time.Now().Add(2 * time.Second))
		var msg [2]byte
		rights := make([]byte, syscall.CmsgSpace(4))
		n, oob, _, _, err := host.ReadMsgUnix(msg[:], rights)
		if err == nil {
			control, parseErr := syscall.ParseSocketControlMessage(rights[:oob])
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			for _, m := range control {
				fds, e := syscall.ParseUnixRights(&m)
				if e != nil {
					t.Fatal(e)
				}
				for _, fd := range fds {
					syscall.Close(fd)
				}
			}
		}
		if err != nil || n != 1 || msg[0] != 'L' {
			host.Close()
			cmd.Wait()
			t.Fatalf("handoff: %v, %d", err, n)
		}
		if ack != "" {
			if _, err := host.Write([]byte(ack)); err != nil {
				t.Fatal(err)
			}
		}
		host.Close()
		if err := cmd.Wait(); err == nil {
			t.Fatal("launcher ignored missing or invalid ACK")
		}
		if _, err := os.Stat(filepath.Join(work, "ran")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("ran target before proxy ACK")
		}
	}
}

func TestLinuxNetworkCancelsInFlightRequest(t *testing.T) {
	requireLinuxNetwork(t)
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("requires curl")
	}
	started, stopped := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(stopped)
	}))
	defer srv.Close()
	defer srv.CloseClientConnections()
	r, err := New(Config{Profiles: map[string]Profile{"fetch": {Program: curl, Args: []string{"--max-time", "8", "--silent", srv.URL}, Network: NetworkPolicy{Allow: []string{srv.Listener.Addr().String()}}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	work := t.TempDir()
	done := make(chan error, 1)
	go func() { _, err := r.Run(ctx, Request{Workspace: work, Profile: "fetch"}, Streams{}); done <- err }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("ended before request: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("proxy did not reach upstream")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("cancelling did not stop the command")
	}
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream connection still open")
	}
}
