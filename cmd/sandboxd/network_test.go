package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sandbox "github.com/sweetpotato0/go-sandbox"
)

// Exercise the real HTTP API, native sandboxed process, proxy and HTTP origins.
// Both origins are live. Observing the denied origin catches a client that
// accidentally accessed it even if its final exit status looks like a denial.
func TestSessionHTTPNetwork(t *testing.T) {
	requireNative(t)
	var allowed, blocked atomic.Int32
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowed.Add(1)
		data, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "POST" || string(data) != "from sandbox" {
			w.WriteHeader(400)
			return
		}
		io.WriteString(w, "delivered")
	}))
	defer good.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		blocked.Add(1)
		io.WriteString(w, "forbidden fixture")
	}))
	defer bad.Close()
	grant, _ := url.Parse(good.URL)
	profile := func(args ...string) sandbox.Profile {
		base := []string{"-q", "--silent", "--show-error", "--noproxy", "", "--connect-timeout", "2", "--max-time", "5", "--fail"}
		return sandbox.Profile{Program: "/usr/bin/curl", Args: append(base, args...), Network: sandbox.NetworkPolicy{Allow: []string{grant.Host}}}
	}
	cfg := opts()
	cfg.Listen = "127.0.0.1:0"
	cfg.MaxDuration = "8s"
	cfg.MaxOutputBytes = 4096
	cfg.Profiles = map[string]sandbox.Profile{
		"allowed": profile("--data", "from sandbox", good.URL),
		"denied":  profile("--output", "/dev/null", "--write-out", "%{http_code}", bad.URL),
	}
	cfg.Workspaces = map[string]string{"demo": t.TempDir()}
	ctx, base := startTestDaemon(t, cfg)
	call := func(method, path, input string, want int) []byte {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer native-key")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s %s: HTTP %d, %q, error %v", method, path, resp.StatusCode, data, err)
		}
		return data
	}
	var session sessionInfo
	if err := json.Unmarshal(call("POST", "/v1/sessions", "{}", 201), &session); err != nil {
		t.Fatal(err)
	}
	path := "/v1/sessions/" + session.ID + "/exec"
	call("POST", path, `{"profile":"denied","network":{"Allow":["127.0.0.1:1234"]}}`, 400)
	call("POST", path, `{"profile":"denied","args":["--proxy",""]}`, 400)
	for _, tt := range []struct {
		name, stdout string
		exit         int
	}{{"allowed", "delivered", 0}, {"denied", "403", 22}} {
		raw := call("POST", path, `{"profile":"`+tt.name+`"}`, 200)
		var result execResult
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		if result.ExitCode != tt.exit || !bytes.Equal(result.Stdout, []byte(tt.stdout)) || result.Truncated {
			t.Fatalf("%s: exit=%d stdout=%q stderr=%q truncated=%t", tt.name, result.ExitCode, result.Stdout, result.Stderr, result.Truncated)
		}
	}
	var j job
	if err := json.Unmarshal(call("POST", "/v1/jobs", `{"workspace":"demo","profile":"allowed"}`, 202), &j); err != nil {
		t.Fatal(err)
	}
	for j.State == "accepted" {
		time.Sleep(10 * time.Millisecond)
		if err := json.Unmarshal(call("GET", "/v1/jobs/"+j.ID, "", 200), &j); err != nil {
			t.Fatal(err)
		}
	}
	if j.State != "exited" || j.ExitCode == nil || *j.ExitCode != 0 || string(j.Stdout) != "delivered" {
		t.Fatalf("network job: %+v", j)
	}
	if allowed.Load() != 2 || blocked.Load() != 0 {
		t.Fatalf("origin calls allowed=%d blocked=%d", allowed.Load(), blocked.Load())
	}
}
