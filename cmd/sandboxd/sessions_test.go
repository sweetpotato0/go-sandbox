package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	sandbox "github.com/sweetpotato0/go-sandbox"
)

func TestSessionHTTPFlow(t *testing.T) {
	requireNative(t)
	cfg := opts()
	cfg.Workspaces = nil
	cfg.Listen = "127.0.0.1:0"
	cfg.MaxDuration = "3s"
	cfg.Sessions = sessionSettings{MaxSessions: 1, MaxLifetime: "1m", MaxFileBytes: 64}
	cfg.Profiles = map[string]sandbox.Profile{
		"copy": {Program: "/bin/cp", Args: []string{"nested/input", "output"}},
		"cat":  {Program: "/bin/cat", Args: []string{"output"}},
	}
	ctx, base := startTestDaemon(t, cfg)
	call := func(method, path, body, token string, code int) ([]byte, http.Header) {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != code {
			t.Fatalf("%s %s got %d %s: %v", method, path, resp.StatusCode, data, err)
		}
		return data, resp.Header
	}
	const key = "native-key"
	const collection = "/v1/sessions"
	call("POST", collection, "", "bad", 401)
	call("POST", collection, `{"workspace":"/tmp"}`, key, 400)
	call("POST", collection, "null", key, 400)
	data, heads := call("POST", collection, "{}", key, 201)
	var session sessionInfo
	if err := json.Unmarshal(data, &session); err != nil || session.ID == "" || time.Until(session.ExpiresAt) <= 0 {
		t.Fatal(session, err)
	}
	path := heads.Get("Location")
	if path != collection+"/"+session.ID {
		t.Fatal(path)
	}
	call("POST", collection, "", key, 429)
	call("GET", path, "", key, 200)
	call("GET", path, "", "", 401)
	file := func(name string) string { return path + "/files?path=" + url.QueryEscape(name) }
	call("PUT", file("../escape"), "x", key, 400)
	call("PUT", file("/tmp/elsewhere"), "x", key, 400)
	call("GET", path+"/files", "", "native-key", 400)
	call("GET", file("absent"), "", key, 404)
	call("PUT", file("nested/input"), "persisted data", key, 204)
	call("PUT", file("nested/input"), strings.Repeat("x", 65), key, 413)
	call("POST", path+"/exec", `{"profile":"nope"}`, key, 400)
	call("POST", path+"/exec", `{"profile":"cat","args":["output"]}`, key, 400)
	call("POST", path+"/exec", `{"profile":1}`, key, 400)
	for _, profile := range []string{"copy", "cat"} {
		data, _ := call("POST", path+"/exec", `{"profile":"`+profile+`"}`, key, 200)
		var res execResult
		if err := json.Unmarshal(data, &res); err != nil || res.ExitCode != 0 {
			t.Fatalf("%+v, %v, %s", res, err, res.Stderr)
		}
		if profile == "cat" && string(res.Stdout) != "persisted data" {
			t.Fatal(res)
		}
	}
	out, header := call("GET", file("output"), "", key, 200)
	if string(out) != "persisted data" || header.Get("Content-Disposition") != "attachment" {
		t.Fatalf("%q, %s", out, header)
	}
	call("DELETE", path, "", key, 204)
	call("GET", path, "", key, 404)
	call("POST", collection, "", key, 201)
}

func TestDownloadFailureAbortsStartedResponse(t *testing.T) {
	// Enough data gets through the server's buffering for the client to see
	// the status. A late failure must still be visible while reading the body.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		download(w, func(out io.Writer) (int64, error) {
			n, err := out.Write(bytes.Repeat([]byte("x"), 16384))
			if err != nil {
				return int64(n), err
			}
			w.(http.Flusher).Flush()
			return int64(n), errors.New("interrupted transfer")
		})
	}))
	defer srv.Close()
	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if len(b) == 0 || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %d bytes, error %v", len(b), err)
	}
}

