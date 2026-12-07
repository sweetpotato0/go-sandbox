package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	sandbox "github.com/sweetpotato0/go-sandbox"
)

type sessionSettings struct {
	BaseDir      string `json:"base_dir"`
	MaxSessions  int    `json:"max_sessions"`
	MaxLifetime  string `json:"max_lifetime"`
	MaxFileBytes int64  `json:"max_file_bytes"`
}

func (cfg sessionSettings) options() (sandbox.ManagerOptions, error) {
	opts := sandbox.ManagerOptions{BaseDir: cfg.BaseDir, MaxSessions: cfg.MaxSessions, MaxFileBytes: cfg.MaxFileBytes}
	if cfg.BaseDir != "" && !filepath.IsAbs(cfg.BaseDir) {
		return opts, errors.New("sessions.base_dir must be absolute")
	}
	if cfg.MaxSessions < 0 || cfg.MaxFileBytes < 0 {
		return opts, errors.New("session limits must be nonnegative")
	}
	if cfg.MaxLifetime != "" {
		d, err := time.ParseDuration(cfg.MaxLifetime)
		if err != nil || d <= 0 {
			return opts, errors.New("sessions.max_lifetime must be a positive Go duration")
		}
		opts.MaxLifetime = d
	}
	return opts, nil
}

type sessionInfo struct {
	ID        string    `json:"id"`
	ExpiresAt time.Time `json:"expires_at"`
}

type execResult struct {
	Signal    int    `json:"signal,omitempty"`
	QueueMS   int64  `json:"queue_ms,omitempty"`
	ExitCode  int    `json:"exit_code"`
	Stdout    []byte `json:"stdout,omitempty"`
	Stderr    []byte `json:"stderr,omitempty"`
	Truncated bool   `json:"truncated"`
}

