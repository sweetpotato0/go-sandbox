//go:build linux

package sandbox

import (
	"context"
	"debug/elf"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLinuxQuotaPreflight(t *testing.T) {
	policy := Config{Profiles: map[string]Profile{"job": {Program: "/bin/true"}}, Limits: Limits{PIDs: 8}}
	// Construction only needs to locate nsjail; it must never run a task
	// when hard quotas cannot be established.
	bin := t.TempDir()
	if err := os.Symlink("/bin/true", filepath.Join(bin, "nsjail")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	for _, tc := range []struct{ name, root string }{
		{"relative", "relative/path"},
		{"missing", filepath.Join(t.TempDir(), "absent")},
		{"ordinary filesystem", t.TempDir()},
		{"control file instead of subtree", "/sys/fs/cgroup/cgroup.controllers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SANDBOX_CGROUP_ROOT", tc.root)
			if r, err := New(policy); !errors.Is(err, ErrUnsupportedLimit) {
				if r != nil {
					r.Close()
				}
				t.Fatalf("quota preflight: %v", err)
			}
		})
	}
}

func TestLinuxQuotaDiscoveryUsesCurrentSubtree(t *testing.T) {
	t.Setenv("SANDBOX_CGROUP_ROOT", "")
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Skipf("requires cgroup v2: %v", err)
	}
	var dir string
	for line := range strings.SplitSeq(string(data), "\n") {
		if path, ok := strings.CutPrefix(line, "0::/"); ok && filepath.IsLocal(filepath.Join(".", path)) {
			dir = filepath.Join("/sys/fs/cgroup", path)
		}
	}
	if dir == "" {
		t.Skip("requires a unified hierarchy")
	}
	data, err = os.ReadFile(filepath.Join(dir, "cgroup.subtree_control"))
	if err != nil {
		t.Skipf("subtree inaccessible: %v", err)
	}
	root, err := localLinuxHost().delegatedCgroup(Limits{PIDs: 8})
	if !slices.Contains(strings.Fields(string(data)), "pids") {
		if err == nil || !strings.Contains(err.Error(), "enable pids") {
			t.Fatalf("missing controller accepted: %s %v", root, err)
		}
		return
	}
	if syscall.Access(dir, 2) != nil {
		if err == nil {
			t.Fatal("read-only subtree accepted")
		}
		return
	}
	if err != nil || root != dir {
		t.Fatalf("expected current subtree %s: %s %v", dir, root, err)
	}
}

func TestLinuxReadOnlyMountValidation(t *testing.T) {
	in := invocation{Workspace: t.TempDir(), Scratch: t.TempDir(), Profile: Profile{Program: "/bin/true"}, Proxy: &egressProxy{}}
	cases := []struct{ name, path, want string }{
		{"missing grant", filepath.Join(t.TempDir(), "missing"), "no such file"},
		{"nested writable mount", "/dev", "contains writable mount"},
		{"reserved launcher", jailLauncher, "reserved"},
		{"below reserved launcher", jailLauncher + "/file", "reserved"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.path == "/dev" {
				data, err := os.ReadFile("/proc/self/mountinfo")
				if err != nil {
					t.Fatal(err)
				}
				if !slices.ContainsFunc(writableMounts(string(data)), func(p string) bool { return strings.HasPrefix(p, "/dev/") }) {
					t.Skip("requires a writable mount beneath /dev")
				}
			}
			in.Profile.ReadOnly = []string{tc.path}
			if _, err := localLinuxHost().jailConfig(in, Limits{}, ""); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s: %v", tc.path, err)
			}
		})
	}
}

func TestLinuxNetworkLauncherOutsideWritableGrants(t *testing.T) {
	in := invocation{Workspace: t.TempDir(), Scratch: t.TempDir(), Profile: Profile{Program: "/bin/true"}, Proxy: &egressProxy{}}
	trusted := t.TempDir()
	t.Setenv("PATH", trusted)
	for _, dir := range []string{in.Workspace, in.Scratch} {
		actual := filepath.Join(dir, "sandbox-net")
		if err := os.WriteFile(actual, []byte("fixture"), 0700); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(trusted, "sandbox-net")
		if err := os.Symlink(actual, alias); err != nil {
			t.Fatal(err)
		}
		if _, err := localLinuxHost().jailConfig(in, Limits{}, ""); err == nil || !strings.Contains(err.Error(), "outside") {
			t.Errorf("accepted launcher from writable directory: %v", err)
		}
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLinuxLauncherMustBeAnExecutableStaticELF(t *testing.T) {
	private := t.TempDir()
	plain := filepath.Join(private, "mode600")
	if err := os.WriteFile(plain, []byte("#!/bin/sh"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{private, plain, filepath.Join(private, "missing")} {
		if err := validateNetLauncher(file); err == nil {
			t.Errorf("accepted %s", file)
		}
	}
	bin, err := elf.Open("/bin/sh")
	if err != nil {
		t.Skip("no system ELF shell")
	}
	defer bin.Close()
	if !slices.ContainsFunc(bin.Progs, func(p *elf.Prog) bool { return p.Type == elf.PT_INTERP }) {
		t.Skip("system shell is statically linked")
	}
	if err := validateNetLauncher("/bin/sh"); err == nil || !strings.Contains(err.Error(), "statically") {
		t.Fatalf("dynamic launcher accepted: %v", err)
	}
}

func TestLinuxSetupFailureNeverReturnsProgramExit(t *testing.T) {
	for _, netEnabled := range []bool{false, true} {
		var proxy *egressProxy
		if netEnabled {
			proxy = newEgressProxy(t.Context(), []string{"example.com:80"})
			defer proxy.close()
		}
		code, err := localLinuxHost().runJail(t.Context(), filepath.Join(t.TempDir(), "missing-nsjail"), Profile{Program: "/bin/true"}, "", io.Discard, io.Discard, proxy)
		if code != -1 || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing supervisor: %d %v", code, err)
		}
	}
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "gone"))
	code, err := localLinuxHost().runJail(t.Context(), "/bin/true", Profile{Program: "/bin/true"}, "", io.Discard, io.Discard, nil)
	if code != -1 || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unavailable policy storage: %d %v", code, err)
	}
}

