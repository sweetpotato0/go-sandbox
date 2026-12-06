package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	sandbox "example.com/go-sandbox"
)

type executor interface {
	Run(context.Context, sandbox.Request, sandbox.Streams) (sandbox.Result, error)
}

type job struct {
	ID        string    `json:"id"`
	Workspace string    `json:"workspace"`
	Profile   string    `json:"profile"`
	State     string    `json:"state"`
	Accepted  time.Time `json:"accepted"`
	Ended     time.Time `json:"ended,omitzero"`
	ExitCode  *int      `json:"exit_code,omitempty"`
	Stdout    []byte    `json:"stdout,omitempty"`
	Stderr    []byte    `json:"stderr,omitempty"`
	Truncated bool      `json:"truncated,omitempty"`
}

type storedJob struct {
	job
	IdempotencyHash string `json:"idempotency_hash,omitempty"`
	ArgsHash        string `json:"args_hash,omitempty"`
}

type service struct {
	cfg         settings
	runner      executor
	sessions    *sandbox.Manager
	digest      [32]byte
	mu          sync.Mutex
	jobs        map[string]storedJob
	cancel      map[string]context.CancelFunc
	done        sync.WaitGroup
	closed      bool
	sessionRuns int
}

func newService(cfg settings, token string, runner executor) (*service, error) {
	if token == "" || strings.ContainsAny(token, " \r\n\t") {
		return nil, errors.New("set SANDBOXD_TOKEN to a bearer token")
	}
	s := &service{cfg: cfg, runner: runner, digest: sha256.Sum256([]byte(token)), jobs: map[string]storedJob{}, cancel: map[string]context.CancelFunc{}}
	if err := s.restore(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *service) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/jobs", s.submit)
	mux.HandleFunc("GET /v1/jobs/{id}", s.status)
	mux.HandleFunc("DELETE /v1/jobs/{id}", s.stop)
	if s.sessions != nil {
		s.sessionRoutes(mux)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		got := sha256.Sum256([]byte(token))
		w.Header().Set("Cache-Control", "no-store")
		if !strings.EqualFold(kind, "Bearer") || subtle.ConstantTimeCompare(s.digest[:], got[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			replyError(w, http.StatusUnauthorized, "unauthorized", "A valid access token is required.")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func replyError(w http.ResponseWriter, status int, code, message string) {
	reply(w, status, map[string]string{"code": code, "message": message})
}

func decodeOne(r io.Reader, out any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return errors.New("expected one JSON value")
	}
	return nil
}

// The shared Runner bounds active and queued work across both HTTP APIs.
// The caller holds s.mu.
func (s *service) atCapacity() bool {
	return len(s.cancel)+s.sessionRuns >= s.cfg.MaxConcurrent+s.cfg.MaxQueued
}

func (s *service) submit(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Workspace, Profile string
		Args               []string
	}
	if err := decodeOne(http.MaxBytesReader(w, r.Body, 4096), &in); err != nil {
		replyError(w, 400, "invalid_request", "Provide a workspace alias and a profile.")
		return
	}
	var keyHash, argsHash string
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		if len(key) > 256 {
			replyError(w, 400, "invalid_key", "Use an idempotency key of at most 256 bytes.")
			return
		}
		hash := sha256.Sum256([]byte(key))
		keyHash = hex.EncodeToString(hash[:])
		if len(in.Args) > 0 {
			encoded, _ := json.Marshal(in.Args)
			hash = sha256.Sum256(encoded)
			argsHash = hex.EncodeToString(hash[:])
		}
	}
	s.mu.Lock()
	if keyHash != "" {
		for _, existing := range s.jobs {
			if existing.IdempotencyHash != keyHash {
				continue
			}
			s.mu.Unlock()
			if existing.Workspace != in.Workspace || existing.Profile != in.Profile || existing.ArgsHash != argsHash {
				replyError(w, 409, "key_conflict", "The idempotency key belongs to a different request.")
				return
			}
			w.Header().Set("Location", "/v1/jobs/"+existing.ID)
			reply(w, http.StatusOK, existing.job)
			return
		}
	}
	path, ok := s.cfg.Workspaces[in.Workspace]
	profile, known := s.cfg.Profiles[in.Profile]
	if !ok || !known {
		s.mu.Unlock()
		replyError(w, 400, "unknown_target", "Choose a configured workspace and profile.")
		return
	}
	if code, msg := argError(profile, in.Args); code != "" {
		s.mu.Unlock()
		replyError(w, 400, code, msg)
		return
	}
	if s.closed {
		s.mu.Unlock()
		replyError(w, 503, "unavailable", "The service is shutting down.")
		return
	}
	if s.atCapacity() {
		s.mu.Unlock()
		replyError(w, 429, "queue_full", "All job slots are occupied.")
		return
	}
	j := storedJob{job: job{ID: rand.Text(), Workspace: in.Workspace, Profile: in.Profile, State: "accepted", Accepted: time.Now().UTC()}, IdempotencyHash: keyHash, ArgsHash: argsHash}
	s.jobs[j.ID] = j
	if err := s.save(); err != nil {
		delete(s.jobs, j.ID)
		s.mu.Unlock()
		log.Printf("save accepted job: %v", err)
		replyError(w, 503, "state_unavailable", "The job could not be recorded.")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel[j.ID] = cancel
	s.done.Add(1)
	s.mu.Unlock()
	go s.run(ctx, j, sandbox.Request{Workspace: path, Profile: in.Profile, Args: in.Args})
	w.Header().Set("Location", "/v1/jobs/"+j.ID)
	reply(w, http.StatusAccepted, j.job)
}

func (s *service) run(ctx context.Context, j storedJob, req sandbox.Request) {
	defer s.done.Done()
	var stdout, stderr bytes.Buffer
	result, err := s.runner.Run(ctx, req, sandbox.Streams{Stdout: &stdout, Stderr: &stderr})
	j.Stdout, j.Stderr, j.Truncated = stdout.Bytes(), stderr.Bytes(), result.Truncated
	switch {
	case err == nil:
		j.State = "exited"
		j.ExitCode = &result.ExitCode
	case errors.Is(err, context.Canceled), errors.Is(err, sandbox.ErrClosed):
		j.State = "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		j.State = "timed_out"
	default:
		j.State = "failed"
		log.Printf("run job %s: %v", j.ID, err)
	}
	j.Ended = time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancel[j.ID]()
	delete(s.cancel, j.ID)
	s.jobs[j.ID] = j
	s.trim()
	if err := s.save(); err != nil {
		log.Printf("save completed job %s: %v", j.ID, err)
	}
}

func (s *service) trim() {
	var ended []job
	for _, j := range s.jobs {
		if !j.Ended.IsZero() {
			ended = append(ended, j.job)
		}
	}
	if len(ended) <= s.cfg.Retain {
		return
	}
	sort.Slice(ended, func(i, j int) bool {
		if ended[i].Ended.Equal(ended[j].Ended) {
			return ended[i].ID < ended[j].ID
		}
		return ended[i].Ended.Before(ended[j].Ended)
	})
	for _, j := range ended[:len(ended)-s.cfg.Retain] {
		delete(s.jobs, j.ID)
	}
}

func (s *service) status(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	j, ok := s.jobs[r.PathValue("id")]
	s.mu.Unlock()
	if !ok {
		replyError(w, 404, "unknown_job", "The requested job is unavailable.")
		return
	}
	reply(w, 200, j.job)
}

func (s *service) stop(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	_, known := s.jobs[id]
	if cancel := s.cancel[id]; cancel != nil {
		cancel()
	}
	s.mu.Unlock()
	if !known {
		replyError(w, 404, "unknown_job", "The requested job is unavailable.")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *service) close() {
	s.mu.Lock()
	s.closed = true
	for _, cancel := range s.cancel {
		cancel()
	}
	s.mu.Unlock()
	s.done.Wait()
}
