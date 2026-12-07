package script_test

import (
	"errors"
	"testing"

	"github.com/sweetpotato0/go-sandbox"
	"github.com/sweetpotato0/go-sandbox/script"
)

func TestScriptCleanupStatus(t *testing.T) {
	e := sessionExecutor(t, script.Config{})
	if pending := e.PendingCleanup(); len(pending) != 0 {
		t.Fatal(pending)
	}
	if err := e.RetryCleanup("unknown"); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatal(err)
	}
}
