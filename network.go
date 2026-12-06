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
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// NetworkPolicy 控制命令可通过 HTTP 正向代理访问的目标。每条授权指定确切的主机和 TCP 端口。
// 零值策略离线运行。AllowAll 允许任意合法主机和 TCP 端口。CONNECT 隧道可向获准的目标传输任意字节。
// 宿主机负责 DNS 解析，因此显式授权的主机名也可以解析到内网服务地址。
type NetworkPolicy struct {
	Allow    []string
	AllowAll bool
}

// normalized 在服务启动时校验配置，将 DNS 名和端口按代理的同一规则规范化。
func (p NetworkPolicy) normalized() (NetworkPolicy, error) {
	if p.AllowAll && len(p.Allow) != 0 {
		return NetworkPolicy{}, errors.New("allow-all and an allowlist are mutually exclusive")
	}
	p.Allow = slices.Clone(p.Allow)
	for i, entry := range p.Allow {
		target, err := authority(entry)
		if err != nil {
			return NetworkPolicy{}, fmt.Errorf("invalid network grant %q: %w", entry, err)
		}
		p.Allow[i] = target
	}
	return p, nil
}

// Permits 判断策略是否允许目标。target 使用 host:port，IPv6 地址带方括号。
func (p NetworkPolicy) Permits(target string) (bool, error) {
	p, err := p.normalized()
	if err != nil {
		return false, err
	}
	canonical, err := authority(target)
	if err != nil {
		return false, err
	}
	return p.AllowAll || slices.Contains(p.Allow, canonical), nil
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
	allowAll        bool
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
	if err != nil || (!p.allowAll && !p.allowed[target]) {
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
