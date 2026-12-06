//go:build linux

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"syscall"
)

// newProxyLink creates a private, message-oriented channel for one launch.
func newProxyLink() (*net.UnixConn, *os.File, error) {
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_SEQPACKET|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	local := os.NewFile(uintptr(pair[0]), "host-control")
	child := os.NewFile(uintptr(pair[1]), "jail-control")
	defer local.Close()
	conn, err := net.FileConn(local)
	if err != nil {
		child.Close()
		return nil, nil, err
	}
	return conn.(*net.UnixConn), child, nil
}

// serveJailedProxy receives one IPv4 loopback TCP listener, starts the proxy, then sends
// its credential-bearing URL over the private channel. It returns at task exit
// or on setup failure. An exec error is reported privately by the launcher.
func serveJailedProxy(control *net.UnixConn, serve func(net.Listener) error, proxyURL func(string) string) error {
	var msg [2]byte
	// Linux limits a SCM_RIGHTS message to 253 descriptors. Always collect
	// and close the descriptors installed by the kernel on a malformed packet.
	rights := make([]byte, syscall.CmsgSpace(253*4))
	n, oob, flags, _, err := control.ReadMsgUnix(msg[:], rights)
	if err != nil {
		return fmt.Errorf("receive jailed listener: %w", err)
	}
	messages, err := syscall.ParseSocketControlMessage(rights[:oob])
	if err != nil {
		return err
	}
	var files []*os.File
	for _, m := range messages {
		fds, err := syscall.ParseUnixRights(&m)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			f := os.NewFile(uintptr(fd), "jailed-listener")
			defer f.Close()
			files = append(files, f)
		}
	}
	if flags&(syscall.MSG_TRUNC|syscall.MSG_CTRUNC) != 0 || n != 1 || msg[0] != 'L' || len(messages) != 1 || len(files) != 1 {
		return errors.New("invalid jailed listener handoff")
	}
	fd := int(files[0].Fd())
	for opt, want := range map[int]int{syscall.SO_TYPE: syscall.SOCK_STREAM, syscall.SO_PROTOCOL: syscall.IPPROTO_TCP, syscall.SO_ACCEPTCONN: 1} {
		got, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, opt)
		if err != nil || got != want {
			return errors.New("jailed proxy requires a listening TCP socket")
		}
	}
	addr, err := syscall.Getsockname(fd)
	loop, ok := addr.(*syscall.SockaddrInet4)
	if err != nil || !ok || loop.Port == 0 || loop.Addr != [4]byte{127, 0, 0, 1} {
		return errors.New("jailed proxy must listen on IPv4 loopback")
	}
	listener, err := net.FileListener(files[0])
	if err != nil {
		return err
	}
	address := listener.Addr().String()
	if err := serve(listener); err != nil {
		listener.Close()
		return err
	}
	if _, err := control.Write([]byte(proxyURL(address))); err != nil {
		return err
	}
	// nsjail holds a second copy of the child endpoint until task exit.
	// A successful exec closes the launcher's descriptor atomically.
	// The workload therefore cannot impersonate a launcher failure.
	n, err = control.Read(msg[:])
	if err == nil || n != 0 {
		return errors.New("jailed launcher could not execute the configured program")
	}
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// runWithProxy keeps the host side and its capability out of the command's
// descriptor table. Close the supervisor's child endpoint after Start, so a
// rejected launch also ends the exchange.
func runWithProxy(ctx context.Context, cmd *exec.Cmd, proxy *egressProxy) (error, error) {
	host, child, err := newProxyLink()
	if err != nil {
		return nil, err
	}
	defer host.Close()
	cmd.ExtraFiles = append(cmd.ExtraFiles, child)
	err = cmd.Start()
	child.Close()
	if err != nil {
		return err, nil
	}
	// A stalled handshake is bounded by the task context, even while the
	// supervisor is still starting. Closing host wakes ReadMsgUnix.
	stop := context.AfterFunc(ctx, func() { host.Close() })
	defer stop()
	done := make(chan error, 1)
	go func() {
		err := serveJailedProxy(host, proxy.serve, proxy.URL)
		if err != nil {
			host.Close() // wake a launcher waiting for the acknowledgement
		}
		done <- err
	}()
	err = cmd.Wait()
	return err, <-done
}
