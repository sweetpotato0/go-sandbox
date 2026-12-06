package sandbox

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
)

func TestInvalidConfiguration(t *testing.T) {
	for name, configure := range map[string]func(*Config){
		"profiles":         func(c *Config) { c.Profiles = nil },
		"workers":          func(c *Config) { c.MaxConcurrent = -1 },
		"queue":            func(c *Config) { c.MaxQueued = -2 },
		"timeout":          func(c *Config) { c.MaxDuration = -1 },
		"output":           func(c *Config) { c.MaxOutputBytes = -1 },
		"limit":            func(c *Config) { c.Limits.MemoryBytes = -1 },
		"relative program": func(c *Config) { c.Profiles["task"] = Profile{Program: "sh"} },
		"nul argument":     func(c *Config) { c.Profiles["task"] = Profile{Program: "/bin/sh", Args: []string{"a\x00b"}} },
		"root grant":       func(c *Config) { c.Profiles["task"] = Profile{Program: "/bin/sh", ReadOnly: []string{"/"}} },
	} {
		t.Run(name, func(t *testing.T) {
			c := testConfig()
			configure(&c)
			if _, err := newRunner(c, nil); err == nil {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
}

func TestInvalidRequest(t *testing.T) {
	r := testRunner(t, testConfig(), func(context.Context, invocation, io.Writer, io.Writer) (int, error) {
		t.Fatal("backend invoked")
		return 0, nil
	})
	for _, req := range []Request{
		{Profile: "unknown", Workspace: t.TempDir()},
		{Profile: "task", Workspace: "relative"},
		{Profile: "task", Workspace: "/"},
		{Profile: "task", Workspace: filepath.Join(t.TempDir(), "missing")},
	} {
		if _, err := r.Run(t.Context(), req, Streams{}); err == nil {
			t.Fatal(req)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.Run(ctx, Request{Profile: "task", Workspace: t.TempDir()}, Streams{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestRequestArgs(t *testing.T) {
	cfg := testConfig()
	cfg.Profiles["variable"] = Profile{Program: "/bin/echo", Args: []string{"--"}, AllowArgs: true}
	var seen []string
	r := testRunner(t, cfg, func(ctx context.Context, j invocation, out, errOut io.Writer) (int, error) {
		seen = append(seen, j.Profile.Args...)
		return 0, nil
	})
	req := Request{Workspace: t.TempDir(), Profile: "task", Args: []string{"one arg"}}
	if _, err := r.Run(t.Context(), req, Streams{}); !errors.Is(err, ErrArgsNotAllowed) {
		t.Fatal(err)
	}
	req.Profile = "variable"
	if _, err := r.Run(t.Context(), req, Streams{}); err != nil || len(seen) != 2 || seen[0] != "--" || seen[1] != "one arg" {
		t.Fatal(seen, err)
	}
	req.Args = []string{"a\x00b"}
	if _, err := r.Run(t.Context(), req, Streams{}); err == nil {
		t.Fatal("NUL argument accepted")
	}
}
