package main

import (
	"bytes"
	"context"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestLocalNetworkExamples(t *testing.T) {
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("nsjail"); err != nil {
			t.Skip("install nsjail for native network examples")
		}
	} else if runtime.GOOS != "darwin" {
		t.Skip("native execution requires Linux or macOS")
	}
	for _, tc := range []struct{ mode, want string }{
		{"local-get", "fixture replied to GET"},
		{"local-post", "fixture received hello"},
		{"denied", "403; target received zero requests"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			var out bytes.Buffer
			if err := run(context.Background(), tc.mode, &out); err != nil || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("output=%q error=%v", out.String(), err)
			}
		})
	}
}
