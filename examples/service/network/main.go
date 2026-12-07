// Run a fixed curl profile inside a private session. The three local examples
// use a real HTTP origin that is reachable without an internet connection.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sweetpotato0/go-sandbox"
)

const outputLimit = 64 << 10

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: go run ./network local-get|local-post|denied|https-get|https-download")
		os.Exit(2)
	}
	if err := run(context.Background(), os.Args[1], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, mode string, dst io.Writer) (err error) {
	return runExample(ctx, mode, dst, "https://example.com/", []string{"/etc/ssl/cert.pem", "/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt"})
}

func runExample(ctx context.Context, mode string, dst io.Writer, httpsURL string, certPaths []string) error {
	// -q skips user curl configuration. The empty --noproxy value also sends
	// loopback requests through the sandbox's operator-controlled proxy.
	profile := sandbox.Profile{Program: "/usr/bin/curl", Args: []string{"-q", "--silent", "--show-error", "--noproxy", "", "--connect-timeout", "5", "--max-time", "12", "--fail"}}
	var calls atomic.Int32
	var expected string
	switch mode {
	case "local-get", "local-post", "denied":
		origin := httptest.NewServer(sampleOrigin(&calls))
		defer origin.Close()
		allowed := origin.URL
		if mode == "denied" {
			// The profile grants a different live origin. The target must see
			// zero requests even though the host itself can reach it.
			granted := httptest.NewServer(http.NotFoundHandler())
			defer granted.Close()
			allowed = granted.URL
			profile.Args = append(profile.Args, "--output", "/dev/null", "--write-out", "%{http_code}")
			expected = "403"
		} else if mode == "local-post" {
			profile.Args = append(profile.Args, "--data", "hello")
			expected = "fixture received hello\n"
		} else {
			expected = "fixture replied to GET\n"
		}
		endpoint, _ := url.Parse(allowed)
		profile.Network = sandbox.NetworkPolicy{Allow: []string{endpoint.Host}}
		profile.Args = append(profile.Args, origin.URL+"/sample")
	case "https-get", "https-download":
		endpoint, err := url.Parse(httpsURL)
		if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" {
			return errors.New("an absolute HTTPS origin is required")
		}
		port := endpoint.Port()
		if port == "" {
			port = "443"
		}
		profile.Network = sandbox.NetworkPolicy{Allow: []string{net.JoinHostPort(endpoint.Hostname(), port)}}
		ca, err := systemCA(certPaths)
		if err != nil {
			return err
		}
		profile.ReadOnly = []string{ca}
		profile.Args = append(profile.Args, "--cacert", ca, "--max-filesize", "65536")
		if mode == "https-download" {
			profile.Args = append(profile.Args, "--output", "download.html")
		}
		profile.Args = append(profile.Args, httpsURL)
	default:
		return fmt.Errorf("unknown example %q", mode)
	}

	return executeRequest(ctx, mode, profile, expected, &calls, dst)
}

func executeRequest(ctx context.Context, mode string, profile sandbox.Profile, expected string, calls *atomic.Int32, dst io.Writer) (err error) {
	runner, err := sandbox.New(sandbox.Config{Profiles: map[string]sandbox.Profile{"request": profile}, MaxDuration: 15 * time.Second, MaxOutputBytes: outputLimit})
	if err != nil {
		return err
	}
	defer runner.Close()
	manager, err := sandbox.NewManager(runner, sandbox.ManagerOptions{MaxSessions: 1, MaxFileBytes: outputLimit})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, manager.Close()) }()
	session, err := manager.Create(ctx)
	if err != nil {
		return err
	}
	var out, diag bytes.Buffer
	result, err := session.Run(ctx, "request", nil, sandbox.Streams{Stdout: &out, Stderr: &diag})
	if err != nil {
		return err
	}
	if result.Truncated {
		return errors.New("curl output exceeded the example's byte limit")
	}
	if mode == "denied" {
		if result.ExitCode != 22 || out.String() != expected || calls.Load() != 0 {
			return fmt.Errorf("expected proxy denial: exit=%d status=%q target requests=%d stderr=%s", result.ExitCode, out.String(), calls.Load(), diag.String())
		}
		_, err = fmt.Fprintln(dst, "proxy returned 403; target received zero requests")
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("curl exited with %d: %s", result.ExitCode, strings.TrimSpace(diag.String()))
	}
	if expected != "" && (out.String() != expected || calls.Load() != 1) {
		return fmt.Errorf("unexpected origin reply %q (%d requests)", out.String(), calls.Load())
	}
	if mode == "https-download" {
		_, err = session.ReadFile(ctx, "download.html", dst)
		return err
	}
	_, err = out.WriteTo(dst)
	return err
}

// Grant the certificate bundle as one read-only file. A canonical path works
// with the read-only mount on Linux and the Seatbelt file grant on macOS.
func systemCA(paths []string) (string, error) {
	for _, name := range paths {
		path, err := filepath.EvalSymlinks(name)
		if err == nil {
			return path, nil
		}
	}
	return "", errors.New("install a system PEM certificate bundle")
}

func sampleOrigin(calls *atomic.Int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.Method {
		case "GET":
			io.WriteString(w, "fixture replied to GET\n")
		case "POST":
			data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256))
			if err != nil {
				http.Error(w, "request too large", 413)
				return
			}
			fmt.Fprintf(w, "fixture received %s\n", data)
		default:
			w.WriteHeader(405)
		}
	})
}
