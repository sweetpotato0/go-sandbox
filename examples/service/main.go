// This service uses the local Go module and writes the task's output to its caller.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"example.com/go-sandbox"
)

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	r, err := sandbox.New(sandbox.Config{
		Profiles:      map[string]sandbox.Profile{"read-input": {Program: "/bin/cat", Args: []string{"input.txt"}}},
		MaxConcurrent: 1, MaxQueued: 4, MaxDuration: 5 * time.Second,
	})
	if err != nil {
		return err
	}
	defer r.Close()
	dir, err := os.MkdirTemp("", "sandbox-example-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "input.txt"), []byte("hello from the embedded sandbox\n"), 0600); err != nil {
		return err
	}
	result, err := r.Run(ctx, sandbox.Request{Workspace: dir, Profile: "read-input"}, sandbox.Streams{Stdout: os.Stdout, Stderr: os.Stderr})
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("read-input exited with code %d", result.ExitCode)
	}
	return nil
}
