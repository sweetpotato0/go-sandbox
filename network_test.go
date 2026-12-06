package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestNetworkPolicyIsExactAndCopied(t *testing.T) {
	for _, bad := range []string{"*", "*.example.com:443", "127.0.0.1", "https://example.com:443", "user@example.com:443", "example.com:0", "[::1%en0]:443", "-foo:80", "example.com:http", "0x7f.0.0.1:00080", "a/b:80", "[invalid]:80"} {
		cfg := testConfig()
		cfg.Profiles["task"] = Profile{Program: "/bin/echo", Network: NetworkPolicy{Allow: []string{bad}}}
		if _, err := newRunner(cfg, nil); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	names := []string{"ExAmPle.CoM:443", "[::1]:1234"}
	cfg := testConfig()
	cfg.Profiles["task"] = Profile{Program: "/bin/echo", Network: NetworkPolicy{Allow: names}}
	r := testRunner(t, cfg, func(ctx context.Context, job invocation, _, _ io.Writer) (int, error) {
		if job.Proxy == nil || !job.Proxy.allowed["example.com:443"] || !job.Proxy.allowed["[::1]:1234"] || job.Proxy.allowed["other:443"] {
			t.Fatal("inaccurate grant")
		}
		return 0, nil
	})
	names[0] = "other:443"
	if _, err := r.Run(t.Context(), Request{Profile: "task", Workspace: t.TempDir()}, Streams{}); err != nil {
		t.Fatal(err)
	}
}

func TestProxyForwardsOnlyAuthorizedRequests(t *testing.T) {
	calls := 0
	allowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("X-Private") != "" {
			t.Error("forwarded proxy headers")
		}
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(201)
		_, _ = w.Write(body)
	}))
	defer allowed.Close()
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("reached unlisted port") }))
	defer blocked.Close()
	p := newEgressProxy(t.Context(), []string{strings.TrimPrefix(allowed.URL, "http://")})
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err = p.serve(listener); err != nil {
		t.Fatal(err)
	}
	defer p.close()
	u, err := url.Parse(p.URL(listener.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u)}}
	defer client.CloseIdleConnections()
	req, _ := http.NewRequest("POST", allowed.URL+"/data", strings.NewReader("sent"))
	req.Header.Set("Connection", "X-Private")
	req.Header.Set("X-Private", "omit")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || string(data) != "sent" || res.StatusCode != 201 {
		t.Fatal(res.Status, string(data), err)
	}
	res, err = client.Get(blocked.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatal(res.Status)
	}
	req, _ = http.NewRequest("GET", "http://"+listener.Addr().String(), nil)
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 407 {
		t.Fatal(res.Status)
	}
	if calls != 1 {
		t.Fatal(calls)
	}
	p.close()
	if _, err := net.Dial("tcp", listener.Addr().String()); err == nil {
		t.Fatal("listener remained open")
	}
}

func TestProxyConnectTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "verified TLS") }))
	defer server.Close()
	p := newEgressProxy(t.Context(), []string{strings.TrimPrefix(server.URL, "https://")})
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err = p.serve(l); err != nil {
		t.Fatal(err)
	}
	defer p.close()
	u, _ := url.Parse(p.URL(l.Addr().String()))
	client := server.Client()
	transport := client.Transport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(u)
	client = &http.Client{Transport: transport}
	defer client.CloseIdleConnections()
	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || string(body) != "verified TLS" {
		t.Fatal(string(body), err)
	}
	resp, err = client.Get("https://example.invalid/")
	if err == nil {
		resp.Body.Close()
		t.Fatal("unlisted CONNECT succeeded")
	}
	p.close()
	another, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err = p.serve(another); !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}
}

type observedListener struct {
	net.Listener
	closed chan struct{}
}

func (l *observedListener) Close() error {
	err := l.Listener.Close()
	if err == nil {
		close(l.closed)
	}
	return err
}

