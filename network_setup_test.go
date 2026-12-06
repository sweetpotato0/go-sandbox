package sandbox

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"testing"
	"time"
)

func TestProxyRejectsDuplicateListener(t *testing.T) {
	p := newEgressProxy(t.Context(), nil)
	defer p.close()
	for i := range 2 {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		err = p.serve(listener)
		if (i == 0) != (err == nil) {
			t.Fatal(i, err)
		}
		if i == 1 {
			if _, err := listener.Accept(); !errors.Is(err, net.ErrClosed) {
				t.Fatal(err)
			}
		}
	}
}

type brokenTunnel struct {
	*httptest.ResponseRecorder
	conn net.Conn
	size int
}

func (w brokenTunnel) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriterSize(w.conn, w.size)), nil
}

func TestTunnelClosesUpstreamOnHandshakeFailure(t *testing.T) {
	for _, size := range []int{0, 1, 4096} { // 不能接管连接、下游写失败、缓冲区刷新失败。
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p := newEgressProxy(t.Context(), nil)
		r := httptest.NewRequest("CONNECT", ln.Addr().String(), nil)
		if size == 0 {
			p.tunnel(httptest.NewRecorder(), r, ln.Addr().String())
		} else {
			down, peer := net.Pipe()
			peer.Close()
			p.tunnel(brokenTunnel{httptest.NewRecorder(), down, size}, r, ln.Addr().String())
		}
		upstream, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		upstream.SetReadDeadline(time.Now().Add(time.Second))
		_, err = io.ReadAll(upstream)
		upstream.Close()
		ln.Close()
		p.close()
		if err != nil {
			t.Fatalf("size=%d upstream remained open: %v", size, err)
		}
	}
}
