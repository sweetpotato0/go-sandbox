package sandbox

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func startLifecycleProxy(t *testing.T, grants ...string) (*egressProxy, *url.URL) {
	t.Helper()
	p := newEgressProxy(t.Context(), grants)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.serve(l); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.close)
	u, err := url.Parse(p.URL(l.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}
	return p, u
}

func TestProxyCredentialsArePerCommand(t *testing.T) {
	var count atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { count.Add(1); w.WriteHeader(204) }))
	defer origin.Close()
	granted := origin.Listener.Addr().String()
	_, first := startLifecycleProxy(t, granted)
	_, second := startLifecycleProxy(t, granted)
	for _, pair := range []struct {
		listener, credentials *url.URL
		want                  int
	}{
		{first, first, 204}, {second, second, 204}, {first, second, 407}, {second, first, 407},
	} {
		endpoint := *pair.listener
		endpoint.User = pair.credentials.User
		client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&endpoint), DisableKeepAlives: true}, Timeout: 3 * time.Second}
		resp, err := client.Get(origin.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != pair.want {
			t.Fatalf("expected %d, got %d", pair.want, resp.StatusCode)
		}
		if pair.want == 407 && !strings.HasPrefix(resp.Header.Get("Proxy-Authenticate"), "Basic ") {
			t.Fatal("missing proxy authentication challenge")
		}
	}
	if count.Load() != 2 {
		t.Fatalf("origin got %d authenticated requests", count.Load())
	}
}

func TestProxyChecksRedirectPort(t *testing.T) {
	var denied atomic.Int32
	forbidden := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { denied.Add(1); w.WriteHeader(204) }))
	defer forbidden.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stay":
			http.Redirect(w, r, "/ok", 302)
		case "/other-port":
			http.Redirect(w, r, forbidden.URL+"/ok", 302)
		case "/ok":
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()
	_, proxyURL := startLifecycleProxy(t, origin.Listener.Addr().String())
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}, Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	for _, tc := range []struct {
		path string
		code int
	}{{"/stay", 204}, {"/other-port", 403}} {
		resp, err := client.Get(origin.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.code {
			t.Fatalf("%s: got %d, want %d", tc.path, resp.StatusCode, tc.code)
		}
	}
	if denied.Load() != 0 {
		t.Fatal("redirect reached the unlisted port")
	}
}

func TestProxyCloseStopsActiveRequests(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			entered, finished, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			hold := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(entered)
				defer close(finished)
				select {
				case <-r.Context().Done():
				case <-release:
				}
			})
			create := httptest.NewServer
			if scheme == "https" {
				create = httptest.NewTLSServer
			}
			origin := create(hold)
			defer origin.Close()
			defer close(release)
			p, endpoint := startLifecycleProxy(t, origin.Listener.Addr().String())
			tr := origin.Client().Transport.(*http.Transport).Clone()
			tr.Proxy = http.ProxyURL(endpoint)
			client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
			defer client.CloseIdleConnections()
			status := make(chan int, 1)
			go func() {
				resp, err := client.Get(origin.URL)
				if err != nil {
					status <- 0
					return
				}
				resp.Body.Close()
				status <- resp.StatusCode
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("origin did not receive request")
			}
			closed := make(chan struct{})
			go func() { p.close(); close(closed) }()
			select {
			case <-closed:
			case <-time.After(2 * time.Second):
				t.Fatal("proxy close did not return")
			}
			select {
			case <-finished:
			case <-time.After(2 * time.Second):
				t.Fatal("origin request remained open")
			}
			select {
			case code := <-status:
				if code != 0 && code < 400 {
					t.Fatalf("shutdown returned HTTP %d", code)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("client request remained open")
			}
		})
	}
}

func TestProxyConnectionLimitReleasesSlot(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer origin.Close()
	p, endpoint := startLifecycleProxy(t, origin.Listener.Addr().String())
	type connection struct {
		net.Conn
		reader *bufio.Reader
	}
	connect := func() connection {
		t.Helper()
		c, err := net.DialTimeout("tcp", endpoint.Host, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if err = c.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err = fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n", origin.URL+"/", origin.Listener.Addr(), p.auth); err != nil {
			t.Fatal(err)
		}
		return connection{c, bufio.NewReader(c)}
	}
	responds := func(c connection) {
		t.Helper()
		resp, err := http.ReadResponse(c.reader, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 204 {
			t.Fatal(resp.Status)
		}
	}
	// Each successful round trip confirms the proxy accepted that connection.
	// HTTP/1.1 keeps its slot occupied while the client remains connected.
	var held []connection
	for range 16 {
		c := connect()
		responds(c)
		held = append(held, c)
	}
	waiting := connect()
	if err := waiting.SetReadDeadline(time.Now().Add(150 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := waiting.reader.Peek(1); err == nil {
		t.Fatal("proxy admitted a seventeenth connection")
	} else {
		var timeout net.Error
		if !errors.As(err, &timeout) || !timeout.Timeout() {
			t.Fatal(err)
		}
	}
	held[0].Close()
	if err := waiting.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	responds(waiting)
}

func TestProxyRejectsMalformedAndUnavailableRequests(t *testing.T) {
	p := newEgressProxy(t.Context(), []string{"example.test:80", "127.0.0.1:12345"})
	defer p.close()
	upstreamFailure := errors.New("upstream deliberately unavailable")
	p.client.DialContext = func(context.Context, string, string) (net.Conn, error) { return nil, upstreamFailure }
	for _, tc := range []struct {
		method, target string
		want           int
	}{
		{"GET", "/relative", 400}, {"GET", "http://user@example.test/", 400}, {"GET", "https://example.test/", 400},
		{"GET", "http://unlisted.test/", 403}, {"GET", "http://example.test:81/", 403}, {"GET", "http://example.test/", 502},
		{"CONNECT", "127.0.0.1:12345", 502},
	} {
		r := httptest.NewRequest(tc.method, tc.target, nil)
		r.Header.Set("Proxy-Authorization", p.auth)
		if tc.method == "CONNECT" {
			ctx, cancel := context.WithCancel(r.Context())
			cancel()
			r = r.WithContext(ctx)
		}
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("%s %s: got %d, want %d", tc.method, tc.target, w.Code, tc.want)
		}
	}
	p.close()
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 503 {
		t.Fatal(w.Code)
	}
}

func TestProxyTruncatedResponseAbortsTransfer(t *testing.T) {
	// HTTP headers advertise more bytes than this origin sends. A clean EOF
	// would tell the caller to accept a partial document.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "32769")
		io.WriteString(w, strings.Repeat("a", 32768))
	}))
	defer origin.Close()
	_, endpoint := startLifecycleProxy(t, origin.Listener.Addr().String())
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(endpoint)}, Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	resp, err := client.Get(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	n, err := io.Copy(io.Discard, resp.Body)
	if err == nil || n >= 32769 {
		t.Fatalf("truncated response returned %d bytes with error %v", n, err)
	}
}