func TestLinuxFailedProxyHandoffClosesListener(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(net.Listener, *os.File) error
	}{
		{"proxy stopped", func(net.Listener, *os.File) error { return ErrClosed }},
		{"launcher disconnected", func(l net.Listener, peer *os.File) error { return peer.Close() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host, peer, err := localProxySockets().newProxyLink()
			if err != nil {
				t.Fatal(err)
			}
			defer host.Close()
			defer peer.Close()
			host.SetDeadline(time.Now().Add(time.Second))
			lc := net.ListenConfig{}
			lc.SetMultipathTCP(false)
			ln, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			f, err := ln.(*net.TCPListener).File()
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Sendmsg(int(peer.Fd()), []byte{'L'}, syscall.UnixRights(int(f.Fd())), nil, 0); err != nil {
				f.Close()
				t.Fatal(err)
			}
			f.Close()
			var handed net.Listener
			err = localProxySockets().serveJailedProxy(host, func(l net.Listener) error { handed = l; return tc.before(l, peer) }, func(addr string) string { return "http://user:pass@" + addr })
			if err == nil || handed == nil {
				t.Fatalf("handoff: %v", err)
			}
			if tc.name == "proxy stopped" {
				if !errors.Is(err, ErrClosed) {
					t.Errorf("expected proxy shutdown: %v", err)
				}
				if _, err := handed.Accept(); !errors.Is(err, net.ErrClosed) {
					t.Errorf("listener leak: %v", err)
				}
			} else {
				handed.Close()
			}
		})
	}
}

func TestLinuxHandoffCanBeCanceledBeforeListener(t *testing.T) {
	host, child, err := localProxySockets().newProxyLink()
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	defer child.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- localProxySockets().serveJailedProxy(host, func(net.Listener) error { return errors.New("not started") }, func(string) string { return "" })
	}()
	stop := context.AfterFunc(ctx, func() { host.Close() })
	defer stop()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("expected transport close: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("handshake blocked after cancellation")
	}
}

func TestJailedProxyDescriptorFailures(t *testing.T) {
	h := localProxySockets()
	h.pair = func(int, int, int) ([2]int, error) { return [2]int{}, syscall.EMFILE }
	if _, err := h.runWithProxy(t.Context(), nil, nil); !errors.Is(err, syscall.EMFILE) {
		t.Fatal(err)
	}
	h = localProxySockets()
	h.conn = func(*os.File) (net.Conn, error) { return nil, syscall.EBADF }
	if _, _, err := h.newProxyLink(); !errors.Is(err, syscall.EBADF) {
		t.Fatal(err)
	}
	url := func(s string) string { return s }
	if err := h.acceptListener(nil, nil, url, []byte{'L'}, make([]byte, syscall.CmsgSpace(4)), 0); err == nil {
		t.Fatal("invalid control header accepted")
	}
	if err := h.acceptListener(nil, nil, url, []byte{'L'}, syscall.UnixCredentials(&syscall.Ucred{}), 0); err == nil {
		t.Fatal("unexpected credential message treated as listener")
	}
	lc := net.ListenConfig{}
	lc.SetMultipathTCP(false)
	for _, host := range []string{"0.0.0.0:0", "127.0.0.1:0"} {
		l, err := lc.Listen(t.Context(), "tcp4", host)
		if err != nil {
			t.Fatal(err)
		}
		file, err := l.(*net.TCPListener).File()
		if err != nil {
			t.Fatal(err)
		}
		fd, err := syscall.Dup(int(file.Fd()))
		if err != nil {
			t.Fatal(err)
		}
		file.Close()
		l.Close()
		h.listener = func(*os.File) (net.Listener, error) { return nil, syscall.EMFILE }
		err = h.acceptListener(nil, nil, url, []byte{'L'}, syscall.UnixRights(fd), 0)
		if host == "0.0.0.0:0" && (err == nil || !strings.Contains(err.Error(), "loopback")) {
			t.Fatal(err)
		}
		if host == "127.0.0.1:0" && !errors.Is(err, syscall.EMFILE) {
			t.Fatal(err)
		}
		if _, err := syscall.Getsockname(fd); !errors.Is(err, syscall.EBADF) {
			t.Fatal("handed off descriptor remained open", err)
		}
	}
}