func TestSessionErrorsAndSettings(t *testing.T) {
	for _, test := range []struct {
		err  error
		code int
	}{
		{sandbox.ErrClosed, 410}, {sandbox.ErrBusy, 429}, {context.DeadlineExceeded, 504}, {context.Canceled, 408}, {sandbox.ErrNotFound, 404}, {os.ErrNotExist, 404}, {sandbox.ErrInvalidPath, 400}, {sandbox.ErrFileTooLarge, 413}, {errors.New("driver failed"), 500},
	} {
		w := httptest.NewRecorder()
		fileError(w, test.err)
		if w.Code != test.code {
			t.Fatalf("%v = %d", test.err, w.Code)
		}
	}
	for _, cfg := range []sessionSettings{{BaseDir: "relative"}, {MaxSessions: -2}, {MaxFileBytes: -2}, {MaxLifetime: "1"}, {MaxLifetime: "-1s"}} {
		if _, err := cfg.options(); err == nil {
			t.Fatal(cfg)
		}
	}
	if opts, err := (sessionSettings{}).options(); err != nil || opts.MaxSessions != 0 {
		t.Fatal(opts, err)
	}
}

func TestDeleteInterruptsStalledUpload(t *testing.T) {
	requireNative(t)
	cfg := opts()
	cfg.Listen = "127.0.0.1:0"
	cfg.Workspaces = nil
	cfg.MaxDuration = "1m"
	cfg.Profiles = map[string]sandbox.Profile{"cat": {Program: "/bin/cat"}}
	cfg.Sessions = sessionSettings{MaxLifetime: "1m"}
	ctx, base := startTestDaemon(t, cfg)
	request := func(method, path string) *http.Response {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, method, base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer native-key")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp
	}
	resp := request("POST", "/v1/sessions")
	path := resp.Header.Get("Location")
	if path == "" {
		t.Fatal(resp.Status)
	}
	target := strings.TrimPrefix(base, "http://")
	conn, err := net.DialTimeout("tcp", target, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(conn, "PUT %s/files?path=partial HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer native-key\r\nTransfer-Encoding: chunked\r\nExpect: 100-continue\r\n\r\n", path, target)
	if err != nil {
		t.Fatal(err)
	}
	// 服务器首次读取请求体时发送 100，此时上传已占用会话。提前轮询 GET 会与上传争抢名额。
	ready, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	ready.Body.Close()
	if ready.StatusCode != http.StatusContinue {
		t.Fatal(ready.Status)
	}
	if _, err := io.WriteString(conn, "6\r\nprefix\r\n"); err != nil {
		t.Fatal(err)
	}
	if resp := request("GET", path+"/files?path=other"); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatal(resp.Status)
	}
	// 在 DELETE 返回前保持分块上传未完成。
	start := time.Now()
	if resp := request("DELETE", path); resp.StatusCode != 204 {
		t.Fatal(resp.Status)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("deletion waited for the ordinary read timeout")
	}
}

func TestHTTPReportsQueueAndCapacityReason(t *testing.T) {
	for _, tc := range []struct {
		err    error
		reason string
	}{{sandbox.ErrQueueFull, "queue_full"}, {sandbox.ErrSessionBusy, "session_busy"}, {sandbox.ErrSessionCapacity, "session_capacity"}} {
		w := httptest.NewRecorder()
		sessionError(w, tc.err)
		if w.Code != 429 || !strings.Contains(w.Body.String(), `"code":"busy"`) || !strings.Contains(w.Body.String(), `"reason":"`+tc.reason+`"`) {
			t.Fatal(tc.reason, w.Body.String())
		}
	}
	s, err := newService(opts(), "key", executorFunc(func(context.Context, sandbox.Request, sandbox.Streams) (sandbox.Result, error) {
		return sandbox.Result{QueueDuration: 3 * time.Millisecond}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	w := invoke(s.handler(), "POST", "/v1/jobs", body, "key")
	s.done.Wait()
	res := invoke(s.handler(), "GET", w.Header().Get("Location"), "", "key")
	if !strings.Contains(res.Body.String(), `"queue_ms":3`) {
		t.Fatal(res.Body.String())
	}
}
