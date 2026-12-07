package main

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"github.com/sweetpotato0/go-sandbox"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestTLSExamplesUseOperatorCA(t *testing.T) {
	requireNetworkBackend(t)
	const body = "TLS fixture verified\n"
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) }))
	defer origin.Close()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw})
	ca := filepath.Join(t.TempDir(), "origin.pem")
	if err := os.WriteFile(ca, cert, 0644); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"https-get", "https-download"} {
		var out bytes.Buffer
		if err := runExample(t.Context(), mode, &out, origin.URL, []string{ca}); err != nil || out.String() != body {
			t.Fatalf("%s: %q %v", mode, &out, err)
		}
	}
	if err := runExample(t.Context(), "https-get", io.Discard, "https://example.test/", []string{filepath.Join(t.TempDir(), "absent")}); err == nil || !strings.Contains(err.Error(), "certificate bundle") {
		t.Fatal(err)
	}
}

func TestFixtureRequestValidation(t *testing.T) {
	var calls atomic.Int32
	h := sampleOrigin(&calls)
	for _, tc := range []struct {
		method string
		status int
	}{{"POST", 413}, {"PATCH", 405}} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(tc.method, "/", strings.NewReader(strings.Repeat("x", 257))))
		if w.Code != tc.status {
			t.Fatal(tc, w.Code)
		}
	}
	if calls.Load() != 2 {
		t.Fatal(calls.Load())
	}
}

func TestRequestConfigurationErrors(t *testing.T) {
	for _, tc := range []struct{ mode, url string }{{"bad", ""}, {"https-get", "://missing-host"}, {"https-get", "http://example.test/"}} {
		if err := runExample(t.Context(), tc.mode, io.Discard, tc.url, nil); err == nil {
			t.Fatal(tc)
		}
	}
}

func TestSandboxExecutionAndResponseErrors(t *testing.T) {
	requireNetworkBackend(t)
	run := func(ctx context.Context, mode string, profile sandbox.Profile, expected string) error {
		return executeRequest(ctx, mode, profile, expected, new(atomic.Int32), io.Discard)
	}
	for _, tc := range []struct {
		mode           string
		profile        sandbox.Profile
		expected, want string
	}{
		{"local-get", sandbox.Profile{Program: "relative"}, "", "profile"},
		{"local-get", sandbox.Profile{Program: "/no/such/program"}, "", ""},
		{"local-get", sandbox.Profile{Program: "/bin/sh", Args: []string{"-c", "printf '%070000d' 1"}}, "", "exceeded"},
		{"denied", sandbox.Profile{Program: "/bin/echo"}, "403", "expected proxy denial"},
		{"https-get", sandbox.Profile{Program: "/bin/sh", Args: []string{"-c", "exit 7"}}, "", "exited with 7"},
		{"local-get", sandbox.Profile{Program: "/bin/echo"}, "different", "unexpected origin reply"},
	} {
		if err := run(t.Context(), tc.mode, tc.profile, tc.expected); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatal(tc, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p := sandbox.Profile{Program: "/bin/echo"}
	if err := run(ctx, "local-get", p, ""); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "absent"))
	if err := run(t.Context(), "local-get", p, ""); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}