func (s *service) sessionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/sessions", s.createSession)
	mux.HandleFunc("GET /v1/sessions/{id}", s.withSession(func(w http.ResponseWriter, r *http.Request, session *sandbox.Session) {
		reply(w, 200, sessionInfo{session.ID(), session.ExpiresAt()})
	}))
	mux.HandleFunc("DELETE /v1/sessions/{id}", s.withSession(func(w http.ResponseWriter, r *http.Request, session *sandbox.Session) {
		if err := session.Close(); err != nil {
			sessionError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /v1/sessions/{id}/exec", s.withSession(s.execute))
	mux.HandleFunc("PUT /v1/sessions/{id}/files", s.withSession(s.uploadFile))
	mux.HandleFunc("GET /v1/sessions/{id}/files", s.withSession(s.downloadFile))
}

func (s *service) createSession(w http.ResponseWriter, r *http.Request) {
	// Creation accepts an empty body or an empty JSON object. The server supplies
	// every path and limit.
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
	data = bytes.TrimSpace(data)
	if err != nil || (len(data) > 0 && (data[0] != '{' || decodeOne(bytes.NewReader(data), &struct{}{}) != nil)) {
		replyError(w, 400, "invalid_request", "Create a session with an empty request.")
		return
	}
	session, err := s.sessions.Create(r.Context())
	if err != nil {
		sessionError(w, err)
		return
	}
	w.Header().Set("Location", "/v1/sessions/"+session.ID())
	reply(w, http.StatusCreated, sessionInfo{session.ID(), session.ExpiresAt()})
}

func (s *service) withSession(fn func(http.ResponseWriter, *http.Request, *sandbox.Session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, err := s.sessions.Lookup(r.PathValue("id"))
		if err != nil {
			sessionError(w, err)
			return
		}
		fn(w, r, session)
	}
}

func argError(p sandbox.Profile, args []string) (string, string) {
	if len(args) > 0 && !p.AllowArgs {
		return "args_not_allowed", "This profile uses fixed arguments."
	}
	for _, arg := range args {
		if strings.IndexByte(arg, 0) >= 0 {
			return "invalid_args", "Arguments must be free of NUL characters."
		}
	}
	return "", ""
}

func (s *service) execute(w http.ResponseWriter, r *http.Request, session *sandbox.Session) {
	var in struct {
		Profile string
		Args    []string
	}
	if err := decodeOne(http.MaxBytesReader(w, r.Body, 4096), &in); err != nil {
		replyError(w, 400, "invalid_request", "Provide a configured profile.")
		return
	}
	p, exists := s.cfg.Profiles[in.Profile]
	if !exists {
		replyError(w, 400, "unknown_profile", "Choose a configured profile.")
		return
	}
	if code, msg := argError(p, in.Args); code != "" {
		replyError(w, 400, code, msg)
		return
	}
	s.mu.Lock()
	if s.closed || s.atCapacity() {
		closed := s.closed
		s.mu.Unlock()
		if closed {
			sessionError(w, sandbox.ErrClosed)
		} else {
			sessionError(w, sandbox.ErrQueueFull)
		}
		return
	}
	if !s.reserveResponse() {
		s.mu.Unlock()
		replyError(w, 429, "response_busy", "Result delivery is at capacity.")
		return
	}
	defer func() { <-s.responses }()
	s.sessionRuns++
	s.mu.Unlock()

	// Run may wait in the shared queue before its execution timeout starts.
	// Apply the ordinary response timeout again when the result is ready.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	var out, diag bytes.Buffer
	result, err := session.Run(r.Context(), in.Profile, in.Args, sandbox.Streams{Stdout: &out, Stderr: &diag})
	s.mu.Lock()
	s.sessionRuns--
	s.mu.Unlock()
	_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
	if err != nil {
		sessionError(w, err)
		return
	}
	reply(w, 200, execResult{ExitCode: result.ExitCode, Signal: result.Signal, Stdout: out.Bytes(), Stderr: diag.Bytes(), Truncated: result.Truncated, QueueMS: result.QueueDuration.Milliseconds()})
}

func fileName(w http.ResponseWriter, r *http.Request) (string, bool) {
	paths := r.URL.Query()["path"]
	if len(paths) != 1 || !fs.ValidPath(paths[0]) || paths[0] == "." || strings.ContainsAny(paths[0], "\\\x00") {
		sessionError(w, sandbox.ErrInvalidPath)
		return "", false
	}
	return paths[0], true
}

func (s *service) uploadFile(w http.ResponseWriter, r *http.Request, session *sandbox.Session) {
	path, ok := fileName(w, r)
	if !ok {
		return
	}
	controller := http.NewResponseController(w)
	defer transferDeadline(r.Context(), session, 15*time.Second, controller.SetReadDeadline)()
	_, err := session.WriteFile(r.Context(), path, r.Body)
	if err != nil {
		fileError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// The status can still change until the first file bytes reach the wire. A
// later error aborts the response, so clients cannot mistake a prefix for a
// successfully downloaded file.
type downloadWriter struct {
	w       http.ResponseWriter
	started bool
}

func (f *downloadWriter) Write(p []byte) (int, error) {
	f.started = true
	return f.w.Write(p)
}
func download(w http.ResponseWriter, read func(io.Writer) (int64, error)) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	dst := downloadWriter{w: w}
	if _, err := read(&dst); err != nil {
		if dst.started {
			panic(http.ErrAbortHandler)
		}
		w.Header().Del("Content-Disposition")
		fileError(w, err)
	}
}

func (s *service) downloadFile(w http.ResponseWriter, r *http.Request, session *sandbox.Session) {
	path, ok := fileName(w, r)
	if !ok {
		return
	}
	controller := http.NewResponseController(w)
	defer transferDeadline(r.Context(), session, 30*time.Second, controller.SetWriteDeadline)()
	download(w, func(dst io.Writer) (int64, error) { return session.ReadFile(r.Context(), path, dst) })
}

// A blocked socket read or write cannot observe context cancellation. End its
// deadline when either the client or the session stops, and join the watcher
// before the connection can be reused for another request.
func transferDeadline(ctx context.Context, session *sandbox.Session, timeout time.Duration, set func(time.Time) error) func() {
	limit := time.Now().Add(timeout)
	if expiry := session.ExpiresAt(); expiry.Before(limit) {
		limit = expiry
	}
	if err := set(limit); err != nil {
		return func() {}
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-stop:
			return
		case <-ctx.Done():
		case <-session.Done():
		}
		_ = set(time.Now())
	}()
	return func() { close(stop); <-done }
}

func fileError(w http.ResponseWriter, err error) {
	if errors.Is(err, fs.ErrNotExist) {
		err = sandbox.ErrNotFound
	}
	sessionError(w, err)
}

func sessionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sandbox.ErrBusy):
		body := map[string]string{"code": "busy", "message": "The session or runner has reached its capacity."}
		switch {
		case errors.Is(err, sandbox.ErrQueueFull):
			body["reason"] = "queue_full"
		case errors.Is(err, sandbox.ErrSessionCapacity):
			body["reason"] = "session_capacity"
		case errors.Is(err, sandbox.ErrSessionBusy):
			body["reason"] = "session_busy"
		}
		reply(w, 429, body)
	case errors.Is(err, sandbox.ErrNotFound):
		replyError(w, 404, "not_found", "The requested session or file is unavailable.")
	case errors.Is(err, sandbox.ErrClosed):
		replyError(w, 410, "closed", "The session is closed.")
	case errors.Is(err, sandbox.ErrInvalidPath):
		replyError(w, 400, "invalid_path", "Choose a relative regular-file path in the session.")
	case errors.Is(err, sandbox.ErrFileTooLarge):
		replyError(w, 413, "file_too_large", "The file exceeds the configured transfer limit.")
	case errors.Is(err, context.DeadlineExceeded):
		replyError(w, 504, "timed_out", "The operation timed out.")
	case errors.Is(err, context.Canceled):
		replyError(w, 408, "canceled", "The operation was canceled.")
	default:
		log.Printf("session operation: %v", err)
		replyError(w, 500, "operation_failed", "The session operation could not be completed.")
	}
}
