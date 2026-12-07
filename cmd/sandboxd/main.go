package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	sandbox "github.com/sweetpotato0/go-sandbox"
)

type settings struct {
	Listen         string                     `json:"listen"`
	Workspaces     map[string]string          `json:"workspaces"`
	Profiles       map[string]sandbox.Profile `json:"profiles"`
	MaxConcurrent  int                        `json:"max_concurrent"`
	MaxQueued      int                        `json:"max_queued"`
	MaxDuration    string                     `json:"max_duration"`
	MaxOutputBytes int64                      `json:"max_output_bytes"`
	Limits         sandbox.Limits             `json:"limits"`
	Retain         int                        `json:"retain"`
	StateFile      string                     `json:"state_file"`
	Sessions       sessionSettings            `json:"sessions,omitempty"`
}

func load(path string) (settings, sandbox.Config, error) {
	var cfg settings
	var rc sandbox.Config
	f, err := os.Open(path)
	if err != nil {
		return cfg, rc, err
	}
	defer f.Close()
	cfg = settings{Listen: "127.0.0.1:8090", MaxConcurrent: 1, MaxQueued: 4, MaxDuration: "2m", MaxOutputBytes: 64 << 10, Retain: 16}
	if err := decodeOne(f, &cfg); err != nil {
		return cfg, rc, err
	}
	if len(cfg.Profiles) == 0 || cfg.MaxConcurrent < 1 || cfg.MaxQueued < 0 || cfg.Retain < 1 || cfg.MaxOutputBytes < 1 {
		return cfg, rc, errors.New("provide profiles, a positive concurrency, output and retention limit, and a nonnegative queue length")
	}
	if cfg.MaxConcurrent > int(^uint(0)>>1)-cfg.MaxQueued {
		return cfg, rc, errors.New("active and queued limits are too large")
	}
	for name, p := range cfg.Workspaces {
		if name == "" || !filepath.IsAbs(p) {
			return cfg, rc, fmt.Errorf("workspace %q needs a name and absolute path", name)
		}
		resolved, err := filepath.EvalSymlinks(p)
		var st os.FileInfo
		if err == nil {
			st, err = os.Stat(resolved)
		}
		if err != nil {
			return cfg, rc, err
		}
		if !st.IsDir() || resolved == string(filepath.Separator) {
			return cfg, rc, fmt.Errorf("workspace %q must be a directory below the filesystem root", name)
		}
		cfg.Workspaces[name] = resolved
	}
	duration, err := time.ParseDuration(cfg.MaxDuration)
	if err != nil || duration <= 0 {
		return cfg, rc, errors.New("max_duration must be a positive Go duration")
	}
	rc = sandbox.Config{Profiles: cfg.Profiles, MaxConcurrent: cfg.MaxConcurrent, MaxQueued: cfg.MaxQueued, MaxOutputBytes: cfg.MaxOutputBytes, MaxDuration: duration, Limits: cfg.Limits}
	if cfg.MaxQueued == 0 {
		rc.MaxQueued = -1
	}
	return cfg, rc, nil
}

func serve(ctx context.Context, path string, listen func(string, string) (net.Listener, error)) (err error) {
	cfg, rc, err := load(path)
	if err != nil {
		return err
	}
	runner, err := sandbox.New(rc)
	if err != nil {
		return err
	}
	defer runner.Close()
	unlock, err := lockState(cfg.StateFile)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := newService(cfg, os.Getenv("SANDBOXD_TOKEN"), runner)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.close()) }()
	opts, err := cfg.Sessions.options()
	if err != nil {
		return err
	}
	s.sessions, err = sandbox.NewManager(runner, opts)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.sessions.Close()) }()
	listener, err := listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10}
	stop := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = server.Close()
		case <-stop:
		}
	}()
	defer close(stop)
	log.Printf("listening on %s", listener.Addr())
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func main() {
	config := flag.String("config", "", "path to the operator's JSON configuration")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, *config, net.Listen); err != nil {
		log.Fatal(err)
	}
}