func TestProxyCloseReleasesListenerBeforeReturning(t *testing.T) {
	for range 12 {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listener := &observedListener{Listener: l, closed: make(chan struct{})}
		p := newEgressProxy(t.Context(), nil)
		if err := p.serve(listener); err != nil {
			t.Fatal(err)
		}
		p.close()
		select {
		case <-listener.closed:
		default:
			t.Fatal("proxy returned before releasing its listener")
		}
	}
}

func TestProxyStreamsEventsAndPreservesRequestedHost(t *testing.T) {
	finish := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "API.example.test" {
			t.Errorf("origin received Host %q", r.Host)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-finish:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(finish)
	p := newEgressProxy(t.Context(), []string{"api.example.test:80"})
	// The fixture stands in for DNS so the test can exercise implicit port 80.
	p.client.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "api.example.test:80" {
			t.Errorf("dialed %q", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err = p.serve(l); err != nil {
		t.Fatal(err)
	}
	defer p.close()
	u, _ := url.Parse(p.URL(l.Addr().String()))
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u)}, Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	resp, err := client.Get("http://API.example.test/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data := make([]byte, len("data: first\n\n"))
	if _, err := io.ReadFull(resp.Body, data); err != nil || string(data) != "data: first\n\n" {
		t.Fatalf("first event %q: %v", data, err)
	}
}

func TestPolicyPreservesAbsoluteDNSGrants(t *testing.T) {
	rooted, err := authority("API.Example.:443")
	if err != nil || rooted != "api.example.:443" {
		t.Fatalf("absolute DNS grant became %q: %v", rooted, err)
	}
	unrooted, err := authority("api.example:443")
	if err != nil || unrooted == rooted {
		t.Fatal("absolute and search-relative DNS names must remain distinct")
	}
	if _, err := authority("K.example:443"); err == nil {
		t.Fatal("accepted non-ASCII configuration as an ASCII grant")
	}
}

func TestAllowAllPolicy(t *testing.T) {
	for _, row := range []struct {
		p             NetworkPolicy
		target        string
		want, invalid bool
	}{
		{NetworkPolicy{AllowAll: true}, "127.0.0.1:8443", true, false},
		{NetworkPolicy{}, "localhost:8000", false, false},
		{NetworkPolicy{Allow: []string{"EXAMPLE.com:443"}}, "example.com:443", true, false},
		{NetworkPolicy{Allow: []string{"example.com:443"}}, "example.com:80", false, false},
		{NetworkPolicy{AllowAll: true}, "no-port", false, true},
		{NetworkPolicy{AllowAll: true, Allow: []string{"example.com:443"}}, "example.com:443", false, true},
		{NetworkPolicy{Allow: []string{"bad"}}, "example.com:443", false, true},
	} {
		allowed, err := row.p.Permits(row.target)
		if allowed != row.want || (err != nil) != row.invalid {
			t.Errorf("%+v %q: %v %v", row.p, row.target, allowed, err)
		}
	}
	cfg := testConfig()
	cfg.Profiles["task"] = Profile{Program: "/bin/sh", Network: NetworkPolicy{AllowAll: true, Allow: []string{"example.com:443"}}}
	if _, err := newRunner(cfg, nil); err == nil {
		t.Fatal("接受了互相冲突的网络策略")
	}
}

func TestAllowAllReachesUnlistedHTTPOrigin(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "hello") }))
	defer origin.Close()
	r, err := New(Config{Profiles: map[string]Profile{"fetch": {Program: "/usr/bin/curl", Args: []string{"-q", "-fsS", "--noproxy", "", origin.URL}, Network: NetworkPolicy{AllowAll: true}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var out strings.Builder
	result, err := r.Run(t.Context(), Request{Profile: "fetch", Workspace: t.TempDir()}, Streams{Stdout: &out})
	if err != nil || result.ExitCode != 0 || out.String() != "hello" {
		t.Fatal(result, err, out.String())
	}
}
