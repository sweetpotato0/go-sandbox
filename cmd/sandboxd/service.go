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
	"maps"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	sandbox "github.com/sweetpotato0/go-sandbox"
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
	Signal    int       `json:"signal,omitempty"`
	QueueMS   int64     `json:"queue_ms,omitempty"`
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
	// writeMu serializes snapshot generations. The job index remains readable during disk I/O.
	writeMu       sync.Mutex
	writeSnapshot func(string, map[string]storedJob) error
	admissions    chan struct{}
	responses     chan struct{}
	stopping      chan struct{}
	unsaved       map[string]error
	pendingWrites int
}

func newService(cfg settings, token string, runner executor) (*service, error) {
	if token == "" || strings.ContainsAny(token, " \r\n\t") {
		return nil, errors.New("set SANDBOXD_TOKEN to a bearer token")
	}
	s := &service{cfg: cfg, runner: runner, digest: sha256.Sum256([]byte(token)), jobs: map[string]storedJob{}, cancel: map[string]context.CancelFunc{}}
	s.writeSnapshot = saveSnapshot
	capacity := max(1, cfg.MaxConcurrent+cfg.MaxQueued)
	s.admissions = make(chan struct{}, capacity)
	// One slow response must not prevent the next execution at single concurrency.
	s.responses = make(chan struct{}, max(2, capacity))
	s.stopping = make(chan struct{})
	s.unsaved = make(map[string]error)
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
	// Bound requests waiting for the snapshot writer independently of execution.
	select {
	case s.admissions <- struct{}{}:
	default:
		replyError(w, 429, "admission_busy", "Job admission is at capacity.")
		return
	}
	existing, accepted, failure := s.accept(in.Workspace, in.Profile, in.Args, keyHash, argsHash)
	<-s.admissions
	if failure != nil {
		replyError(w, failure.status, failure.code, failure.message)
		return
	}
	w.Header().Set("Location", "/v1/jobs/"+existing.ID)
	if accepted {
		reply(w, http.StatusAccepted, existing)
	} else {
		s.replyJob(w, existing)
	}
}

type submissionFailure struct {
	status  int
	code    string
	message string
}

// Hold writeMu across copy, write and publication. Readers only see generations
// that have reached storage, and GET and DELETE never wait for fsync.
func (s *service) accept(workspace, profileName string, args []string, keyHash, argsHash string) (job, bool, *submissionFailure) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	reject := func(status int, code, message string) (job, bool, *submissionFailure) {
		s.mu.Unlock()
		return job{}, false, &submissionFailure{status, code, message}
	}
	if keyHash != "" {
		for _, existing := range s.jobs {
			if existing.IdempotencyHash == keyHash {
				if existing.Workspace != workspace || existing.Profile != profileName || existing.ArgsHash != argsHash {
					return reject(409, "key_conflict", "The idempotency key belongs to a different request.")
				}
				if s.unsaved[existing.ID] != nil {
					return reject(503, "state_unavailable", "The job result is awaiting durable storage.")
				}
				s.mu.Unlock()
				return existing.job, false, nil
			}
		}
	}
	path, ok := s.cfg.Workspaces[workspace]
	profile, known := s.cfg.Profiles[profileName]
	if !ok || !known {
		return reject(400, "unknown_target", "Choose a configured workspace and profile.")
	}
	if code, msg := argError(profile, args); code != "" {
		return reject(400, code, msg)
	}
	if s.closed {
		return reject(503, "unavailable", "The service is shutting down.")
	}
	// Preserve the bounded result buffers until storage recovers.
	if len(s.unsaved) > 0 || s.pendingWrites >= cap(s.admissions) {
		return reject(503, "state_unavailable", "Job results are awaiting durable storage.")
	}
	if s.atCapacity() {
		return reject(429, "queue_full", "All job slots are occupied.")
	}
	j := storedJob{job: job{ID: rand.Text(), Workspace: workspace, Profile: profileName, State: "accepted", Accepted: time.Now().UTC()}, IdempotencyHash: keyHash, ArgsHash: argsHash}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel[j.ID] = cancel
	s.done.Add(1)
	next := maps.Clone(s.jobs)
	next[j.ID] = j
	s.mu.Unlock()
	if err := s.writeSnapshot(s.cfg.StateFile, next); err != nil {
		cancel()
		s.mu.Lock()
		delete(s.cancel, j.ID)
		s.mu.Unlock()
		s.done.Done()
		log.Printf("save accepted job: %v", err)
		return job{}, false, &submissionFailure{503, "state_unavailable", "The job could not be recorded."}
	}
	s.mu.Lock()
	s.jobs = next
	s.mu.Unlock()
	go s.run(ctx, j, sandbox.Request{Workspace: path, Profile: profileName, Args: args})
	return j.job, true, nil
}

func (s *service) run(ctx context.Context, j storedJob, req sandbox.Request) {
	defer s.done.Done()
	var stdout, stderr bytes.Buffer
	result, err := s.runner.Run(ctx, req, sandbox.Streams{Stdout: &stdout, Stderr: &stderr})
	j.QueueMS = result.QueueDuration.Milliseconds()
	j.Signal = result.Signal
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
	s.cancel[j.ID]()
	delete(s.cancel, j.ID)
	s.pendingWrites++
	s.mu.Unlock()
	for {
		err := s.finish(j)
		if err == nil {
			return
		}
		log.Printf("save completed job %s: %v", j.ID, err)
		select {
		case <-s.stopping:
			return
		case <-time.After(time.Second):
		}
	}
}

func (s *service) finish(j storedJob) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	next := maps.Clone(s.jobs)
	s.mu.Unlock()
	next[j.ID] = j
	trim(next, s.cfg.Retain)
	err := s.writeSnapshot(s.cfg.StateFile, next)
	s.mu.Lock()
	if err == nil {
		s.jobs = next
		s.pendingWrites--
		delete(s.unsaved, j.ID)
	} else {
		s.unsaved[j.ID] = err
	}
	s.mu.Unlock()
	return err
}

func trim(jobs map[string]storedJob, retain int) {
	var ended []job
	for _, j := range jobs {
		if !j.Ended.IsZero() {
			ended = append(ended, j.job)
		}
	}
	if len(ended) <= retain {
		return
	}
	sort.Slice(ended, func(i, j int) bool {
		if ended[i].Ended.Equal(ended[j].Ended) {
			return ended[i].ID < ended[j].ID
		}
		return ended[i].Ended.Before(ended[j].Ended)
	})
	for _, j := range ended[:len(ended)-retain] {
		delete(jobs, j.ID)
	}
}

func (s *service) status(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	id := r.PathValue("id")
	j, ok := s.jobs[id]
	pending := s.unsaved[id] != nil
	s.mu.Unlock()
	if !ok {
		replyError(w, 404, "unknown_job", "The requested job is unavailable.")
		return
	}
	if pending {
		replyError(w, 503, "state_unavailable", "The job result is awaiting durable storage.")
		return
	}
	s.replyJob(w, j.job)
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

func (s *service) reserveResponse() bool {
	select {
	case s.responses <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *service) replyJob(w http.ResponseWriter, j job) {
	if !s.reserveResponse() {
		replyError(w, 429, "response_busy", "Result delivery is at capacity.")
		return
	}
	defer func() { <-s.responses }()
	reply(w, 200, j)
}

func (s *service) close() error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.stopping)
	}
	for _, cancel := range s.cancel {
		cancel()
	}
	s.mu.Unlock()
	s.done.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	for _, cause := range s.unsaved {
		err = errors.Join(err, cause)
	}
	return err
}
