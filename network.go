package sandbox

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// NetworkPolicy grants outbound traffic through an HTTP forward proxy. Each
// entry names an exact host and TCP port. An empty list keeps the command offline.
// A CONNECT tunnel carries arbitrary bytes to that destination. DNS is resolved
// by the host, including private service addresses when explicitly authorized.
type NetworkPolicy struct {
	Allow []string
}

func authority(raw string) (string, error) {
	host, port, err := net.SplitHostPort(raw)
	if err != nil {
		return "", err
	}
	num, err := strconv.Atoi(port)
	if err != nil || num <= 0 || num > 65535 || port != strconv.Itoa(num) {
		return "", errors.New("expected a decimal TCP port between 1 and 65535")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() != "" {
			return "", errors.New("scoped IP addresses are unsupported")
		}
		return net.JoinHostPort(addr.String(), port), nil
	}
	name := strings.TrimSuffix(host, ".")
	if len(name) > 253 || strings.Contains(raw, "[") {
		return "", errors.New("invalid DNS name")
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", errors.New("invalid DNS label")
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return "", errors.New("invalid DNS label")
			}
		}
	}
	// A trailing dot instructs the resolver to skip DNS search suffixes.
	return net.JoinHostPort(strings.ToLower(host), port), nil
}

type egressProxy struct {
	ctx             context.Context
	cancel          context.CancelFunc
	token           string
	auth            string
	allowed         map[string]bool
	client          *http.Transport
	server          *http.Server
	mu              sync.Mutex
	started, closed bool
	active          sync.WaitGroup
}

func newEgressProxy(parent context.Context, grants []string) *egressProxy {
	ctx, cancel := context.WithCancel(parent)
	token := rand.Text()
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte("sandbox:"+token))
	p := &egressProxy{
		ctx: ctx, cancel: cancel,
		token: token, auth: auth,
		allowed: make(map[string]bool, len(grants)),
	}
	for _, name := range grants {
		p.allowed[name] = true
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	p.client = &http.Transport{
		DialContext:            dialer.DialContext,
		DisableCompression:     true,
		MaxIdleConns:           4,
		IdleConnTimeout:        15 * time.Second,
		ResponseHeaderTimeout:  30 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
	}
	p.server = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       15 * time.Second,
		MaxHeaderBytes:    32 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	return p
}

func (p *egressProxy) URL(addr string) string {
	return (&url.URL{Scheme: "http", Host: addr, User: url.UserPassword("sandbox", p.token)}).String()
}

// serve takes ownership of l, including on failure. Each task supplies its
// platform-specific listener; on Linux the FD belongs to the private netns.
func (p *egressProxy) serve(l net.Listener) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.ctx.Err() != nil {
		l.Close()
		return net.ErrClosed
	}
	if p.started {
		l.Close()
		return errors.New("proxy listener already started")
	}
	p.started = true
	bounded := &proxyListener{Listener: l, ctx: p.ctx, slots: make(chan struct{}, 16)}
	p.active.Go(func() { _ = p.server.Serve(bounded) })
	return nil
}

func (p *egressProxy) close() {
	p.mu.Lock()
	p.closed = true
	p.cancel()
	p.mu.Unlock()
	_ = p.server.Close()
	p.active.Wait()
	p.client.CloseIdleConnections()
}

type proxyListener struct {
	net.Listener
	ctx   context.Context
	slots chan struct{}
}

func (l *proxyListener) Accept() (net.Conn, error) {
	select {
	case l.slots <- struct{}{}:
	case <-l.ctx.Done():
		return nil, net.ErrClosed
	}
	conn, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &countedConn{Conn: conn, release: sync.OnceFunc(func() { <-l.slots })}, nil
}

type countedConn struct {
	net.Conn
	release func()
}

func (c *countedConn) Close() error {
	err := c.Conn.Close()
	c.release()
	return err
}

func (p *egressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		http.Error(w, "proxy closed", 503)
		return
	}
	p.active.Add(1)
	p.mu.Unlock()
	defer p.active.Done()

	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Proxy-Authorization")), []byte(p.auth)) != 1 {
		w.Header().Set("Proxy-Authenticate", `Basic realm="sandbox"`)
		http.Error(w, "proxy credentials required", http.StatusProxyAuthRequired)
		return
	}
	var raw string
	switch {
	case r.Method == http.MethodConnect:
		raw = r.Host
	case r.URL.Scheme == "http" && r.URL.Host != "" && r.URL.User == nil:
		if r.URL.Port() == "" {
			raw = net.JoinHostPort(r.URL.Hostname(), "80")
		} else {
			raw = r.URL.Host
		}
	default:
		http.Error(w, "expected an HTTP proxy request or CONNECT", http.StatusBadRequest)
		return
	}
	target, err := authority(raw)
	if err != nil || !p.allowed[target] {
		http.Error(w, "destination denied by sandbox profile", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodConnect {
		p.tunnel(w, r, target)
		return
	}

	// The transport dials the approved authority. The origin sees the original
	// Host, including its spelling and omission of the default port.
	forward := httputil.ReverseProxy{
		Transport: p.client,
		Rewrite: func(req *httputil.ProxyRequest) {
			req.Out.URL.Host = target
			req.Out.Host = req.In.URL.Host
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
		},
	}
	forward.ServeHTTP(w, r)
}

func (p *egressProxy) tunnel(w http.ResponseWriter, r *http.Request, target string) {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	up, err := dialer.DialContext(r.Context(), "tcp", target)
	if err != nil {
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	defer up.Close()
	down, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer down.Close()
	stop := context.AfterFunc(p.ctx, func() { down.Close(); up.Close() })
	defer stop()
	if _, err = fmt.Fprint(rw, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if err = rw.Flush(); err != nil {
		return
	}
	sent := make(chan struct{})
	go func() {
		_, _ = io.Copy(up, rw.Reader)
		if tcp, ok := up.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		close(sent)
	}()
	_, _ = io.Copy(down, up)
	_ = down.Close()
	_ = up.Close()
	<-sent
}
