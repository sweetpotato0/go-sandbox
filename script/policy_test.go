package script_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sweetpotato0/go-sandbox"
	"github.com/sweetpotato0/go-sandbox/script"
)

func TestPolicyNetwork(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "accepted") }))
	defer origin.Close()
	target := strings.TrimPrefix(origin.URL, "http://")
	e := sessionExecutor(t, script.Config{Network: map[string]sandbox.NetworkPolicy{"shell": {Allow: []string{target}}}})
	s := openSession(t, e)
	if got := runSession(t, s, "shell", fmt.Sprintf("exec /usr/bin/curl -qsSf --noproxy '' '%s'", origin.URL)); got != "accepted" {
		t.Fatal(got)
	}
	if got := runSession(t, s, "python", "import os; print('HTTP_PROXY' in os.environ)"); got != "False\n" {
		t.Fatal(got)
	}
	if _, err := script.New(script.Config{Network: map[string]sandbox.NetworkPolicy{"install-project": {Allow: []string{target}}}}); err == nil {
		t.Fatal("安装模式不应开放网络")
	}
}

func TestPolicyWorkspaceVolume(t *testing.T) {
	requireBackend(t)
	base := t.TempDir()
	if err := os.Chmod(base, 0700); err != nil {
		t.Fatal(err)
	}
	e := sessionExecutor(t, script.Config{BaseDir: base})
	s := openSession(t, e)
	observed := false
	check := func(p []byte) (int, error) {
		var work, scratch string
		err := filepath.WalkDir(base, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			switch entry.Name() {
			case "workspace-marker":
				work = filepath.Dir(path)
			case "scratch-marker":
				scratch = filepath.Dir(path)
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
		if work == "" || scratch == "" || filepath.Dir(work) != filepath.Dir(scratch) || work == scratch {
			return 0, errors.New("工作区与临时目录应位于同一受管存储下")
		}
		observed = true
		return len(p), nil
	}
	r, err := s.Run(context.Background(), "shell", "touch workspace-marker && touch \"$TMPDIR/scratch-marker\" && printf ready", sandbox.Streams{Stdout: writeFunc(check)})
	if err != nil || r.ExitCode != 0 || !observed {
		t.Fatal(r, err, observed)
	}
	var file bytes.Buffer
	if _, err := s.ReadFile(t.Context(), "workspace-marker", &file); err != nil {
		t.Fatal(err)
	}
}

type writeFunc func([]byte) (int, error)

func (w writeFunc) Write(p []byte) (int, error) { return w(p) }

var _ io.Writer = writeFunc(nil)
