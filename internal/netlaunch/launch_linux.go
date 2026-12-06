// Package netlaunch implements nsjail's private per-task listener handoff.
package netlaunch

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
)

// ControlFD is the only additional FD that nsjail passes to the launcher.
const ControlFD = 5

// Launch runs inside the new network namespace. The host receives a listener,
// never a socket connected to any host network or service.
func Launch(argv []string) (err error) {
	kind, err := syscall.GetsockoptInt(ControlFD, syscall.SOL_SOCKET, syscall.SO_TYPE)
	if err != nil || kind != syscall.SOCK_SEQPACKET {
		return errors.New("missing launcher control socket")
	}
	if peer, err := syscall.Getpeername(ControlFD); err != nil {
		return err
	} else if _, ok := peer.(*syscall.SockaddrUnix); !ok {
		return errors.New("invalid launcher control socket")
	}
	syscall.CloseOnExec(ControlFD)
	defer func() {
		if err != nil {
			// This signal is private to the host and distinguishes setup
			// errors from a workload that legitimately exits with status 125.
			_ = syscall.Sendmsg(ControlFD, []byte{'E'}, nil, nil, syscall.MSG_NOSIGNAL)
		}
	}()
	if len(argv) == 0 || !filepath.IsAbs(argv[0]) {
		return errors.New("the configured program must be an absolute path")
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, syscall.IPPROTO_TCP)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		return err
	}
	if err := syscall.Listen(fd, 128); err != nil {
		return err
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		return err
	}
	address := fmt.Sprintf("127.0.0.1:%d", sa.(*syscall.SockaddrInet4).Port)
	err = syscall.Sendmsg(ControlFD, []byte{'L'}, syscall.UnixRights(fd), nil, syscall.MSG_NOSIGNAL)
	if err != nil {
		return fmt.Errorf("send jailed listener: %w", err)
	}
	var packet [4096]byte
	n, _, flags, _, err := syscall.Recvmsg(ControlFD, packet[:], nil, 0)
	if err != nil || n == 0 || flags&(syscall.MSG_TRUNC|syscall.MSG_CTRUNC) != 0 {
		return errors.New("host proxy did not acknowledge the jailed listener")
	}
	proxy := string(packet[:n])
	u, err := url.Parse(proxy)
	if err != nil || u.Scheme != "http" || u.Host != address || u.User == nil || u.User.Username() == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("host proxy supplied an invalid address")
	}
	if password, ok := u.User.Password(); !ok || password == "" {
		return errors.New("host proxy did not provide a credential")
	}
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if err := os.Setenv(name, proxy); err != nil {
			return err
		}
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		if err := os.Setenv(name, ""); err != nil {
			return err
		}
	}
	return syscall.Exec(argv[0], argv, os.Environ())
}
