// Package netlaunch implements nsjail's private per-task listener handoff.
package netlaunch

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ControlFD is the only additional FD that nsjail passes to the launcher.
const ControlFD = 5

// Launch runs inside the new network namespace. The host receives a listener,
// never a socket connected to any host network or service.
func Launch(argv []string) error {
	return launch(ControlFD, argv, syscall.Getpeername, loopbackListener, syscall.Exec)
}

func loopbackListener() (*os.File, string, error) {
	// SO_PROTOCOL must be IPPROTO_TCP for the receiver. Force ordinary TCP even
	// on Go versions and hosts that default to multipath TCP.
	var cfg net.ListenConfig
	cfg.SetMultipathTCP(false)
	return openListener(cfg.Listen, "127.0.0.1:0")
}

func openListener(listen func(context.Context, string, string) (net.Listener, error), address string) (*os.File, string, error) {
	listener, err := listen(context.Background(), "tcp4", address)
	if err != nil {
		return nil, "", err
	}
	defer listener.Close()
	tcp := listener.(*net.TCPListener)
	f, err := tcp.File()
	return f, tcp.Addr().String(), err
}

func launch(control int, argv []string, peerName func(int) (syscall.Sockaddr, error), listen func() (*os.File, string, error), execute func(string, []string, []string) error) (err error) {
	kind, err := syscall.GetsockoptInt(control, syscall.SOL_SOCKET, syscall.SO_TYPE)
	if err != nil || kind != syscall.SOCK_SEQPACKET {
		return errors.New("missing launcher control socket")
	}
	if peer, err := peerName(control); err != nil {
		return err
	} else if _, ok := peer.(*syscall.SockaddrUnix); !ok {
		return errors.New("invalid launcher control socket")
	}
	syscall.CloseOnExec(control)
	defer func() {
		if err != nil {
			_ = syscall.Sendmsg(control, []byte{'E'}, nil, nil, syscall.MSG_NOSIGNAL)
		}
	}()
	if len(argv) == 0 || !filepath.IsAbs(argv[0]) {
		return errors.New("the configured program must be an absolute path")
	}
	file, address, err := listen()
	if err != nil {
		return err
	}
	defer file.Close()
	if err := syscall.Sendmsg(control, []byte{'L'}, syscall.UnixRights(int(file.Fd())), nil, syscall.MSG_NOSIGNAL); err != nil {
		return fmt.Errorf("send jailed listener: %w", err)
	}
	var packet [4096]byte
	n, _, flags, _, err := syscall.Recvmsg(control, packet[:], nil, 0)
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
	return execute(argv[0], argv, proxyEnvironment(os.Environ(), proxy))
}

func proxyEnvironment(base []string, proxy string) []string {
	env := make([]string, 0, len(base)+6)
	for _, item := range base {
		name, _, _ := strings.Cut(item, "=")
		switch name {
		case "http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "no_proxy", "NO_PROXY":
		default:
			env = append(env, item)
		}
	}
	for _, key := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY"} {
		env = append(env, key+"="+proxy)
	}
	return append(env, "no_proxy=", "NO_PROXY=")
}
