package netlaunch

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestLauncherControlAndLocalFailures(t *testing.T) {
	if err := Launch(nil); err == nil {
		t.Fatal("missing program/control accepted")
	}
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_SEQPACKET, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	argv := []string{"/bin/true"}
	if err := launch(fd, argv, syscall.Getpeername, nil, nil); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatal(err)
	}
	if err := launch(fd, argv, func(int) (syscall.Sockaddr, error) { return &syscall.SockaddrInet4{}, nil }, nil, nil); err == nil {
		t.Fatal("non-unix peer accepted")
	}
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_SEQPACKET, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(pair[0])
	syscall.Close(pair[1])
	if err := launch(pair[0], nil, syscall.Getpeername, nil, nil); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatal(err)
	}
	if err := launch(pair[0], argv, syscall.Getpeername, func() (*os.File, string, error) { return nil, "", syscall.EMFILE }, nil); !errors.Is(err, syscall.EMFILE) {
		t.Fatal(err)
	}
	if err := launch(pair[0], argv, syscall.Getpeername, loopbackListener, nil); !errors.Is(err, syscall.EPIPE) {
		t.Fatal(err)
	}
	if _, _, err := openListener(func(context.Context, string, string) (net.Listener, error) { return nil, syscall.EADDRNOTAVAIL }, "127.0.0.1:0"); !errors.Is(err, syscall.EADDRNOTAVAIL) {
		t.Fatal(err)
	}
}

func TestAcknowledgedProxyEnvironment(t *testing.T) {
	for _, mode := range []string{"close", "address", "password", "ok"} {
		t.Run(mode, func(t *testing.T) {
			pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_SEQPACKET, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(pair[0])
			defer syscall.Close(pair[1])
			var addr string
			listen := func() (*os.File, string, error) {
				f, address, err := loopbackListener()
				addr = address
				return f, address, err
			}
			done := make(chan error, 1)
			go func() {
				var tag [4]byte
				rights := make([]byte, syscall.CmsgSpace(4))
				n, count, _, _, err := syscall.Recvmsg(pair[1], tag[:], rights, 0)
				if err != nil || n != 1 || tag[0] != 'L' {
					done <- fmt.Errorf("listener packet: %v", err)
					return
				}
				msgs, err := syscall.ParseSocketControlMessage(rights[:count])
				if err != nil {
					done <- err
					return
				}
				fds, err := syscall.ParseUnixRights(&msgs[0])
				if err != nil {
					done <- err
					return
				}
				defer syscall.Close(fds[0])
				sa, err := syscall.Getsockname(fds[0])
				if err != nil {
					done <- err
					return
				}
				port := sa.(*syscall.SockaddrInet4).Port
				var ack string
				switch mode {
				case "close":
					done <- syscall.Shutdown(pair[1], syscall.SHUT_WR)
					return
				case "address":
					ack = "invalid"
				case "password":
					ack = fmt.Sprintf("http://sandbox@127.0.0.1:%d", port)
				case "ok":
					ack = fmt.Sprintf("http://sandbox:key@127.0.0.1:%d", port)
				}
				done <- syscall.Sendmsg(pair[1], []byte(ack), nil, nil, 0)
			}()
			t.Setenv("HTTP_PROXY", "old")
			t.Setenv("NO_PROXY", "old")
			args := []string{"/bin/true", "a b"}
			ran := false
			execute := func(exe string, argv, env []string) error {
				ran = true
				if exe != args[0] || !slices.Equal(argv, args) {
					return errors.New("argv changed")
				}
				if !slices.Contains(env, "HTTP_PROXY=http://sandbox:key@"+addr) || slices.Contains(env, "HTTP_PROXY=old") || !slices.Contains(env, "NO_PROXY=") {
					return errors.New("incorrect proxy environment")
				}
				return nil
			}
			err = launch(pair[0], args, syscall.Getpeername, listen, execute)
			if serverErr := <-done; serverErr != nil {
				t.Fatal(serverErr)
			}
			if ran != (mode == "ok") || (err == nil) != ran {
				t.Fatal(ran, err)
			}
		})
	}
}
