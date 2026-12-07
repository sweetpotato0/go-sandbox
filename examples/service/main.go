// This independent service keeps a private sandbox workspace between commands.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/sweetpotato0/go-sandbox"
)

func main() {
	if err := copyWorkflow(context.Background(), copyConfig(), strings.NewReader("hello from the embedded sandbox\n"), os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func copyConfig() sandbox.Config {
	return sandbox.Config{
		Profiles: map[string]sandbox.Profile{
			"prepare": {Program: "/bin/cp", Args: []string{"input.txt", "output.txt"}},
			"verify":  {Program: "/bin/cat", Args: []string{"output.txt"}},
		},
		MaxConcurrent: 1, MaxQueued: 4, MaxDuration: 5 * time.Second,
	}
}

func copyWorkflow(ctx context.Context, cfg sandbox.Config, input io.Reader, output io.Writer) (err error) {
	runner, err := sandbox.New(cfg)
	if err != nil {
		return err
	}
	defer runner.Close()
	manager, err := sandbox.NewManager(runner, sandbox.ManagerOptions{MaxSessions: 2})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, manager.Close()) }()
	session, err := manager.Create(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, session.Close()) }()
	if _, err = session.WriteFile(ctx, "input.txt", input); err != nil {
		return err
	}
	for _, profile := range []string{"prepare", "verify"} {
		result, err := session.Run(ctx, profile, nil, sandbox.Streams{Stderr: os.Stderr})
		if err != nil {
			return err
		}
		if result.ExitCode != 0 {
			return fmt.Errorf("%s exited with code %d", profile, result.ExitCode)
		}
	}
	_, err = session.ReadFile(ctx, "output.txt", output)
	return err
}
