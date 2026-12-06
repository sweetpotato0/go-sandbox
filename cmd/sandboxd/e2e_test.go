package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func requireNative(t *testing.T) {
	t.Helper()
	switch runtime.GOOS {
	case "darwin":
	case "linux":
		if _, err := exec.LookPath("nsjail"); err != nil {
			t.Skip("install nsjail to exercise native execution")
		}
	default:
		t.Skip("native execution requires Linux or macOS")
	}
}

func TestNativeHTTPJob(t *testing.T) {
	requireNative(t)
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "test.txt"), []byte("sandboxed output"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := settings{Workspaces: map[string]string{"demo": work}, Profiles: opts().Profiles, Listen: "127.0.0.1:0", MaxConcurrent: 1, MaxOutputBytes: 64, MaxDuration: "10s", Retain: 1}
	cat := cfg.Profiles["check"]
	cat.Program = "/bin/cat"
	cat.AllowArgs = true
	cfg.Profiles["check"] = cat
	ctx, base := startTestDaemon(t, cfg)
	do := func(method, path, b string) (*http.Response, job) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer native-key")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		var j job
		if err := json.Unmarshal(data, &j); err != nil {
			t.Fatalf("%s: %v", data, err)
		}
		return resp, j
	}
	resp, _ := do("POST", "/v1/jobs", `{"workspace":"demo","profile":"check","args":["test.txt"]}`)
	if resp.StatusCode != 202 {
		t.Fatal(resp.Status)
	}
	for {
		resp, j := do("GET", resp.Header.Get("Location"), "")
		if resp.StatusCode != 200 {
			t.Fatal(resp.Status)
		}
		if j.State != "accepted" {
			if j.State != "exited" || j.ExitCode == nil || *j.ExitCode != 0 || string(j.Stdout) != "sandboxed output" {
				t.Fatalf("result %+v stderr=%s", j, j.Stderr)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func startTestDaemon(t *testing.T, cfg settings) (context.Context, string) {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "config")
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANDBOXD_TOKEN", "native-key")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	addr := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, configPath, func(network, address string) (net.Listener, error) {
			l, err := net.Listen(network, address)
			if err == nil {
				addr <- l.Addr().String()
			}
			return l, err
		})
	}()
	var base string
	select {
	case a := <-addr:
		base = "http://" + a
	case err := <-done:
		t.Fatalf("server startup: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return ctx, base
}
